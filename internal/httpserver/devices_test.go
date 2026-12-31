package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type sipAccount struct{ Server, Username, Password, Transport string }

func deviceWorld(t *testing.T) *contextWorld {
	t.Helper()
	w := newContextWorld(t)
	w.srv.cfg.AsteriskRealtime.SIPTransport = "transport-udp"
	w.srv.cfg.AsteriskRealtime.SIPAddress = "pbx.example.test:5060"
	return w
}

func (w *contextWorld) account(who person, tenantID, id string) sipAccount {
	w.t.Helper()
	resp := w.do(who, "POST", "/v1/extensions/"+id+"/sip-account", tenantID, "")
	if resp.Code != http.StatusOK {
		w.t.Fatalf("sip-account: %d %s", resp.Code, resp.Body)
	}
	if got := resp.Header().Get("Cache-Control"); got != "no-store, private" {
		w.t.Errorf("Cache-Control %q", got)
	}
	var out sipAccount
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *contextWorld) devices(who person, tenantID, id, body string) string {
	w.t.Helper()
	return w.want(200, who, "PATCH", "/v1/extensions/"+id, tenantID, body)
}

func (w *contextWorld) endpoints() string {
	w.t.Helper()
	return w.asterisk(`SELECT coalesce(string_agg(id, ',' ORDER BY id),'') FROM ps_endpoints`)
}

func (w *contextWorld) password(endpoint string) string {
	w.t.Helper()
	return w.asterisk(`SELECT coalesce((SELECT password FROM ps_auths WHERE id='` + endpoint + `'),'')`)
}

func TestANewExtensionHasOnlyTheSoftphone(t *testing.T) {
	w := deviceWorld(t)
	id, _ := w.create(w.alice, w.a, "2001")
	body := w.want(200, w.alice, "GET", "/v1/extensions", w.a, "")
	if !strings.Contains(body, `"softphoneEnabled":true`) || !strings.Contains(body, `"externalSipEnabled":false`) {
		t.Errorf("listing: %s", body)
	}
	if got := w.endpoints(); got != "echopbx_2001" {
		t.Errorf("endpoints: %s", got)
	}
	w.want(409, w.alice, "POST", "/v1/extensions/"+id+"/sip-account", w.a, "")
}

func TestExternalAccountInBothTenants(t *testing.T) {
	w := deviceWorld(t)
	a, _ := w.create(w.alice, w.a, "2001")
	b, _ := w.create(w.bob, w.b, "2001")
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"dial","endpointId":"echopbx_2001","timeout":20}]}`)
	body := w.devices(w.alice, w.a, a, `{"externalSipEnabled":true}`)
	if !strings.Contains(body, `"externalSipEnabled":true`) || strings.Contains(strings.ToLower(body), "password") {
		t.Errorf("patch: %s", body)
	}
	w.devices(w.bob, w.b, b, `{"externalSipEnabled":true}`)

	got := w.asterisk(`SELECT string_agg(concat_ws(' ',id,context,transport,webrtc,allow,direct_media,rtp_symmetric,force_rport,rewrite_contact,aors,auth), E'\n' ORDER BY id) FROM ps_endpoints WHERE id LIKE '%\_sip'`)
	want := "echopbx_2001_sip echopbx-internal transport-udp no alaw,ulaw no yes yes yes echopbx_2001_sip echopbx_2001_sip\n" +
		"echopbx_t002_2001_sip echopbx-t002-internal transport-udp no alaw,ulaw no yes yes yes echopbx_t002_2001_sip echopbx_t002_2001_sip"
	if got != want {
		t.Errorf("external endpoints:\n%s", got)
	}
	for _, line := range []string{
		"echopbx-internal 2001 Dial PJSIP/echopbx_2001&PJSIP/echopbx_2001_sip",
		"echopbx-internal 9 Dial PJSIP/echopbx_2001&PJSIP/echopbx_2001_sip,20",
		"echopbx-t002-internal 2001 Dial PJSIP/echopbx_t002_2001&PJSIP/echopbx_t002_2001_sip",
	} {
		if !strings.Contains(w.routes(), line) {
			t.Errorf("missing %q in:\n%s", line, w.routes())
		}
	}

	// The account works and is never the softphone's.
	soft := w.password("echopbx_2001")
	first := w.account(w.alice, w.a, a)
	if first.Server != "pbx.example.test:5060" || first.Username != "echopbx_2001_sip" || first.Transport != "udp" || len(first.Password) < 20 {
		t.Errorf("account: %s %s %s", first.Server, first.Username, first.Transport)
	}
	if w.password("echopbx_2001_sip") != first.Password || first.Password == soft || w.password("echopbx_2001") != soft {
		t.Error("passwords are not separate, or Asterisk does not have the new one")
	}
	if second := w.account(w.alice, w.a, a); second.Password == first.Password || w.password("echopbx_2001_sip") != second.Password {
		t.Error("a new password must replace the old one")
	}
	if got := w.value(`SELECT count(*)::text FROM extensions WHERE position(convert_to($1,'UTF8') IN sip_password_external_ciphertext) > 0`, w.password("echopbx_2001_sip")); got != "0" {
		t.Error("the password is stored in clear")
	}

	w.want(204, w.alice, "DELETE", "/v1/extensions/"+a, w.a, "")
	if got := w.endpoints(); got != "echopbx_t002_2001,echopbx_t002_2001_sip" {
		t.Errorf("after delete: %s", got)
	}
	if strings.Contains(w.routes(), "echopbx_2001") {
		t.Errorf("routes ring a removed endpoint:\n%s", w.routes())
	}
}

func TestTogglingDevicesKeepsRoutesEditable(t *testing.T) {
	w := deviceWorld(t)
	id, _ := w.create(w.alice, w.a, "2001")
	save := `{"steps":[{"kind":"dial","endpointId":"echopbx_2001"},{"kind":"hangup"}]}`
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, save)
	for _, c := range []struct{ body, endpoints, route string }{
		{`{"externalSipEnabled":true}`, "echopbx_2001,echopbx_2001_sip", "Dial PJSIP/echopbx_2001&PJSIP/echopbx_2001_sip"},
		{`{"softphoneEnabled":false}`, "echopbx_2001_sip", "Dial PJSIP/echopbx_2001_sip"},
		{`{"externalSipEnabled":false}`, "", "NoOp echopbx-off,echopbx_2001"},
		{`{"softphoneEnabled":true}`, "echopbx_2001", "Dial PJSIP/echopbx_2001"},
	} {
		w.devices(w.alice, w.a, id, c.body)
		if got := w.endpoints(); got != c.endpoints {
			t.Errorf("%s: endpoints %s", c.body, got)
		}
		for _, number := range []string{"9", "2001"} {
			got := w.asterisk(`SELECT coalesce((SELECT app || ' ' || appdata FROM extensions WHERE context='echopbx-internal' AND exten='` + number + `' AND priority=1),'')`)
			if strings.TrimSuffix(got, ",30") != c.route {
				t.Errorf("%s: %s rings %q", c.body, number, got)
			}
		}
		// Forget the stored route: what Asterisk holds must import again.
		w.exec(`DELETE FROM dialplan_routes WHERE context='echopbx-internal' AND extension='9'`)
		graph := w.want(200, w.alice, "GET", "/v1/dialplan", w.a, "")
		if strings.Contains(graph, `"readOnly":true`) || !strings.Contains(graph, `"extension":"9"`) {
			t.Errorf("%s: graph %s", c.body, graph)
		}
		w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, save)
	}
}

func TestSoftphoneOffRefusesTheSoftphone(t *testing.T) {
	w := deviceWorld(t)
	id, _ := w.create(w.alice, w.a, "2001")
	w.want(204, w.alice, "PUT", "/v1/users/"+w.alice.id+"/extensions/"+id, w.a, "")
	w.want(200, w.alice, "GET", "/v1/me/extensions/"+id+"/softphone", w.a, "")
	w.devices(w.alice, w.a, id, `{"softphoneEnabled":false}`)
	w.want(404, w.alice, "GET", "/v1/me/extensions/"+id+"/softphone", w.a, "")
	req := websocketRequest(w.alice, w.a)
	resp := serve(w.srv, req)
	if resp.Code != http.StatusForbidden {
		t.Errorf("proxy: %d %s", resp.Code, resp.Body)
	}
	// Still listed, so the console can offer the external account.
	if body := w.want(200, w.alice, "GET", "/v1/me/extensions", w.a, ""); !strings.Contains(body, `"softphoneEnabled":false`) {
		t.Errorf("mine: %s", body)
	}
}

func TestOnlyAdminsAndAssignedUsersReachASIPAccount(t *testing.T) {
	w := deviceWorld(t)
	a, _ := w.create(w.alice, w.a, "2001")
	other, _ := w.create(w.alice, w.a, "2002")
	w.devices(w.alice, w.a, a, `{"externalSipEnabled":true}`)
	w.devices(w.alice, w.a, other, `{"externalSipEnabled":true}`)
	agent := w.person("agent@example.test", w.a, "agent")
	w.want(403, agent, "POST", "/v1/extensions/"+a+"/sip-account", w.a, "")
	w.want(204, w.alice, "PUT", "/v1/users/"+agent.id+"/extensions/"+a, w.a, "")
	if got := w.account(agent, w.a, a).Username; got != "echopbx_2001_sip" {
		t.Errorf("username %s", got)
	}
	before := w.password("echopbx_2002_sip")
	w.want(403, agent, "POST", "/v1/extensions/"+other+"/sip-account", w.a, "")
	w.want(403, agent, "PATCH", "/v1/extensions/"+a, w.a, `{"softphoneEnabled":false}`)
	// Another tenant's admin, in either tenant.
	w.want(403, w.bob, "POST", "/v1/extensions/"+a+"/sip-account", w.a, "")
	w.want(404, w.bob, "POST", "/v1/extensions/"+a+"/sip-account", w.b, "")
	w.want(404, w.bob, "PATCH", "/v1/extensions/"+a, w.b, `{"externalSipEnabled":false}`)
	if w.password("echopbx_2002_sip") != before {
		t.Error("a refused request changed a password")
	}
}

func TestAFailedDeviceChangeIsReportedAndRetried(t *testing.T) {
	w := deviceWorld(t)
	id, _ := w.create(w.alice, w.a, "2001")
	w.devices(w.alice, w.a, id, `{"externalSipEnabled":true}`)
	old := w.account(w.alice, w.a, id).Password
	if _, err := w.rt.Migrator.Exec(`REVOKE INSERT, UPDATE, DELETE ON ps_auths FROM echopbx_app`); err != nil {
		t.Fatal(err)
	}
	if resp := w.do(w.alice, "POST", "/v1/extensions/"+id+"/sip-account", w.a, ""); resp.Code != 502 || strings.Contains(resp.Body.String(), old) {
		t.Errorf("sip-account: %d %s", resp.Code, resp.Body)
	}
	w.want(502, w.alice, "PATCH", "/v1/extensions/"+id, w.a, `{"externalSipEnabled":false}`)
	if w.state(id) != "error" {
		t.Errorf("state %s", w.state(id))
	}
	if _, err := w.rt.Migrator.Exec(`GRANT INSERT, UPDATE, DELETE ON ps_auths TO echopbx_app`); err != nil {
		t.Fatal(err)
	}
	w.devices(w.alice, w.a, id, `{"externalSipEnabled":false}`)
	if w.endpoints() != "echopbx_2001" || w.password("echopbx_2001_sip") != "" || w.state(id) != "active" {
		t.Errorf("after retry: %s %s", w.endpoints(), w.state(id))
	}
}

func websocketRequest(who person, tenantID string) *http.Request {
	req := httptest.NewRequest("GET", "/v1/softphone/ws?tenant="+tenantID, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", testOrigin)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Protocol", "sip")
	req.AddCookie(&http.Cookie{Name: "echopbx_session", Value: who.session})
	return req
}

func serve(srv *Server, req *http.Request) *httptest.ResponseRecorder {
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	return resp
}

// Not every installation keeps registrations in Realtime.
func TestDevicesAndRevocationWorkWithoutAContactsTable(t *testing.T) {
	w := deviceWorld(t)
	id, _ := w.create(w.alice, w.a, "2001")
	w.want(204, w.alice, "PUT", "/v1/users/"+w.alice.id+"/extensions/"+id, w.a, "")
	w.devices(w.alice, w.a, id, `{"externalSipEnabled":true}`)
	if _, err := w.rt.Migrator.Exec(`DROP TABLE ps_contacts`); err != nil {
		t.Fatal(err)
	}
	w.want(204, w.alice, "DELETE", "/v1/users/"+w.alice.id+"/extensions/"+id, w.a, "")
	w.devices(w.alice, w.a, id, `{"externalSipEnabled":false}`)
	if got := w.endpoints(); got != "echopbx_2001" {
		t.Errorf("endpoints: %s", got)
	}
}
