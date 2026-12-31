package extensions

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
)

func TestLinksBetweenTenants(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	repo := d.repo
	a := d.tenant("Alpha")
	b := d.tenant("Bravo")
	c := d.tenant("Charlie")
	u := d.user("linker@example.test", "owner")
	aExt := d.extension(a.ID, "2001", "echopbx_t002_2001")
	bExt := d.extension(b.ID, "101", "echopbx_t003_101")

	if _, err := repo.CreateLink(ctx, a.ID, a.Number, u); !errors.Is(err, ErrLinkSelf) {
		t.Fatalf("link to itself: %v", err)
	}
	if _, err := repo.CreateLink(ctx, a.ID, 999, u); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown tenant number: %v", err)
	}
	ab, err := repo.CreateLink(ctx, a.ID, b.Number, u)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if ab.State != "pending" || ab.Requester.ID != a.ID || ab.Target.ID != b.ID {
		t.Fatalf("new link: %+v", ab)
	}
	if _, err := repo.CreateLink(ctx, a.ID, b.Number, u); !errors.Is(err, ErrLinkExists) {
		t.Fatalf("second request a->b: %v", err)
	}
	if _, err := repo.CreateLink(ctx, b.ID, a.Number, u); !errors.Is(err, ErrLinkExists) {
		t.Fatalf("reverse request b->a: %v", err)
	}

	links, err := repo.Links(ctx, b.ID)
	if err != nil || len(links) != 1 || links[0].ID != ab.ID {
		t.Fatalf("links of b: %+v %v", links, err)
	}
	if _, err := repo.Link(ctx, c.ID, ab.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("link as a stranger: %v", err)
	}

	if err := repo.AcceptLink(ctx, a.ID, ab.ID, u); !errors.Is(err, ErrLinkState) {
		t.Fatalf("requester accepts: %v", err)
	}
	if err := repo.AcceptLink(ctx, c.ID, ab.ID, u); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stranger accepts: %v", err)
	}
	if err := repo.SetLinkExtensions(ctx, a.ID, ab.ID, []string{aExt}); !errors.Is(err, ErrLinkState) {
		t.Fatalf("choose while pending: %v", err)
	}
	if err := repo.AcceptLink(ctx, b.ID, ab.ID, u); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if err := repo.AcceptLink(ctx, b.ID, ab.ID, u); !errors.Is(err, ErrLinkState) {
		t.Fatalf("accept twice: %v", err)
	}

	for _, tenant := range []string{a.ID, b.ID} {
		if ids, err := repo.LinkExtensionIDs(ctx, tenant, ab.ID); err != nil || len(ids) != 0 {
			t.Fatalf("fresh link, tenant %s chose %v (%v)", tenant, ids, err)
		}
	}
	if err := repo.SetLinkExtensions(ctx, b.ID, ab.ID, []string{aExt}); !errors.Is(err, ErrLinkExtension) {
		t.Fatalf("b chooses a's extension: %v", err)
	}
	if ids, _ := repo.LinkExtensionIDs(ctx, b.ID, ab.ID); len(ids) != 0 {
		t.Fatalf("a refused choice changed the list: %v", ids)
	}
	if err := repo.SetLinkExtensions(ctx, b.ID, ab.ID, []string{bExt, aExt}); !errors.Is(err, ErrLinkExtension) {
		t.Fatalf("a list with a foreign id: %v", err)
	}
	if err := repo.SetLinkExtensions(ctx, b.ID, ab.ID, []string{"not-a-uuid"}); !errors.Is(err, ErrLinkExtension) {
		t.Fatalf("a malformed id: %v", err)
	}
	if err := repo.SetLinkExtensions(ctx, b.ID, ab.ID, []string{bExt}); err != nil {
		t.Fatalf("b chooses its extension: %v", err)
	}
	peers, err := repo.LinkExtensions(ctx, b.ID, ab.ID)
	if err != nil || len(peers) != 1 || peers[0] != (PeerExtension{Number: "101", Name: "101"}) {
		t.Fatalf("b's list as shown to a: %+v %v", peers, err)
	}
	if ids, _ := repo.LinkExtensionIDs(ctx, a.ID, ab.ID); len(ids) != 0 {
		t.Fatalf("b's choice changed a's list: %v", ids)
	}

	if err := repo.SetLinkExtensions(ctx, b.ID, ab.ID, nil); err != nil {
		t.Fatalf("b clears its list: %v", err)
	}
	if err := repo.SetLinkExtensions(ctx, b.ID, ab.ID, []string{bExt}); err != nil {
		t.Fatalf("b chooses again: %v", err)
	}
	mustExec(t, d.migrator, `UPDATE extensions SET enabled=FALSE WHERE id=$1`, bExt)
	if err := repo.SetLinkExtensions(ctx, b.ID, ab.ID, []string{bExt}); !errors.Is(err, ErrLinkExtension) {
		t.Fatalf("a disabled extension: %v", err)
	}
	mustExec(t, d.migrator, `UPDATE extensions SET enabled=TRUE WHERE id=$1`, bExt)

	if peers, err := repo.LinkPeers(ctx, a.ID); err != nil || len(peers) != 1 || peers[0].ID != b.ID {
		t.Fatalf("peers of a: %+v %v", peers, err)
	}
	if err := repo.RemoveFromLinks(ctx, b.ID, bExt); err != nil {
		t.Fatalf("remove from links: %v", err)
	}
	if ids, _ := repo.LinkExtensionIDs(ctx, b.ID, ab.ID); len(ids) != 0 {
		t.Fatalf("removed extension is still chosen: %v", ids)
	}

	cb, err := repo.CreateLink(ctx, a.ID, c.Number, u)
	if err != nil {
		t.Fatalf("request to c: %v", err)
	}
	if err := repo.DeleteTenant(ctx, c.ID); err != nil {
		t.Fatalf("delete c: %v", err)
	}
	if _, err := repo.Link(ctx, a.ID, cb.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("pending link to a deleted tenant: %v", err)
	}
}

func TestLinkTargets(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	repo := d.repo
	a := d.tenant("Alpha")
	b := d.tenant("Bravo")
	u := d.user("linker@example.test", "owner")
	aExt := d.extension(a.ID, "2001", "echopbx_t002_2001")
	bExt := d.extension(b.ID, "101", "echopbx_t003_101")
	d.extension(b.ID, "102", "echopbx_t003_102")
	link, err := repo.CreateLink(ctx, a.ID, b.Number, u)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if err := repo.AcceptLink(ctx, b.ID, link.ID, u); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if err := repo.SetLinkExtensions(ctx, b.ID, link.ID, []string{bExt}); err != nil {
		t.Fatalf("choose: %v", err)
	}
	targets := func(caller, exclude string) []dialplan.LinkRoute {
		t.Helper()
		routes, err := repo.LinkTargets(ctx, caller, exclude)
		if err != nil {
			t.Fatalf("targets: %v", err)
		}
		return routes
	}

	want := []dialplan.LinkRoute{{Caller: a.Number, Callee: b.Number, Number: "101", Softphone: true}}
	if got := targets(a.ID, ""); !reflect.DeepEqual(got, want) {
		t.Fatalf("targets of a: %+v", got)
	}
	if got := targets(b.ID, ""); len(got) != 0 {
		t.Fatalf("a chose nothing, but b may dial %+v", got)
	}
	if got := targets(a.ID, b.ID); len(got) != 0 {
		t.Fatalf("excluded tenant is still a target: %+v", got)
	}
	if err := repo.SetLinkExtensions(ctx, a.ID, link.ID, []string{aExt}); err != nil {
		t.Fatalf("a chooses: %v", err)
	}
	mustExec(t, d.migrator, `UPDATE extensions SET softphone_enabled=FALSE,sip_enabled=TRUE WHERE id=$1`, aExt)
	want = []dialplan.LinkRoute{{Caller: b.Number, Callee: a.Number, Number: "2001", External: true}}
	if got := targets(b.ID, ""); !reflect.DeepEqual(got, want) {
		t.Fatalf("targets of b: %+v", got)
	}
	mustExec(t, d.migrator, `UPDATE extensions SET enabled=FALSE WHERE id=$1`, bExt)
	if got := targets(a.ID, ""); len(got) != 0 {
		t.Fatalf("a disabled extension is still a target: %+v", got)
	}
	mustExec(t, d.migrator, `UPDATE extensions SET enabled=TRUE WHERE id=$1`, bExt)
	if err := repo.MarkLinkRevoked(ctx, a.ID, link.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if got := targets(a.ID, ""); len(got) != 0 {
		t.Fatalf("a revoked link still has targets: %+v", got)
	}
}
