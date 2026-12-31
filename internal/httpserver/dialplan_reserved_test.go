package httpserver

import (
	"strings"
	"testing"
)

func TestInboundContextIsReserved(t *testing.T) {
	w := newContextWorld(t)
	w.want(400, w.alice, "POST", "/v1/dialplan/contexts", w.a, `{"name":"echopbx-t001-inbound"}`)
	w.want(400, w.bob, "POST", "/v1/dialplan/contexts", w.b, `{"name":"echopbx-t002-inbound"}`)
	w.want(400, w.alice, "PUT", "/v1/dialplan/echopbx-t001-inbound/100", w.a, `{"steps":[{"kind":"hangup"}]}`)
	w.want(400, w.bob, "PUT", "/v1/dialplan/echopbx-t002-inbound/100", w.b, `{"steps":[{"kind":"hangup"}]}`)
	w.want(400, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, `{"steps":[{"kind":"goto","context":"echopbx-t001-inbound","extension":"100","priority":"1"}]}`)
	w.want(400, w.bob, "PUT", "/v1/dialplan/echopbx-t002-internal/9", w.b, `{"steps":[{"kind":"goto","context":"echopbx-t002-inbound","extension":"100","priority":"1"}]}`)
}

func TestOutboundPatternIsReserved(t *testing.T) {
	w := newContextWorld(t)
	for _, ext := range []string{"_0X.", "_X.", "_."} {
		body := w.want(409, w.alice, "PUT", "/v1/dialplan/echopbx-internal/"+ext, w.a, `{"steps":[{"kind":"hangup"}]}`)
		if !strings.Contains(body, "reserved: EchoPBX generates outside calls and calls between tenants") {
			t.Fatalf("PUT %s: %s", ext, body)
		}
		w.want(409, w.alice, "DELETE", "/v1/dialplan/echopbx-internal/"+ext, w.a, "")
	}
	w.want(409, w.bob, "PUT", "/v1/dialplan/echopbx-t002-internal/_0X.", w.b, `{"steps":[{"kind":"hangup"}]}`)
	w.want(409, w.bob, "DELETE", "/v1/dialplan/echopbx-t002-internal/_0X.", w.b, "")
	w.want(409, w.alice, "PUT", "/v1/dialplan/echopbx-internal/_*X.", w.a, `{"steps":[{"kind":"hangup"}]}`)
	w.want(409, w.alice, "DELETE", "/v1/dialplan/echopbx-internal/_*X.", w.a, "")
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/_9X.", w.a, `{"steps":[{"kind":"hangup"}]}`)
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/0112", w.a, `{"steps":[{"kind":"hangup"}]}`)
}

func TestGeneratedRowsAreNotListed(t *testing.T) {
	w := newContextWorld(t)
	if _, err := w.rt.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) VALUES
		('echopbx-internal','_0X.',1,'Set','ECHOPBX_N=${FILTER(0-9,${EXTEN:1})}'),
		('echopbx-internal','_0X.',2,'Hangup',''),
		('echopbx-internal','_9X.',1,'Hangup','')`); err != nil {
		t.Fatal(err)
	}
	body := w.want(200, w.alice, "GET", "/v1/dialplan", w.a, "")
	if strings.Contains(body, "_0X.") || !strings.Contains(body, "_9X.") {
		t.Fatalf("tenant 1 graph: %s", body)
	}
	w.want(409, w.alice, "GET", "/v1/dialplan/echopbx-internal/_0X.", w.a, "")
}

func TestLinkRowsAreNotListed(t *testing.T) {
	w := newContextWorld(t)
	if _, err := w.rt.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) VALUES
		('echopbx-internal','*2*101',1,'Hangup',''),
		('echopbx-internal','_9X.',1,'Hangup','')`); err != nil {
		t.Fatal(err)
	}
	body := w.want(200, w.alice, "GET", "/v1/dialplan", w.a, "")
	if strings.Contains(body, "*2*101") || !strings.Contains(body, "_9X.") {
		t.Fatalf("tenant 1 graph: %s", body)
	}
}

// A literal *12*101 is how EchoPBX names a call to another tenant, so no tenant
// may save, read or remove a route under such a number, however it is spelled.
func TestLinkNumbersCannotBeRoutes(t *testing.T) {
	w := newContextWorld(t)
	for _, path := range []string{"echopbx-internal/*2*101", "echopbx-internal/%2A2%2A101"} {
		w.want(400, w.alice, "PUT", "/v1/dialplan/"+path, w.a, `{"steps":[{"kind":"hangup"}]}`)
		w.want(400, w.alice, "GET", "/v1/dialplan/"+path, w.a, "")
		w.want(400, w.alice, "DELETE", "/v1/dialplan/"+path, w.a, "")
	}
	w.want(400, w.bob, "PUT", "/v1/dialplan/echopbx-t002-internal/*1*101", w.b, `{"steps":[{"kind":"hangup"}]}`)
}

// With tenant contexts off, a tenant after the first still has an internal
// context of its own, and its reserved patterns are refused there too.
func TestReservedPatternsRefusedWithTenantContextsOff(t *testing.T) {
	w := newContextWorld(t)
	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	for _, ext := range []string{"_*X.", "_0X.", "_X."} {
		w.want(409, w.bob, "PUT", "/v1/dialplan/echopbx-t002-internal/"+ext, w.b, `{"steps":[{"kind":"hangup"}]}`)
	}
	if w.routes() != "" {
		t.Errorf("a reserved pattern was saved:\n%s", w.routes())
	}
}
