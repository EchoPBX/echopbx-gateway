package httpserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/go-chi/chi/v5"
)

// root is a platform admin who belongs to no tenant.
func (w *tenantWorld) root(email string) person {
	w.t.Helper()
	p := w.person(email, "", "")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, p.id)
	return p
}

func decode[T any](t *testing.T, body string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return out
}

func TestPlatformRoutesRefuseNonAdmins(t *testing.T) {
	w := newTenantWorld(t)
	fill := strings.NewReplacer("{tenantID}", w.b, "{userID}", w.bob.id)
	checked := 0
	err := chi.Walk(w.srv.r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(route, "/v1/platform/") {
			return nil
		}
		checked++
		target := fill.Replace(route)
		w.want(403, w.alice, method, target, w.a, `{}`)
		w.want(401, person{}, method, target, "", `{}`)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked != 8 {
		t.Fatalf("%d platform routes, want 8", checked)
	}
}

func TestPlatformMutationsNeedTheConsoleOrigin(t *testing.T) {
	w := newTenantWorld(t)
	root := w.root("root@example.test")
	for _, c := range []struct{ method, target, body string }{
		{"POST", "/v1/platform/tenants", `{"name":"x"}`},
		{"PUT", "/v1/platform/tenants/" + w.b, `{"name":"x"}`},
		{"DELETE", "/v1/platform/tenants/" + w.b, ""},
		{"PUT", "/v1/platform/users/" + w.bob.id, `{"platformAdmin":true}`},
		{"DELETE", "/v1/platform/users/" + w.bob.id, ""},
		{"POST", "/v1/platform/invites", `{"email":"x@example.test","tenants":[]}`},
		{"POST", "/v1/invites", `{"email":"x@example.test","role":"agent"}`},
		{"DELETE", "/v1/invites/" + w.bob.id, ""},
		{"POST", "/v1/invite/token/accept", `{}`},
	} {
		if resp := w.from("https://evil.example", root, c.method, c.target, w.a, c.body); resp.Code != 403 {
			t.Errorf("%s %s: status=%d body=%s", c.method, c.target, resp.Code, resp.Body.String())
		}
	}
}

func TestPlatformTenants(t *testing.T) {
	w := newTenantWorld(t)
	root := w.root("root@example.test")
	created := decode[extensions.Tenant](t, w.want(201, root, "POST", "/v1/platform/tenants", "", `{"name":"Gamma"}`))
	if created.ID == "" || created.Number != 3 || created.Name != "Gamma" {
		t.Fatalf("created = %+v", created)
	}
	if got := w.value(`SELECT string_agg(name,',' ORDER BY name) FROM roles WHERE tenant_id=$1`, created.ID); got != "admin,agent,owner,supervisor" {
		t.Errorf("roles = %s", got)
	}
	w.want(409, root, "POST", "/v1/platform/tenants", "", `{"name":"gamma"}`)
	w.want(400, root, "POST", "/v1/platform/tenants", "", `{"name":" "}`)
	list := decode[[]extensions.TenantSummary](t, w.want(200, root, "GET", "/v1/platform/tenants", "", ""))
	if len(list) != 3 || list[0].Number != 1 || list[0].Members != 1 || list[2].Name != "Gamma" {
		t.Fatalf("tenants = %+v", list)
	}
	renamed := decode[extensions.Tenant](t, w.want(200, root, "PUT", "/v1/platform/tenants/"+created.ID, "", `{"name":"Delta"}`))
	if renamed.Name != "Delta" || renamed.Number != 3 {
		t.Errorf("renamed = %+v", renamed)
	}
	w.want(409, root, "PUT", "/v1/platform/tenants/"+created.ID, "", `{"name":"Beta"}`)
	w.want(404, root, "PUT", "/v1/platform/tenants/nope", "", `{"name":"x"}`)
	w.want(409, root, "DELETE", "/v1/platform/tenants/"+w.a, "", "")
	w.seed(w.b, w.bob, "b")
	w.want(409, root, "DELETE", "/v1/platform/tenants/"+w.b, "", "")
	w.want(204, root, "DELETE", "/v1/platform/tenants/"+created.ID, "", "")
	w.want(404, root, "DELETE", "/v1/platform/tenants/"+created.ID, "", "")
}

type platformAccount struct {
	ID, Email, Name string
	PlatformAdmin   bool
	Memberships     []extensions.Membership
}

func TestPlatformUsers(t *testing.T) {
	w := newTenantWorld(t)
	root := w.root("root@example.test")
	w.join(w.b, w.alice.id, "agent")
	body := w.want(200, root, "GET", "/v1/platform/users", "", "")
	accounts := map[string]platformAccount{}
	for _, a := range decode[[]platformAccount](t, body) {
		if a.Memberships == nil {
			t.Fatalf("memberships must be an array: %s", body)
		}
		accounts[a.ID] = a
	}
	if len(accounts) != 3 || !accounts[root.id].PlatformAdmin || len(accounts[root.id].Memberships) != 0 {
		t.Fatalf("accounts = %s", body)
	}
	if a := accounts[w.alice.id]; a.PlatformAdmin || a.Email != w.alice.email || a.Name != w.alice.email || len(a.Memberships) != 2 || a.Memberships[1].Role != "agent" || a.Memberships[1].TenantID != w.b {
		t.Fatalf("alice = %+v", a)
	}

	w.want(409, root, "PUT", "/v1/platform/users/"+root.id, "", `{"platformAdmin":false}`)
	w.want(400, root, "PUT", "/v1/platform/users/"+w.alice.id, "", `{}`)
	w.want(404, root, "PUT", "/v1/platform/users/nope", "", `{"platformAdmin":true}`)
	w.want(204, root, "PUT", "/v1/platform/users/"+w.alice.id, "", `{"platformAdmin":true}`)
	w.want(204, w.alice, "PUT", "/v1/platform/users/"+root.id, "", `{"platformAdmin":false}`)
	w.want(403, root, "GET", "/v1/platform/users", "", "")
}

func TestPlatformDeletesAccounts(t *testing.T) {
	w := newTenantWorld(t)
	root := w.root("root@example.test")
	o := w.seed(w.a, w.alice, "a")
	carol := w.person("carol@example.test", w.a, "agent")
	w.join(w.b, carol.id, "agent")
	w.exec(`INSERT INTO user_extensions(tenant_id,user_id,extension_id,assigned_by) VALUES($1,$2,$3,$4)`, w.a, carol.id, o.extension, w.alice.id)
	w.exec(`INSERT INTO contacts(tenant_id,user_id,display_name,number) VALUES($1,$2,'c','300')`, w.a, carol.id)
	w.exec(`INSERT INTO call_records(tenant_id,user_id,extension_id,direction,remote_number,started_at,ended_at,disposition) VALUES($1,$2,$3,'outgoing','555',now(),now(),'answered')`, w.a, carol.id, o.extension)
	if _, _, err := w.repo.CreateInvite(t.Context(), carol.email, root.id, []extensions.InviteGrant{{TenantID: w.b, Role: "admin"}}); err != nil {
		t.Fatal(err)
	}

	w.want(409, root, "DELETE", "/v1/platform/users/"+root.id, "", "")
	w.want(404, root, "DELETE", "/v1/platform/users/nope", "", "")
	w.want(204, root, "DELETE", "/v1/platform/users/"+carol.id, "", "")
	w.want(404, root, "DELETE", "/v1/platform/users/"+carol.id, "", "")
	w.want(401, carol, "GET", "/v1/auth/me", "", "")
	if got := w.value(`SELECT count(*)::text FROM invites`); got != "0" {
		t.Errorf("a pending invite would let the deleted account return: %s", got)
	}

	// alice assigned extensions, and is the only owner of tenant A.
	w.want(409, root, "DELETE", "/v1/platform/users/"+w.alice.id, "", "")
	dan := w.person("dan@example.test", w.a, "admin")
	w.want(409, root, "DELETE", "/v1/platform/users/"+w.alice.id, "", "")
	w.exec(`UPDATE tenant_memberships SET role='owner' WHERE user_id=$1`, dan.id)
	w.want(204, root, "DELETE", "/v1/platform/users/"+w.alice.id, "", "")

	// A tenant with only an admin keeps them.
	w.exec(`UPDATE tenant_memberships SET role='admin' WHERE user_id=$1`, w.bob.id)
	w.want(409, root, "DELETE", "/v1/platform/users/"+w.bob.id, "", "")
}

func TestDeleteAccountKeepsAPlatformAdmin(t *testing.T) {
	w := newTenantWorld(t)
	root := w.root("root@example.test")
	// The handler refuses self-deletion, so this is the repository's own rule.
	if err := w.repo.DeleteAccount(t.Context(), root.id); err != extensions.ErrLastPlatformAdmin {
		t.Fatalf("err = %v", err)
	}
	for i := range 10 {
		one, two := w.root("one"+string(rune('a'+i))+"@example.test"), w.root("two"+string(rune('a'+i))+"@example.test")
		w.exec(`UPDATE users SET platform_admin=FALSE WHERE id NOT IN ($1,$2)`, one.id, two.id)
		done := make(chan struct{})
		for actor, target := range map[person]person{one: two, two: one} {
			go func() {
				defer func() { done <- struct{}{} }()
				w.do(actor, "DELETE", "/v1/platform/users/"+target.id, "", "")
			}()
		}
		<-done
		<-done
		if got := w.value(`SELECT count(*)::text FROM users WHERE platform_admin`); got == "0" {
			t.Fatal("no platform admin left")
		}
	}
}

func TestDeleteAccountKeepsATenantOwner(t *testing.T) {
	w := newTenantWorld(t)
	root := w.root("root@example.test")
	for i := range 10 {
		carol := w.person("carol"+string(rune('a'+i))+"@example.test", w.a, "owner")
		dan := w.person("dan"+string(rune('a'+i))+"@example.test", w.a, "owner")
		w.exec(`DELETE FROM tenant_memberships WHERE tenant_id=$1 AND user_id NOT IN ($2,$3)`, w.a, carol.id, dan.id)
		done := make(chan struct{})
		for _, target := range []person{carol, dan} {
			go func() {
				defer func() { done <- struct{}{} }()
				w.do(root, "DELETE", "/v1/platform/users/"+target.id, "", "")
			}()
		}
		<-done
		<-done
		if got := w.value(`SELECT count(*)::text FROM tenant_memberships WHERE tenant_id=$1`, w.a); got == "0" {
			t.Fatal("tenant A has no owner left")
		}
	}
}
