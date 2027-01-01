package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/queue"
)

type fakeQueueEngine struct {
	reloads   int
	sets      []string
	setErr    error
	reachable map[string]bool
}

func (f *fakeQueueEngine) Reload(context.Context) { f.reloads++ }
func (f *fakeQueueEngine) SetMember(_ context.Context, queueID, extensionID string, joined, paused bool) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.sets = append(f.sets, queueID+" "+extensionID+" "+map[bool]string{true: "joined", false: "left"}[joined]+map[bool]string{true: " paused"}[paused])
	return nil
}
func (f *fakeQueueEngine) Reachable(extensionID string) bool { return f.reachable[extensionID] }

func queueWorld(t *testing.T) *contextWorld {
	t.Helper()
	w := lineWorld(t)
	w.srv.cfg.ARI.App = "echopbx"
	return w
}

// extensionOf is the id of a tenant's extension.
func (w *contextWorld) extensionOf(tenantID, number string) string {
	w.t.Helper()
	return w.value(`SELECT id::text FROM extensions WHERE tenant_id=$1 AND extension=$2`, tenantID, number)
}

func queueBody(name, number string, allowed ...string) string {
	if allowed == nil {
		allowed = []string{}
	}
	body, _ := json.Marshal(map[string]any{"name": name, "number": number, "allowedExtensionIds": allowed})
	return string(body)
}

func (w *contextWorld) addQueue(who person, tenantID, name, number string, allowed ...string) queueView {
	w.t.Helper()
	var out queueView
	body := w.want(201, who, "POST", "/v1/queues", tenantID, queueBody(name, number, allowed...))
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatalf("%v: %s", err, body)
	}
	return out
}

func (w *contextWorld) queues(who person, tenantID string) []queueView {
	w.t.Helper()
	var out []queueView
	body := w.want(200, who, "GET", "/v1/queues", tenantID, "")
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatalf("%v: %s", err, body)
	}
	return out
}

func (w *contextWorld) queueKey(id string) string {
	w.t.Helper()
	return w.value(`SELECT key::text FROM queues WHERE id=$1`, id)
}

func queueGraph(queueID string) string {
	return `{"nodes":[{"id":"start","type":"start","x":0,"y":0},{"id":"q","type":"queue","x":0,"y":1,"queue":"` + queueID + `","priority":5}],"edges":[{"from":"start","out":"next","to":"q"}]}`
}

func TestAQueueIsPublishedBehindItsNumber(t *testing.T) {
	w := queueWorld(t)
	engine := &fakeQueueEngine{}
	w.srv.SetQueueEngine(engine)
	ext := w.extensionOf(w.a, "2001")
	q := w.addQueue(w.alice, w.a, "Support", "600", ext)
	if !q.Live || q.Problem != "" {
		t.Fatalf("not live: %+v", q)
	}
	if q.Strategy != "ringall" || q.RingSeconds != 20 || q.RetrySeconds != 5 || q.WrapupSeconds != 10 || q.Music != "default" {
		t.Errorf("defaults: %+v", q)
	}
	if !slices.Equal(q.AllowedExtensionIDs, []string{ext}) || len(q.Members) != 1 || q.Members[0].Extension != "2001" {
		t.Errorf("members: %+v", q)
	}
	key := w.queueKey(q.ID)
	if got := w.rows("echopbx-internal", "600"); got != "Goto echopbx-t001-flows,q"+key+",1" {
		t.Errorf("phone entry: %q", got)
	}
	if got := w.rows("echopbx-t001-flows", "q"+key); !strings.Contains(got, "Stasis echopbx,direct,"+key) {
		t.Errorf("queue rows: %q", got)
	}
	if got := w.rows("echopbx-t001-flows", "qback"); !strings.Contains(got, "Stasis echopbx,back") {
		t.Errorf("back rows: %q", got)
	}
	if !strings.Contains(w.declared(), "echopbx-t001-flows") {
		t.Errorf("flow context not declared: %s", w.declared())
	}
	if engine.reloads != 1 {
		t.Errorf("reloads: %d", engine.reloads)
	}

	// A flow with a queue block publishes now, and does not disturb the queue.
	flow := w.addFlow(w.a, "Sales", "700", queueGraph(q.ID))
	if !flow.Live {
		t.Fatalf("flow not live: %+v", flow)
	}
	if got := w.rows("echopbx-t001-flows", "f"+w.value(`SELECT key::text FROM call_flows`)+"n1"); !strings.Contains(got, "Stasis echopbx,queue,") {
		t.Errorf("flow rows: %q", got)
	}
	if w.rows("echopbx-internal", "600") == "" {
		t.Error("the queue jump was cleaned away")
	}

	// A new number moves the jumps; zero retry and wrap-up are kept, as is
	// everything the request leaves out.
	var saved queueView
	body := w.want(200, w.alice, "PUT", "/v1/queues/"+q.ID, w.a, `{"number":"601","retrySeconds":0,"wrapupSeconds":0}`)
	if err := json.Unmarshal([]byte(body), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Name != "Support" || saved.RetrySeconds != 0 || saved.WrapupSeconds != 0 || saved.RingSeconds != 20 || len(saved.AllowedExtensionIDs) != 1 {
		t.Errorf("after the change: %+v", saved)
	}
	w.want(200, w.alice, "PUT", "/v1/queues/"+q.ID, w.a, `{"ringSeconds":30}`)
	if got := w.value(`SELECT concat_ws(' ',retry_seconds,wrapup_seconds,ring_seconds) FROM queues`); got != "0 0 30" {
		t.Errorf("stored: %s", got)
	}
	if w.rows("echopbx-internal", "600") != "" || w.rows("echopbx-internal", "*0*1*600") != "" || w.rows("echopbx-internal", "601") == "" {
		t.Errorf("routes after renumbering: %s", w.routes())
	}

	w.want(200, w.alice, "PUT", "/v1/queues/"+q.ID, w.a, `{"allowedExtensionIds":[]}`)
	if got := w.value(`SELECT count(*)::text FROM queue_members`); got != "0" {
		t.Errorf("members left: %s", got)
	}

	// A new queue can be created with no retry or wrap-up at all.
	var zero queueView
	body = w.want(201, w.alice, "POST", "/v1/queues", w.a, `{"name":"Fast","number":"602","retrySeconds":0,"wrapupSeconds":0}`)
	if err := json.Unmarshal([]byte(body), &zero); err != nil {
		t.Fatal(err)
	}
	if zero.RetrySeconds != 0 || zero.WrapupSeconds != 0 || zero.RingSeconds != 20 {
		t.Errorf("zeros: %+v", zero)
	}
}

func TestQueueSettingsOutOfRangeAreRefused(t *testing.T) {
	w := queueWorld(t)
	for _, body := range []string{
		`{"name":"","number":"600"}`,
		`{"name":"` + strings.Repeat("a", 81) + `","number":"600"}`,
		`{"name":"x","number":"6"}`,
		`{"name":"x","number":"*600"}`,
		`{"name":"x","number":"600","strategy":"random"}`,
		`{"name":"x","number":"600","strategy":""}`,
		`{"name":"x","number":"600","ringSeconds":4}`,
		`{"name":"x","number":"600","retrySeconds":61}`,
		`{"name":"x","number":"600","wrapupSeconds":601}`,
		`{"name":"x","number":"600","maxCallers":1001}`,
		`{"name":"x","number":"600","autopauseAfter":21}`,
		`{"name":"x","number":"600","music":"a b;c"}`,
		`{"name":"x","number":"600","allowedExtensionIds":["nope"]}`,
		`{"name":"x","number":"600","key":7}`,
		`not json`,
	} {
		w.want(400, w.alice, "POST", "/v1/queues", w.a, body)
	}
	if got := w.value(`SELECT count(*)::text FROM queues`); got != "0" {
		t.Errorf("stored: %s", got)
	}
	w.addQueue(w.alice, w.a, "Support", "600")
	w.want(409, w.alice, "POST", "/v1/queues", w.a, queueBody("Support", "601"))

	// A store failure is not the client's fault.
	w.exec(`ALTER TABLE queues ADD CONSTRAINT boom CHECK (name <> 'boom')`)
	w.want(500, w.alice, "POST", "/v1/queues", w.a, queueBody("boom", "602"))
}

func TestAQueueNumberIsNobodyElses(t *testing.T) {
	w := queueWorld(t)
	if got := w.want(409, w.alice, "POST", "/v1/queues", w.a, queueBody("Clash", "2001")); !strings.Contains(got, "extension") {
		t.Errorf("does not say what has the number: %q", got)
	}
	w.addFlow(w.a, "Sales", "700", ringGraph)
	w.want(409, w.alice, "POST", "/v1/queues", w.a, queueBody("Clash", "700"))
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/800", w.a, `{"name":"x","steps":[{"kind":"hangup"}]}`)
	w.want(409, w.alice, "POST", "/v1/queues", w.a, queueBody("Clash", "800"))

	q := w.addQueue(w.alice, w.a, "Support", "600")
	w.want(409, w.alice, "POST", "/v1/queues", w.a, queueBody("Other", "600"))
	// Keeping its own number is no clash.
	w.want(200, w.alice, "PUT", "/v1/queues/"+q.ID, w.a, `{"number":"600"}`)
	other := w.addQueue(w.alice, w.a, "Other", "601")
	w.want(409, w.alice, "PUT", "/v1/queues/"+other.ID, w.a, `{"number":"600"}`)

	w.want(409, w.alice, "POST", "/v1/extensions", w.a, `{"number":"600","name":"Desk"}`)
	if got := w.want(409, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Clash", "600", ringGraph)); !strings.Contains(got, "queue") {
		t.Errorf("does not say a queue has it: %q", got)
	}
	w.want(409, w.alice, "PUT", "/v1/dialplan/echopbx-internal/600", w.a, `{"name":"x","steps":[{"kind":"hangup"}]}`)
	// Another tenant has its own numbers.
	w.addQueue(w.bob, w.b, "Support", "600")
}

func TestQueuesStayInTheirTenant(t *testing.T) {
	w := queueWorld(t)
	engine := &fakeQueueEngine{}
	w.srv.SetQueueEngine(engine)
	extA, extB := w.extensionOf(w.a, "2001"), w.extensionOf(w.b, "2001")
	q := w.addQueue(w.alice, w.a, "Support", "600", extA)
	own := w.addQueue(w.bob, w.b, "Theirs", "600", extB)
	w.want(204, w.bob, "PUT", "/v1/users/"+w.bob.id+"/extensions/"+extB, w.b, "")

	if got := w.queues(w.bob, w.b); len(got) != 1 || got[0].ID != own.ID {
		t.Errorf("another tenant sees %+v", got)
	}
	w.want(404, w.bob, "PUT", "/v1/queues/"+q.ID, w.b, `{"name":"Mine"}`)
	w.want(404, w.bob, "DELETE", "/v1/queues/"+q.ID, w.b, "")
	on := `{"joined":true,"paused":false}`
	w.want(404, w.bob, "PUT", "/v1/queues/"+q.ID+"/members/"+extA, w.b, on)
	// Another tenant's extension is not a member of the caller's queue.
	w.want(404, w.bob, "PUT", "/v1/queues/"+own.ID+"/members/"+extA, w.b, on)
	w.want(404, w.bob, "PUT", "/v1/me/queues/"+q.ID+"/extensions/"+extB, w.b, on)
	w.want(403, w.bob, "PUT", "/v1/me/queues/"+own.ID+"/extensions/"+extA, w.b, on)
	w.want(400, w.bob, "POST", "/v1/queues", w.b, queueBody("Steal", "601", extA))
	w.want(400, w.bob, "PUT", "/v1/queues/"+own.ID, w.b, `{"allowedExtensionIds":["`+extA+`"]}`)
	w.want(400, w.bob, "POST", "/v1/call-flows", w.b, flowBody("Steal", "700", queueGraph(q.ID)))
	// Not a member of that tenant at all.
	w.want(403, w.bob, "GET", "/v1/queues", w.a, "")

	if len(engine.sets) != 0 {
		t.Errorf("the engine was told: %v", engine.sets)
	}
	if got := w.value(`SELECT concat_ws(' ',count(*),count(*) FILTER (WHERE joined)) FROM queue_members`); got != "2 0" {
		t.Errorf("members: %s", got)
	}
}

func TestAUserJoinsOnlyWithTheirOwnAllowedExtension(t *testing.T) {
	w := queueWorld(t)
	engine := &fakeQueueEngine{reachable: map[string]bool{}}
	w.srv.SetQueueEngine(engine)
	own := w.extensionOf(w.a, "2001")
	other, _ := w.create(w.alice, w.a, "2002")
	unallowed, _ := w.create(w.alice, w.a, "2003")
	agent := w.person("agent@example.test", w.a, "agent")
	for _, ext := range []string{own, unallowed} {
		w.want(204, w.alice, "PUT", "/v1/users/"+agent.id+"/extensions/"+ext, w.a, "")
	}
	q := w.addQueue(w.alice, w.a, "Support", "600", own, other)
	engine.reachable[own] = true

	mine := func() string { return strings.TrimSpace(w.want(200, agent, "GET", "/v1/me/queues", w.a, "")) }
	want := `[{"queueId":"` + q.ID + `","name":"Support","extensionId":"` + own + `","extension":"2001","joined":false,"paused":false,"reachable":true}]`
	if got := mine(); got != want {
		t.Errorf("my queues:\n%s\nwant\n%s", got, want)
	}

	target := "/v1/me/queues/" + q.ID + "/extensions/"
	on := `{"joined":true,"paused":true}`
	w.want(204, agent, "PUT", target+own, w.a, on)
	if !slices.Equal(engine.sets, []string{q.ID + " " + own + " joined paused"}) {
		t.Errorf("sets: %v", engine.sets)
	}
	w.want(403, agent, "PUT", target+other, w.a, on)     // allowed, not theirs
	w.want(403, agent, "PUT", target+unallowed, w.a, on) // theirs, not allowed
	w.want(400, agent, "PUT", target+own, w.a, `{"joined":true}`)
	w.want(204, w.alice, "DELETE", "/v1/users/"+agent.id+"/extensions/"+own, w.a, "")
	w.want(403, agent, "PUT", target+own, w.a, on)
	if got := mine(); got != "[]" {
		t.Errorf("after unassignment: %s", got)
	}
	if len(engine.sets) != 1 {
		t.Errorf("sets: %v", engine.sets)
	}
}

func TestMembershipIsChangedThroughTheEngineOrTheStore(t *testing.T) {
	w := queueWorld(t)
	ext := w.extensionOf(w.a, "2001")
	q := w.addQueue(w.alice, w.a, "Support", "600", ext)
	target := "/v1/queues/" + q.ID + "/members/" + ext
	state := func() string {
		return w.value(`SELECT concat_ws(' ',joined,paused,missed) FROM queue_members`)
	}

	// Without an engine the change is stored.
	w.exec(`UPDATE queue_members SET missed=2`)
	w.want(204, w.alice, "PUT", target, w.a, `{"joined":true,"paused":false}`)
	if got := state(); got != "t f 0" {
		t.Errorf("stored: %s", got)
	}
	w.exec(`UPDATE queue_members SET missed=2`)
	w.want(204, w.alice, "PUT", target, w.a, `{"joined":true,"paused":true}`)
	if got := state(); got != "t t 2" {
		t.Errorf("pausing: %s", got)
	}
	if got := w.queues(w.alice, w.a)[0].Members[0]; !got.Joined || !got.Paused || got.Reachable {
		t.Errorf("view: %+v", got)
	}

	engine := &fakeQueueEngine{}
	w.srv.SetQueueEngine(engine)
	w.want(204, w.alice, "PUT", target, w.a, `{"joined":false,"paused":false}`)
	if !slices.Equal(engine.sets, []string{q.ID + " " + ext + " left"}) || state() != "t t 2" {
		t.Errorf("the engine owns the state: %v %s", engine.sets, state())
	}
	for status, err := range map[int]error{404: queue.ErrNotMember, 503: queue.ErrStopped, 500: errors.New("database")} {
		engine.setErr = err
		w.want(status, w.alice, "PUT", target, w.a, `{"joined":true,"paused":false}`)
	}
}

func TestDeletingAQueueUsedByAFlowIsRefused(t *testing.T) {
	w := queueWorld(t)
	engine := &fakeQueueEngine{}
	w.srv.SetQueueEngine(engine)
	q := w.addQueue(w.alice, w.a, "Support", "600")
	w.addFlow(w.a, "Sales", "700", queueGraph(strings.ToUpper(q.ID)))
	if got := w.want(409, w.alice, "DELETE", "/v1/queues/"+q.ID, w.a, ""); !strings.Contains(got, "Sales") {
		t.Errorf("does not name the flow: %q", got)
	}
	key := w.queueKey(q.ID)
	w.want(204, w.alice, "DELETE", "/v1/call-flows/"+w.value(`SELECT id::text FROM call_flows`), w.a, "")
	reloads := engine.reloads
	w.want(204, w.alice, "DELETE", "/v1/queues/"+q.ID, w.a, "")
	if engine.reloads != reloads+1 {
		t.Errorf("reloads: %d", engine.reloads)
	}
	for _, exten := range []string{"600", "*0*1*600", "*0*2*600", "*0*3*600"} {
		if got := w.rows("echopbx-internal", exten); got != "" {
			t.Errorf("%s is left: %q", exten, got)
		}
	}
	for _, exten := range []string{"q", "j", "l", "p"} {
		if got := w.rows("echopbx-t001-flows", exten+key); got != "" {
			t.Errorf("%s%s is left: %q", exten, key, got)
		}
	}
	w.want(404, w.alice, "DELETE", "/v1/queues/"+q.ID, w.a, "")
	w.want(404, w.alice, "DELETE", "/v1/queues/nope", w.a, "")
	w.want(400, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Gone", "701", queueGraph(q.ID)))
}

func TestPhoneCodesAreGenerated(t *testing.T) {
	w := queueWorld(t)
	q := w.addQueue(w.alice, w.a, "Support", "600")
	theirs := w.addQueue(w.bob, w.b, "Support", "600")
	for tenant, id := range map[string]string{"001": q.ID, "002": theirs.ID} {
		phone := "echopbx-internal"
		if tenant != "001" {
			phone = "echopbx-t" + tenant + "-internal"
		}
		key, flows := w.queueKey(id), "echopbx-t"+tenant+"-flows"
		for code, want := range map[string]struct{ exten, action string }{"1": {"j", "join"}, "2": {"l", "leave"}, "3": {"p", "pause"}} {
			if got := w.rows(phone, "*0*"+code+"*600"); got != "Goto "+flows+","+want.exten+key+",1" {
				t.Errorf("code %s of tenant %s: %q", code, tenant, got)
			}
			got := w.rows(flows, want.exten+key)
			if !strings.HasPrefix(got, "GotoIf $[${LEN(${BLINDTRANSFER})} > 0]?4\n") || !strings.Contains(got, "Stasis echopbx,member,"+want.action+","+key) {
				t.Errorf("%s rows of tenant %s: %q", want.action, tenant, got)
			}
		}
	}
	// Publishing again, and the startup resync, keep them.
	if err := w.srv.resyncLinesOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.rows("echopbx-internal", "*0*1*600") == "" || w.rows("echopbx-internal", "600") == "" {
		t.Errorf("gone after a resync: %s", w.routes())
	}
}

func TestTheAdvancedDialplanCannotTakeAQueueCodeOrNumber(t *testing.T) {
	w := queueWorld(t)
	w.addQueue(w.alice, w.a, "Support", "600")
	hangup := `{"name":"x","steps":[{"kind":"hangup"}]}`
	w.want(409, w.alice, "PUT", "/v1/dialplan/echopbx-internal/600", w.a, hangup)
	w.want(400, w.alice, "PUT", "/v1/dialplan/echopbx-internal/*0*1*600", w.a, hangup)
	w.want(400, w.alice, "DELETE", "/v1/dialplan/echopbx-internal/*0*1*600", w.a, "")
	w.want(409, w.alice, "PUT", "/v1/dialplan/echopbx-internal/_*0*1*.", w.a, hangup)
	graph := w.want(200, w.alice, "GET", "/v1/dialplan", w.a, "")
	if strings.Contains(graph, `"extension":"600"`) || strings.Contains(graph, "*0*") {
		t.Errorf("queue jumps are listed: %s", graph)
	}
}

func TestPermissionIsNeededToManageQueues(t *testing.T) {
	w := queueWorld(t)
	ext := w.extensionOf(w.a, "2001")
	q := w.addQueue(w.alice, w.a, "Support", "600", ext)
	w.customRole("queuer", "queues.manage")
	w.customRole("planner", "dialplans.manage")
	agent := w.person("agent@example.test", w.a, "agent")
	planner := w.person("planner@example.test", w.a, "planner")
	queuer := w.person("queuer@example.test", w.a, "queuer")

	member := "/v1/queues/" + q.ID + "/members/" + ext
	on := `{"joined":true,"paused":false}`
	for _, who := range []person{agent, planner} {
		w.want(403, who, "POST", "/v1/queues", w.a, queueBody("New", "601"))
		w.want(403, who, "PUT", "/v1/queues/"+q.ID, w.a, `{"name":"New"}`)
		w.want(403, who, "DELETE", "/v1/queues/"+q.ID, w.a, "")
		w.want(403, who, "PUT", member, w.a, on)
	}
	w.want(403, agent, "GET", "/v1/queues", w.a, "")
	w.want(200, planner, "GET", "/v1/queues", w.a, "")
	w.want(200, queuer, "GET", "/v1/queues", w.a, "")
	w.want(204, queuer, "PUT", member, w.a, on)
	w.want(201, queuer, "POST", "/v1/queues", w.a, queueBody("New", "601"))
	w.want(401, person{}, "GET", "/v1/queues", w.a, "")
	w.want(401, person{}, "GET", "/v1/me/queues", w.a, "")
	// Another site cannot make a signed-in browser change queues.
	if got := w.from("https://evil.example", w.alice, "DELETE", "/v1/queues/"+q.ID, w.a, ""); got.Code != 403 {
		t.Errorf("foreign origin: %d", got.Code)
	}
}

// Device changes alter who can be rung, so the engine reads members again.
func TestExtensionChangesReloadTheQueues(t *testing.T) {
	w := queueWorld(t)
	engine := &fakeQueueEngine{}
	w.srv.SetQueueEngine(engine)
	ext := w.extensionOf(w.a, "2001")
	w.addQueue(w.alice, w.a, "Support", "600", ext)
	reloads := engine.reloads
	w.want(200, w.alice, "PATCH", "/v1/extensions/"+ext, w.a, `{"softphoneEnabled":false}`)
	w.want(204, w.alice, "DELETE", "/v1/extensions/"+ext, w.a, "")
	if engine.reloads != reloads+2 {
		t.Errorf("reloads: %d, want %d", engine.reloads, reloads+2)
	}
}

// A role with only queues.manage cannot list extensions, so the queue API
// offers the ones to choose from, of its own tenant only.
func TestMemberCandidatesAreTheTenantsOwnExtensions(t *testing.T) {
	w := queueWorld(t)
	own := w.extensionOf(w.a, "2001")
	second, _ := w.create(w.alice, w.a, "2002")
	disabled, _ := w.create(w.alice, w.a, "2003")
	w.exec(`UPDATE extensions SET enabled=FALSE WHERE id=$1`, disabled)
	w.exec(`UPDATE extensions SET display_name='Ada' WHERE id=$1`, own)
	w.exec(`UPDATE extensions SET display_name='Theirs' WHERE id=$1`, w.extensionOf(w.b, "2001"))
	w.customRole("queuer", "queues.manage")
	w.customRole("planner", "dialplans.manage")
	queuer := w.person("queuer@example.test", w.a, "queuer")
	planner := w.person("planner@example.test", w.a, "planner")
	agent := w.person("agent@example.test", w.a, "agent")
	const target = "/v1/queues/candidates"

	w.want(403, queuer, "GET", "/v1/extensions", w.a, "")
	want := `[{"extensionId":"` + own + `","extension":"2001","name":"Ada"},{"extensionId":"` + second + `","extension":"2002","name":"Desk"}]`
	if got := strings.TrimSpace(w.want(200, queuer, "GET", target, w.a, "")); got != want {
		t.Errorf("candidates:\n%s\nwant\n%s", got, want)
	}
	if got := w.want(200, w.bob, "GET", target, w.b, ""); !strings.Contains(got, "Theirs") || strings.Contains(got, "Ada") || strings.Contains(got, own) {
		t.Errorf("tenant b: %s", got)
	}
	w.want(403, planner, "GET", target, w.a, "")
	w.want(403, agent, "GET", target, w.a, "")
	w.want(403, w.bob, "GET", target, w.a, "")
	w.want(401, person{}, "GET", target, w.a, "")
}

func TestQueueMembersAreNamedForThoseWhoManageQueues(t *testing.T) {
	w := queueWorld(t)
	own := w.extensionOf(w.a, "2001")
	w.exec(`UPDATE extensions SET display_name='Ada' WHERE id=$1`, own)
	w.customRole("queuer", "queues.manage")
	w.customRole("planner", "dialplans.manage")
	queuer := w.person("queuer@example.test", w.a, "queuer")
	planner := w.person("planner@example.test", w.a, "planner")

	if q := w.addQueue(queuer, w.a, "Support", "600", own); q.Members[0].Name != "Ada" || q.Members[0].Extension != "2001" {
		t.Errorf("created: %+v", q.Members)
	}
	if got := w.queues(queuer, w.a)[0].Members[0]; got.Name != "Ada" || got.Extension != "2001" {
		t.Errorf("listed: %+v", got)
	}
	// The flow editor reads queues too, and needs no names.
	if got := w.want(200, planner, "GET", "/v1/queues", w.a, ""); strings.Contains(got, "Ada") {
		t.Errorf("named without queues.manage: %s", got)
	}
}
