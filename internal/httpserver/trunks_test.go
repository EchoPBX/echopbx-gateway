package httpserver

import (
	"strings"
	"testing"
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
		VALUES($1,$2,'gxw4108','','credentials',$3,$4,$5,'active') RETURNING id::text`, tenantID, name, user, sealed, number)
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
		if !strings.Contains(got, "@"+c.mine+",60,i") || !strings.Contains(got, c.caller) || strings.Contains(got, c.theirs) || strings.Contains(got, c.otherCaller) {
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
