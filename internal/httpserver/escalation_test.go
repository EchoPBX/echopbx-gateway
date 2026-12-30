package httpserver

import (
	"strings"
	"testing"
)

func (w *tenantWorld) customRole(name string, permissions ...string) {
	w.t.Helper()
	w.exec(`INSERT INTO roles(tenant_id,name,description) VALUES($1,$2,'x')`, w.a, name)
	for _, permission := range permissions {
		w.exec(`INSERT INTO role_permissions(tenant_id,role_name,permission) VALUES($1,$2,$3)`, w.a, name, permission)
	}
}

func TestUserManagersGrantOnlyWhatTheyHold(t *testing.T) {
	w := newTenantWorld(t)
	w.customRole("hr", "users.manage")
	w.customRole("pbx", "trunks.manage", "system.roles.manage")
	hr := w.person("hr@example.test", w.a, "hr")
	carol := w.person("carol@example.test", w.a, "agent")
	for _, target := range []person{hr, carol} {
		for _, role := range []string{"pbx", "supervisor"} {
			w.want(403, hr, "PUT", "/v1/users/"+target.id+"/role", w.a, `{"role":"`+role+`"}`)
		}
	}
	w.want(403, hr, "POST", "/v1/invites", w.a, `{"email":"x@example.test","role":"pbx"}`)
	// Keeping a role gives nothing; giving a role no larger than its own is fine.
	w.want(204, hr, "PUT", "/v1/users/"+carol.id+"/role", w.a, `{"role":"agent"}`)
	w.want(204, hr, "PUT", "/v1/users/"+carol.id+"/role", w.a, `{"role":"hr"}`)
	w.invite(hr, w.a, "new@example.test", "hr")
	w.want(204, w.alice, "PUT", "/v1/users/"+carol.id+"/role", w.a, `{"role":"pbx"}`)
}

func TestRoleEditorsGrantOnlyWhatTheyHold(t *testing.T) {
	w := newTenantWorld(t)
	w.customRole("editor", "system.roles.manage")
	w.customRole("pbx", "trunks.manage")
	editor := w.person("editor@example.test", w.a, "editor")
	w.want(403, editor, "POST", "/v1/roles", w.a, `{"name":"mine","permissions":["users.manage"]}`)
	w.want(403, editor, "PUT", "/v1/roles/editor", w.a, `{"permissions":["system.roles.manage","trunks.manage"]}`)
	w.want(403, editor, "PUT", "/v1/roles/pbx", w.a, `{"permissions":["trunks.manage"]}`)
	w.want(204, editor, "POST", "/v1/roles", w.a, `{"name":"mine","permissions":["system.roles.manage"]}`)
	w.want(204, editor, "PUT", "/v1/roles/pbx", w.a, `{"permissions":[]}`)
	w.want(204, w.alice, "PUT", "/v1/roles/pbx", w.a, `{"permissions":["trunks.manage"]}`)
	if got := w.value(`SELECT string_agg(permission,',') FROM role_permissions WHERE tenant_id=$1 AND role_name='editor'`, w.a); strings.Contains(got, "trunks") {
		t.Errorf("editor permissions = %s", got)
	}
}

// refused checks that an invite can neither be read, listed nor accepted.
func (w *tenantWorld) refused(who person, token string) {
	w.t.Helper()
	w.want(404, person{}, "GET", "/v1/invite/"+token, "", "")
	w.accept(404, who, token, `{"name":"x","password":"long-enough-password"}`)
}

func TestRemovalWithdrawsInvitesToAndFromTheMember(t *testing.T) {
	w := newTenantWorld(t)
	admin := w.person("admin@example.test", w.a, "admin")
	// Kept back by the admin to return with, and sent to a second address.
	self := w.invite(admin, w.a, admin.email, "admin")
	other := w.invite(admin, w.a, "second@example.test", "admin")
	// Sent by someone else while the admin was still a member.
	byOwner := w.invite(w.alice, w.a, admin.email, "admin")
	w.want(204, w.alice, "DELETE", "/v1/users/"+admin.id, w.a, "")
	w.refused(admin, self.Token)
	w.refused(person{}, other.Token)
	w.refused(admin, byOwner.Token)
	if body := w.want(200, w.alice, "GET", "/v1/invites", w.a, ""); strings.TrimSpace(body) != "[]" {
		t.Errorf("invites = %s", body)
	}
}

func TestInvitesLapseWithTheInvitersRights(t *testing.T) {
	w := newTenantWorld(t)
	root := w.root("root@example.test")
	admin := w.person("admin@example.test", w.a, "admin")
	demoted := w.invite(admin, w.a, "one@example.test", "admin")
	w.want(204, w.alice, "PUT", "/v1/users/"+admin.id+"/role", w.a, `{"role":"agent"}`)
	w.refused(person{}, demoted.Token)

	leaver := w.person("leaver@example.test", w.a, "admin")
	orphaned := w.invite(leaver, w.a, "two@example.test", "admin")
	w.want(204, root, "DELETE", "/v1/platform/users/"+leaver.id, "", "")
	w.refused(person{}, orphaned.Token)

	second := w.root("second@example.test")
	platform := w.invite(second, w.a, "three@example.test", "owner")
	w.want(204, root, "PUT", "/v1/platform/users/"+second.id, "", `{"platformAdmin":false}`)
	w.refused(person{}, platform.Token)

	// An invite from someone who still may send it is unaffected.
	good := w.invite(w.alice, w.a, "four@example.test", "admin")
	w.accept(204, person{}, good.Token, `{"name":"x","password":"long-enough-password"}`)
}
