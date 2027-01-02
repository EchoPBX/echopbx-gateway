package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/events"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/testdb"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

const testOrigin = "http://localhost:5173"

type fakeProjector struct {
	writes []string
	rules  []asteriskrealtime.DialplanRule
}

func (f *fakeProjector) ProvisionEndpoint(_ context.Context, e asteriskrealtime.Endpoint) error {
	f.writes = append(f.writes, "provision "+e.ID)
	return nil
}
func (f *fakeProjector) RemoveEndpoint(_ context.Context, id string) error {
	f.writes = append(f.writes, "remove "+id)
	return nil
}
func (f *fakeProjector) RemoveDevice(_ context.Context, id string) error {
	f.writes = append(f.writes, "remove device "+id)
	return nil
}
func (f *fakeProjector) RevokeEndpoint(_ context.Context, id, _ string) error {
	f.writes = append(f.writes, "revoke "+id)
	return nil
}
func (f *fakeProjector) ListDialplan(context.Context) ([]asteriskrealtime.DialplanRule, error) {
	return f.rules, nil
}
func (f *fakeProjector) ReplaceDialplan(_ context.Context, c, e string, _ []asteriskrealtime.DialplanPriority) error {
	f.writes = append(f.writes, "replace "+c+" "+e)
	return nil
}
func (f *fakeProjector) DeleteDialplan(_ context.Context, c, e string) error {
	f.writes = append(f.writes, "delete "+c+" "+e)
	return nil
}

func (f *fakeProjector) SetMohSuggest(_ context.Context, ids []string, class string) error {
	f.writes = append(f.writes, "moh "+class+" "+strings.Join(ids, ","))
	return nil
}

func (f *fakeProjector) ReplaceFlows(context.Context, string, map[string][]dialplan.Application) error {
	return nil
}

func (f *fakeProjector) ProvisionCarrier(_ context.Context, c asteriskrealtime.Carrier) error {
	f.writes = append(f.writes, "carrier "+c.ID)
	return nil
}

func (f *fakeProjector) ReplaceLinks(_ context.Context, c string, routes map[string][]dialplan.Application) error {
	f.writes = append(f.writes, "links "+c)
	return nil
}

func (f *fakeProjector) ReplaceGenerated(_ context.Context, c, e string, _ []dialplan.Application) error {
	f.writes = append(f.writes, "generate "+c+" "+e)
	return nil
}

func (f *fakeProjector) SyncContexts(context.Context, []string) error {
	f.writes = append(f.writes, "sync contexts")
	return nil
}
func (f *fakeProjector) DeleteTenantDialplan(_ context.Context, n int) error {
	f.writes = append(f.writes, fmt.Sprintf("delete tenant %d", n))
	return nil
}

type person struct{ id, email, session string }

// tenantWorld is a gateway over a real database with tenant A (number 1) and
// tenant B. alice owns A, bob owns B, and neither belongs to the other.
type tenantWorld struct {
	t         *testing.T
	db        *testdb.DB
	repo      *extensions.Repository
	srv       *Server
	projector *fakeProjector
	a, b      string
	alice     person
	bob       person
}

func newTenantWorld(t *testing.T) *tenantWorld {
	t.Helper()
	db := testdb.New(t).Migrate(t)
	repo, err := extensions.New(db.Config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{testOrigin}
	cfg.AsteriskRealtime.PJSIPContext = "echopbx-internal"
	cfg.SecretEncryptionKey = []byte("0123456789abcdef0123456789abcdef")
	cfg.Softphone.WebSocketURL = "ws://localhost:8080/v1/softphone/ws"
	cfg.Softphone.SIPDomain = "sip.example.test"
	cfg.Asterisk.SIPWebSocketURL = "ws://127.0.0.1:1/ws"
	srv := New(cfg, zap.NewNop(), events.NewBus())
	srv.SetExtensionRepository(repo)
	projector := &fakeProjector{}
	srv.SetRealtimeProjector(projector)

	w := &tenantWorld{t: t, db: db, repo: repo, srv: srv, projector: projector}
	w.a = w.value(`SELECT id::text FROM tenants WHERE number=1`)
	beta, err := repo.CreateTenant(context.Background(), "Beta")
	if err != nil {
		t.Fatal(err)
	}
	w.b = beta.ID
	w.alice = w.person("alice@example.test", w.a, "owner")
	w.bob = w.person("bob@example.test", w.b, "owner")
	return w
}

func (w *tenantWorld) value(query string, args ...any) string {
	w.t.Helper()
	var out string
	if err := w.db.Migrator.QueryRow(query, args...).Scan(&out); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
	return out
}

func (w *tenantWorld) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.db.Migrator.Exec(query, args...); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
}

// person creates a signed-in account, a member of tenantID unless it is empty.
func (w *tenantWorld) person(email, tenantID, role string) person {
	w.t.Helper()
	id := w.value(`INSERT INTO users(email,display_name,password_hash,role) VALUES($1,$1,'!','agent') RETURNING id::text`, email)
	if tenantID != "" {
		w.join(tenantID, id, role)
	}
	session, err := w.repo.CreateSession(context.Background(), id, "")
	if err != nil {
		w.t.Fatal(err)
	}
	return person{id: id, email: email, session: session}
}

func (w *tenantWorld) join(tenantID, userID, role string) {
	w.t.Helper()
	w.exec(`INSERT INTO tenant_memberships(tenant_id,user_id,role) VALUES($1,$2,$3)`, tenantID, userID, role)
}

func (w *tenantWorld) do(who person, method, target, tenantID, body string) *httptest.ResponseRecorder {
	w.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", testOrigin)
	if who.session != "" {
		req.AddCookie(&http.Cookie{Name: "echopbx_session", Value: who.session})
	}
	if tenantID != "" {
		req.Header.Set("X-EchoPBX-Tenant", tenantID)
	}
	resp := httptest.NewRecorder()
	w.srv.Router().ServeHTTP(resp, req)
	return resp
}

func (w *tenantWorld) want(status int, who person, method, target, tenantID, body string) string {
	w.t.Helper()
	resp := w.do(who, method, target, tenantID, body)
	if resp.Code != status {
		w.t.Errorf("%s %s: status=%d want %d body=%s", method, target, resp.Code, status, resp.Body.String())
	}
	return resp.Body.String()
}

// objects is one of everything a tenant can own.
type objects struct{ extension, trunk, contact, role, context string }

func (w *tenantWorld) seed(tenantID string, owner person, tag string) objects {
	w.t.Helper()
	number := w.value(`SELECT number::text FROM tenants WHERE id=$1`, tenantID)
	endpoint, contextName := "echopbx_100", "echopbx-main"
	if number != "1" {
		endpoint, contextName = "echopbx_t00"+number+"_100", "echopbx-t00"+number+"-main"
	}
	var o objects
	o.context, o.role = contextName, "desk-"+tag
	o.extension = w.value(`INSERT INTO extensions(tenant_id,extension,display_name,sip_endpoint_id,sip_auth_username,sip_password_ciphertext,provisioning_state) VALUES($1,'100',$2,$3,$3,'\x00','active') RETURNING id::text`, tenantID, "phone-"+tag, endpoint)
	w.exec(`INSERT INTO user_extensions(tenant_id,user_id,extension_id) VALUES($1,$2,$3)`, tenantID, owner.id, o.extension)
	o.trunk = w.value(`INSERT INTO sip_trunks(tenant_id,name,sip_domain) VALUES($1,$2,'sip.example.test') RETURNING id::text`, tenantID, "trunk-"+tag)
	o.contact = w.value(`INSERT INTO contacts(tenant_id,user_id,display_name,number) VALUES($1,$2,$3,'200') RETURNING id::text`, tenantID, owner.id, "contact-"+tag)
	w.exec(`INSERT INTO call_records(tenant_id,user_id,extension_id,direction,remote_number,started_at,ended_at,disposition) VALUES($1,$2,$3,'outgoing',$4,now(),now(),'answered')`, tenantID, owner.id, o.extension, "555"+number)
	w.exec(`INSERT INTO roles(tenant_id,name,description) VALUES($1,$2,'custom')`, tenantID, o.role)
	w.exec(`INSERT INTO dialplan_contexts(tenant_id,name) VALUES($1,$2)`, tenantID, o.context)
	route := w.value(`INSERT INTO dialplan_routes(context,extension,display_name) VALUES($1,'100',$2) RETURNING id::text`, o.context, "route-"+tag)
	w.exec(`INSERT INTO dialplan_steps(route_id,position,kind,config) VALUES($1,1,'hangup','{}')`, route)
	return o
}

func (w *tenantWorld) snapshot() string {
	w.t.Helper()
	return w.value(`SELECT concat_ws('|',
		(SELECT string_agg(e::text,',' ORDER BY e.id) FROM extensions e WHERE tenant_id=$1),
		(SELECT string_agg(s::text,',' ORDER BY s.id) FROM sip_trunks s WHERE tenant_id=$1),
		(SELECT string_agg(c::text,',' ORDER BY c.id) FROM contacts c WHERE tenant_id=$1),
		(SELECT string_agg(r::text,',' ORDER BY r.name) FROM roles r WHERE tenant_id=$1),
		(SELECT string_agg(p::text,',' ORDER BY p.role_name,p.permission) FROM role_permissions p WHERE tenant_id=$1),
		(SELECT string_agg(m::text,',' ORDER BY m.user_id) FROM tenant_memberships m WHERE tenant_id=$1),
		(SELECT string_agg(u::text,',' ORDER BY u.extension_id) FROM user_extensions u WHERE tenant_id=$1),
		(SELECT string_agg(k::text,',' ORDER BY k.id) FROM call_records k WHERE tenant_id=$1),
		(SELECT string_agg(d::text,',' ORDER BY d.name) FROM dialplan_contexts d WHERE tenant_id=$1),
		(SELECT string_agg(t::text,',' ORDER BY t.id) FROM dialplan_routes t JOIN dialplan_contexts d ON d.name=t.context WHERE d.tenant_id=$1))`, w.b)
}

// sessionRoutes need no tenant, and /v1/sync/ takes a token instead of a
// session. Every other /v1 route must refuse a tenant the caller does not belong
// to.
var sessionRoutes = []string{"/v1/status", "/v1/system/state", "/v1/dev/status", "/v1/info", "/v1/auth/", "/v1/events", "/v1/platform/", "/v1/invite/", "/v1/sync/"}

func TestEveryTenantRouteRefusesAnotherTenant(t *testing.T) {
	w := newTenantWorld(t)
	o := w.seed(w.b, w.bob, "b")
	before := w.snapshot()
	fill := strings.NewReplacer("{userID}", w.bob.id, "{extensionID}", o.extension, "{trunkID}", o.trunk, "{contactID}", o.contact, "{roleName}", o.role, "{context}", o.context, "{extension}", "100", "{id}", o.extension)
	checked := 0
	err := chi.Walk(w.srv.r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if route == "/healthz" || slices.ContainsFunc(sessionRoutes, func(p string) bool { return strings.HasPrefix(route, p) }) {
			return nil
		}
		checked++
		w.want(http.StatusForbidden, w.alice, method, fill.Replace(route), w.b, `{}`)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 35 {
		t.Fatalf("only %d tenant routes were checked", checked)
	}
	w.want(403, w.alice, "GET", "/v1/softphone/ws?tenant="+w.b, "", "")
	w.want(403, w.alice, "GET", "/v1/users", "not-a-tenant", "")
	if after := w.snapshot(); after != before {
		t.Fatalf("tenant B changed:\n%s\n%s", before, after)
	}
}

func TestAnotherTenantsObjectIDsAreNotFound(t *testing.T) {
	w := newTenantWorld(t)
	own := w.seed(w.a, w.alice, "a")
	o := w.seed(w.b, w.bob, "b")
	before := w.snapshot()
	bob := "/v1/users/" + w.bob.id
	alice := "/v1/users/" + w.alice.id
	for _, c := range []struct{ method, target, body string }{
		{"GET", bob, ""},
		{"GET", bob + "/extensions", ""},
		{"GET", bob + "/calls", ""},
		{"GET", bob + "/contacts", ""},
		{"POST", bob + "/contacts", `{"name":"x","number":"300"}`},
		{"PUT", bob + "/contacts/" + o.contact, `{"name":"x","number":"300"}`},
		{"DELETE", bob + "/contacts/" + o.contact, ""},
		{"PUT", bob + "/role", `{"role":"agent"}`},
		{"DELETE", bob, ""},
		{"PUT", bob + "/extensions/" + own.extension, ""},
		{"PUT", alice + "/extensions/" + o.extension, ""},
		{"DELETE", alice + "/extensions/" + o.extension, ""},
		{"DELETE", bob + "/extensions/" + o.extension, ""},
		{"PUT", alice + "/contacts/" + o.contact, `{"name":"x","number":"300"}`},
		{"DELETE", alice + "/contacts/" + o.contact, ""},
		{"DELETE", "/v1/me/contacts/" + o.contact, ""},
		{"GET", "/v1/me/extensions/" + o.extension + "/softphone", ""},
		{"PUT", "/v1/extensions/" + o.extension, `{"name":"x"}`},
		{"POST", "/v1/extensions/" + o.extension + "/provision", ""},
		{"DELETE", "/v1/extensions/" + o.extension, ""},
		{"PUT", "/v1/sip-trunks/" + o.trunk, `{"name":"x","sipDomain":"sip.example.test"}`},
		{"DELETE", "/v1/sip-trunks/" + o.trunk, ""},
		{"PUT", "/v1/roles/" + o.role, `{"description":"x","permissions":[]}`},
		{"DELETE", "/v1/roles/" + o.role, ""},
		{"GET", "/v1/dialplan/" + o.context + "/100", ""},
		{"PUT", "/v1/dialplan/" + o.context + "/100", `{"name":"x","steps":[{"kind":"hangup"}]}`},
		{"PUT", "/v1/dialplan/" + o.context + "/101", `{"name":"x","steps":[{"kind":"hangup"}]}`},
		{"DELETE", "/v1/dialplan/" + o.context + "/100", ""},
		{"DELETE", "/v1/dialplan/contexts/" + o.context, ""},
	} {
		w.want(404, w.alice, c.method, c.target, w.a, c.body)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	w.want(403, w.alice, "POST", "/v1/me/calls", w.a, `{"extensionId":"`+o.extension+`","direction":"outgoing","remoteNumber":"8000","startedAt":"`+now+`","endedAt":"`+now+`","disposition":"answered"}`)
	if after := w.snapshot(); after != before {
		t.Fatalf("tenant B changed:\n%s\n%s", before, after)
	}
}

func TestListsShowOnlyTheTenant(t *testing.T) {
	w := newTenantWorld(t)
	w.seed(w.a, w.alice, "a")
	w.seed(w.b, w.bob, "b")
	// The same account in both tenants must still see one tenant at a time.
	w.join(w.b, w.alice.id, "agent")
	w.exec(`INSERT INTO contacts(tenant_id,user_id,display_name,number) VALUES($1,$2,'contact-b-alice','201')`, w.b, w.alice.id)
	for target, mine := range map[string]string{
		"/v1/users":            w.alice.email,
		"/v1/extensions":       "phone-a",
		"/v1/me/extensions":    "phone-a",
		"/v1/me/contacts":      "contact-a",
		"/v1/me/calls":         "5551",
		"/v1/calls":            "5551",
		"/v1/sip-trunks":       "trunk-a",
		"/v1/roles":            "desk-a",
		"/v1/roles/assignable": "desk-a",
		"/v1/dialplan":         "route-a",
	} {
		body := w.want(200, w.alice, "GET", target, w.a, "")
		if !strings.Contains(body, mine) {
			t.Errorf("%s: %q missing from %s", target, mine, body)
		}
		for _, theirs := range []string{w.bob.email, "phone-b", "contact-b", "5552", "trunk-b", "desk-b", "route-b"} {
			if strings.Contains(body, theirs) {
				t.Errorf("%s: shows %q of tenant B", target, theirs)
			}
		}
	}
	var users []extensions.User
	if err := json.Unmarshal([]byte(w.want(200, w.bob, "GET", "/v1/users", w.b, "")), &users); err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{}
	for _, u := range users {
		roles[u.ID] = u.Role
	}
	if len(users) != 2 || roles[w.bob.id] != "owner" || roles[w.alice.id] != "agent" {
		t.Fatalf("tenant B members = %+v", users)
	}
}

func TestPermissionsComeFromTheTenantRole(t *testing.T) {
	w := newTenantWorld(t)
	w.join(w.b, w.alice.id, "agent")
	// users.role must not authorize anything.
	w.exec(`UPDATE users SET role='owner' WHERE id=$1`, w.alice.id)
	w.want(200, w.alice, "GET", "/v1/users", w.a, "")
	w.want(403, w.alice, "GET", "/v1/users", w.b, "")
	w.want(403, w.alice, "GET", "/v1/sip-trunks", w.b, "")
	// A custom role's grants apply only in its own tenant.
	for _, tenantID := range []string{w.a, w.b} {
		w.exec(`INSERT INTO roles(tenant_id,name,description) VALUES($1,'ops','x')`, tenantID)
	}
	w.exec(`INSERT INTO role_permissions(tenant_id,role_name,permission) VALUES($1,'ops','trunks.manage')`, w.a)
	carol := w.person("carol@example.test", w.a, "ops")
	w.join(w.b, carol.id, "ops")
	w.want(200, carol, "GET", "/v1/sip-trunks", w.a, "")
	w.want(403, carol, "GET", "/v1/sip-trunks", w.b, "")
}

func TestRemovedMemberIsRefused(t *testing.T) {
	w := newTenantWorld(t)
	o := w.seed(w.a, w.alice, "a")
	carol := w.person("carol@example.test", w.a, "agent")
	w.join(w.b, carol.id, "agent")
	w.exec(`INSERT INTO user_extensions(tenant_id,user_id,extension_id) VALUES($1,$2,$3)`, w.a, carol.id, o.extension)
	for _, tenantID := range []string{w.a, w.b} {
		w.exec(`INSERT INTO contacts(tenant_id,user_id,display_name,number) VALUES($1,$2,'kept','300')`, tenantID, carol.id)
	}
	w.want(200, carol, "GET", "/v1/me/contacts", w.a, "")
	w.want(204, w.alice, "DELETE", "/v1/users/"+carol.id, w.a, "")
	w.want(403, carol, "GET", "/v1/me/contacts", w.a, "")
	w.want(403, carol, "GET", "/v1/me/extensions", w.a, "")
	w.want(403, carol, "GET", "/v1/softphone/ws?tenant="+w.a, "", "")
	w.want(200, carol, "GET", "/v1/me/contacts", w.b, "")
	for query, want := range map[string]string{
		`SELECT count(*)::text FROM users WHERE id=$1`:                   "1",
		`SELECT count(*)::text FROM tenant_memberships WHERE user_id=$1`: "1",
		`SELECT count(*)::text FROM user_extensions WHERE user_id=$1`:    "0",
		`SELECT count(*)::text FROM contacts WHERE user_id=$1`:           "1",
	} {
		if got := w.value(query, carol.id); got != want {
			t.Errorf("%s = %s, want %s", query, got, want)
		}
	}
}

func TestOwnerRoleRules(t *testing.T) {
	w := newTenantWorld(t)
	admin := w.person("admin@example.test", w.a, "admin")
	carol := w.person("carol@example.test", w.a, "agent")
	role := func(who, target person, name string, status int) {
		t.Helper()
		w.want(status, who, "PUT", "/v1/users/"+target.id+"/role", w.a, `{"role":"`+name+`"}`)
	}
	role(admin, carol, "owner", 403)
	role(admin, admin, "owner", 403)
	role(admin, w.alice, "agent", 403)
	w.want(403, admin, "DELETE", "/v1/users/"+w.alice.id, w.a, "")
	role(w.alice, carol, "no-such-role", 400)

	// The last owner stays, even though an admin would remain.
	role(w.alice, w.alice, "admin", 409)
	role(w.alice, w.alice, "owner", 204)
	w.want(409, w.alice, "DELETE", "/v1/users/"+w.alice.id, w.a, "")
	root := w.person("root@example.test", "", "")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, root.id)
	role(root, w.alice, "agent", 409)
	w.want(409, root, "DELETE", "/v1/users/"+w.alice.id, w.a, "")

	role(w.alice, carol, "owner", 204)
	role(w.alice, w.alice, "admin", 204)
	role(root, w.alice, "owner", 204)
	role(carol, w.alice, "agent", 204)
	w.want(204, root, "DELETE", "/v1/users/"+admin.id, w.a, "")

	// A tenant with only admins keeps its last one.
	dan := w.person("dan@example.test", w.b, "admin")
	w.exec(`DELETE FROM tenant_memberships WHERE user_id=$1`, w.bob.id)
	w.want(409, root, "PUT", "/v1/users/"+dan.id+"/role", w.b, `{"role":"agent"}`)
	w.want(409, root, "DELETE", "/v1/users/"+dan.id, w.b, "")
}

func TestConcurrentDemotionKeepsAnOwner(t *testing.T) {
	w := newTenantWorld(t)
	carol := w.person("carol@example.test", w.a, "owner")
	for range 10 {
		w.exec(`UPDATE tenant_memberships SET role='owner' WHERE tenant_id=$1`, w.a)
		done := make(chan struct{})
		for actor, target := range map[person]person{w.alice: carol, carol: w.alice} {
			go func() {
				defer func() { done <- struct{}{} }()
				w.do(actor, "PUT", "/v1/users/"+target.id+"/role", w.a, `{"role":"agent"}`)
			}()
		}
		<-done
		<-done
		if got := w.value(`SELECT count(*)::text FROM tenant_memberships WHERE tenant_id=$1 AND role='owner'`, w.a); got == "0" {
			t.Fatal("tenant A has no owner left")
		}
	}
}

type meResponse struct {
	Sub, Email, Name string
	PlatformAdmin    bool
	Memberships      []extensions.Membership
	Tenant           *extensions.Tenant
	Role             string
	Permissions      []string
}

func (w *tenantWorld) me(who person, tenantID string) meResponse {
	w.t.Helper()
	body := w.want(200, who, "GET", "/v1/auth/me", tenantID, "")
	var out meResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatal(err)
	}
	if out.Memberships == nil || out.Permissions == nil {
		w.t.Fatalf("memberships and permissions must be arrays: %s", body)
	}
	return out
}

func TestSessionDescribesTheTenant(t *testing.T) {
	w := newTenantWorld(t)
	tenantPermissions := []string{"calls.register_extension", "calls.make_call", "calls.history.view", "users.manage", "extensions.manage", "dialplans.manage", "trunks.manage", "system.roles.manage", "queues.manage", "sounds.manage"}

	one := w.me(w.alice, "")
	if one.Sub != w.alice.id || one.Email != w.alice.email || one.PlatformAdmin || one.Tenant == nil || one.Tenant.ID != w.a || one.Tenant.Number != 1 || one.Role != "owner" || !slices.Equal(one.Permissions, tenantPermissions) {
		t.Fatalf("one membership: %+v", one)
	}
	if other := w.me(w.alice, w.b); other.Tenant != nil || other.Role != "" || len(other.Permissions) != 0 {
		t.Fatalf("a tenant alice does not belong to: %+v", other)
	}
	w.join(w.b, w.alice.id, "agent")
	two := w.me(w.alice, "")
	if two.Tenant != nil || two.Role != "" || len(two.Permissions) != 0 || len(two.Memberships) != 2 {
		t.Fatalf("two memberships, no header: %+v", two)
	}
	agent := w.me(w.alice, w.b)
	if agent.Tenant == nil || agent.Tenant.Name != "Beta" || agent.Role != "agent" || !slices.Equal(agent.Permissions, []string{"calls.history.view", "calls.make_call", "calls.register_extension"}) {
		t.Fatalf("agent in B: %+v", agent)
	}

	root := w.person("root@example.test", w.a, "agent")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, root.id)
	if got := w.me(root, ""); !got.PlatformAdmin || got.Tenant != nil {
		t.Fatalf("platform admin, no header: %+v", got)
	}
	for _, tenantID := range []string{w.a, w.b} {
		if got := w.me(root, tenantID); got.Role != "owner" || got.Tenant == nil || !slices.Equal(got.Permissions, tenantPermissions) {
			t.Fatalf("platform admin acts as owner: %+v", got)
		}
	}
	if got := w.me(w.person("new@example.test", "", ""), ""); got.Tenant != nil || len(got.Memberships) != 0 {
		t.Fatalf("no membership: %+v", got)
	}
}

func TestTenantResolution(t *testing.T) {
	w := newTenantWorld(t)
	root := w.person("root@example.test", "", "")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, root.id)
	w.want(200, w.alice, "GET", "/v1/users", "", "")
	if body := w.want(400, root, "GET", "/v1/users", "", ""); !strings.Contains(body, "tenant required") {
		t.Errorf("body = %q", body)
	}
	w.want(200, root, "GET", "/v1/users", w.b, "")
	w.want(403, root, "GET", "/v1/users", "00000000-0000-4000-8000-000000000000", "")
	w.want(400, w.person("new@example.test", "", ""), "GET", "/v1/users", "", "")
	w.join(w.b, w.alice.id, "agent")
	w.want(400, w.alice, "GET", "/v1/users", "", "")
	// The query parameter is for the WebSocket only.
	w.want(400, w.alice, "GET", "/v1/users?tenant="+w.a, "", "")
}

func TestSystemStateIsForPlatformAdmins(t *testing.T) {
	w := newTenantWorld(t)
	w.want(403, w.alice, "GET", "/v1/system/state", w.a, "")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, w.alice.id)
	w.want(200, w.alice, "GET", "/v1/system/state", "", "")
	if body := w.want(200, w.alice, "GET", "/v1/permissions", w.a, ""); strings.Contains(body, "system.state.view") {
		t.Errorf("system.state.view is offered to tenant roles: %s", body)
	}
	w.want(400, w.alice, "POST", "/v1/roles", w.a, `{"name":"spy","permissions":["system.state.view"]}`)
}

func TestRolesArePerTenant(t *testing.T) {
	w := newTenantWorld(t)
	body := `{"name":"reception","description":"Front desk","permissions":["calls.make_call"]}`
	w.want(204, w.alice, "POST", "/v1/roles", w.a, body)
	w.want(204, w.bob, "POST", "/v1/roles", w.b, body)
	w.want(409, w.alice, "POST", "/v1/roles", w.a, body)
	w.want(204, w.alice, "PUT", "/v1/roles/reception", w.a, `{"description":"new","permissions":["users.manage"]}`)
	if got := w.value(`SELECT permission FROM role_permissions WHERE tenant_id=$1 AND role_name='reception'`, w.b); got != "calls.make_call" {
		t.Errorf("tenant B grant = %s", got)
	}
	carol := w.person("carol@example.test", w.a, "reception")
	w.want(409, w.alice, "DELETE", "/v1/roles/reception", w.a, "")
	w.want(204, w.bob, "DELETE", "/v1/roles/reception", w.b, "")
	w.want(204, w.alice, "PUT", "/v1/users/"+carol.id+"/role", w.a, `{"role":"agent"}`)
	w.want(204, w.alice, "DELETE", "/v1/roles/reception", w.a, "")
}

func TestOnlyTenantOneReachesAsterisk(t *testing.T) {
	w := newTenantWorld(t)
	var created extensions.Extension
	if err := json.Unmarshal([]byte(w.want(201, w.bob, "POST", "/v1/extensions", w.b, `{"number":"101","name":"Desk"}`)), &created); err != nil {
		t.Fatal(err)
	}
	if created.ProvisioningState != "pending" {
		t.Errorf("state = %s", created.ProvisioningState)
	}
	if got := w.value(`SELECT sip_endpoint_id||' '||sip_auth_username FROM extensions WHERE id=$1`, created.ID); got != "echopbx_t002_101 echopbx_t002_101" {
		t.Errorf("tenant 2 ids = %s", got)
	}
	w.want(409, w.bob, "POST", "/v1/extensions/"+created.ID+"/provision", w.b, "")
	w.want(204, w.bob, "PUT", "/v1/users/"+w.bob.id+"/extensions/"+created.ID, w.b, "")
	w.want(409, w.bob, "PUT", "/v1/users/"+w.bob.id+"/extensions/"+created.ID, w.b, "")

	w.want(201, w.bob, "POST", "/v1/dialplan/contexts", w.b, `{"name":"echopbx-t002-main"}`)
	for _, name := range []string{"echopbx-sales", "echopbx-t003-main", "echopbx-internal"} {
		w.want(400, w.bob, "POST", "/v1/dialplan/contexts", w.b, `{"name":"`+name+`"}`)
	}
	w.want(400, w.alice, "POST", "/v1/dialplan/contexts", w.a, `{"name":"echopbx-t002-sales"}`)
	w.want(400, w.bob, "PUT", "/v1/dialplan/echopbx-sales/1", w.b, `{"steps":[{"kind":"hangup"}]}`)

	saved := w.want(200, w.bob, "PUT", "/v1/dialplan/echopbx-t002-main/101", w.b, `{"steps":[{"kind":"dial","endpointId":"echopbx_t002_101"}]}`)
	if !strings.Contains(saved, `"published":false`) {
		t.Errorf("tenant 2 route was published: %s", saved)
	}
	w.want(204, w.bob, "DELETE", "/v1/dialplan/echopbx-t002-main/101", w.b, "")
	w.want(204, w.bob, "DELETE", "/v1/extensions/"+created.ID, w.b, "")
	if len(w.projector.writes) != 0 {
		t.Errorf("tenant 2 wrote to Asterisk: %v", w.projector.writes)
	}

	w.want(201, w.alice, "POST", "/v1/extensions", w.a, `{"number":"101","name":"Desk"}`)
	if !slices.Contains(w.projector.writes, "provision echopbx_101") {
		t.Errorf("tenant 1 was not provisioned: %v", w.projector.writes)
	}
}

func TestDialplanTargetsStayInTheTenant(t *testing.T) {
	w := newTenantWorld(t)
	a := w.seed(w.a, w.alice, "a")
	b := w.seed(w.b, w.bob, "b")
	save := func(who person, tenantID, contextName, step string, status int) {
		t.Helper()
		w.want(status, who, "PUT", "/v1/dialplan/"+contextName+"/101", tenantID, `{"steps":[`+step+`]}`)
	}
	dial := func(endpoint string) string { return `{"kind":"dial","endpointId":"` + endpoint + `"}` }
	jump := func(contextName string) string {
		return `{"kind":"goto","context":"` + contextName + `","extension":"100","priority":"1"}`
	}
	save(w.bob, w.b, b.context, dial("echopbx_100"), 400)
	save(w.alice, w.a, a.context, dial("echopbx_t002_100"), 400)
	save(w.bob, w.b, b.context, jump(a.context), 400)
	save(w.bob, w.b, b.context, jump("from-trunk"), 400)
	save(w.alice, w.a, a.context, jump(b.context), 400)
	save(w.alice, w.a, a.context, jump("echopbx-t002-unused"), 400)
	save(w.bob, w.b, b.context, jump(b.context), 200)
	// Tenant 1 keeps jumping into contexts Asterisk defines itself.
	save(w.alice, w.a, a.context, jump("from-trunk"), 200)
	if got := w.value(`SELECT count(*)::text FROM dialplan_routes WHERE context=$1`, b.context); got != "2" {
		t.Errorf("tenant B routes = %s", got)
	}
}

func TestUnmanagedRealtimeContextsBelongToTenantOne(t *testing.T) {
	w := newTenantWorld(t)
	b := w.seed(w.b, w.bob, "b")
	w.projector.rules = []asteriskrealtime.DialplanRule{
		{Context: "echopbx-legacy", Extension: "600", Priority: 1, App: "Echo"},
		{Context: b.context, Extension: "700", Priority: 1, App: "Hangup"},
	}
	if body := w.want(200, w.alice, "GET", "/v1/dialplan", w.a, ""); !strings.Contains(body, "echopbx-legacy") || strings.Contains(body, b.context) {
		t.Errorf("tenant 1 graph: %s", body)
	}
	if body := w.want(200, w.bob, "GET", "/v1/dialplan", w.b, ""); strings.Contains(body, "echopbx-legacy") || strings.Contains(body, "echopbx-internal") || strings.Contains(body, `"700"`) {
		t.Errorf("tenant 2 graph: %s", body)
	}
	w.want(200, w.alice, "GET", "/v1/dialplan/echopbx-legacy/600", w.a, "")
	w.want(404, w.bob, "GET", "/v1/dialplan/echopbx-legacy/600", w.b, "")
	w.want(404, w.alice, "GET", "/v1/dialplan/"+b.context+"/700", w.a, "")
	if got := w.value(`SELECT count(*)::text FROM dialplan_routes WHERE context=$1 AND extension='700'`, b.context); got != "0" {
		t.Error("tenant 1 adopted a route into tenant B's context")
	}
}

func TestCORSAllowsTheTenantHeader(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.AllowedOrigins = []string{testOrigin}
	s := New(cfg, zap.NewNop(), events.NewBus())
	req := httptest.NewRequest(http.MethodOptions, "/v1/users", nil)
	req.Header.Set("Origin", testOrigin)
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "x-echopbx-tenant")
	resp := httptest.NewRecorder()
	s.Router().ServeHTTP(resp, req)
	if got := resp.Header().Get("Access-Control-Allow-Headers"); !strings.EqualFold(got, "x-echopbx-tenant") {
		t.Fatalf("status=%d allow-headers=%q %s", resp.Code, got, fmt.Sprint(resp.Header()))
	}
}

func TestSoftphoneProxyNeedsAnExtensionInTheTenant(t *testing.T) {
	w := newTenantWorld(t)
	w.seed(w.a, w.alice, "a")
	w.join(w.b, w.alice.id, "agent")
	connect := func(tenantID string, status int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/softphone/ws?tenant="+tenantID, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		for name, value := range map[string]string{"Origin": testOrigin, "Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Protocol": "sip"} {
			req.Header.Set(name, value)
		}
		req.AddCookie(&http.Cookie{Name: "echopbx_session", Value: w.alice.session})
		resp := httptest.NewRecorder()
		w.srv.Router().ServeHTTP(resp, req)
		if resp.Code != status {
			t.Errorf("tenant %s: status=%d want %d body=%s", tenantID, resp.Code, status, resp.Body.String())
		}
	}
	// 502: access was granted and only the unreachable Asterisk upstream failed.
	connect(w.a, http.StatusBadGateway)
	connect(w.b, http.StatusForbidden)
}

func (f *fakeProjector) HasLineAccount(context.Context, string, string, string) (bool, error) {
	return false, nil
}
