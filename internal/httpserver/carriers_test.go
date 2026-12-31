package httpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
)

const twilio = `{"name":"Twilio dev","provider":"twilio","sipDomain":"demo.sip.example.test","authType":"ip_acl"}`

func (w *contextWorld) addCarrier(who person, tenantID, body string) extensions.SIPTrunk {
	w.t.Helper()
	var out extensions.SIPTrunk
	if err := json.Unmarshal([]byte(w.want(201, who, "POST", "/v1/sip-trunks", tenantID, body)), &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func callGraph(line string) string {
	return `{"nodes":[{"id":"start","type":"start"},{"id":"a","type":"ask","sound":"custom/ask-last-four","invalidSound":"custom/invalid-digits","digits":4,"tries":3,"seconds":8},` +
		`{"id":"c","type":"call","line":"` + line + `","number":"8000","callerId":"+34600000{digits}","seconds":60}],` +
		`"edges":[{"from":"start","out":"next","to":"a"},{"from":"a","out":"ok","to":"c"}]}`
}

func TestACarrierLineReachesAsterisk(t *testing.T) {
	w := lineWorld(t)
	trunk := w.addCarrier(w.alice, w.a, twilio)
	id := dialplan.CarrierEndpoint(trunk.ID)
	if trunk.ProvisioningState != "active" {
		t.Errorf("state %q", trunk.ProvisioningState)
	}
	got := w.asterisk(`SELECT concat_ws(' ', a.contact, e.from_domain, e.identify_by, e.context, coalesce(e.outbound_auth,'-'), coalesce(e.auth,'-')) FROM ps_endpoints e JOIN ps_aors a ON a.id=e.id WHERE e.id='` + id + `'`)
	if got != "sip:demo.sip.example.test demo.sip.example.test ip echopbx-carrier-rejected - -" {
		t.Errorf("endpoint: %q", got)
	}
}

func TestACarrierWithAPasswordSignsIn(t *testing.T) {
	w := lineWorld(t)
	trunk := w.addCarrier(w.alice, w.a, `{"name":"Voip","provider":"generic","sipDomain":"sip.example.test","authType":"credentials","authUsername":"me","password":"0123456789abcdef"}`)
	id := dialplan.CarrierEndpoint(trunk.ID)
	const query = `SELECT concat_ws(' ', e.outbound_auth, a.username, a.password) FROM ps_endpoints e JOIN ps_auths a ON a.id=e.outbound_auth WHERE e.id=`
	if got := w.asterisk(query + `'` + id + `'`); got != id+" me 0123456789abcdef" {
		t.Errorf("auth: %q", got)
	}
	// Changing something else keeps the password.
	w.want(204, w.alice, "PUT", "/v1/sip-trunks/"+trunk.ID, w.a, `{"name":"Voip 2","provider":"generic","sipDomain":"sip2.example.test","authType":"credentials","authUsername":"me"}`)
	if got := w.asterisk(query + `'` + id + `'`); got != id+" me 0123456789abcdef" {
		t.Errorf("auth after update: %q", got)
	}
}

func TestAFlowCallsOutOnTheTenantsLine(t *testing.T) {
	w := lineWorld(t)
	trunk := w.addCarrier(w.alice, w.a, twilio)
	w.addFlow(w.a, "Menu", "600", callGraph(trunk.ID))
	const callBlock = "f1n2"
	if got := w.rows("echopbx-t001-flows", callBlock); strings.Contains(got, "CHANNEL(endpoint)") {
		t.Errorf("nobody may dial outside yet: %q", got)
	}
	extension := w.value(`SELECT id::text FROM extensions WHERE extension='2001' AND tenant_id=$1`, w.a)
	w.outside(w.alice, w.a, extension, true)
	got := w.rows("echopbx-t001-flows", callBlock)
	if !strings.Contains(got, `"${CHANNEL(endpoint)}" = "echopbx_2001"`) || !strings.Contains(got, "Dial PJSIP/8000@"+dialplan.CarrierEndpoint(trunk.ID)+",60,i") {
		t.Errorf("call block: %q", got)
	}
	// The line cannot go while a flow uses it.
	w.want(409, w.alice, "DELETE", "/v1/sip-trunks/"+trunk.ID, w.a, "")
	w.want(204, w.alice, "DELETE", "/v1/call-flows/"+w.value(`SELECT id::text FROM call_flows`), w.a, "")
	w.want(204, w.alice, "DELETE", "/v1/sip-trunks/"+trunk.ID, w.a, "")
	if got := w.asterisk(`SELECT count(*)::text FROM ps_endpoints WHERE id LIKE 'echopbx\_c%'`); got != "0" {
		t.Errorf("%s endpoints left", got)
	}
}

func TestOutsideCallersNeverReachAFlowThatDialsOut(t *testing.T) {
	w := lineWorld(t)
	trunk := w.addCarrier(w.alice, w.a, twilio)
	w.addFlow(w.a, "Menu", "600", callGraph(trunk.ID))
	w.want(400, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Door","provider":"pstn","inboundNumber":"600"}`)
	w.addFlow(w.a, "Sales", "601", ringGraph)
	w.want(201, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Door","provider":"pstn","inboundNumber":"601"}`)
	id := w.value(`SELECT id::text FROM call_flows WHERE number='601'`)
	w.want(409, w.alice, "PUT", "/v1/call-flows/"+id, w.a, flowBody("Sales", "601", callGraph(trunk.ID)))
}

func TestAFlowCannotUseAnotherTenantsLine(t *testing.T) {
	w := lineWorld(t)
	theirs := w.addCarrier(w.bob, w.b, twilio)
	w.want(400, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Menu", "600", callGraph(theirs.ID)))
}

func TestResyncPublishesCarriers(t *testing.T) {
	w := lineWorld(t)
	id := w.value(`INSERT INTO sip_trunks(tenant_id,name,provider,sip_domain,auth_type) VALUES($1,'Old','generic','old.example.test','ip_acl') RETURNING id::text`, w.a)
	if err := w.srv.resyncLinesOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.asterisk(`SELECT count(*)::text FROM ps_endpoints WHERE id='`+dialplan.CarrierEndpoint(id)+`'`) != "1" || w.lineState(id) != "active" {
		t.Error("the saved carrier was not published")
	}
}
