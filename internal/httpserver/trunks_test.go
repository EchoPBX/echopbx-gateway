package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/linestatus"
)

const (
	userA = "8000000001"
	userB = "8000000002"
)

// seedLine stores an already published line, without going through the API.
func (w *contextWorld) seedLine(tenantID, name, user, number string) string {
	w.t.Helper()
	sealed, err := w.srv.secretBox.Seal([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		w.t.Fatal(err)
	}
	return w.value(`INSERT INTO sip_trunks(tenant_id,name,provider,sip_domain,auth_type,auth_username,secret_ciphertext,inbound_number,provisioning_state)
		VALUES($1,$2,'pstn','','credentials',$3,$4,$5,'active') RETURNING id::text`, tenantID, name, user, sealed, number)
}

func (w *contextWorld) rows(contextName, exten string) string {
	w.t.Helper()
	return w.asterisk(`SELECT coalesce(string_agg(concat_ws(' ',app,nullif(appdata,'')), E'\n' ORDER BY priority),'') FROM extensions WHERE context='` + contextName + `' AND exten='` + exten + `'`)
}

func (w *contextWorld) lineState(id string) string {
	w.t.Helper()
	return w.value(`SELECT provisioning_state FROM sip_trunks WHERE id=$1`, id)
}

func (w *contextWorld) outside(who person, tenantID, id string, on bool) string {
	w.t.Helper()
	body := `{"outsideCallsEnabled":false}`
	if on {
		body = `{"outsideCallsEnabled":true}`
	}
	return w.want(200, who, "PATCH", "/v1/extensions/"+id, tenantID, body)
}

func (w *contextWorld) breakDialplanWrites() {
	w.t.Helper()
	if _, err := w.rt.Migrator.Exec(`REVOKE INSERT, UPDATE, DELETE ON extensions FROM echopbx_app`); err != nil {
		w.t.Fatal(err)
	}
}

func (w *contextWorld) mendDialplanWrites() {
	w.t.Helper()
	if _, err := w.rt.Migrator.Exec(`GRANT INSERT, UPDATE, DELETE ON extensions TO echopbx_app`); err != nil {
		w.t.Fatal(err)
	}
}

func TestOutboundUsesOnlyTheTenantsLines(t *testing.T) {
	w := deviceWorld(t)
	a, _ := w.create(w.alice, w.a, "2001")
	b, _ := w.create(w.bob, w.b, "2001")
	w.seedLine(w.a, "door", userA, "2001")
	w.seedLine(w.b, "door", userB, "2001")
	w.outside(w.alice, w.a, a, true)
	w.outside(w.bob, w.b, b, true)
	for _, c := range []struct{ context, mine, caller, theirs, otherCaller string }{
		{"echopbx-internal", userA, `"echopbx_2001"`, userB, "echopbx_t002_2001"},
		{"echopbx-t002-internal", userB, `"echopbx_t002_2001"`, userA, `"echopbx_2001"`},
	} {
		got := w.rows(c.context, "_0X.")
		if !strings.Contains(got, "@"+c.mine+")},60,i") || !strings.Contains(got, c.caller) || strings.Contains(got, c.theirs) || strings.Contains(got, c.otherCaller) {
			t.Errorf("%s:\n%s", c.context, got)
		}
	}
}

func TestOutsideSwitchIsOffByDefault(t *testing.T) {
	w := deviceWorld(t)
	line := w.seedLine(w.a, "door", userA, "2001")
	id, _ := w.create(w.alice, w.a, "2001")
	if got := w.rows("echopbx-internal", "_0X."); got != "" {
		t.Fatalf("outside calls without being switched on:\n%s", got)
	}
	if body := w.outside(w.alice, w.a, id, true); !strings.Contains(body, `"outsideCallsEnabled":true`) {
		t.Errorf("patch: %s", body)
	}
	if got := w.rows("echopbx-internal", "_0X."); !strings.Contains(got, `"echopbx_2001"`) {
		t.Fatalf("no outside pattern:\n%s", got)
	}

	// A removal that cannot be applied is reported, and applies on retry.
	w.breakDialplanWrites()
	w.want(502, w.alice, "PATCH", "/v1/extensions/"+id, w.a, `{"outsideCallsEnabled":false}`)
	if w.lineState(line) != "error" {
		t.Errorf("line state %s", w.lineState(line))
	}
	w.mendDialplanWrites()
	w.outside(w.alice, w.a, id, false)
	if got := w.rows("echopbx-internal", "_0X."); got != "" {
		t.Errorf("permission survived:\n%s", got)
	}
}

func TestOutsidePermissionIsRemovedEvenIfADeviceChangeFails(t *testing.T) {
	w := deviceWorld(t)
	w.seedLine(w.a, "door", userA, "2001")
	id, _ := w.create(w.alice, w.a, "2001")
	w.outside(w.alice, w.a, id, true)
	if _, err := w.rt.Migrator.Exec(`REVOKE INSERT, UPDATE, DELETE ON ps_auths FROM echopbx_app`); err != nil {
		t.Fatal(err)
	}
	w.want(502, w.alice, "PATCH", "/v1/extensions/"+id, w.a, `{"externalSipEnabled":true,"outsideCallsEnabled":false}`)
	if got := w.rows("echopbx-internal", "_0X."); got != "" {
		t.Errorf("permission survived:\n%s", got)
	}
}

func TestADeletedExtensionNeverLeavesItsPermissionBehind(t *testing.T) {
	w := deviceWorld(t)
	w.seedLine(w.a, "door", userA, "2001")
	id, _ := w.create(w.alice, w.a, "2001")
	w.outside(w.alice, w.a, id, true)
	w.breakDialplanWrites()
	if resp := w.do(w.alice, "DELETE", "/v1/extensions/"+id, w.a, ""); resp.Code < 500 {
		t.Fatalf("delete: %d %s", resp.Code, resp.Body)
	}
	if got := w.value(`SELECT count(*)::text FROM extensions WHERE id=$1`, id); got != "1" {
		t.Fatal("the extension is gone, so the number can be reused while it may still dial out")
	}
	w.mendDialplanWrites()
	w.want(204, w.alice, "DELETE", "/v1/extensions/"+id, w.a, "")
	w.create(w.alice, w.a, "2001")
	if got := w.rows("echopbx-internal", "_0X."); got != "" {
		t.Errorf("a new 2001 inherits outside calls:\n%s", got)
	}
}

func TestInboundFollowsItsRoute(t *testing.T) {
	w := deviceWorld(t)
	w.seedLine(w.a, "door", userA, "9")
	id, _ := w.create(w.alice, w.a, "2001")
	check := func(step, want string) {
		t.Helper()
		if got := w.rows("echopbx-t001-inbound", userA); got != "Set GROUP(echopbx-line)="+userA+"\n"+want {
			t.Errorf("%s:\n%s", step, got)
		}
	}
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"answer"},{"kind":"dial","endpointId":"echopbx_2001","timeout":20}]}`)
	check("saved", "Answer\nDial PJSIP/echopbx_2001,20,i\nHangup")
	w.devices(w.alice, w.a, id, `{"externalSipEnabled":true}`)
	check("two devices", "Answer\nDial PJSIP/echopbx_2001&PJSIP/echopbx_2001_sip,20,i\nHangup")
	w.want(204, w.alice, "DELETE", "/v1/dialplan/echopbx-internal/9", w.a, "")
	check("route deleted", "Hangup")
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"dial","endpointId":"echopbx_2001"}]}`)
	w.want(204, w.alice, "DELETE", "/v1/extensions/"+id, w.a, "")
	check("extension deleted", "Hangup\nHangup")
}

// The destination is looked up and rung only inside the line's own tenant.
func TestInboundStaysInItsTenant(t *testing.T) {
	w := deviceWorld(t)
	w.create(w.alice, w.a, "2001")
	w.create(w.bob, w.b, "2002")
	w.seedLine(w.a, "door", userA, "2001")
	w.seedLine(w.b, "door", userB, "2001")
	// Tenant B has no 2001, so its line rings nothing; a route of its own that
	// names tenant A's phone, which the API refuses, rings nothing either.
	w.want(200, w.bob, "PUT", "/v1/dialplan/echopbx-t002-internal/5", w.b, `{"steps":[{"kind":"hangup"}]}`)
	if got := w.rows("echopbx-t002-inbound", userB); got != "Set GROUP(echopbx-line)="+userB+"\nHangup" {
		t.Errorf("a line without a destination route:\n%s", got)
	}
	w.want(200, w.bob, "PUT", "/v1/dialplan/echopbx-t002-internal/2001", w.b, `{"steps":[{"kind":"dial","endpointId":"echopbx_t002_2002"}]}`)
	w.exec(`UPDATE dialplan_steps SET config=jsonb_set(config,'{endpointId}','"echopbx_2001"') WHERE kind='dial' AND route_id=(SELECT id FROM dialplan_routes WHERE context='echopbx-t002-internal' AND extension='2001')`)
	w.create(w.bob, w.b, "2003")
	if got := w.rows("echopbx-t002-inbound", userB); strings.Contains(got, "Dial") || got == "" {
		t.Errorf("tenant B's line rings tenant A:\n%s", got)
	}
	if got := w.asterisk(`SELECT count(*)::text FROM extensions WHERE context='echopbx-t001-inbound' AND exten='` + userB + `' OR context='echopbx-t002-inbound' AND exten='` + userA + `'`); got != "0" {
		t.Error("a line is in another tenant's inbound context")
	}
}

func TestInboundNeverContainsAnOutboundDial(t *testing.T) {
	w := deviceWorld(t)
	w.seedLine(w.a, "door", userA, "2001")
	w.seedLine(w.a, "gate", "8000000003", "9")
	id, _ := w.create(w.alice, w.a, "2001")
	w.outside(w.alice, w.a, id, true)
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"dial","endpointId":"echopbx_2001"},{"kind":"hangup"}]}`)
	if got := w.asterisk(`SELECT count(*)::text FROM extensions WHERE context LIKE '%-inbound'`); got == "0" {
		t.Fatal("no inbound rows")
	}
	if got := w.asterisk(`SELECT count(*)::text FROM extensions WHERE context LIKE '%-inbound' AND (app='Goto' OR position('@echopbx-line' IN appdata)=0 AND position('@' IN appdata)>0)`); got != "0" {
		t.Errorf("%s inbound rows can leave the tenant", got)
	}
}

func TestGotoOnALineDestinationIsRefused(t *testing.T) {
	w := deviceWorld(t)
	w.seedLine(w.a, "door", userA, "9")
	w.create(w.alice, w.a, "2001")
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"dial","endpointId":"echopbx_2001"}]}`)
	stored := func() string {
		return w.value(`SELECT string_agg(kind || config::text, ',' ORDER BY position) FROM dialplan_steps s JOIN dialplan_routes r ON r.id=s.route_id WHERE r.extension='9'`)
	}
	before, published := stored(), w.routes()
	body := w.want(409, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"goto","context":"echopbx-internal","extension":"2001","priority":"1"}]}`)
	if !strings.Contains(body, "jumps elsewhere") || stored() != before || w.routes() != published {
		t.Errorf("%s\n%s\n%s", body, stored(), w.routes())
	}
}

func TestSyncFailureNeverStaysActive(t *testing.T) {
	w := deviceWorld(t)
	line := w.seedLine(w.a, "door", userA, "9")
	w.create(w.alice, w.a, "2001")
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"hangup"}]}`)
	if w.lineState(line) != "active" {
		t.Fatalf("state %s", w.lineState(line))
	}
	// Only the line's rows are refused; the route itself publishes.
	if _, err := w.rt.Migrator.Exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
		CREATE TRIGGER no_inbound BEFORE INSERT ON extensions FOR EACH ROW WHEN (NEW.context LIKE '%-inbound') EXECUTE FUNCTION refuse()`); err != nil {
		t.Fatal(err)
	}
	if body := w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"answer"}]}`); !strings.Contains(body, `"published":false`) {
		t.Errorf("save: %s", body)
	}
	if w.lineState(line) != "error" {
		t.Errorf("state %s", w.lineState(line))
	}
	w.want(502, w.alice, "DELETE", "/v1/dialplan/echopbx-internal/9", w.a, "")
}

// lineWorld has 2001 routed in both tenants.
func lineWorld(t *testing.T) *contextWorld {
	t.Helper()
	w := deviceWorld(t)
	w.create(w.alice, w.a, "2001")
	w.create(w.bob, w.b, "2001")
	return w
}

func (w *contextWorld) addLine(who person, tenantID, name string) extensions.SIPTrunk {
	w.t.Helper()
	var out extensions.SIPTrunk
	body := w.want(201, who, "POST", "/v1/sip-trunks", tenantID, `{"name":"`+name+`","provider":"pstn","inboundNumber":"2001"}`)
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *contextWorld) linePassword(who person, tenantID, id string) sipAccount {
	w.t.Helper()
	resp := w.do(who, "POST", "/v1/sip-trunks/"+id+"/sip-account", tenantID, "")
	if resp.Code != 200 || resp.Header().Get("Cache-Control") != "no-store, private" {
		w.t.Fatalf("sip-account: %d %q %s", resp.Code, resp.Header().Get("Cache-Control"), resp.Body)
	}
	var out sipAccount
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *contextWorld) storedLinePassword(id string) string {
	w.t.Helper()
	var sealed []byte
	if err := w.db.Migrator.QueryRow(`SELECT secret_ciphertext FROM sip_trunks WHERE id=$1`, id).Scan(&sealed); err != nil {
		w.t.Fatal(err)
	}
	plain, err := w.srv.secretBox.Open(sealed)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(plain)
}

func TestCreateLineRegistersIt(t *testing.T) {
	w := lineWorld(t)
	raw := w.want(201, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Front","provider":"pstn","inboundNumber":"2001"}`)
	var line extensions.SIPTrunk
	if err := json.Unmarshal([]byte(raw), &line); err != nil {
		t.Fatal(err)
	}
	if line.ProvisioningState != "active" || line.AuthType != "credentials" || line.InboundNumber != "2001" || !line.HasCredentials || !regexp.MustCompile(`^8[0-9]{9}$`).MatchString(line.AuthUsername) {
		t.Fatalf("line: %s", raw)
	}
	password := w.storedLinePassword(line.ID)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(password) || w.password(line.AuthUsername) != password {
		t.Error("Asterisk does not have the stored 32 hex password")
	}
	list := w.want(200, w.alice, "GET", "/v1/sip-trunks", w.a, "")
	if strings.Contains(raw+list, password) {
		t.Error("the password is in a response")
	}
	if got := w.value(`SELECT count(*)::text FROM sip_trunks WHERE position(convert_to($1,'UTF8') IN secret_ciphertext) > 0`, password); got != "0" {
		t.Error("the password is stored in clear")
	}
	if got := w.asterisk(`SELECT context || ' ' || transport || ' ' || identify_by FROM ps_endpoints WHERE id='` + line.AuthUsername + `'`); got != "echopbx-t001-inbound transport-udp username" {
		t.Errorf("endpoint: %s", got)
	}
	if !strings.Contains(w.declared(), "echopbx-t001-inbound") {
		t.Errorf("declared: %s", w.declared())
	}
	if got := w.rows("echopbx-t001-inbound", line.AuthUsername); !strings.Contains(got, "PJSIP/echopbx_2001,30,i") {
		t.Errorf("inbound:\n%s", got)
	}
	// Another tenant's line gets that tenant's context.
	other := w.addLine(w.bob, w.b, "Front")
	if got := w.asterisk(`SELECT context FROM ps_endpoints WHERE id='` + other.AuthUsername + `'`); got != "echopbx-t002-inbound" {
		t.Errorf("tenant 2 endpoint context: %s", got)
	}
}

func TestLineCredentialsIgnoreClientInput(t *testing.T) {
	w := lineWorld(t)
	for _, extra := range []string{`"sipDomain":"sip.example.test"`, `"outboundProxy":"p.example.test"`, `"authType":"ip_acl"`, `"authUsername":"echopbx_2001"`, `"password":"a-long-enough-password"`} {
		w.want(400, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Front","provider":"pstn","inboundNumber":"2001",`+extra+`}`)
	}
	// A destination, when given, has to be a routed number of the tenant that stays put.
	w.want(400, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Front","provider":"pstn","inboundNumber":"2999"}`)
	w.want(400, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Front","provider":"pstn","inboundNumber":"_9X."}`)
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"goto","context":"echopbx-internal","extension":"2001","priority":"1"}]}`)
	w.want(400, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Front","provider":"pstn","inboundNumber":"9"}`)
	w.want(400, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Front","sipDomain":"sip.example.test","inboundNumber":"2001"}`)
	if got := w.value(`SELECT count(*)::text FROM sip_trunks`); got != "0" {
		t.Errorf("%s trunks were created", got)
	}
	w.addLine(w.alice, w.a, "Front")
	w.want(409, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Front","provider":"pstn","inboundNumber":"2001"}`)
}

func TestAGenericTrunkCannotBecomeALine(t *testing.T) {
	w := lineWorld(t)
	var trunk extensions.SIPTrunk
	if err := json.Unmarshal([]byte(w.want(201, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Carrier","sipDomain":"sip.example.test"}`)), &trunk); err != nil {
		t.Fatal(err)
	}
	w.want(409, w.alice, "PUT", "/v1/sip-trunks/"+trunk.ID, w.a, `{"name":"Carrier","provider":"pstn","inboundNumber":"2001"}`)
	w.want(400, w.alice, "PUT", "/v1/sip-trunks/"+trunk.ID, w.a, `{"name":"Carrier","sipDomain":"sip.example.test","inboundNumber":"2001"}`)
	w.want(404, w.alice, "POST", "/v1/sip-trunks/"+trunk.ID+"/sip-account", w.a, "")
	w.want(404, w.alice, "POST", "/v1/sip-trunks/"+trunk.ID+"/provision", w.a, "")
	line := w.addLine(w.alice, w.a, "Front")
	w.want(409, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"Front","provider":"generic","sipDomain":"sip.example.test"}`)
	w.want(400, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"Front","inboundNumber":"2001","authUsername":"echopbx_2001"}`)
	w.want(400, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"Front","inboundNumber":"2999"}`)
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"answer"}]}`)
	w.want(204, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"Gate","inboundNumber":"9"}`)
	if got := w.rows("echopbx-t001-inbound", line.AuthUsername); !strings.Contains(got, "Answer") || strings.Contains(got, "Dial") {
		t.Errorf("inbound after the change:\n%s", got)
	}
	if got := w.value(`SELECT concat_ws(' ',name,inbound_number,provider,auth_username) FROM sip_trunks WHERE id=$1`, line.ID); got != "Gate 9 pstn "+line.AuthUsername {
		t.Errorf("stored: %s", got)
	}
}

func TestAnotherTenantCannotTouchALine(t *testing.T) {
	w := lineWorld(t)
	line := w.addLine(w.bob, w.b, "Front")
	before, rows, password := w.value(`SELECT s::text FROM sip_trunks s WHERE id=$1`, line.ID), w.routes(), w.password(line.AuthUsername)
	w.want(404, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"x","inboundNumber":"2001"}`)
	w.want(404, w.alice, "DELETE", "/v1/sip-trunks/"+line.ID, w.a, "")
	w.want(404, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/sip-account", w.a, "")
	w.want(404, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/provision", w.a, "")
	w.want(403, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/sip-account", w.b, "")
	agent := w.person("agent@example.test", w.b, "agent")
	w.want(403, agent, "POST", "/v1/sip-trunks/"+line.ID+"/sip-account", w.b, "")
	if w.value(`SELECT s::text FROM sip_trunks s WHERE id=$1`, line.ID) != before || w.routes() != rows || w.password(line.AuthUsername) != password {
		t.Error("a refused request changed the line")
	}
}

func TestNewPasswordReplacesTheOld(t *testing.T) {
	w := lineWorld(t)
	line := w.addLine(w.alice, w.a, "Front")
	old := w.password(line.AuthUsername)
	if _, err := w.rt.Migrator.Exec(`INSERT INTO ps_contacts(id,endpoint) VALUES('a',$1)`, line.AuthUsername); err != nil {
		t.Fatal(err)
	}
	got := w.linePassword(w.alice, w.a, line.ID)
	if got.Server != "pbx.example.test:5060" || got.Username != line.AuthUsername || got.Transport != "udp" || len(got.Password) != 32 || got.Password == old {
		t.Errorf("account: %s %s %s", got.Server, got.Username, got.Transport)
	}
	if w.password(line.AuthUsername) != got.Password || w.storedLinePassword(line.ID) != got.Password {
		t.Error("Asterisk or EchoPBX does not have the new password")
	}
	if n := w.asterisk(`SELECT count(*)::text FROM ps_contacts`); n != "0" {
		t.Error("the old registration stayed")
	}

	if _, err := w.rt.Migrator.Exec(`REVOKE INSERT, UPDATE, DELETE ON ps_auths FROM echopbx_app`); err != nil {
		t.Fatal(err)
	}
	if resp := w.do(w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/sip-account", w.a, ""); resp.Code != 502 || strings.Contains(resp.Body.String(), "password\":") {
		t.Errorf("failed change: %d %s", resp.Code, resp.Body)
	}
	if w.lineState(line.ID) != "error" {
		t.Errorf("state %s", w.lineState(line.ID))
	}
	w.want(502, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/provision", w.a, "")
	if _, err := w.rt.Migrator.Exec(`GRANT INSERT, UPDATE, DELETE ON ps_auths TO echopbx_app`); err != nil {
		t.Fatal(err)
	}
	w.want(204, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/provision", w.a, "")
	if w.lineState(line.ID) != "active" || w.password(line.AuthUsername) != w.storedLinePassword(line.ID) {
		t.Errorf("after retry: %s", w.lineState(line.ID))
	}

	w.srv.cfg.AsteriskRealtime.SIPAddress = ""
	w.want(503, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/sip-account", w.a, "")
	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	w.want(409, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/sip-account", w.a, "")
	w.want(409, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/provision", w.a, "")
}

func TestALineThatCannotBePublishedIsNotActive(t *testing.T) {
	w := lineWorld(t)
	w.reload.err = errors.New("HTTP 403")
	line := w.addLine(w.alice, w.a, "Front")
	if line.ProvisioningState != "error" || w.lineState(line.ID) != "error" {
		t.Fatalf("state %s", line.ProvisioningState)
	}
	w.reload.err = nil
	w.want(204, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/provision", w.a, "")
	if w.lineState(line.ID) != "active" {
		t.Errorf("state %s", w.lineState(line.ID))
	}
}

func TestDeleteRemovesEveryTrace(t *testing.T) {
	w := lineWorld(t)
	first, second := w.addLine(w.alice, w.a, "A"), w.addLine(w.alice, w.a, "B")
	id := w.value(`SELECT id::text FROM extensions WHERE tenant_id=$1`, w.a)
	w.outside(w.alice, w.a, id, true)
	w.want(204, w.alice, "DELETE", "/v1/sip-trunks/"+first.ID, w.a, "")
	if got := w.rows("echopbx-internal", "_0X."); strings.Contains(got, first.AuthUsername) || !strings.Contains(got, second.AuthUsername) {
		t.Errorf("outside pattern:\n%s", got)
	}
	// Removal still works after the flag is turned off again.
	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	w.want(204, w.alice, "DELETE", "/v1/sip-trunks/"+second.ID, w.a, "")
	if got := w.asterisk(`SELECT concat((SELECT count(*) FROM ps_endpoints WHERE id LIKE '8%'),(SELECT count(*) FROM ps_auths WHERE id LIKE '8%'),(SELECT count(*) FROM ps_aors WHERE id LIKE '8%'),(SELECT count(*) FROM extensions WHERE context LIKE '%-inbound' OR exten='_0X.'))`); got != "0000" {
		t.Errorf("left behind: %s", got)
	}
	if got := w.value(`SELECT count(*)::text FROM sip_trunks`); got != "0" {
		t.Errorf("rows left: %s", got)
	}
}

func TestFailedDeleteKeepsTheLine(t *testing.T) {
	w := lineWorld(t)
	line := w.addLine(w.alice, w.a, "Front")
	for _, table := range []string{"ps_endpoints", "extensions"} {
		if _, err := w.rt.Migrator.Exec(`REVOKE DELETE ON ` + table + ` FROM echopbx_app`); err != nil {
			t.Fatal(err)
		}
		w.want(502, w.alice, "DELETE", "/v1/sip-trunks/"+line.ID, w.a, "")
		if w.lineState(line.ID) != "error" {
			t.Errorf("%s: state %s", table, w.lineState(line.ID))
		}
		if _, err := w.rt.Migrator.Exec(`GRANT DELETE ON ` + table + ` TO echopbx_app`); err != nil {
			t.Fatal(err)
		}
	}
	w.want(204, w.alice, "DELETE", "/v1/sip-trunks/"+line.ID, w.a, "")
}

func TestFlagOffLineStaysPending(t *testing.T) {
	w := lineWorld(t)
	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	before := w.routes() + w.endpoints()
	line := w.addLine(w.alice, w.a, "Front")
	id := w.value(`SELECT id::text FROM extensions WHERE tenant_id=$1`, w.a)
	w.outside(w.alice, w.a, id, true)
	w.want(204, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"Front","inboundNumber":"2001"}`)
	if line.ProvisioningState != "pending" || w.lineState(line.ID) != "pending" || w.routes()+w.endpoints() != before || w.declared() != "echopbx-t002-internal" {
		t.Errorf("flag off touched Asterisk: %s\n%s\n%s", line.ProvisioningState, w.routes(), w.declared())
	}
	w.want(204, w.alice, "DELETE", "/v1/sip-trunks/"+line.ID, w.a, "")
}

// fakeLines records which accounts it was asked about.
type fakeLines struct{ asked [][]string }

func (f *fakeLines) Status(_ context.Context, usernames []string) map[string]linestatus.Status {
	f.asked = append(f.asked, usernames)
	out := map[string]linestatus.Status{}
	for _, username := range usernames {
		out[username] = linestatus.Status{Registration: "registered", Failures: []linestatus.Failure{}}
	}
	return out
}

func TestLineStatusStaysInItsTenant(t *testing.T) {
	w := lineWorld(t)
	a := w.addLine(w.alice, w.a, "Front")
	b := w.addLine(w.bob, w.b, "Back")
	status := func(who person, tenantID string) map[string]linestatus.Status {
		t.Helper()
		var out map[string]linestatus.Status
		if err := json.Unmarshal([]byte(w.want(200, who, "GET", "/v1/sip-trunks/status", tenantID, "")), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// Without AMI every line is unknown.
	if got := status(w.alice, w.a); len(got) != 1 || got[a.ID].Registration != "unknown" || got[a.ID].Failures == nil {
		t.Errorf("without a monitor: %+v", got)
	}
	monitor := &fakeLines{}
	w.srv.SetLineMonitor(monitor)
	// A carrier is not a line, so it is not asked about.
	w.addCarrier(w.alice, w.a, `{"name":"Carrier","provider":"generic","sipDomain":"sip.example.test","authType":"credentials","authUsername":"me","password":"0123456789abcdef"}`)
	for _, c := range []struct {
		who      person
		tenantID string
		line     extensions.SIPTrunk
	}{{w.alice, w.a, a}, {w.bob, w.b, b}} {
		monitor.asked = nil
		if got := status(c.who, c.tenantID); len(got) != 1 || got[c.line.ID].Registration != "registered" {
			t.Errorf("%s: %+v", c.line.Name, got)
		}
		if want := [][]string{{c.line.AuthUsername}}; !reflect.DeepEqual(monitor.asked, want) {
			t.Errorf("%s asked %v, want %v", c.line.Name, monitor.asked, want)
		}
	}
	monitor.asked = nil
	if resp := w.do(w.bob, "GET", "/v1/sip-trunks/status", w.a, ""); resp.Code < 400 {
		t.Errorf("another tenant: %d %s", resp.Code, resp.Body)
	}
	if len(monitor.asked) != 0 {
		t.Errorf("asked for a stranger: %v", monitor.asked)
	}
}

func TestLineStatusNeedsTrunksPermission(t *testing.T) {
	w := lineWorld(t)
	w.addLine(w.alice, w.a, "Front")
	monitor := &fakeLines{}
	w.srv.SetLineMonitor(monitor)
	w.customRole("pbx", "trunks.manage")
	w.customRole("hr", "users.manage", "extensions.manage", "dialplans.manage")
	w.want(403, w.person("hr@example.test", w.a, "hr"), "GET", "/v1/sip-trunks/status", w.a, "")
	w.want(401, person{}, "GET", "/v1/sip-trunks/status", w.a, "")
	if len(monitor.asked) != 0 {
		t.Errorf("asked without permission: %v", monitor.asked)
	}
	w.want(200, w.person("pbx@example.test", w.a, "pbx"), "GET", "/v1/sip-trunks/status", w.a, "")
}
