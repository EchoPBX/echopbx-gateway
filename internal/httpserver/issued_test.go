package httpserver

import (
	"net/http/httptest"
	"testing"
	"time"
)

const (
	managerRole = `{"name":"manager","permissions":["extensions.manage"]}`
	phoneAdmin  = `{"name":"phoneadmin","permissions":["extensions.manage","calls.register_extension","calls.make_call"]}`
)

// issue generates the external password of 2001 as who.
func (w *revocationWorld) issue(who person) {
	w.t.Helper()
	w.account(who, w.a, w.extension)
}

// manager is a member assigned to no extension, with a custom role.
func (w *revocationWorld) manager(role, name string) person {
	w.t.Helper()
	w.want(204, w.alice, "POST", "/v1/roles", w.a, role)
	return w.person("manager@example.test", w.a, name)
}

// platformOutsider is a platform admin who is not a member of tenant A.
func (w *revocationWorld) platformOutsider() person {
	w.t.Helper()
	who := w.person("outsider@example.test", "", "")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, who.id)
	return who
}

type issuedTrigger struct {
	name string
	// holder creates whoever is given the password.
	holder func(w *revocationWorld) person
	do     func(w *revocationWorld, holder person) *httptest.ResponseRecorder
}

func plainManager(w *revocationWorld) person { return w.manager(managerRole, "manager") }

var issuedTriggers = []issuedTrigger{
	{"member removal", plainManager, func(w *revocationWorld, h person) *httptest.ResponseRecorder {
		return w.do(w.alice, "DELETE", "/v1/users/"+h.id, w.a, "")
	}},
	{"account deletion", plainManager, func(w *revocationWorld, h person) *httptest.ResponseRecorder {
		return w.do(w.admin, "DELETE", "/v1/platform/users/"+h.id, "", "")
	}},
	{"role change", plainManager, func(w *revocationWorld, h person) *httptest.ResponseRecorder {
		return w.do(w.alice, "PUT", "/v1/users/"+h.id+"/role", w.a, `{"role":"agent"}`)
	}},
	{"role edit", plainManager, func(w *revocationWorld, h person) *httptest.ResponseRecorder {
		return w.do(w.alice, "PUT", "/v1/roles/manager", w.a, `{"permissions":[]}`)
	}},
	{"losing calls but not management", func(w *revocationWorld) person { return w.manager(phoneAdmin, "phoneadmin") },
		func(w *revocationWorld, h person) *httptest.ResponseRecorder {
			return w.do(w.alice, "PUT", "/v1/roles/phoneadmin", w.a, `{"permissions":["extensions.manage"]}`)
		}},
	{"demotion of a member", func(w *revocationWorld) person {
		h := w.person("member@example.test", w.a, "agent")
		w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, h.id)
		return h
	}, func(w *revocationWorld, h person) *httptest.ResponseRecorder {
		return w.do(w.admin, "PUT", "/v1/platform/users/"+h.id, "", `{"platformAdmin":false}`)
	}},
	{"demotion of a non-member", (*revocationWorld).platformOutsider, func(w *revocationWorld, h person) *httptest.ResponseRecorder {
		return w.do(w.admin, "PUT", "/v1/platform/users/"+h.id, "", `{"platformAdmin":false}`)
	}},
	{"deletion of a non-member", (*revocationWorld).platformOutsider, func(w *revocationWorld, h person) *httptest.ResponseRecorder {
		return w.do(w.admin, "DELETE", "/v1/platform/users/"+h.id, "", "")
	}},
}

func TestLosingAccessRotatesPasswordsIssuedToYou(t *testing.T) {
	for _, c := range issuedTriggers {
		t.Run(c.name, func(t *testing.T) {
			w := newRevocationWorld(t)
			holder := c.holder(w)
			w.issue(holder)
			other := w.password("echopbx_2002")
			before := w.credentials()
			if resp := c.do(w, holder); resp.Code != 204 {
				t.Fatalf("%d %s", resp.Code, resp.Body)
			}
			w.assertRevoked(before)
			if w.password("echopbx_2002") != other {
				t.Error("an unrelated extension was rotated")
			}
		})
	}
}

func TestRotatingIssuedPasswordsFailsClosed(t *testing.T) {
	for _, c := range issuedTriggers {
		t.Run(c.name, func(t *testing.T) {
			w := newRevocationWorld(t)
			holder := c.holder(w)
			w.issue(holder)
			access := func() string {
				return w.value(`SELECT concat_ws('|',
					(SELECT string_agg(role,',') FROM tenant_memberships WHERE user_id=$1),
					(SELECT platform_admin FROM users WHERE id=$1),
					(SELECT count(*) FROM role_permissions WHERE role_name IN ('manager','phoneadmin')))`, holder.id)
			}
			before, held := w.credentials(), access()
			if _, err := w.rt.Migrator.Exec(`REVOKE UPDATE ON ps_auths FROM echopbx_app`); err != nil {
				t.Fatal(err)
			}
			if resp := c.do(w, holder); resp.Code != 502 {
				t.Fatalf("%d %s", resp.Code, resp.Body)
			}
			if got := access(); got != held {
				t.Errorf("access changed: %s, was %s", got, held)
			}
			if _, err := w.rt.Migrator.Exec(`GRANT UPDATE ON ps_auths TO echopbx_app`); err != nil {
				t.Fatal(err)
			}
			if resp := c.do(w, holder); resp.Code != 204 {
				t.Fatalf("retry: %d %s", resp.Code, resp.Body)
			}
			w.assertRevoked(before)
		})
	}
}

// untouched runs a change that must leave 2001 alone.
func (w *revocationWorld) untouched(change func()) {
	w.t.Helper()
	before := w.credentials()
	change()
	if w.credentials() != before || closed(w.socket, 200*time.Millisecond) {
		w.t.Error("2001 was rotated")
	}
}

func TestOnlyTheHolderOfTheCurrentPasswordCausesARotation(t *testing.T) {
	remove := func(w *revocationWorld, who person) {
		w.t.Helper()
		w.want(204, w.alice, "DELETE", "/v1/users/"+who.id, w.a, "")
	}
	t.Run("never issued", func(t *testing.T) {
		w := newRevocationWorld(t)
		h := plainManager(w)
		w.untouched(func() { remove(w, h) })
	})
	t.Run("superseded", func(t *testing.T) {
		w := newRevocationWorld(t)
		h := plainManager(w)
		w.issue(h)
		w.issue(w.alice)
		w.untouched(func() { remove(w, h) })
	})
	t.Run("discarded with the account", func(t *testing.T) {
		w := newRevocationWorld(t)
		h := plainManager(w)
		w.issue(h)
		w.devices(w.alice, w.a, w.extension, `{"externalSipEnabled":false}`)
		w.devices(w.alice, w.a, w.extension, `{"externalSipEnabled":true}`)
		w.untouched(func() { remove(w, h) })
	})
	t.Run("already rotated", func(t *testing.T) {
		w := newRevocationWorld(t)
		h := plainManager(w)
		w.issue(h)
		w.want(204, w.alice, "DELETE", "/v1/users/"+w.agent.id+"/extensions/"+w.extension, w.a, "")
		// The agent has no socket left to watch.
		before := w.credentials()
		remove(w, h)
		if w.credentials() != before {
			t.Error("2001 was rotated")
		}
	})
	t.Run("unassigning what was never assigned", func(t *testing.T) {
		w := newRevocationWorld(t)
		h := plainManager(w)
		w.issue(h)
		w.untouched(func() {
			w.do(w.alice, "DELETE", "/v1/users/"+h.id+"/extensions/"+w.extension, w.a, "")
		})
	})
	t.Run("still assigned with both call permissions", func(t *testing.T) {
		w := newRevocationWorld(t)
		h := w.manager(phoneAdmin, "phoneadmin")
		w.want(204, w.alice, "PUT", "/v1/users/"+h.id+"/extensions/"+w.extension, w.a, "")
		w.issue(h)
		w.untouched(func() {
			w.want(204, w.alice, "PUT", "/v1/users/"+h.id+"/role", w.a, `{"role":"agent"}`)
		})
	})
	t.Run("demoting someone who is no platform admin", func(t *testing.T) {
		w := newRevocationWorld(t)
		h := plainManager(w)
		w.issue(h)
		w.untouched(func() {
			w.want(204, w.admin, "PUT", "/v1/platform/users/"+h.id, "", `{"platformAdmin":false}`)
		})
	})
}

// A password that could not be published leaves the earlier one working.
func TestAFailedIssueKeepsTheEarlierHolder(t *testing.T) {
	for _, change := range []string{"new password", "switch off"} {
		t.Run(change, func(t *testing.T) {
			w := newRevocationWorld(t)
			h := plainManager(w)
			w.issue(h)
			if _, err := w.rt.Migrator.Exec(`REVOKE INSERT, UPDATE, DELETE ON ps_auths FROM echopbx_app`); err != nil {
				t.Fatal(err)
			}
			if change == "new password" {
				w.want(502, w.alice, "POST", "/v1/extensions/"+w.extension+"/sip-account", w.a, "")
			} else {
				w.want(502, w.alice, "PATCH", "/v1/extensions/"+w.extension, w.a, `{"externalSipEnabled":false}`)
			}
			if _, err := w.rt.Migrator.Exec(`GRANT INSERT, UPDATE, DELETE ON ps_auths TO echopbx_app`); err != nil {
				t.Fatal(err)
			}
			old := w.password("echopbx_2001_sip")
			w.want(204, w.alice, "DELETE", "/v1/users/"+h.id, w.a, "")
			if w.password("echopbx_2001_sip") == old {
				t.Error("the removed holder's password still works")
			}
		})
	}
}

func TestAFailedSoftphoneSwitchStillClosesItsSockets(t *testing.T) {
	w := newRevocationWorld(t)
	if _, err := w.rt.Migrator.Exec(`REVOKE INSERT, UPDATE, DELETE ON ps_auths, ps_endpoints FROM echopbx_app`); err != nil {
		t.Fatal(err)
	}
	w.want(502, w.alice, "PATCH", "/v1/extensions/"+w.extension, w.a, `{"softphoneEnabled":false}`)
	if !closed(w.socket, 2*time.Second) {
		t.Error("the softphone socket is still open")
	}
}
