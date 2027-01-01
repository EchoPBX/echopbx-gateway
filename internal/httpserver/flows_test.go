package httpserver

import (
	"encoding/json"
	"strings"
	"testing"
)

const ringGraph = `{"nodes":[{"id":"start","type":"start","x":0,"y":0},{"id":"r","type":"ring","x":0,"y":1,"extensions":["2001"],"seconds":20}],"edges":[{"from":"start","out":"next","to":"r"}]}`

func flowBody(name, number, graph string) string {
	return `{"name":"` + name + `","number":"` + number + `","graph":` + graph + `}`
}

func (w *contextWorld) addFlow(tenantID, name, number, graph string) flowView {
	w.t.Helper()
	var out flowView
	body := w.want(201, w.alice, "POST", "/v1/call-flows", tenantID, flowBody(name, number, graph))
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func TestAFlowIsPublishedBehindItsNumber(t *testing.T) {
	w := lineWorld(t)
	flow := w.addFlow(w.a, "Sales", "600", ringGraph)
	if !flow.Live {
		t.Fatalf("not live: %+v", flow)
	}
	if got := w.rows("echopbx-internal", "600"); got != "Goto echopbx-t001-flows,f1,1" {
		t.Errorf("phone entry: %q", got)
	}
	if got := w.rows("echopbx-t001-flows", "f1n1"); !strings.Contains(got, "Dial PJSIP/echopbx_2001,20,i") {
		t.Errorf("flow rows: %q", got)
	}
	// The jump is EchoPBX's own, so the advanced dialplan does not list it.
	if graph := w.want(200, w.alice, "GET", "/v1/dialplan", w.a, ""); strings.Contains(graph, `"extension":"600"`) {
		t.Error("the flow's number shows as a dialplan route")
	}
}

func TestAnOutsideLineCanRingAFlow(t *testing.T) {
	w := lineWorld(t)
	w.addFlow(w.a, "Sales", "600", ringGraph)
	w.want(201, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Main","provider":"pstn","inboundNumber":"600"}`)
	user := w.value(`SELECT auth_username FROM sip_trunks WHERE name='Main'`)
	if got := w.rows("echopbx-t001-inbound", user); got != "Set GROUP(echopbx-line)="+user+"\nGoto echopbx-t001-flows,f1,1\nHangup" {
		t.Errorf("inbound rows: %q", got)
	}
	// Deleting the flow would leave the line ringing nothing.
	id := w.value(`SELECT id::text FROM call_flows`)
	w.want(409, w.alice, "DELETE", "/v1/call-flows/"+id, w.a, "")
	// A new number takes its lines with it.
	w.want(200, w.alice, "PUT", "/v1/call-flows/"+id, w.a, flowBody("Sales", "601", ringGraph))
	if got := w.value(`SELECT inbound_number FROM sip_trunks WHERE name='Main'`); got != "601" {
		t.Errorf("the line rings %q", got)
	}
	if got := w.rows("echopbx-t001-inbound", user); !strings.Contains(got, "Goto echopbx-t001-flows,") {
		t.Errorf("inbound rows after the renumber: %q", got)
	}
}

func TestALineCanWaitForItsDestination(t *testing.T) {
	w := lineWorld(t)
	w.want(201, w.alice, "POST", "/v1/sip-trunks", w.a, `{"name":"Main","provider":"pstn","inboundNumber":""}`)
	user := w.value(`SELECT auth_username FROM sip_trunks WHERE name='Main'`)
	if got := w.rows("echopbx-t001-inbound", user); strings.Contains(got, "Dial") || strings.Contains(got, "Goto") {
		t.Errorf("a line with no destination rings something: %q", got)
	}
	id := w.value(`SELECT id::text FROM sip_trunks WHERE name='Main'`)
	w.addFlow(w.a, "Sales", "600", ringGraph)
	w.want(204, w.alice, "PUT", "/v1/sip-trunks/"+id, w.a, `{"name":"Main","inboundNumber":"600"}`)
	w.want(204, w.alice, "PUT", "/v1/sip-trunks/"+id, w.a, `{"name":"Main","inboundNumber":""}`)
	if got := w.rows("echopbx-t001-inbound", user); strings.Contains(got, "Goto") {
		t.Errorf("still goes to the flow: %q", got)
	}
}

func TestAFlowNumberIsNobodyElses(t *testing.T) {
	w := lineWorld(t)
	if got := w.want(409, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Clash", "2001", ringGraph)); !strings.Contains(got, "2001 is an extension") {
		t.Errorf("does not say what has the number: %q", got)
	}
	w.addFlow(w.a, "Sales", "600", ringGraph)
	w.want(409, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Other", "600", ringGraph))
	w.want(409, w.alice, "POST", "/v1/extensions", w.a, `{"number":"600","name":"Desk"}`)
	w.want(409, w.alice, "PUT", "/v1/dialplan/echopbx-internal/600", w.a, `{"name":"x","steps":[{"kind":"hangup"}]}`)
	w.want(400, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Ghost", "602", strings.Replace(ringGraph, `"2001"`, `"7777"`, 1)))
}

func TestFlowsStayInTheirTenant(t *testing.T) {
	w := lineWorld(t)
	w.addFlow(w.a, "Sales", "600", ringGraph)
	id := w.value(`SELECT id::text FROM call_flows`)
	if got := w.want(200, w.bob, "GET", "/v1/call-flows", w.b, ""); strings.TrimSpace(got) != "[]" {
		t.Errorf("another tenant sees %s", got)
	}
	w.want(404, w.bob, "PUT", "/v1/call-flows/"+id, w.b, flowBody("Mine", "600", ringGraph))
	w.want(404, w.bob, "DELETE", "/v1/call-flows/"+id, w.b, "")
}

func TestDeletingAFlowRemovesEveryRow(t *testing.T) {
	w := lineWorld(t)
	w.addFlow(w.a, "Sales", "600", ringGraph)
	w.want(204, w.alice, "DELETE", "/v1/call-flows/"+w.value(`SELECT id::text FROM call_flows`), w.a, "")
	if w.rows("echopbx-internal", "600") != "" || w.rows("echopbx-t001-flows", "f1n1") != "" {
		t.Error("rows are left in Asterisk")
	}
}

func TestAFlowFollowsDeviceChanges(t *testing.T) {
	w := lineWorld(t)
	w.addFlow(w.a, "Sales", "600", ringGraph)
	extension := w.value(`SELECT id::text FROM extensions WHERE extension='2001' AND tenant_id=$1`, w.a)
	w.want(200, w.alice, "PATCH", "/v1/extensions/"+extension, w.a, `{"softphoneEnabled":false}`)
	if got := w.rows("echopbx-t001-flows", "f1n1"); strings.Contains(got, "Dial") {
		t.Errorf("still rings a device that is off: %q", got)
	}
}
