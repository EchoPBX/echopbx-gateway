package extensions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lib/pq"
)

func (d *testDB) user(email, role string) string {
	d.t.Helper()
	return d.value(`INSERT INTO users(email,display_name,password_hash,role) VALUES($1,$1,'!',$2) RETURNING id::text`, email, role)
}

func (d *testDB) tenant(name string) Tenant {
	d.t.Helper()
	tenant, err := d.repo.CreateTenant(context.Background(), name)
	if err != nil {
		d.t.Fatalf("create tenant %s: %v", name, err)
	}
	return tenant
}

func (d *testDB) defaultTenantID() string {
	d.t.Helper()
	return d.value(`SELECT id::text FROM tenants WHERE number=1`)
}

func (d *testDB) member(tenantID, userID, role string) {
	d.t.Helper()
	mustExec(d.t, d.migrator, `INSERT INTO tenant_memberships(tenant_id,user_id,role) VALUES($1,$2,$3)`, tenantID, userID, role)
}

func (d *testDB) extension(tenantID, number, endpoint string) string {
	d.t.Helper()
	return d.value(`INSERT INTO extensions(tenant_id,extension,display_name,sip_endpoint_id) VALUES($1,$2,$2,$3) RETURNING id::text`, tenantID, number, endpoint)
}

func wantPQ(t *testing.T, err error, code string) {
	t.Helper()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || string(pqErr.Code) != code {
		t.Fatalf("want PostgreSQL error %s, got %v", code, err)
	}
}

func TestMigrationMovesExistingDataToDefaultTenant(t *testing.T) {
	d := newTestDB(t)
	owner := d.user("owner@example.test", "owner")
	admin := d.user("admin@example.test", "admin")
	mustExec(t, d.migrator, `INSERT INTO roles(name,description) VALUES('reception','Front desk')`)
	mustExec(t, d.migrator, `INSERT INTO role_permissions(role_name,permission) VALUES('reception','calls.make_call')`)
	clerk := d.user("clerk@example.test", "reception")
	stray := d.user("stray@example.test", "no-such-role")
	extension := d.value(`INSERT INTO extensions(extension,display_name,sip_endpoint_id) VALUES('100','Desk','echopbx_100') RETURNING id::text`)
	mustExec(t, d.migrator, `INSERT INTO user_extensions(user_id,extension_id,assigned_by) VALUES($1,$2,$3)`, clerk, extension, owner)
	mustExec(t, d.migrator, `INSERT INTO sip_trunks(name,sip_domain) VALUES('carrier','sip.example.test')`)
	mustExec(t, d.migrator, `INSERT INTO contacts(user_id,display_name,number) VALUES($1,'Ada','200')`, clerk)
	mustExec(t, d.migrator, `INSERT INTO call_records(user_id,extension_id,direction,remote_number,started_at,ended_at,disposition) VALUES($1,$2,'outgoing','200',now(),now(),'answered')`, clerk, extension)
	mustExec(t, d.migrator, `INSERT INTO dialplan_contexts(name) VALUES('echopbx-internal')`)
	mustExec(t, d.migrator, `INSERT INTO dialplan_routes(context,extension) VALUES('echopbx-internal','100')`)

	d.migrate()

	if got := d.value(`SELECT concat_ws(' ',softphone_enabled,sip_enabled,sip_password_external_ciphertext IS NULL) FROM extensions WHERE id=$1`, extension); got != "t f t" {
		t.Errorf("an existing extension's devices: %s", got)
	}

	tenant := d.defaultTenantID()
	if name := d.value(`SELECT name FROM tenants WHERE id=$1`, tenant); name != "Default" {
		t.Fatalf("default tenant is named %q", name)
	}
	for user, role := range map[string]string{owner: "owner", admin: "admin", clerk: "reception", stray: "agent"} {
		if got := d.value(`SELECT role FROM tenant_memberships WHERE tenant_id=$1 AND user_id=$2`, tenant, user); got != role {
			t.Errorf("membership role = %q, want %q", got, role)
		}
		want := "false"
		if user == owner {
			want = "true"
		}
		if got := d.value(`SELECT platform_admin::text FROM users WHERE id=$1`, user); got != want {
			t.Errorf("%s platform_admin = %s, want %s", role, got, want)
		}
	}
	for _, table := range []string{"extensions", "sip_trunks", "contacts", "call_records", "dialplan_contexts", "user_extensions", "roles", "role_permissions"} {
		if got := d.value(`SELECT count(*) FROM `+table+` WHERE tenant_id<>$1`, tenant); got != "0" {
			t.Errorf("%s has %s rows outside the default tenant", table, got)
		}
		if got := d.value(`SELECT count(*) FROM ` + table); got == "0" {
			t.Errorf("%s lost its rows", table)
		}
	}
	if got := d.value(`SELECT permission FROM role_permissions WHERE role_name='reception'`); got != "calls.make_call" {
		t.Errorf("custom role permission = %q", got)
	}
	if got := d.value(`SELECT count(*) FROM role_permissions WHERE permission='system.state.view'`); got != "0" {
		t.Errorf("system.state.view is still a tenant permission on %s roles", got)
	}

	memberships, err := d.repo.Memberships(context.Background(), clerk)
	if err != nil {
		t.Fatal(err)
	}
	want := []Membership{{TenantID: tenant, TenantName: "Default", TenantNumber: 1, Role: "reception"}}
	if !slices.Equal(memberships, want) {
		t.Fatalf("memberships = %+v", memberships)
	}
}

func TestCompositeKeysRefuseCrossTenantAssignment(t *testing.T) {
	d := newTestDB(t).migrate()
	a, b := d.defaultTenantID(), d.tenant("Beta").ID
	alice, bob := d.user("a@example.test", "agent"), d.user("b@example.test", "agent")
	d.member(a, alice, "agent")
	d.member(b, bob, "agent")
	extensionA := d.extension(a, "100", "echopbx_100")
	extensionB := d.extension(b, "100", "echopbx_t002_100")

	assign := `INSERT INTO user_extensions(tenant_id,user_id,extension_id) VALUES($1,$2,$3)`
	for name, args := range map[string][]any{
		"B extension under tenant A":   {a, alice, extensionB},
		"non-member under tenant B":    {b, alice, extensionB},
		"B user with tenant A's phone": {a, bob, extensionA},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := d.repo.db.Exec(assign, args...)
			wantPQ(t, err, "23503")
		})
	}

	_, err := d.repo.db.Exec(`INSERT INTO call_records(tenant_id,user_id,extension_id,direction,remote_number,started_at,ended_at,disposition) VALUES($1,$2,$3,'outgoing','200',now(),now(),'answered')`, a, alice, extensionB)
	wantPQ(t, err, "23503")
	_, err = d.repo.db.Exec(`INSERT INTO tenant_memberships(tenant_id,user_id,role) VALUES($1,$2,'no-such-role')`, b, alice)
	wantPQ(t, err, "23503")

	mustExec(t, d.repo.db, assign, a, alice, extensionA)
	mustExec(t, d.repo.db, `INSERT INTO call_records(tenant_id,user_id,extension_id,direction,remote_number,started_at,ended_at,disposition) VALUES($1,$2,$3,'outgoing','200',now(),now(),'answered')`, a, alice, extensionA)
	mustExec(t, d.repo.db, `DELETE FROM extensions WHERE id=$1`, extensionA)
	if got := d.value(`SELECT count(*) FROM call_records WHERE tenant_id=$1 AND extension_id IS NULL`, a); got != "1" {
		t.Fatalf("call history did not survive deleting its extension")
	}
	mustExec(t, d.repo.db, assign, b, bob, extensionB)
	mustExec(t, d.repo.db, `DELETE FROM tenant_memberships WHERE tenant_id=$1 AND user_id=$2`, b, bob)
	if got := d.value(`SELECT count(*) FROM user_extensions WHERE user_id=$1`, bob); got != "0" {
		t.Fatalf("assignments survived removing the membership")
	}
}

func TestSameExtensionNumberInTwoTenants(t *testing.T) {
	d := newTestDB(t).migrate()
	a, b := d.defaultTenantID(), d.tenant("Beta").ID
	user := d.user("a@example.test", "agent")
	d.extension(a, "100", "echopbx_100")
	d.extension(b, "100", "echopbx_t002_100")

	insert := `INSERT INTO extensions(tenant_id,extension,display_name,sip_endpoint_id) VALUES($1,$2,'x',$3)`
	_, err := d.repo.db.Exec(insert, a, "100", "other")
	wantPQ(t, err, "23505")
	_, err = d.repo.db.Exec(insert, b, "101", "echopbx_100")
	wantPQ(t, err, "23505")
	for _, tenant := range []string{a, b} {
		mustExec(t, d.repo.db, `INSERT INTO sip_trunks(tenant_id,name,sip_domain) VALUES($1,'carrier','sip.example.test')`, tenant)
		mustExec(t, d.repo.db, `INSERT INTO contacts(tenant_id,user_id,display_name,number) VALUES($1,$2,'Ada','200')`, tenant, user)
	}
	mustExec(t, d.repo.db, `INSERT INTO dialplan_contexts(tenant_id,name) VALUES($1,'echopbx-internal')`, a)
	_, err = d.repo.db.Exec(`INSERT INTO dialplan_contexts(tenant_id,name) VALUES($1,'echopbx-internal')`, b)
	wantPQ(t, err, "23505")
}

func TestCreateTenantSeedsSystemRoles(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	beta := d.tenant("  Beta  ")
	if beta.Number != 2 || beta.Name != "Beta" || beta.ID == "" {
		t.Fatalf("tenant = %+v", beta)
	}
	permissions := func(tenantID string) string {
		return d.value(`SELECT string_agg(r.name||':'||r.system_role||':'||COALESCE(p.permission,''),',' ORDER BY r.name,p.permission) FROM roles r LEFT JOIN role_permissions p ON p.tenant_id=r.tenant_id AND p.role_name=r.name WHERE r.tenant_id=$1`, tenantID)
	}
	// A new tenant starts exactly like an untouched migrated one.
	if got, want := permissions(beta.ID), permissions(d.defaultTenantID()); got != want {
		t.Fatalf("seeded roles:\n%s\nwant:\n%s", got, want)
	}

	if _, err := d.repo.CreateTenant(ctx, "beta"); !errors.Is(err, ErrTenantExists) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := d.repo.CreateTenant(ctx, "   "); !errors.Is(err, ErrTenantName) {
		t.Fatalf("blank name: %v", err)
	}
	if err := d.repo.RenameTenant(ctx, beta.ID, "default"); !errors.Is(err, ErrTenantExists) {
		t.Fatalf("rename to a taken name: %v", err)
	}
	if err := d.repo.RenameTenant(ctx, beta.ID, "Gamma"); err != nil {
		t.Fatal(err)
	}
	got, err := d.repo.TenantByID(ctx, beta.ID)
	if err != nil || got.Name != "Gamma" || got.Number != 2 {
		t.Fatalf("TenantByID = %+v, %v", got, err)
	}
	for _, id := range []string{"00000000-0000-0000-0000-000000000000", "not-a-uuid"} {
		if _, err := d.repo.TenantByID(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("TenantByID(%s): %v", id, err)
		}
		if err := d.repo.RenameTenant(ctx, id, "Nobody"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("RenameTenant(%s): %v", id, err)
		}
		if err := d.repo.DeleteTenant(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("DeleteTenant(%s): %v", id, err)
		}
	}

	user := d.user("a@example.test", "agent")
	d.member(beta.ID, user, "agent")
	extension := d.extension(beta.ID, "100", "echopbx_t002_100")
	list, err := d.repo.ListTenants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Number != 1 || list[1] != (TenantSummary{ID: beta.ID, Number: 2, Name: "Gamma", Members: 1, Extensions: 1}) {
		t.Fatalf("list = %+v", list)
	}

	if err := d.repo.DeleteTenant(ctx, d.defaultTenantID()); !errors.Is(err, ErrTenantInUse) {
		t.Fatalf("delete tenant 1: %v", err)
	}
	if err := d.repo.DeleteTenant(ctx, beta.ID); !errors.Is(err, ErrTenantInUse) {
		t.Fatalf("delete with an extension: %v", err)
	}
	mustExec(t, d.migrator, `DELETE FROM extensions WHERE id=$1`, extension)
	mustExec(t, d.migrator, `INSERT INTO sip_trunks(tenant_id,name,sip_domain) VALUES($1,'carrier','sip.example.test')`, beta.ID)
	if err := d.repo.DeleteTenant(ctx, beta.ID); !errors.Is(err, ErrTenantInUse) {
		t.Fatalf("delete with a trunk: %v", err)
	}
	mustExec(t, d.migrator, `DELETE FROM sip_trunks`)

	mustExec(t, d.migrator, `INSERT INTO contacts(tenant_id,user_id,display_name,number) VALUES($1,$2,'Ada','200')`, beta.ID, user)
	mustExec(t, d.migrator, `INSERT INTO dialplan_contexts(tenant_id,name) VALUES($1,'echopbx-t002-internal')`, beta.ID)
	mustExec(t, d.migrator, `INSERT INTO dialplan_routes(context,extension) VALUES('echopbx-t002-internal','100')`)
	if _, _, err := d.repo.CreateInvite(ctx, "new@example.test", user, []InviteGrant{{TenantID: beta.ID, Role: "agent"}}); err != nil {
		t.Fatal(err)
	}
	if err := d.repo.DeleteTenant(ctx, beta.ID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"tenant_memberships", "contacts", "dialplan_contexts", "invite_tenants", "roles"} {
		if got := d.value(`SELECT count(*) FROM `+table+` WHERE tenant_id=$1`, beta.ID); got != "0" {
			t.Errorf("%s still has %s rows of the deleted tenant", table, got)
		}
	}
	if d.value(`SELECT count(*) FROM users`) != "1" {
		t.Error("deleting a tenant deleted the account")
	}
}

func TestInviteSingleUseAndExpiry(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a, beta := d.defaultTenantID(), d.tenant("Beta")
	admin := d.sender()
	grants := []InviteGrant{{TenantID: a, Role: "agent"}, {TenantID: beta.ID, Role: "admin"}}

	invite, token, err := d.repo.CreateInvite(ctx, " New@Example.Test ", admin, grants)
	if err != nil {
		t.Fatal(err)
	}
	if invite.ID == "" || invite.Email != "new@example.test" || len(token) < 40 {
		t.Fatalf("invite = %+v", invite)
	}
	if days := d.value(`SELECT round(extract(epoch FROM expires_at-created_at)/86400)::text FROM invites`); days != "7" {
		t.Fatalf("invite lasts %s days", days)
	}
	sum := sha256.Sum256([]byte(token))
	var stored []byte
	if err := d.migrator.QueryRow(`SELECT token_hash FROM invites`).Scan(&stored); err != nil || string(stored) != string(sum[:]) {
		t.Fatalf("stored hash is not the SHA-256 of the token: %v", err)
	}

	got, err := d.repo.InviteByToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	wantGrants := []InviteGrant{{TenantID: a, TenantName: "Default", Role: "agent"}, {TenantID: beta.ID, TenantName: "Beta", Role: "admin"}}
	if got.Email != "new@example.test" || got.AccountExists || !slices.Equal(got.Grants, wantGrants) {
		t.Fatalf("InviteByToken = %+v", got)
	}

	pending, err := d.repo.ListInvites(ctx, beta.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != invite.ID || pending[0].Role != "admin" || pending[0].Email != "new@example.test" || pending[0].ExpiresAt.IsZero() {
		t.Fatalf("ListInvites = %+v, %v", pending, err)
	}

	for _, password := range []string{"short", strings.Repeat("x", 73)} {
		if _, err := d.repo.AcceptInviteNewUser(ctx, token, "New", password); !errors.Is(err, ErrInvitePassword) {
			t.Fatalf("password of %d bytes: %v", len(password), err)
		}
	}
	if _, err := d.repo.AcceptInviteNewUser(ctx, token, "  ", "correct horse battery"); !errors.Is(err, ErrInviteName) {
		t.Fatalf("blank name: %v", err)
	}
	user, err := d.repo.AcceptInviteNewUser(ctx, token, " New Person ", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if user.Email != "new@example.test" || user.Name != "New Person" {
		t.Fatalf("user = %+v", user)
	}
	if _, ok, err := d.repo.Authenticate(ctx, "new@example.test", "correct horse battery"); err != nil || !ok {
		t.Fatalf("new account cannot sign in: %v", err)
	}
	memberships, err := d.repo.Memberships(ctx, user.ID)
	if err != nil || len(memberships) != 2 || memberships[0].Role != "agent" || memberships[1].Role != "admin" {
		t.Fatalf("memberships = %+v, %v", memberships, err)
	}

	refused := func(token string) {
		t.Helper()
		if _, err := d.repo.InviteByToken(ctx, token); !errors.Is(err, ErrInviteInvalid) {
			t.Fatalf("InviteByToken: %v", err)
		}
		if err := d.repo.AcceptInvite(ctx, token, user.ID); !errors.Is(err, ErrInviteInvalid) {
			t.Fatalf("AcceptInvite: %v", err)
		}
		if _, err := d.repo.AcceptInviteNewUser(ctx, token, "Again", "correct horse battery"); !errors.Is(err, ErrInviteInvalid) {
			t.Fatalf("AcceptInviteNewUser: %v", err)
		}
	}
	refused(token) // used
	refused("unknown")

	_, expired, err := d.repo.CreateInvite(ctx, "new@example.test", admin, grants)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, d.migrator, `UPDATE invites SET expires_at=now()-interval '1 second' WHERE accepted_at IS NULL`)
	refused(expired)
	if pending, err := d.repo.ListInvites(ctx, beta.ID); err != nil || len(pending) != 0 {
		t.Fatalf("used and expired invites listed: %+v, %v", pending, err)
	}
}

func TestConcurrentAcceptUsesAnInviteOnce(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	user := d.user("a@example.test", "agent")
	_, token, err := d.repo.CreateInvite(ctx, "a@example.test", d.sender(), []InviteGrant{{TenantID: d.defaultTenantID(), Role: "agent"}})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 4)
	for range cap(results) {
		go func() { results <- d.repo.AcceptInvite(ctx, token, user) }()
	}
	accepted := 0
	for range cap(results) {
		if err := <-results; err == nil {
			accepted++
		} else if !errors.Is(err, ErrInviteInvalid) {
			t.Fatal(err)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d times", accepted)
	}
}

func TestInviteEmailMustMatch(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a, b := d.defaultTenantID(), d.tenant("Beta").ID
	invited := d.user("Invited@Example.test", "agent")
	other := d.user("other@example.test", "agent")
	d.member(a, invited, "owner")
	mustExec(t, d.migrator, `UPDATE users SET platform_admin=TRUE WHERE id=$1`, other)
	_, token, err := d.repo.CreateInvite(ctx, "invited@example.test", other, []InviteGrant{{TenantID: a, Role: "agent"}, {TenantID: b, Role: "supervisor"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.repo.InviteByToken(ctx, token); err != nil || !got.AccountExists {
		t.Fatalf("InviteByToken = %+v, %v", got, err)
	}
	if err := d.repo.AcceptInvite(ctx, token, other); !errors.Is(err, ErrInviteEmailMismatch) {
		t.Fatalf("wrong account: %v", err)
	}
	if _, err := d.repo.AcceptInviteNewUser(ctx, token, "Impostor", "correct horse battery"); !errors.Is(err, ErrInviteAccountExists) {
		t.Fatalf("second account for the same email: %v", err)
	}
	if got := d.value(`SELECT count(*) FROM tenant_memberships WHERE tenant_id=$1`, b); got != "0" {
		t.Fatal("a refused invite added a member")
	}
	if err := d.repo.AcceptInvite(ctx, token, invited); err != nil {
		t.Fatal(err)
	}
	// An invite never changes the role someone already holds.
	memberships, err := d.repo.Memberships(ctx, invited)
	if err != nil || len(memberships) != 2 || memberships[0].Role != "owner" || memberships[1].Role != "supervisor" {
		t.Fatalf("memberships = %+v, %v", memberships, err)
	}
}

func TestInviteGrantsAndDeletion(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a, b := d.defaultTenantID(), d.tenant("Beta").ID
	for name, grants := range map[string][]InviteGrant{
		"none":           nil,
		"unknown role":   {{TenantID: a, Role: "emperor"}},
		"unknown tenant": {{TenantID: "00000000-0000-0000-0000-000000000000", Role: "agent"}},
		"bad tenant id":  {{TenantID: "nope", Role: "agent"}},
		"tenant twice":   {{TenantID: a, Role: "agent"}, {TenantID: a, Role: "owner"}},
	} {
		if _, _, err := d.repo.CreateInvite(ctx, "x@example.test", "", grants); !errors.Is(err, ErrInviteGrant) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := d.repo.CreateInvite(ctx, "not-an-email", "", []InviteGrant{{TenantID: a, Role: "agent"}}); !errors.Is(err, ErrInviteEmail) {
		t.Errorf("bad email: %v", err)
	}

	invite, token, err := d.repo.CreateInvite(ctx, "x@example.test", d.sender(), []InviteGrant{{TenantID: a, Role: "agent"}, {TenantID: b, Role: "agent"}})
	if err != nil {
		t.Fatal(err)
	}
	// Each tenant can only withdraw its own part of an invite.
	if err := d.repo.DeleteInvite(ctx, a, invite.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.repo.DeleteInvite(ctx, a, invite.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("delete again: %v", err)
	}
	got, err := d.repo.InviteByToken(ctx, token)
	if err != nil || len(got.Grants) != 1 || got.Grants[0].TenantID != b {
		t.Fatalf("after withdrawing A: %+v, %v", got, err)
	}
	if err := d.repo.DeleteInvite(ctx, b, invite.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.repo.InviteByToken(ctx, token); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("withdrawn invite: %v", err)
	}
	if d.value(`SELECT count(*) FROM invites`) != "0" {
		t.Fatal("an invite with no tenants was kept")
	}
}

func TestLastPlatformAdminKept(t *testing.T) {
	d := newTestDB(t)
	first := d.user("first@example.test", "owner")
	second := d.user("second@example.test", "agent")
	d.migrate()
	ctx := context.Background()
	isAdmin := func(id string) bool {
		t.Helper()
		ok, err := d.repo.IsPlatformAdmin(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !isAdmin(first) || isAdmin(second) {
		t.Fatal("unexpected platform admins after migration")
	}
	if err := d.repo.SetPlatformAdmin(ctx, first, false); !errors.Is(err, ErrLastPlatformAdmin) {
		t.Fatalf("demote the only admin: %v", err)
	}
	if err := d.repo.SetPlatformAdmin(ctx, first, true); err != nil {
		t.Fatal(err)
	}
	if err := d.repo.SetPlatformAdmin(ctx, second, false); err != nil {
		t.Fatal(err)
	}
	if err := d.repo.SetPlatformAdmin(ctx, "00000000-0000-0000-0000-000000000000", true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown user: %v", err)
	}

	// Two admins demoting each other at once must leave one.
	for range 10 {
		for _, id := range []string{first, second} {
			if err := d.repo.SetPlatformAdmin(ctx, id, true); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		for _, id := range []string{first, second} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := d.repo.SetPlatformAdmin(ctx, id, false); err != nil && !errors.Is(err, ErrLastPlatformAdmin) {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if got := d.value(`SELECT count(*) FROM users WHERE platform_admin`); got != "1" {
			t.Fatalf("%s platform admins left", got)
		}
	}
}

func TestBootstrapOwnerIsPlatformAdminAndOwnsTenantOne(t *testing.T) {
	d := newTestDB(t).migrate()
	user, err := d.repo.BootstrapOwner(context.Background(), "root@example.test", "Root", "a-long-test-password")
	if err != nil {
		t.Fatal(err)
	}
	if got := d.value(`SELECT platform_admin::text FROM users WHERE id=$1`, user.ID); got != "true" {
		t.Errorf("platform_admin = %s", got)
	}
	memberships, err := d.repo.Memberships(context.Background(), user.ID)
	if err != nil || len(memberships) != 1 || memberships[0].TenantNumber != 1 || memberships[0].Role != "owner" {
		t.Fatalf("memberships = %+v %v", memberships, err)
	}
}

func TestNewOIDCAccountHasNoMembership(t *testing.T) {
	d := newTestDB(t).migrate()
	user, err := d.repo.LinkOIDCIdentity(context.Background(), "subject-1", "new@example.test", "New", true)
	if err != nil {
		t.Fatal(err)
	}
	memberships, err := d.repo.Memberships(context.Background(), user.ID)
	if err != nil || len(memberships) != 0 {
		t.Fatalf("memberships = %+v %v", memberships, err)
	}
}

func TestDeletingARoleDropsInvitesThatOnlyGrantIt(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	tenant := d.defaultTenantID()
	if err := d.repo.CreateRole(ctx, tenant, "reception", "", nil); err != nil {
		t.Fatal(err)
	}
	inviter := d.user("root@example.test", "agent")
	if _, _, err := d.repo.CreateInvite(ctx, "new@example.test", inviter, []InviteGrant{{TenantID: tenant, Role: "reception"}}); err != nil {
		t.Fatal(err)
	}
	if err := d.repo.DeleteRole(ctx, tenant, "reception"); err != nil {
		t.Fatal(err)
	}
	if got := d.value(`SELECT count(*) FROM invites`); got != "0" {
		t.Fatalf("invites left = %s", got)
	}
}
