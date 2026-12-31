package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/testdb"
)

type fakeReloader struct {
	calls int
	err   error
}

func (f *fakeReloader) ReloadDialplan(context.Context) error {
	f.calls++
	return f.err
}

// contextWorld is a tenantWorld with tenant contexts on, a real Realtime
// database and a fake ARI reload.
type contextWorld struct {
	*tenantWorld
	rt     *testdb.DB
	reload *fakeReloader
}

func newContextWorld(t *testing.T) *contextWorld {
	t.Helper()
	w := &contextWorld{tenantWorld: newTenantWorld(t), rt: testdb.NewRealtime(t), reload: &fakeReloader{}}
	cfg := w.rt.Config
	cfg.AsteriskRealtime.TenantContexts = true
	projector, err := asteriskrealtime.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = projector.Close() })
	w.srv.cfg.AsteriskRealtime.TenantContexts = true
	w.srv.cfg.AsteriskRealtime.PJSIPTransport = "transport-wss"
	w.srv.SetRealtimeProjector(projector)
	w.srv.SetDialplanReloader(w.reload)
	return w
}

func (w *contextWorld) asterisk(query string) string {
	w.t.Helper()
	var out string
	if err := w.rt.Migrator.QueryRow(query).Scan(&out); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
	return out
}

func (w *contextWorld) routes() string {
	w.t.Helper()
	return w.asterisk(`SELECT coalesce(string_agg(concat_ws(' ',context,exten,app,appdata), E'\n' ORDER BY context,exten,priority),'') FROM extensions`)
}

func (w *contextWorld) declared() string {
	w.t.Helper()
	return w.asterisk(`SELECT coalesce(string_agg(category, ',' ORDER BY category),'') FROM ast_config WHERE filename='echopbx_dialplan.conf'`)
}

func (w *contextWorld) create(who person, tenantID, number string) (string, string) {
	w.t.Helper()
	var out struct{ ID, ProvisioningState string }
	body := w.want(201, who, "POST", "/v1/extensions", tenantID, `{"number":"`+number+`","name":"Desk"}`)
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatal(err)
	}
	return out.ID, out.ProvisioningState
}

func (w *contextWorld) state(id string) string {
	w.t.Helper()
	return w.value(`SELECT provisioning_state FROM extensions WHERE id=$1`, id)
}

func TestTheSameNumberInTwoTenantsStaysApart(t *testing.T) {
	w := newContextWorld(t)
	a, stateA := w.create(w.alice, w.a, "2001")
	b, stateB := w.create(w.bob, w.b, "2001")
	if stateA != "active" || stateB != "active" {
		t.Fatalf("states %s %s", stateA, stateB)
	}
	if got := w.asterisk(`SELECT string_agg(id || ' ' || context, ',' ORDER BY id) FROM ps_endpoints`); got != "echopbx_2001 echopbx-internal,echopbx_t002_2001 echopbx-t002-internal" {
		t.Errorf("endpoints: %s", got)
	}
	want := "echopbx-internal 2001 Dial PJSIP/echopbx_2001,30\nechopbx-t002-internal 2001 Dial PJSIP/echopbx_t002_2001,30"
	if got := w.routes(); strings.ReplaceAll(got, ",30", "") != strings.ReplaceAll(want, ",30", "") {
		t.Errorf("routes:\n%s", got)
	}
	// The configured context stays declared by the VM, never by ast_config.
	if got := w.declared(); got != "echopbx-t002-internal" {
		t.Errorf("declared: %s", got)
	}
	// Tenant 2 cannot reach tenant 1's endpoint or context, and the reverse.
	w.want(400, w.bob, "PUT", "/v1/dialplan/echopbx-t002-internal/9", w.b, `{"steps":[{"kind":"dial","endpointId":"echopbx_2001"}]}`)
	w.want(400, w.bob, "PUT", "/v1/dialplan/echopbx-t002-internal/9", w.b, `{"steps":[{"kind":"goto","context":"echopbx-internal","extension":"2001","priority":"1"}]}`)
	w.want(400, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"goto","context":"echopbx-t002-internal","extension":"2001","priority":"1"}]}`)

	w.want(204, w.bob, "DELETE", "/v1/extensions/"+b, w.b, "")
	if got := w.routes(); !strings.HasPrefix(got, "echopbx-internal 2001 Dial PJSIP/echopbx_2001") || strings.Contains(got, "t002") {
		t.Errorf("after deleting tenant 2's extension:\n%s", got)
	}
	if w.state(a) != "active" {
		t.Error("tenant 1's extension changed")
	}
}

func TestAFailedReloadNeverReportsActiveAndCanBeRetried(t *testing.T) {
	w := newContextWorld(t)
	w.reload.err = errors.New("ARI dialplan reload failed: HTTP 403")
	id, state := w.create(w.bob, w.b, "2001")
	if state != "error" || w.state(id) != "error" {
		t.Fatalf("state %s / %s", state, w.state(id))
	}
	w.want(502, w.bob, "POST", "/v1/extensions/"+id+"/provision", w.b, "")
	if w.state(id) != "error" {
		t.Errorf("state %s", w.state(id))
	}
	w.reload.err = nil
	w.want(204, w.bob, "POST", "/v1/extensions/"+id+"/provision", w.b, "")
	if w.state(id) != "active" {
		t.Errorf("state %s", w.state(id))
	}
}

func TestAReloaderThatIsMissingIsAnError(t *testing.T) {
	w := newContextWorld(t)
	w.srv.SetDialplanReloader(nil)
	if _, state := w.create(w.bob, w.b, "2001"); state != "error" {
		t.Errorf("state %s", state)
	}
}

func TestRouteSaveDoesNotClaimPublishedWhenTheReloadFails(t *testing.T) {
	w := newContextWorld(t)
	w.want(201, w.bob, "POST", "/v1/dialplan/contexts", w.b, `{"name":"echopbx-t002-menu"}`)
	if w.declared() != "echopbx-t002-internal,echopbx-t002-menu" || w.reload.calls != 1 {
		t.Errorf("declared %s after %d reloads", w.declared(), w.reload.calls)
	}
	save := func() string {
		return w.want(200, w.bob, "PUT", "/v1/dialplan/echopbx-t002-menu/9", w.b, `{"steps":[{"kind":"hangup"}]}`)
	}
	if body := save(); !strings.Contains(body, `"published":true`) {
		t.Errorf("save: %s", body)
	}
	w.reload.err = errors.New("HTTP 403")
	if body := save(); !strings.Contains(body, `"published":false`) {
		t.Errorf("save with a failing reload: %s", body)
	}
	w.reload.err = nil
	w.want(204, w.bob, "DELETE", "/v1/dialplan/echopbx-t002-menu/9", w.b, "")
	w.want(204, w.bob, "DELETE", "/v1/dialplan/contexts/echopbx-t002-menu", w.b, "")
	if w.declared() != "echopbx-t002-internal" || w.routes() != "" {
		t.Errorf("declared %s routes %q", w.declared(), w.routes())
	}
}

func TestRoutesSavedBeforeTheFlagArePublishedOnProvisioning(t *testing.T) {
	w := newContextWorld(t)
	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	id, state := w.create(w.bob, w.b, "2001")
	w.want(200, w.bob, "PUT", "/v1/dialplan/echopbx-t002-menu/9", w.b, `{"steps":[{"kind":"dial","endpointId":"echopbx_t002_2001","timeout":20}]}`)
	w.want(409, w.bob, "POST", "/v1/extensions/"+id+"/provision", w.b, "")
	if state != "pending" || w.routes() != "" || w.declared() != "" || w.reload.calls != 0 {
		t.Fatalf("flag off touched Asterisk: state %s, routes %q, contexts %q, reloads %d", state, w.routes(), w.declared(), w.reload.calls)
	}
	w.srv.cfg.AsteriskRealtime.TenantContexts = true
	w.want(204, w.bob, "POST", "/v1/extensions/"+id+"/provision", w.b, "")
	if got := w.routes(); !strings.Contains(got, "echopbx-t002-menu 9 Dial PJSIP/echopbx_t002_2001,20") || !strings.Contains(got, "echopbx-t002-internal 2001 Dial") {
		t.Errorf("routes:\n%s", got)
	}
	if got := w.declared(); got != "echopbx-t002-internal,echopbx-t002-menu" {
		t.Errorf("declared: %s", got)
	}
}

func TestDeletingATenantLeavesNothingInAsterisk(t *testing.T) {
	w := newContextWorld(t)
	admin := w.person("root@example.test", "", "")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, admin.id)
	w.want(200, w.bob, "PUT", "/v1/dialplan/echopbx-t002-menu/9", w.b, `{"steps":[{"kind":"hangup"}]}`)

	// A tenant that cannot be deleted keeps its routes.
	id, _ := w.create(w.bob, w.b, "2001")
	before := w.routes()
	w.want(409, admin, "DELETE", "/v1/platform/tenants/"+w.b, "", "")
	if w.routes() != before {
		t.Errorf("routes of a tenant in use changed:\n%s", w.routes())
	}
	w.want(204, w.bob, "DELETE", "/v1/extensions/"+id, w.b, "")

	// Realtime refuses the cleanup: the tenant stays, so it can be retried.
	if _, err := w.rt.Migrator.Exec(`REVOKE DELETE ON extensions FROM echopbx_app`); err != nil {
		t.Fatal(err)
	}
	w.want(502, admin, "DELETE", "/v1/platform/tenants/"+w.b, "", "")
	if got := w.value(`SELECT count(*)::text FROM tenants WHERE id=$1`, w.b); got != "1" {
		t.Fatal("tenant was deleted although its routes remain")
	}
	if _, err := w.rt.Migrator.Exec(`GRANT DELETE ON extensions TO echopbx_app`); err != nil {
		t.Fatal(err)
	}
	w.want(204, admin, "DELETE", "/v1/platform/tenants/"+w.b, "", "")
	if w.routes() != "" || w.declared() != "" {
		t.Errorf("left behind: routes %q contexts %q", w.routes(), w.declared())
	}

	// Leftovers from a deletion made with the flag off must not reach the
	// tenant that reuses the number.
	if _, err := w.rt.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) VALUES('echopbx-t002-old','1',1,'Hangup','')`); err != nil {
		t.Fatal(err)
	}
	w.want(201, admin, "POST", "/v1/platform/tenants", "", `{"name":"Gamma"}`)
	if w.routes() != "" || w.declared() != "echopbx-t002-internal" {
		t.Errorf("new tenant: routes %q contexts %q", w.routes(), w.declared())
	}
}

func TestTenantContextsInTheDialplanGraph(t *testing.T) {
	w := newContextWorld(t)
	if _, err := w.rt.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) VALUES('echopbx-t002-orphan','700',1,'Hangup',''),('echopbx-legacy','600',1,'Hangup','')`); err != nil {
		t.Fatal(err)
	}
	if body := w.want(200, w.alice, "GET", "/v1/dialplan", w.a, ""); !strings.Contains(body, "echopbx-legacy") || strings.Contains(body, "echopbx-t002") {
		t.Errorf("tenant 1 graph: %s", body)
	}
	w.want(404, w.alice, "GET", "/v1/dialplan/echopbx-t002-orphan/700", w.a, "")
	body := w.want(200, w.bob, "GET", "/v1/dialplan", w.b, "")
	if !strings.Contains(body, `"phoneContext":"echopbx-t002-internal","asterisk":"connected"`) || strings.Contains(body, "legacy") || strings.Contains(body, "700") {
		t.Errorf("tenant 2 graph: %s", body)
	}
	w.want(409, w.bob, "DELETE", "/v1/dialplan/contexts/echopbx-t002-internal", w.b, "")
}

func TestStartupSyncDeclaresEveryContext(t *testing.T) {
	w := newContextWorld(t)
	w.exec(`INSERT INTO dialplan_contexts(tenant_id,name) VALUES($1,'echopbx-inbound'),($1,'echopbx-internal'),($2,'echopbx-t002-menu')`, w.a, w.b)
	w.exec(`INSERT INTO dialplan_contexts(tenant_id,name) VALUES($1,'echopbx-t002-internal')`, w.b)
	if err := w.srv.SyncAsteriskContexts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := w.declared(); got != "echopbx-inbound,echopbx-t002-internal,echopbx-t002-menu" || w.reload.calls != 1 {
		t.Errorf("declared %s after %d reloads", got, w.reload.calls)
	}
	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	if err := w.srv.SyncAsteriskContexts(context.Background()); err != nil || w.reload.calls != 1 {
		t.Errorf("flag off: %v, %d reloads", err, w.reload.calls)
	}
}

// publishThenTurnOff leaves tenant 2 with a provisioned extension and a route in
// Asterisk, then turns tenant contexts off.
func publishThenTurnOff(w *contextWorld) string {
	w.t.Helper()
	id, state := w.create(w.bob, w.b, "2001")
	if state != "active" {
		w.t.Fatalf("state %s", state)
	}
	w.want(200, w.bob, "PUT", "/v1/dialplan/echopbx-t002-menu/9", w.b, `{"steps":[{"kind":"dial","endpointId":"echopbx_t002_2001"},{"kind":"hangup"}]}`)
	w.want(200, w.bob, "PUT", "/v1/dialplan/echopbx-t002-menu/8", w.b, `{"steps":[{"kind":"hangup"}]}`)
	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	return id
}

func (w *contextWorld) sipObjects() string {
	w.t.Helper()
	return w.asterisk(`SELECT concat((SELECT count(*) FROM ps_endpoints),(SELECT count(*) FROM ps_auths),(SELECT count(*) FROM ps_aors))`)
}

func TestDeletingAfterTheFlagIsTurnedOffStillRemovesFromAsterisk(t *testing.T) {
	w := newContextWorld(t)
	id := publishThenTurnOff(w)
	declared, reloads := w.declared(), w.reload.calls

	w.want(204, w.bob, "DELETE", "/v1/dialplan/echopbx-t002-menu/8", w.b, "")
	if strings.Contains(w.routes(), "echopbx-t002-menu 8 ") {
		t.Errorf("a deleted route is still live:\n%s", w.routes())
	}
	w.want(204, w.bob, "DELETE", "/v1/extensions/"+id, w.b, "")
	if got := w.sipObjects(); got != "000" {
		t.Errorf("a deleted extension can still register: %s", got)
	}
	if w.routes() != "" {
		t.Errorf("routes left:\n%s", w.routes())
	}
	if got := w.value(`SELECT count(*)::text FROM dialplan_routes WHERE context='echopbx-t002-internal'`); got != "0" {
		t.Error("the phone route was kept, so a new 2001 would inherit it")
	}
	if w.declared() != declared || w.reload.calls != reloads {
		t.Errorf("flag off touched the contexts: %s, %d reloads", w.declared(), w.reload.calls)
	}
}

func TestDeletingATenantWithTheFlagOffLeavesNoRoutes(t *testing.T) {
	w := newContextWorld(t)
	admin := w.person("root@example.test", "", "")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, admin.id)
	id := publishThenTurnOff(w)
	w.want(204, w.bob, "DELETE", "/v1/extensions/"+id, w.b, "")
	w.want(204, admin, "DELETE", "/v1/platform/tenants/"+w.b, "", "")
	if w.routes() != "" {
		t.Errorf("routes left:\n%s", w.routes())
	}
	if _, err := w.rt.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) VALUES('echopbx-t002-old','1',1,'Hangup','')`); err != nil {
		t.Fatal(err)
	}
	w.want(201, admin, "POST", "/v1/platform/tenants", "", `{"name":"Gamma"}`)
	if w.routes() != "" {
		t.Errorf("the next tenant 2 inherits:\n%s", w.routes())
	}
}
