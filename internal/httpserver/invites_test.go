package httpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func (w *tenantWorld) from(origin string, who person, method, target, tenantID, body string) *httptest.ResponseRecorder {
	w.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", origin)
	if who.session != "" {
		req.AddCookie(&http.Cookie{Name: "echopbx_session", Value: who.session})
	}
	if tenantID != "" {
		req.Header.Set(tenantHeader, tenantID)
	}
	resp := httptest.NewRecorder()
	w.srv.Router().ServeHTTP(resp, req)
	return resp
}

type createdInvite struct {
	ID, Email, Token string
	ExpiresAt        time.Time
}

type shownInvite struct {
	Email                      string
	Tenants                    []struct{ Name, Role string }
	AccountExists, LocalSignup bool
}

func (w *tenantWorld) invite(who person, tenantID, email, role string) createdInvite {
	w.t.Helper()
	out := decode[createdInvite](w.t, w.want(201, who, "POST", "/v1/invites", tenantID, `{"email":"`+email+`","role":"`+role+`"}`))
	if out.ID == "" || out.Token == "" || out.Email != email || time.Until(out.ExpiresAt) < 6*24*time.Hour {
		w.t.Fatalf("invite = %+v", out)
	}
	return out
}

// accept uses a fresh server each time unless the test is about rate limiting.
func (w *tenantWorld) accept(status int, who person, token, body string) *httptest.ResponseRecorder {
	w.t.Helper()
	clear(w.srv.loginAttempts)
	resp := w.do(who, "POST", "/v1/invite/"+token+"/accept", "", body)
	if resp.Code != status {
		w.t.Errorf("accept: status=%d want %d body=%s", resp.Code, status, resp.Body.String())
	}
	return resp
}

func TestTenantInvites(t *testing.T) {
	w := newTenantWorld(t)
	a := w.invite(w.alice, w.a, "new@example.test", "agent")
	w.invite(w.bob, w.b, "other@example.test", "agent")

	body := w.want(200, w.alice, "GET", "/v1/invites", w.a, "")
	list := decode[[]map[string]any](t, body)
	if len(list) != 1 || len(list[0]) != 4 || list[0]["id"] != a.ID || list[0]["email"] != "new@example.test" || list[0]["role"] != "agent" || list[0]["expiresAt"] == nil {
		t.Fatalf("invites = %s", body)
	}

	// An owner of A cannot invite into or see B.
	w.want(403, w.alice, "POST", "/v1/invites", w.b, `{"email":"x@example.test","role":"agent"}`)
	w.want(403, w.alice, "GET", "/v1/invites", w.b, "")
	w.want(400, w.alice, "POST", "/v1/invites", w.a, `{"email":"x@example.test","role":"agent","tenantId":"`+w.b+`"}`)
	w.want(404, w.bob, "DELETE", "/v1/invites/"+a.ID, w.b, "")

	w.want(400, w.alice, "POST", "/v1/invites", w.a, `{"email":"nope","role":"agent"}`)
	w.want(400, w.alice, "POST", "/v1/invites", w.a, `{"email":"x@example.test","role":"no-such-role"}`)
	agent := w.person("agent@example.test", w.a, "agent")
	w.want(403, agent, "GET", "/v1/invites", w.a, "")
	w.want(403, agent, "POST", "/v1/invites", w.a, `{"email":"x@example.test","role":"agent"}`)
	w.want(403, agent, "DELETE", "/v1/invites/"+a.ID, w.a, "")

	w.want(204, w.alice, "DELETE", "/v1/invites/"+a.ID, w.a, "")
	w.want(404, w.alice, "DELETE", "/v1/invites/"+a.ID, w.a, "")
	w.want(404, person{}, "GET", "/v1/invite/"+a.Token, "", "")
}

// TestOnlyAdministratorsHandleAdministrators covers a custom role that holds
// users.manage: it must not reach the admin or owner role by any route.
func TestOnlyAdministratorsHandleAdministrators(t *testing.T) {
	w := newTenantWorld(t)
	w.exec(`INSERT INTO roles(tenant_id,name,description) VALUES($1,'hr','x')`, w.a)
	w.exec(`INSERT INTO role_permissions(tenant_id,role_name,permission) SELECT $1::uuid,'hr',unnest(ARRAY['users.manage','calls.register_extension','calls.make_call','calls.history.view'])`, w.a)
	hr := w.person("hr@example.test", w.a, "hr")
	admin := w.person("admin@example.test", w.a, "admin")
	carol := w.person("carol@example.test", w.a, "agent")
	role := func(who, target person, name string, status int) {
		t.Helper()
		w.want(status, who, "PUT", "/v1/users/"+target.id+"/role", w.a, `{"role":"`+name+`"}`)
	}
	role(hr, hr, "admin", 403)
	role(hr, carol, "admin", 403)
	role(hr, carol, "owner", 403)
	role(hr, admin, "agent", 403)
	w.want(403, hr, "DELETE", "/v1/users/"+admin.id, w.a, "")
	w.want(403, hr, "DELETE", "/v1/users/"+w.alice.id, w.a, "")
	for _, name := range []string{"admin", "owner"} {
		w.want(403, hr, "POST", "/v1/invites", w.a, `{"email":"x@example.test","role":"`+name+`"}`)
	}
	// It still manages everyone else.
	role(hr, carol, "supervisor", 204)
	w.invite(hr, w.a, "new@example.test", "agent")
	w.want(204, hr, "DELETE", "/v1/users/"+carol.id, w.a, "")

	w.want(403, admin, "POST", "/v1/invites", w.a, `{"email":"x@example.test","role":"owner"}`)
	w.invite(admin, w.a, "second-admin@example.test", "admin")
	w.invite(w.alice, w.a, "second-owner@example.test", "owner")
	role(admin, hr, "admin", 204)
}

func TestPlatformInvite(t *testing.T) {
	w := newTenantWorld(t)
	root := w.root("root@example.test")
	body := `{"email":"new@example.test","tenants":[{"tenantId":"` + w.a + `","role":"owner"},{"tenantId":"` + w.b + `","role":"agent"}]}`
	created := decode[createdInvite](t, w.want(201, root, "POST", "/v1/platform/invites", "", body))
	w.want(400, root, "POST", "/v1/platform/invites", "", `{"email":"x@example.test","tenants":[]}`)
	shown := decode[shownInvite](t, w.want(200, person{}, "GET", "/v1/invite/"+created.Token, "", ""))
	if shown.Email != "new@example.test" || shown.AccountExists || !shown.LocalSignup || len(shown.Tenants) != 2 || shown.Tenants[0].Name != "Default" || shown.Tenants[0].Role != "owner" || shown.Tenants[1].Name != "Beta" {
		t.Fatalf("shown = %+v", shown)
	}
}

func TestAcceptingAsANewUser(t *testing.T) {
	w := newTenantWorld(t)
	invite := w.invite(w.alice, w.a, "new@example.test", "agent")
	good := `{"name":"New Person","password":"long-enough-password"}`
	w.accept(400, person{}, invite.Token, `{"name":"","password":"long-enough-password"}`)
	w.accept(400, person{}, invite.Token, `{"name":"x","password":"short"}`)
	resp := w.accept(204, person{}, invite.Token, good)
	cookies := resp.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "echopbx_session" || !cookies[0].HttpOnly {
		t.Fatalf("cookies = %v", cookies)
	}
	me := w.me(person{session: cookies[0].Value}, "")
	if me.Email != "new@example.test" || me.Tenant == nil || me.Tenant.ID != w.a || me.Role != "agent" {
		t.Fatalf("me = %+v", me)
	}
	// Reuse is refused.
	w.accept(404, person{}, invite.Token, good)
	w.accept(404, person{session: cookies[0].Value}, invite.Token, "")
	w.want(404, person{}, "GET", "/v1/invite/"+invite.Token, "", "")
}

func TestAcceptingWithAnAccount(t *testing.T) {
	w := newTenantWorld(t)
	invite := w.invite(w.alice, w.a, w.bob.email, "agent")
	if shown := decode[shownInvite](t, w.want(200, person{}, "GET", "/v1/invite/"+invite.Token, "", "")); !shown.AccountExists || shown.LocalSignup {
		t.Fatalf("shown = %+v", shown)
	}
	// Without a session an existing account is neither added nor replaced.
	w.accept(401, person{}, invite.Token, `{"name":"x","password":"long-enough-password"}`)
	w.accept(403, w.alice, invite.Token, "")
	w.accept(204, w.bob, invite.Token, "")
	if got := w.value(`SELECT role FROM tenant_memberships WHERE tenant_id=$1 AND user_id=$2`, w.a, w.bob.id); got != "agent" {
		t.Errorf("role = %s", got)
	}
}

func TestExpiredInviteIsNotFound(t *testing.T) {
	w := newTenantWorld(t)
	invite := w.invite(w.alice, w.a, "new@example.test", "agent")
	w.exec(`UPDATE invites SET expires_at=now()-interval '1 minute'`)
	w.want(404, person{}, "GET", "/v1/invite/"+invite.Token, "", "")
	w.accept(404, person{}, invite.Token, `{"name":"x","password":"long-enough-password"}`)
	w.accept(404, w.bob, invite.Token, "")
}

func TestNoLocalSignupWithKeycloak(t *testing.T) {
	w := newTenantWorld(t)
	invite := w.invite(w.alice, w.a, "new@example.test", "agent")
	w.srv.cfg.Auth.OIDCIssuer = "https://sso.example.test/realms/x"
	if shown := decode[shownInvite](t, w.want(200, person{}, "GET", "/v1/invite/"+invite.Token, "", "")); shown.LocalSignup {
		t.Fatalf("shown = %+v", shown)
	}
	w.accept(401, person{}, invite.Token, `{"name":"x","password":"long-enough-password"}`)
}

func TestAcceptIsRateLimited(t *testing.T) {
	w := newTenantWorld(t)
	for range 6 {
		w.want(404, person{}, "POST", "/v1/invite/unknown/accept", "", `{}`)
	}
	w.want(429, person{}, "POST", "/v1/invite/unknown/accept", "", `{}`)
}
