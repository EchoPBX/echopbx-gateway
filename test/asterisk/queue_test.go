//go:build asterisk

// Whole calls through the gateway: the built binary, a disposable database, the
// dialplan it publishes, and real SIP calls on the disposable Asterisk.
package asterisk_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
	"github.com/EchoPBX/echopbx-gateway/internal/testdb"
)

// ---- the gateway ----

// switchboard is one test's database and the gateway process that uses it.
type switchboard struct {
	*lab
	t      *testing.T
	db, rt *testdb.DB
	repo   *extensions.Repository
	tenant string
	ext    map[string]string // number → extension ID
	music  *musicLog
	bin    string

	process *exec.Cmd
	output  *syncBuffer
	numbers []string // that must be published
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newSwitchboard has extensions 2001 to 2010 and no queue yet.
func newSwitchboard(t *testing.T) *switchboard {
	t.Helper()
	s := &switchboard{lab: newLab(t), t: t, ext: map[string]string{}}
	s.db = testdb.New(t).Migrate(t)
	s.rt = testdb.NewRealtime(t)
	repo, err := extensions.New(s.db.Config)
	must(t, err)
	t.Cleanup(func() { _ = repo.Close() })
	s.repo = repo
	must(t, s.db.Migrator.QueryRow(`SELECT id::text FROM tenants WHERE number=1`).Scan(&s.tenant))
	for n := 2001; n <= 2010; n++ {
		number := strconv.Itoa(n)
		e, err := repo.CreateExtension(context.Background(), s.tenant, number, "Desk "+number, []byte("unused"))
		must(t, err)
		s.ext[number] = e.ID
	}
	s.exec(`UPDATE extensions SET provisioning_state='active'`)
	s.music = watchMusic(t, s.pbxAMI)
	s.bin = filepath.Join(t.TempDir(), "gateway")
	build := exec.Command("go", "build", "-o", s.bin, "../../cmd/echopbx-gateway")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the gateway: %v\n%s", err, out)
	}
	return s
}

func (s *switchboard) exec(query string, args ...any) {
	s.t.Helper()
	if _, err := s.db.Migrator.Exec(query, args...); err != nil {
		s.t.Fatalf("%s: %v", query, err)
	}
}

// addQueue saves a queue on 600 and joins the members.
func (s *switchboard) addQueue(change func(*queue.Config), members ...string) queue.Config {
	s.t.Helper()
	ctx := context.Background()
	c := queue.DefaultConfig()
	c.Name, c.Number, c.RingSeconds, c.RetrySeconds, c.WrapupSeconds = "Support", "600", 30, 1, 0
	if change != nil {
		change(&c)
	}
	q, err := s.repo.SaveQueue(ctx, s.tenant, c)
	must(s.t, err)
	var ids []string
	for _, number := range members {
		ids = append(ids, s.ext[number])
	}
	must(s.t, s.repo.SetAllowed(ctx, s.tenant, q.ID, ids))
	for _, id := range ids {
		must(s.t, s.repo.SetMemberState(ctx, q.ID, id, true, false, 0))
	}
	// The phone codes are published one by one with the number, in no order.
	s.numbers = append(s.numbers, q.Number, "*0*1*"+q.Number, "*0*2*"+q.Number, "*0*3*"+q.Number)
	return q
}

// addFlow saves a flow on 700.
func (s *switchboard) addFlow(nodes []dialplan.FlowNode, edges ...dialplan.FlowEdge) {
	s.t.Helper()
	nodes = append([]dialplan.FlowNode{{ID: "start", Type: "start"}}, nodes...)
	edges = append([]dialplan.FlowEdge{{From: "start", Out: "next", To: nodes[1].ID}}, edges...)
	flow, err := s.repo.SaveFlow(context.Background(), s.tenant, extensions.CallFlow{Name: "Sales", Number: "700", Graph: dialplan.FlowGraph{Nodes: nodes, Edges: edges}})
	must(s.t, err)
	s.numbers = append(s.numbers, flow.Number)
}

func queueNode(q queue.Config, after ...int) dialplan.FlowNode {
	return dialplan.FlowNode{ID: "q", Type: "queue", Queue: q.ID, Priority: 5, After: after}
}

func ringNode(id, number string, seconds int) dialplan.FlowNode {
	return dialplan.FlowNode{ID: id, Type: "ring", Extensions: []string{number}, Seconds: seconds}
}

func edge(from, out, to string) dialplan.FlowEdge {
	return dialplan.FlowEdge{From: from, Out: out, To: to}
}

// start runs the gateway and returns once it is connected to Asterisk.
func (s *switchboard) start() {
	s.t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	must(s.t, err)
	port := free.Addr().(*net.TCPAddr).Port
	must(s.t, free.Close())
	database, realtime := s.db.Config.Database, s.rt.Config.AsteriskRealtimeDatabase
	s.process, s.output = exec.Command(s.bin), &syncBuffer{}
	s.process.Stdout, s.process.Stderr = s.output, s.output
	// Nothing is inherited: the gateway must reach only the disposable servers.
	s.process.Env = []string{
		"ECHOPBX_HTTP_BIND=127.0.0.1", "ECHOPBX_HTTP_PORT=" + strconv.Itoa(port),
		"ECHOPBX_DB_HOST=" + database.Host, "ECHOPBX_DB_PORT=" + strconv.Itoa(database.Port),
		"ECHOPBX_DB_NAME=" + database.Name, "ECHOPBX_DB_USER=" + database.User,
		"ECHOPBX_DB_PASSWORD=" + database.Password, "ECHOPBX_DB_SSLMODE=disable",
		"ASTERISK_RT_DB_HOST=" + realtime.Host, "ASTERISK_RT_DB_PORT=" + strconv.Itoa(realtime.Port),
		"ASTERISK_RT_DB_NAME=" + realtime.Name, "ASTERISK_RT_DB_USER=" + realtime.User,
		"ASTERISK_RT_DB_PASSWORD=" + realtime.Password, "ASTERISK_RT_DB_SSLMODE=disable",
		"ASTERISK_TENANT_CONTEXTS=true",
		"ASTERISK_ARI_BASE_URL=" + s.pbx.base, "ASTERISK_ARI_APP=" + app,
		"ASTERISK_ARI_USERNAME=" + secret, "ASTERISK_ARI_PASSWORD=" + secret,
		"ASTERISK_AMI_ADDRESS=" + s.pbxAMI, "ASTERISK_AMI_USERNAME=" + secret, "ASTERISK_AMI_PASSWORD=" + secret,
	}
	must(s.t, s.process.Start())
	process, output := s.process, s.output
	s.t.Cleanup(func() {
		_ = process.Process.Kill()
		_, _ = process.Process.Wait()
		if s.t.Failed() {
			s.t.Logf("gateway output:\n%s", output)
		}
	})
	eventually(s.t, "the gateway to connect to ARI", func() bool { return s.connected(s.t) })
}

// kill ends the gateway as a crash would.
func (s *switchboard) kill() {
	s.t.Helper()
	must(s.t, s.process.Process.Kill())
	_, _ = s.process.Process.Wait()
}

// load copies the rows the gateway published into the PBX's dialplan, in place
// of the Realtime tables the disposable Asterisk does not read.
func (s *switchboard) load() {
	s.t.Helper()
	eventually(s.t, "the gateway to publish the dialplan", func() bool {
		for _, number := range s.numbers {
			var n int
			must(s.t, s.rt.Migrator.QueryRow(`SELECT count(*) FROM extensions WHERE context='echopbx-internal' AND exten=$1`, number).Scan(&n))
			if n == 0 {
				return false
			}
		}
		return true
	})
	rows, err := s.rt.Migrator.Query(`SELECT context,exten,priority,app,coalesce(appdata,'') FROM extensions ORDER BY context,exten,priority`)
	must(s.t, err)
	defer rows.Close()
	var conf strings.Builder
	last := ""
	for rows.Next() {
		var context, exten, application, data string
		var priority int
		must(s.t, rows.Scan(&context, &exten, &priority, &application, &data))
		if context != last {
			fmt.Fprintf(&conf, "[%s]\n", context)
			last = context
		}
		fmt.Fprintf(&conf, "exten => %s,%d,%s(%s)\n", exten, priority, application, strings.ReplaceAll(data, ";", `\;`))
	}
	must(s.t, rows.Err())
	s.t.Cleanup(func() { s.install("") })
	s.install(conf.String())
}

func (s *switchboard) install(conf string) {
	s.t.Helper()
	copyIn := exec.Command("docker", "compose", "-f", "compose.yaml", "exec", "-T", "pbx", "sh", "-c", "cat > /tmp/echopbx-flows.conf")
	copyIn.Stdin = strings.NewReader(conf)
	if out, err := copyIn.CombinedOutput(); err != nil {
		s.t.Fatalf("copy the dialplan: %v\n%s", err, out)
	}
	s.pbx.call(s.t, "PUT", "/asterisk/modules/pbx_config.so", nil, nil)
}

// run starts the gateway and loads what it publishes.
func (s *switchboard) run() {
	s.t.Helper()
	s.start()
	s.load()
}

// ---- what happened ----

type turnRow struct {
	ID, Channel, State, Outcome, AnsweredBy, Fired string
	Arrived                                        time.Time
}

func (s *switchboard) turns() []turnRow {
	s.t.Helper()
	rows, err := s.db.Migrator.Query(`SELECT id::text,channel_id,state,outcome,answered_by,fired::text,arrived_at FROM queue_turns ORDER BY arrived_at,id`)
	must(s.t, err)
	defer rows.Close()
	var out []turnRow
	for rows.Next() {
		var r turnRow
		must(s.t, rows.Scan(&r.ID, &r.Channel, &r.State, &r.Outcome, &r.AnsweredBy, &r.Fired, &r.Arrived))
		out = append(out, r)
	}
	must(s.t, rows.Err())
	return out
}

// turn waits until the only turn is in a state.
func (s *switchboard) turn(state string) turnRow {
	s.t.Helper()
	var got []turnRow
	deadline := time.Now().Add(patience + 15*time.Second)
	for {
		got = s.turns()
		if len(got) == 1 && got[0].State == state {
			return got[0]
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("no turn in state %s: %+v", state, got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *switchboard) member(queueID, number string) string {
	s.t.Helper()
	var joined, paused bool
	err := s.db.Migrator.QueryRow(`SELECT joined,paused FROM queue_members WHERE queue_id=$1 AND extension_id=$2`, queueID, s.ext[number]).Scan(&joined, &paused)
	if err != nil && err != sql.ErrNoRows {
		s.t.Fatal(err)
	}
	return fmt.Sprint(joined, paused)
}

// bridged waits for the PBX channel to share a bridge with another one, and
// returns the other.
func (s *switchboard) bridged(channelID string) string {
	s.t.Helper()
	var other string
	eventually(s.t, "the caller to be bridged", func() bool {
		var bridges []struct {
			Channels []string `json:"channels"`
		}
		s.pbx.call(s.t, "GET", "/bridges", nil, &bridges)
		for _, b := range bridges {
			if len(b.Channels) == 2 && slices.Contains(b.Channels, channelID) {
				other = b.Channels[0]
				if other == channelID {
					other = b.Channels[1]
				}
				return true
			}
		}
		return false
	})
	return other
}

func (s *switchboard) channelName(id string) string {
	s.t.Helper()
	for _, c := range s.pbx.channels(s.t) {
		if c.ID == id {
			return c.Name
		}
	}
	return ""
}

// phoneRings waits for an account's phone to have a call.
func (s *switchboard) phoneRings(number string) channel {
	s.t.Helper()
	var c []channel
	eventually(s.t, number+"'s phone to ring", func() bool {
		c = s.phone.channelsOf(s.t, "echopbx_"+number)
		return len(c) > 0
	})
	return c[0]
}

func (s *switchboard) quiet(number string) {
	s.t.Helper()
	eventually(s.t, number+"'s phone to stop", func() bool { return len(s.phone.channelsOf(s.t, "echopbx_"+number)) == 0 })
}

// ---- hold music, which ARI does not report ----

type musicLog struct {
	mu  sync.Mutex
	log []string // "Start <channel id>" or "Stop <channel id>"
}

func watchMusic(t *testing.T, address string) *musicLog {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	must(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = io.WriteString(conn, "Action: Login\r\nUsername: observer\r\nSecret: "+secret+"\r\n\r\n")
	must(t, err)
	r := bufio.NewReader(conn)
	m := &musicLog{}
	loggedIn := make(chan bool, 1)
	go func() {
		block := map[string]string{}
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if line = strings.TrimRight(line, "\r\n"); line != "" {
				k, v, _ := strings.Cut(line, ": ")
				block[k] = v
				continue
			}
			if block["Response"] != "" {
				loggedIn <- block["Response"] == "Success"
			}
			if kind, ok := strings.CutPrefix(block["Event"], "MusicOnHold"); ok {
				m.mu.Lock()
				m.log = append(m.log, kind+" "+block["Uniqueid"])
				m.mu.Unlock()
			}
			block = map[string]string{}
		}
	}()
	select {
	case ok := <-loggedIn:
		if !ok {
			t.Fatal("AMI observer refused")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AMI observer: no answer")
	}
	return m
}

func (m *musicLog) count(what, channelID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, entry := range m.log {
		if entry == what+" "+channelID {
			n++
		}
	}
	return n
}

// playing reports whether the last thing about the channel was music starting.
func (m *musicLog) playing(channelID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	playing := false
	for _, entry := range m.log {
		if kind, id, _ := strings.Cut(entry, " "); id == channelID {
			playing = kind == "Start"
		}
	}
	return playing
}

func (s *switchboard) hears(channelID string) {
	s.t.Helper()
	eventually(s.t, "the caller to hear music", func() bool { return s.music.playing(channelID) })
}

// ---- tests ----

func TestCallerWaitsThenIsAnswered(t *testing.T) {
	s := newSwitchboard(t)
	q := s.addQueue(nil, "2001")
	s.addFlow([]dialplan.FlowNode{queueNode(q)})
	s.run()
	s.answers(t, "echopbx_2001", "4")

	phone := s.dial(t, "caller", "700")
	waiting := s.turn("waiting")
	s.hears(waiting.Channel)
	s.phoneRings("2001")

	got := s.turn("connected")
	if got.ID != waiting.ID || got.AnsweredBy != s.ext["2001"] {
		t.Fatalf("connected turn %+v", got)
	}
	s.bridged(got.Channel)
	eventually(t, "the music to stop", func() bool { return !s.music.playing(got.Channel) })

	s.hangup(t, phone)
	if got := s.turn("ended"); got.Outcome != "answered" {
		t.Errorf("outcome %q", got.Outcome)
	}
	s.quiet("2001")
}

func TestNobodyThere(t *testing.T) {
	s := newSwitchboard(t)
	q := s.addQueue(nil)
	s.addFlow([]dialplan.FlowNode{queueNode(q), ringNode("r", "2002", 30)}, edge("q", "nobody", "r"))
	s.run()

	s.dial(t, "caller", "700")
	got := s.turn("ended")
	if got.Outcome != "nobody" {
		t.Errorf("outcome %q", got.Outcome)
	}
	s.phoneRings("2002")
	s.bridged(got.Channel)
}

func TestBackupAfterSeconds(t *testing.T) {
	s := newSwitchboard(t)
	q := s.addQueue(nil, "2001")
	s.addFlow([]dialplan.FlowNode{queueNode(q, 5), ringNode("r", "2002", 30)}, edge("q", "after:5", "r"))
	s.run()
	s.answers(t, "echopbx_2001", "never")

	start := time.Now()
	s.dial(t, "caller", "700")
	waiting := s.turn("waiting")
	s.phoneRings("2002")
	if waited := time.Since(start); waited < 4*time.Second {
		t.Errorf("the event ran after %s", waited)
	}
	got := s.turn("ended")
	if got.ID != waiting.ID || got.Outcome != "answered" || got.Fired != "{5}" {
		t.Errorf("turn %+v", got)
	}
	s.bridged(got.Channel)
	s.quiet("2001")
}

func TestBackToWaitingKeepsTheTurn(t *testing.T) {
	s := newSwitchboard(t)
	q := s.addQueue(func(c *queue.Config) { c.RingSeconds = 5 }, "2001")
	s.addFlow([]dialplan.FlowNode{queueNode(q, 5), ringNode("r", "2002", 5)}, edge("q", "after:5", "r"))
	s.run()
	s.answers(t, "echopbx_2001", "never")
	s.answers(t, "echopbx_2002", "never")

	s.dial(t, "caller", "700")
	waiting := s.turn("waiting")
	s.hears(waiting.Channel)
	s.turn("branch")
	back := s.turn("waiting")
	if back.ID != waiting.ID || !back.Arrived.Equal(waiting.Arrived) || back.Fired != "{5}" {
		t.Fatalf("after the branch %+v, before it %+v", back, waiting)
	}
	eventually(t, "the music to start again", func() bool {
		return s.music.count("Start", back.Channel) >= 2 && s.music.playing(back.Channel)
	})
	s.answers(t, "echopbx_2001", "")
	if got := s.turn("connected"); got.ID != waiting.ID || got.AnsweredBy != s.ext["2001"] {
		t.Errorf("turn %+v", got)
	}
}

func TestAnswerDuringARingBlockPullsTheCallerBack(t *testing.T) {
	s := newSwitchboard(t)
	q := s.addQueue(nil, "2001")
	s.addFlow([]dialplan.FlowNode{queueNode(q, 5), ringNode("r", "2002", 60)}, edge("q", "after:5", "r"))
	s.run()
	s.answers(t, "echopbx_2001", "10")
	s.answers(t, "echopbx_2002", "never")

	s.dial(t, "caller", "700")
	s.turn("branch")
	s.phoneRings("2002")
	got := s.turn("connected")
	if got.AnsweredBy != s.ext["2001"] {
		t.Errorf("answered by %s", got.AnsweredBy)
	}
	if other := s.bridged(got.Channel); !strings.HasPrefix(s.channelName(other), "PJSIP/echopbx_2001-") {
		t.Errorf("bridged to %s", s.channelName(other))
	}
	s.quiet("2002")
}

func TestGatewayRestartWithAWaitingCaller(t *testing.T) {
	s := newSwitchboard(t)
	s.addQueue(func(c *queue.Config) { c.RingSeconds = 10 }, "2001")
	s.run()
	s.answers(t, "echopbx_2001", "never")

	// The queue's own number, without a flow.
	s.dial(t, "caller", "600")
	waiting := s.turn("waiting")
	s.phoneRings("2001")
	s.kill()
	if s.channelName(waiting.Channel) == "" {
		t.Fatal("the caller did not survive the gateway")
	}
	s.answers(t, "echopbx_2001", "")
	s.start()
	got := s.turn("connected")
	if got.ID != waiting.ID || got.Channel != waiting.Channel {
		t.Errorf("turn %+v, was %+v", got, waiting)
	}
	s.bridged(got.Channel)
}

func TestQueueUnavailableWhileTheGatewayIsDown(t *testing.T) {
	s := newSwitchboard(t)
	q := s.addQueue(nil, "2001")
	s.addFlow([]dialplan.FlowNode{queueNode(q), ringNode("r", "2002", 30)}, edge("q", "unavailable", "r"))
	s.run()
	s.kill()
	eventually(t, "the application to disconnect", func() bool { return !s.connected(t) })

	s.dial(t, "caller", "700")
	s.phoneRings("2002")
	eventually(t, "2002 to take the call", func() bool {
		c := s.phone.channelsOf(t, "echopbx_2002")
		return len(c) == 1 && c[0].State == "Up"
	})
	if got := s.turns(); len(got) != 0 {
		t.Errorf("turns %+v", got)
	}
}

func TestPhoneCodeJoins(t *testing.T) {
	s := newSwitchboard(t)
	q := s.addQueue(nil, "2001")
	s.exec(`UPDATE queue_members SET joined=FALSE`)
	s.run()

	code := func(account, number, want string) {
		t.Helper()
		c := s.dial(t, account, number)
		deadline := time.Now().Add(patience)
		for s.member(q.ID, "2001") != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s from %s: member is %q, want %q; PBX channels %+v", number, account, s.member(q.ID, "2001"), want, s.pbx.channels(t))
			}
			time.Sleep(50 * time.Millisecond)
		}
		eventually(t, "the code call to be ended by the PBX", func() bool {
			return !slices.ContainsFunc(s.phone.channels(t), func(x channel) bool { return x.ID == c.ID })
		})
	}
	code("echopbx_2001", "*0*1*600", "true false")
	code("echopbx_2001", "*0*3*600", "true true")
	code("echopbx_2001", "*0*3*600", "true false")
	// A phone that is not allowed changes nothing.
	code("echopbx_2002", "*0*2*600", "true false")
	code("echopbx_2001", "*0*2*600", "false false")
}

func TestMemberHoldAndBlindTransferKeepTheCallerConnected(t *testing.T) {
	s := newSwitchboard(t)
	s.addQueue(nil, "2001")
	s.run()
	phoneApp := listenApp(t, s.phone, "phone")

	s.dial(t, "caller", "600")
	got := s.turn("connected")
	s.bridged(got.Channel)
	member := s.phoneRings("2001")

	redirect := func(context, exten string) {
		t.Helper()
		res := amiAction(t, s.phoneAMI, "Action", "Redirect", "Channel", member.Name, "Context", context, "Exten", exten, "Priority", "1")
		if res["Response"] != "Success" {
			t.Fatalf("redirect to %s: %v", context, res)
		}
	}
	from := phoneApp.mark()
	redirect("hold", "s")
	phoneApp.wait(t, from, "the member's phone in the application", about("StasisStart", member.ID))
	path := "/channels/" + url.PathEscape(member.ID) + "/hold"
	s.phone.call(t, "POST", path, nil, nil)
	s.hears(got.Channel)
	s.phone.call(t, "DELETE", path, nil, nil)
	eventually(t, "the caller to be off hold", func() bool { return !s.music.playing(got.Channel) })
	s.turn("connected")

	redirect("transfer", "101")
	// Asterisk puts a channel of its own in the member's place.
	standIn := func() string {
		other := s.bridged(got.Channel)
		if !strings.HasPrefix(s.channelName(other), "Local/101@") {
			return ""
		}
		return other
	}
	eventually(t, "the caller to be transferred", func() bool { return standIn() != "" })
	s.quiet("2001")
	// Past the sweep, which must not take anyone for gone.
	time.Sleep(12 * time.Second)
	if s.channelName(got.Channel) == "" || standIn() == "" {
		t.Fatal("the transferred caller was cut off")
	}
	if turn := s.turns()[0]; turn.State != "connected" {
		t.Errorf("during the transferred call %+v", turn)
	}

	// Whoever took the transfer hangs up, which must not leave the caller alone.
	for _, c := range s.pbx.channels(t) {
		if strings.HasPrefix(c.Name, "Local/101@") && strings.HasSuffix(c.Name, ";2") {
			s.pbx.call(t, "DELETE", "/channels/"+url.PathEscape(c.ID), nil, nil)
		}
	}
	eventually(t, "the caller to be released", func() bool { return s.channelName(got.Channel) == "" })
	if ended := s.turn("ended"); ended.Outcome != "answered" {
		t.Errorf("outcome %q", ended.Outcome)
	}
}

func TestCallerBlindTransferKeepsTheMemberConnected(t *testing.T) {
	s := newSwitchboard(t)
	s.addQueue(nil, "2001")
	s.run()

	phone := s.dial(t, "caller", "600")
	got := s.turn("connected")
	member := s.bridged(got.Channel)
	var name string
	for _, c := range s.phone.channels(t) {
		if c.ID == phone.ID {
			name = c.Name
		}
	}
	if res := amiAction(t, s.phoneAMI, "Action", "Redirect", "Channel", name, "Context", "transfer", "Exten", "101", "Priority", "1"); res["Response"] != "Success" {
		t.Fatalf("redirect: %v", res)
	}
	eventually(t, "the member to be transferred", func() bool {
		return strings.HasPrefix(s.channelName(s.bridged(member)), "Local/101@")
	})
	eventually(t, "the caller to be gone", func() bool { return s.channelName(got.Channel) == "" })
	time.Sleep(12 * time.Second)
	if s.channelName(member) == "" {
		t.Fatal("the transferred member was cut off")
	}
	if turn := s.turns()[0]; turn.State != "connected" {
		t.Errorf("during the transferred call %+v", turn)
	}
	for _, c := range s.pbx.channels(t) {
		if strings.HasPrefix(c.Name, "Local/101@") && strings.HasSuffix(c.Name, ";2") {
			s.pbx.call(t, "DELETE", "/channels/"+url.PathEscape(c.ID), nil, nil)
		}
	}
	s.quiet("2001")
	if ended := s.turn("ended"); ended.Outcome != "answered" {
		t.Errorf("outcome %q", ended.Outcome)
	}
}

// phoneName is the name, on the phone Asterisk, of one of its channels.
func (s *switchboard) phoneName(id string) string {
	s.t.Helper()
	for _, c := range s.phone.channels(s.t) {
		if c.ID == id {
			return c.Name
		}
	}
	s.t.Fatalf("no phone channel %s", id)
	return ""
}

// blindTransfer has a phone transfer its call to a PBX number.
func (s *switchboard) blindTransfer(phoneChannel, number string) {
	s.t.Helper()
	res := amiAction(s.t, s.phoneAMI, "Action", "Redirect", "Channel", s.phoneName(phoneChannel), "Context", "transfer", "Exten", number, "Priority", "1")
	if res["Response"] != "Success" {
		s.t.Fatalf("transfer to %s: %v", number, res)
	}
}

// talksTo2002 reports whether a PBX channel is bridged to 2002's phone, directly
// or through the channel pair a transfer made, followed to its far end.
func (s *switchboard) talksTo2002(id string) bool {
	s.t.Helper()
	var bridges []struct {
		Channels []string `json:"channels"`
	}
	s.pbx.call(s.t, "GET", "/bridges", nil, &bridges)
	names, ids := map[string]string{}, map[string]string{}
	for _, c := range s.pbx.channels(s.t) {
		names[c.ID], ids[c.Name] = c.Name, c.ID
	}
	peer := func(id string) string {
		for _, b := range bridges {
			if len(b.Channels) == 2 && slices.Contains(b.Channels, id) {
				if b.Channels[0] == id {
					return b.Channels[1]
				}
				return b.Channels[0]
			}
		}
		return ""
	}
	other := peer(id)
	if near, ok := strings.CutSuffix(names[other], ";1"); ok {
		other = peer(ids[near+";2"])
	}
	return strings.HasPrefix(names[other], "PJSIP/echopbx_2002-")
}

// A transfer to a phone or back into a queue, by either end of a queue call.
func TestBlindTransferToAPhoneOrAQueue(t *testing.T) {
	for _, tc := range []struct{ name, by, number string }{
		{"member to a phone", "member", "102"},
		{"caller to a phone", "caller", "102"},
		{"member back to the queue", "member", "600"},
		{"caller to the queue", "caller", "600"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSwitchboard(t)
			s.addQueue(nil, "2001", "2002")
			s.run()
			s.answers(t, "echopbx_2002", "never")

			phone := s.dial(t, "caller", "600")
			got := s.turn("connected")
			member := s.bridged(got.Channel)
			transferrer, stays := s.phoneRings("2001").ID, got.Channel
			if tc.by == "caller" {
				transferrer, stays = phone.ID, member
			}
			s.quiet("2002") // it stopped ringing when 2001 answered
			// Only 2002 takes what comes next.
			s.answers(t, "echopbx_2002", "")
			s.answers(t, "echopbx_2001", "never")
			s.blindTransfer(transferrer, tc.number)

			eventually(t, "the one who stayed to reach 2002", func() bool { return s.talksTo2002(stays) })
			time.Sleep(12 * time.Second) // past the sweep
			if s.channelName(stays) == "" || !s.talksTo2002(stays) {
				t.Fatalf("cut off after the transfer; turns %+v", s.turns())
			}

			// 2002 hangs up, which ends the call for the one who stayed.
			for _, c := range s.phone.channelsOf(t, "echopbx_2002") {
				s.hangup(t, c)
			}
			eventually(t, "the one who stayed to be released", func() bool { return s.channelName(stays) == "" })
			eventually(t, "every turn to end as answered", func() bool {
				return !slices.ContainsFunc(s.turns(), func(r turnRow) bool { return r.State != "ended" || r.Outcome != "answered" })
			})
		})
	}
}

// The target of PROJECT.md: 100 calls, waiting and talking.
func TestOneHundredCallers(t *testing.T) {
	const callers = 100
	s := newSwitchboard(t)
	var members []string
	for n := 2001; n <= 2010; n++ {
		members = append(members, strconv.Itoa(n))
	}
	s.addQueue(func(c *queue.Config) { c.Strategy, c.RetrySeconds = queue.StrategyLongestIdle, 0 }, members...)
	s.run()
	// Nobody answers until all are waiting.
	for _, number := range members {
		s.answers(t, "echopbx_"+number, "never")
	}
	s.exec(`UPDATE queues SET ring_seconds=5`)
	for range callers {
		s.dial(t, "caller", "600")
	}
	deadline := time.Now().Add(time.Minute)
	for len(s.turns()) < callers {
		if time.Now().After(deadline) {
			t.Fatalf("%d callers arrived", len(s.turns()))
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, number := range members {
		s.answers(t, "echopbx_"+number, "")
	}

	start := time.Now()
	hungUp := map[string]bool{}
	answeredBy := map[string]int{}
	for deadline = time.Now().Add(3 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		turns := s.turns()
		ended := 0
		for _, turn := range turns {
			switch turn.State {
			case "ended":
				ended++
			case "connected":
				if !hungUp[turn.Channel] {
					// The conversation is over: the caller's side hangs up.
					s.pbx.call(t, "DELETE", "/channels/"+url.PathEscape(turn.Channel), nil, nil)
					hungUp[turn.Channel] = true
				}
			}
		}
		if ended == callers {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d turns ended after 3 minutes, %d connected", ended, len(turns), len(hungUp))
		}
	}
	seen := map[string]bool{}
	for _, turn := range s.turns() {
		if turn.Outcome != "answered" || turn.AnsweredBy == "" || seen[turn.Channel] {
			t.Errorf("turn %+v", turn)
		}
		seen[turn.Channel] = true
		answeredBy[turn.AnsweredBy]++
	}
	t.Logf("%d callers answered in %s; per member: %v", len(seen), time.Since(start).Round(time.Second), answeredBy)
	if len(seen) != callers || len(hungUp) != callers || len(answeredBy) != len(members) {
		t.Errorf("%d turns, %d answered calls, %d members used", len(seen), len(hungUp), len(answeredBy))
	}
}
