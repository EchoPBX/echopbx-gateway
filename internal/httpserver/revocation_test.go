package httpserver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// revocationWorld has an agent of tenant A assigned to 2001, which has both
// devices, a registration on each and an open softphone socket.
type revocationWorld struct {
	*contextWorld
	agent, admin     person
	extension, other string
	socket           *websocket.Conn
	gateway          *httptest.Server
}

func newRevocationWorld(t *testing.T) *revocationWorld {
	t.Helper()
	w := &revocationWorld{contextWorld: deviceWorld(t)}
	w.agent = w.person("agent@example.test", w.a, "agent")
	w.admin = w.person("root@example.test", "", "")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, w.admin.id)
	w.extension, _ = w.create(w.alice, w.a, "2001")
	w.other, _ = w.create(w.alice, w.a, "2002")
	w.devices(w.alice, w.a, w.extension, `{"externalSipEnabled":true}`)
	w.want(204, w.alice, "PUT", "/v1/users/"+w.agent.id+"/extensions/"+w.extension, w.a, "")
	if _, err := w.rt.Migrator.Exec(`INSERT INTO ps_contacts(id,endpoint) VALUES('a','echopbx_2001'),('b','echopbx_2001_sip'),('c','echopbx_2002')`); err != nil {
		t.Fatal(err)
	}
	w.srv.sipWebSocketDial = func(context.Context, string) (*websocket.Conn, error) {
		_, upstream := newPipeWebSocketPair(t)
		return upstream, nil
	}
	w.gateway = httptest.NewServer(w.srv.Router())
	t.Cleanup(w.gateway.Close)
	w.socket = w.open(w.agent)
	return w
}

func (w *revocationWorld) open(who person) *websocket.Conn {
	w.t.Helper()
	dialer := websocket.Dialer{Subprotocols: []string{"sip"}}
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(w.gateway.URL, "http")+"/v1/softphone/ws?tenant="+w.a,
		http.Header{"Origin": {testOrigin}, "Cookie": {"echopbx_session=" + who.session}})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func closed(conn *websocket.Conn, wait time.Duration) bool {
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	_, _, err := conn.ReadMessage()
	var timeout net.Error
	return err != nil && !(errors.As(err, &timeout) && timeout.Timeout())
}

// credentials is what Asterisk and EchoPBX hold for 2001.
func (w *revocationWorld) credentials() [4]string {
	w.t.Helper()
	return [4]string{
		w.password("echopbx_2001"), w.password("echopbx_2001_sip"),
		w.value(`SELECT encode(sip_password_ciphertext,'hex') FROM extensions WHERE id=$1`, w.extension),
		w.value(`SELECT encode(sip_password_external_ciphertext,'hex') FROM extensions WHERE id=$1`, w.extension),
	}
}

func (w *revocationWorld) contacts() string {
	w.t.Helper()
	return w.asterisk(`SELECT coalesce(string_agg(endpoint, ',' ORDER BY endpoint),'') FROM ps_contacts`)
}

func (w *revocationWorld) stored(column string) string {
	w.t.Helper()
	var sealed []byte
	if err := w.db.Migrator.QueryRow(`SELECT `+column+` FROM extensions WHERE id=$1`, w.extension).Scan(&sealed); err != nil {
		w.t.Fatal(err)
	}
	plain, err := w.srv.secretBox.Open(sealed)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(plain)
}

func (w *revocationWorld) assertRevoked(before [4]string) {
	w.t.Helper()
	after := w.credentials()
	for i := range after {
		if after[i] == "" || after[i] == before[i] {
			w.t.Errorf("credential %d was not replaced", i)
		}
	}
	if w.stored("sip_password_ciphertext") != after[0] || w.stored("sip_password_external_ciphertext") != after[1] {
		w.t.Error("EchoPBX and Asterisk hold different passwords")
	}
	if got := w.contacts(); got != "echopbx_2002" {
		w.t.Errorf("registrations left: %s", got)
	}
	if !closed(w.socket, 2*time.Second) {
		w.t.Error("the softphone socket is still open")
	}
	if w.state(w.extension) != "active" {
		w.t.Errorf("state %s", w.state(w.extension))
	}
}

type trigger struct {
	name    string
	prepare func(w *revocationWorld)
	do      func(w *revocationWorld) *httptest.ResponseRecorder
}

const deskRole = `{"name":"desk","permissions":["calls.register_extension","calls.make_call"]}`

var triggers = []trigger{
	{name: "unassign", do: func(w *revocationWorld) *httptest.ResponseRecorder {
		return w.do(w.alice, "DELETE", "/v1/users/"+w.agent.id+"/extensions/"+w.extension, w.a, "")
	}},
	{name: "member removal", do: func(w *revocationWorld) *httptest.ResponseRecorder {
		return w.do(w.alice, "DELETE", "/v1/users/"+w.agent.id, w.a, "")
	}},
	{name: "account deletion", do: func(w *revocationWorld) *httptest.ResponseRecorder {
		return w.do(w.admin, "DELETE", "/v1/platform/users/"+w.agent.id, "", "")
	}},
	{name: "role change", prepare: func(w *revocationWorld) {
		w.want(204, w.alice, "POST", "/v1/roles", w.a, `{"name":"nophone","permissions":["calls.history.view"]}`)
	}, do: func(w *revocationWorld) *httptest.ResponseRecorder {
		return w.do(w.alice, "PUT", "/v1/users/"+w.agent.id+"/role", w.a, `{"role":"nophone"}`)
	}},
	{name: "role edit", prepare: func(w *revocationWorld) {
		w.want(204, w.alice, "POST", "/v1/roles", w.a, deskRole)
		w.want(204, w.alice, "PUT", "/v1/users/"+w.agent.id+"/role", w.a, `{"role":"desk"}`)
	}, do: func(w *revocationWorld) *httptest.ResponseRecorder {
		return w.do(w.alice, "PUT", "/v1/roles/desk", w.a, `{"permissions":[]}`)
	}},
	{name: "platform admin demotion", prepare: func(w *revocationWorld) {
		w.want(204, w.alice, "POST", "/v1/roles", w.a, `{"name":"nophone","permissions":[]}`)
		w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, w.agent.id)
		w.exec(`UPDATE tenant_memberships SET role='nophone' WHERE user_id=$1`, w.agent.id)
	}, do: func(w *revocationWorld) *httptest.ResponseRecorder {
		return w.do(w.admin, "PUT", "/v1/platform/users/"+w.agent.id, "", `{"platformAdmin":false}`)
	}},
}

func TestLosingAccessCutsThePhones(t *testing.T) {
	for _, c := range triggers {
		t.Run(c.name, func(t *testing.T) {
			w := newRevocationWorld(t)
			if c.prepare != nil {
				c.prepare(w)
			}
			if closed(w.socket, 100*time.Millisecond) {
				t.Fatal("socket closed too early")
			}
			// gorilla connections cannot be read again after a timeout.
			w.socket = w.open(w.agent)
			other := w.password("echopbx_2002")
			before := w.credentials()
			if resp := c.do(w); resp.Code != 204 {
				t.Fatalf("%d %s", resp.Code, resp.Body)
			}
			w.assertRevoked(before)
			if w.password("echopbx_2002") != other {
				t.Error("an unrelated extension was rotated")
			}
		})
	}
}

func TestRevocationFailsClosedAndCanBeRetried(t *testing.T) {
	for _, c := range triggers {
		t.Run(c.name, func(t *testing.T) {
			w := newRevocationWorld(t)
			if c.prepare != nil {
				c.prepare(w)
			}
			access := func() string {
				return w.value(`SELECT concat_ws('|',
					(SELECT string_agg(role,',') FROM tenant_memberships WHERE user_id=$1),
					(SELECT count(*) FROM user_extensions WHERE user_id=$1),
					(SELECT platform_admin FROM users WHERE id=$1),
					(SELECT count(*) FROM role_permissions WHERE role_name='desk'))`, w.agent.id)
			}
			before, held := w.credentials(), access()
			if _, err := w.rt.Migrator.Exec(`REVOKE UPDATE ON ps_auths FROM echopbx_app`); err != nil {
				t.Fatal(err)
			}
			if resp := c.do(w); resp.Code != 502 {
				t.Fatalf("%d %s", resp.Code, resp.Body)
			}
			if got := access(); got != held {
				t.Errorf("access changed although Asterisk kept the password: %s, was %s", got, held)
			}
			if w.state(w.extension) != "error" {
				t.Errorf("state %s", w.state(w.extension))
			}
			if _, err := w.rt.Migrator.Exec(`GRANT UPDATE ON ps_auths TO echopbx_app`); err != nil {
				t.Fatal(err)
			}
			if resp := c.do(w); resp.Code != 204 {
				t.Fatalf("retry: %d %s", resp.Code, resp.Body)
			}
			w.assertRevoked(before)
		})
	}
}

func TestARefusedChangeRevokesNothing(t *testing.T) {
	w := newRevocationWorld(t)
	before := w.credentials()
	manager := w.person("manager@example.test", w.a, "agent")
	w.want(403, manager, "DELETE", "/v1/users/"+w.agent.id, w.a, "")
	w.want(403, manager, "DELETE", "/v1/users/"+w.agent.id+"/extensions/"+w.extension, w.a, "")
	w.want(204, w.alice, "PUT", "/v1/users/"+w.alice.id+"/extensions/"+w.extension, w.a, "")
	w.want(409, w.admin, "DELETE", "/v1/platform/users/"+w.alice.id, "", "")
	// A change that keeps phone access keeps the passwords.
	w.want(204, w.alice, "POST", "/v1/roles", w.a, deskRole)
	w.want(204, w.alice, "PUT", "/v1/users/"+w.agent.id+"/role", w.a, `{"role":"desk"}`)
	if w.credentials() != before || closed(w.socket, 200*time.Millisecond) {
		t.Error("something was revoked")
	}
}

func TestSwitchingTheSoftphoneOffClosesItsSockets(t *testing.T) {
	w := newRevocationWorld(t)
	w.devices(w.alice, w.a, w.extension, `{"softphoneEnabled":false}`)
	if !closed(w.socket, 2*time.Second) {
		t.Error("the softphone socket is still open")
	}
}
