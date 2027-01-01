//go:build asterisk

// Package asterisk_test talks to the disposable Asterisk of compose.yaml.
// Run: eval "$(sh scripts/test-asterisk.sh)" && go test -tags asterisk ./test/asterisk/
package asterisk_test

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	app    = "echopbx-dev" // the Stasis application named in pbx/extensions.conf
	secret = "devonly"     // ARI and AMI user and password
)

func env(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skip(name + " is not set (see scripts/test-asterisk.sh)")
	}
	return v
}

// ---- ARI ----

type ari struct{ base string }

type channel struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

type event struct {
	Type        string   `json:"type"`
	Args        []string `json:"args"`
	Channel     channel  `json:"channel"`
	Caller      channel  `json:"caller"` // of a Dial event
	Dialstatus  string   `json:"dialstatus"`
	DeviceState struct {
		Name  string `json:"name"`
		State string `json:"state"`
	} `json:"device_state"`
	Playback struct {
		ID    string `json:"id"`
		State string `json:"state"` // of PlaybackFinished: "done" or "failed"
	} `json:"playback"`
}

// call does one request and fails the test on a non-2xx answer. path is already
// escaped. out may be nil.
func (a ari) call(t *testing.T, method, path string, query url.Values, out any) {
	t.Helper()
	target := a.base + "/ari" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(secret, secret)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if res.StatusCode/100 != 2 {
		t.Fatalf("%s %s: HTTP %d %s", method, path, res.StatusCode, body)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
}

func (a ari) channels(t *testing.T) []channel {
	t.Helper()
	var out []channel
	a.call(t, "GET", "/channels", nil, &out)
	return out
}

// channelsOf lists the channels of one PJSIP endpoint.
func (a ari) channelsOf(t *testing.T, endpoint string) []channel {
	t.Helper()
	var out []channel
	for _, c := range a.channels(t) {
		if strings.HasPrefix(c.Name, "PJSIP/"+endpoint+"-") {
			out = append(out, c)
		}
	}
	return out
}

// ---- events ----

// events records everything the application receives, so that a wait can never
// miss an event that arrived before it was asked for.
type events struct {
	conn *websocket.Conn
	mu   sync.Mutex
	log  []event
	err  error // why reading stopped
}

// listen registers the application; calls can reach Stasis() once it returns.
func listen(t *testing.T, a ari) *events {
	t.Helper()
	return listenApp(t, a, app)
}

func listenApp(t *testing.T, a ari, name string) *events {
	t.Helper()
	u := "ws" + strings.TrimPrefix(a.base, "http") + "/ari/events?app=" + name
	auth := base64.StdEncoding.EncodeToString([]byte(secret + ":" + secret))
	conn, _, err := websocket.DefaultDialer.Dial(u, http.Header{"Authorization": {"Basic " + auth}})
	if err != nil {
		t.Fatalf("ARI events: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	e := &events{conn: conn}
	go func() {
		for {
			var ev event
			if err := conn.ReadJSON(&ev); err != nil {
				e.mu.Lock()
				e.err = err
				e.mu.Unlock()
				return
			}
			e.mu.Lock()
			e.log = append(e.log, ev)
			e.mu.Unlock()
		}
	}()
	return e
}

// drop cuts the connection, as a gateway that dies or loses the network would.
func (e *events) drop() { _ = e.conn.Close() }

// mark is a position to wait from.
func (e *events) mark() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.log)
}

func (e *events) wait(t *testing.T, from int, what string, match func(event) bool) event {
	t.Helper()
	ev, _ := e.waitAt(t, from, what, match)
	return ev
}

// waitAt is wait that also returns the position after the event it found, to
// wait for something that has to come later.
func (e *events) waitAt(t *testing.T, from int, what string, match func(event) bool) (event, int) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for {
		e.mu.Lock()
		for i := from; i < len(e.log); i++ {
			if match(e.log[i]) {
				ev := e.log[i]
				e.mu.Unlock()
				return ev, i + 1
			}
		}
		if time.Now().After(deadline) {
			var seen []string
			for _, ev := range e.log[from:] {
				seen = append(seen, ev.Type)
			}
			err := e.err
			e.mu.Unlock()
			t.Fatalf("timed out waiting for %s; event connection error: %v; events since the mark: %v", what, err, seen)
		}
		e.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
}

func stasisStart(arg string) func(event) bool {
	return func(ev event) bool { return ev.Type == "StasisStart" && len(ev.Args) > 0 && ev.Args[0] == arg }
}

func about(kind, channelID string) func(event) bool {
	return func(ev event) bool { return ev.Type == kind && ev.Channel.ID == channelID }
}

// patience is how long any wait lasts before the test fails.
const patience = 15 * time.Second

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---- AMI ----

// amiAction logs in, runs one action and returns its response fields.
func amiAction(t *testing.T, address string, fields ...string) map[string]string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		t.Fatalf("AMI %s: %v", address, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(conn)
	line := func() string {
		s, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("AMI %s: %v", address, err)
		}
		return strings.TrimRight(s, "\r\n")
	}
	line() // banner
	send := func(fields ...string) map[string]string {
		var b strings.Builder
		for i := 0; i+1 < len(fields); i += 2 {
			fmt.Fprintf(&b, "%s: %s\r\n", fields[i], fields[i+1])
		}
		b.WriteString("\r\n")
		if _, err := io.WriteString(conn, b.String()); err != nil {
			t.Fatalf("AMI %s: %v", address, err)
		}
		for {
			block := map[string]string{}
			for s := line(); s != ""; s = line() {
				k, v, _ := strings.Cut(s, ": ")
				block[k] = v
			}
			if block["Response"] != "" {
				return block
			}
		}
	}
	if res := send("Action", "Login", "Username", secret, "Secret", secret); res["Response"] != "Success" {
		t.Fatalf("AMI login: %v", res)
	}
	return send(fields...)
}

// ---- the lab: PBX plus phone ----

type lab struct {
	pbx, phone       ari
	pbxAMI, phoneAMI string
}

// newLab starts from no calls on either side and no device subscriptions, and
// leaves no calls behind.
func newLab(t *testing.T) *lab {
	t.Helper()
	l := &lab{
		pbx:      ari{env(t, "ECHOPBX_TEST_ARI_URL")},
		phone:    ari{env(t, "ECHOPBX_TEST_PHONE_ARI_URL")},
		pbxAMI:   env(t, "ECHOPBX_TEST_AMI_ADDR"),
		phoneAMI: env(t, "ECHOPBX_TEST_PHONE_AMI_ADDR"),
	}
	l.hangupAll(t)
	l.unsubscribeDevices(t)
	t.Cleanup(func() { l.hangupAll(t) })
	return l
}

// unsubscribeDevices drops the device state subscriptions an earlier test left:
// they belong to the application name and come back with its next connection.
// Asterisk only shows them while the application is connected (404 otherwise),
// so this connects to look. Channel subscriptions end with their channels.
func (l *lab) unsubscribeDevices(t *testing.T) {
	t.Helper()
	conn := listen(t, l.pbx)
	var out struct {
		DeviceNames []string `json:"device_names"`
	}
	l.pbx.call(t, "GET", "/applications/"+app, nil, &out)
	for _, name := range out.DeviceNames {
		l.pbx.call(t, "DELETE", "/applications/"+app+"/subscription", url.Values{"eventSource": {"deviceState:" + name}}, nil)
	}
	conn.drop()
	// Gone before the test connects, so the old connection's end cannot take
	// the new one with it.
	eventually(t, "the application to disconnect", func() bool { return !l.connected(t) })
}

func (l *lab) connected(t *testing.T) bool {
	t.Helper()
	req, err := http.NewRequest("GET", l.pbx.base+"/ari/applications/"+app, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(secret, secret)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("GET application: %v", err)
	}
	_ = res.Body.Close()
	return res.StatusCode != http.StatusNotFound
}

func (l *lab) hangupAll(t *testing.T) {
	t.Helper()
	// An application's bridge outlives its channels, and keeps the application
	// listed after it disconnects.
	defer func() {
		var bridges []struct {
			ID string `json:"id"`
		}
		l.pbx.call(t, "GET", "/bridges", nil, &bridges)
		for _, b := range bridges {
			req, _ := http.NewRequest("DELETE", l.pbx.base+"/ari/bridges/"+url.PathEscape(b.ID), nil)
			req.SetBasicAuth(secret, secret)
			if res, err := http.DefaultClient.Do(req); err == nil {
				_ = res.Body.Close()
			}
		}
	}()
	eventually(t, "all calls to end", func() bool {
		left := 0
		for _, a := range []ari{l.phone, l.pbx} {
			for _, c := range a.channels(t) {
				left++
				// It may be gone already, so the answer is not checked.
				req, _ := http.NewRequest("DELETE", a.base+"/ari/channels/"+url.PathEscape(c.ID), nil)
				req.SetBasicAuth(secret, secret)
				if res, err := http.DefaultClient.Do(req); err == nil {
					_ = res.Body.Close()
				}
			}
		}
		return left == 0
	})
}

// dial places a call from a phone account ("echopbx_2001", or "caller" for an
// outside caller) to a PBX number, and returns the phone's end of it.
func (l *lab) dial(t *testing.T, account, number string) channel {
	t.Helper()
	var c channel
	l.phone.call(t, "POST", "/channels", url.Values{
		"endpoint": {"PJSIP/" + number + "@" + account},
		"context":  {"idle"}, "extension": {"s"}, "priority": {"1"},
	}, &c)
	return c
}

func (l *lab) hangup(t *testing.T, c channel) {
	t.Helper()
	l.phone.call(t, "DELETE", "/channels/"+url.PathEscape(c.ID), nil, nil)
}

// answers scripts how an account treats calls; see phone/extensions.conf.
func (l *lab) answers(t *testing.T, account, how string) {
	t.Helper()
	set := func(v string) {
		l.phone.call(t, "POST", "/asterisk/variable", url.Values{"variable": {"ANSWER_" + account}, "value": {v}}, nil)
	}
	set(how)
	t.Cleanup(func() { set("") })
}

// register turns an account's registration on or off.
func (l *lab) register(t *testing.T, account string, on bool) {
	t.Helper()
	action := "PJSIPUnregister"
	if on {
		action = "PJSIPRegister"
	}
	if res := amiAction(t, l.phoneAMI, "Action", action, "Registration", account); res["Response"] != "Success" {
		t.Fatalf("%s %s: %v", action, account, res)
	}
}
