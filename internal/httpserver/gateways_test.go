package httpserver

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
)

func (w *contextWorld) addGateway(who person, tenantID, name string) extensions.Gateway {
	w.t.Helper()
	var out extensions.Gateway
	body := w.want(201, who, "POST", "/v1/gateways", tenantID, `{"name":"`+name+`"}`)
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *contextWorld) addPort(tenantID, name, gatewayID string, port, status int) extensions.SIPTrunk {
	w.t.Helper()
	body := w.want(status, w.alice, "POST", "/v1/sip-trunks", tenantID,
		fmt.Sprintf(`{"name":%q,"provider":"pstn","inboundNumber":"2001","gatewayId":%q,"port":%d}`, name, gatewayID, port))
	var out extensions.SIPTrunk
	if status == 201 {
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			w.t.Fatal(err)
		}
	}
	return out
}

func (w *contextWorld) gateways(who person, tenantID string) []extensions.Gateway {
	w.t.Helper()
	var out []extensions.Gateway
	if err := json.Unmarshal([]byte(w.want(200, who, "GET", "/v1/gateways", tenantID, "")), &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func TestALineSitsOnOnePortOfItsGateway(t *testing.T) {
	w := lineWorld(t)
	g := w.addGateway(w.alice, w.a, "Office")
	line := w.addPort(w.a, "Front", g.ID, 3, 201)
	if line.GatewayID != g.ID || line.Port != 3 {
		t.Fatalf("line: %+v", line)
	}
	w.addPort(w.a, "Back", g.ID, 3, 409) // the port is taken
	w.addPort(w.a, "Back", g.ID, 9, 400) // this gateway has 8 ports
	w.addPort(w.a, "Back", g.ID, 0, 400)
	w.want(204, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"Front","inboundNumber":"2001","port":5}`)
	w.want(204, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"Main","inboundNumber":"2001"}`)
	var listed []extensions.SIPTrunk
	if err := json.Unmarshal([]byte(w.want(200, w.alice, "GET", "/v1/sip-trunks", w.a, "")), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Port != 5 || listed[0].GatewayID != g.ID || listed[0].Name != "Main" {
		t.Fatalf("listed: %+v", listed)
	}
}

func TestALineWithoutAPortGetsTheFirstFreeOne(t *testing.T) {
	w := lineWorld(t)
	first := w.addLine(w.alice, w.a, "One")
	second := w.addLine(w.alice, w.a, "Two")
	all := w.gateways(w.alice, w.a)
	if len(all) != 1 || all[0].Name != "PSTN gateway" || all[0].Model != "other" || all[0].Ports != 8 || first.Port != 1 || second.Port != 2 || second.GatewayID != all[0].ID {
		t.Fatalf("gateways %+v lines %+v %+v", all, first, second)
	}
}

func TestGatewaysBelongToOneTenant(t *testing.T) {
	w := lineWorld(t)
	g := w.addGateway(w.alice, w.a, "Office")
	if got := w.gateways(w.bob, w.b); len(got) != 0 {
		t.Fatalf("another tenant sees %+v", got)
	}
	w.want(404, w.bob, "PUT", "/v1/gateways/"+g.ID, w.b, `{"name":"Mine"}`)
	w.want(404, w.bob, "DELETE", "/v1/gateways/"+g.ID, w.b, "")
	w.want(400, w.bob, "POST", "/v1/sip-trunks", w.b, `{"name":"X","provider":"pstn","inboundNumber":"2001","gatewayId":"`+g.ID+`","port":1}`)
}

func TestAGatewayIsDeletedOnlyWhenEmpty(t *testing.T) {
	w := lineWorld(t)
	g := w.addGateway(w.alice, w.a, "Office")
	w.want(409, w.alice, "POST", "/v1/gateways", w.a, `{"name":"Office"}`)
	w.want(400, w.alice, "POST", "/v1/gateways", w.a, `{"name":"  "}`)
	w.want(204, w.alice, "PUT", "/v1/gateways/"+g.ID, w.a, `{"name":"Warehouse"}`)
	line := w.addPort(w.a, "Front", g.ID, 1, 201)
	w.want(409, w.alice, "DELETE", "/v1/gateways/"+g.ID, w.a, "")
	w.want(204, w.alice, "DELETE", "/v1/sip-trunks/"+line.ID, w.a, "")
	w.want(204, w.alice, "DELETE", "/v1/gateways/"+g.ID, w.a, "")
}

func TestAGatewayHasAsManyPortsAsItSays(t *testing.T) {
	w := lineWorld(t)
	var big extensions.Gateway
	body := w.want(201, w.alice, "POST", "/v1/gateways", w.a, `{"name":"Rack","model":"other","ports":16}`)
	if err := json.Unmarshal([]byte(body), &big); err != nil || big.Ports != 16 || big.Model != "other" {
		t.Fatalf("gateway %s: %v", body, err)
	}
	line := w.addPort(w.a, "Front", big.ID, 12, 201)
	// Fewer ports than a line sits on would lose the line.
	w.want(409, w.alice, "PUT", "/v1/gateways/"+big.ID, w.a, `{"name":"Rack","ports":8}`)
	w.want(204, w.alice, "PUT", "/v1/gateways/"+big.ID, w.a, `{"name":"Rack","ports":12}`)
	w.want(400, w.alice, "PUT", "/v1/sip-trunks/"+line.ID, w.a, `{"name":"Front","inboundNumber":"2001","port":13}`)
	for _, bad := range []string{`{"name":"X","ports":0}`, `{"name":"X","ports":33}`, `{"name":"X","model":"cisco"}`, `{"name":"X","model":"gxw4108","ports":4}`} {
		w.want(400, w.alice, "POST", "/v1/gateways", w.a, bad)
	}
	if preset := w.gateways(w.alice, w.a); len(preset) != 1 {
		t.Fatalf("refused gateways were stored: %+v", preset)
	}
}
