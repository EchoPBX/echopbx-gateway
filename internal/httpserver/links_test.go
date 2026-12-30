package httpserver

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// seedLink stores an accepted link from requester to target, without going
// through the API.
func (w *contextWorld) seedLink(requester, target string) string {
	w.t.Helper()
	ctx := context.Background()
	number := w.tenantNumber(target)
	link, err := w.repo.CreateLink(ctx, requester, number, w.alice.id)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.repo.AcceptLink(ctx, target, link.ID, w.bob.id); err != nil {
		w.t.Fatal(err)
	}
	return link.ID
}

func (w *contextWorld) tenantNumber(id string) int {
	w.t.Helper()
	tenant, err := w.repo.TenantByID(context.Background(), id)
	if err != nil {
		w.t.Fatal(err)
	}
	return tenant.Number
}

// expose chooses extensions for the other side and writes Asterisk, as a
// provision of each of them does.
func (w *contextWorld) expose(tenantID, linkID string, who person, extensionIDs ...string) {
	w.t.Helper()
	if err := w.repo.SetLinkExtensions(context.Background(), tenantID, linkID, extensionIDs); err != nil {
		w.t.Fatal(err)
	}
	for _, id := range extensionIDs {
		w.want(204, who, "POST", "/v1/extensions/"+id+"/provision", tenantID, "")
	}
}

// linkRows lists the literal link extensions of a phone context.
func (w *contextWorld) linkRows(contextName string) string {
	w.t.Helper()
	return w.asterisk(`SELECT coalesce(string_agg(DISTINCT exten, ','),'') FROM extensions WHERE context='` + contextName + `' AND exten LIKE '*%'`)
}

func (w *contextWorld) chosen(tenantID, linkID string) []string {
	w.t.Helper()
	ids, err := w.repo.LinkExtensionIDs(context.Background(), tenantID, linkID)
	if err != nil {
		w.t.Fatal(err)
	}
	return ids
}

const (
	contextA = "echopbx-internal"
	contextB = "echopbx-t002-internal"
)

func TestDeletedExtensionLeavesNoLinkRow(t *testing.T) {
	w := deviceWorld(t)
	id, _ := w.create(w.bob, w.b, "101")
	link := w.seedLink(w.a, w.b)
	w.expose(w.b, link, w.bob, id)
	if got := w.rows(contextA, "*2*101"); !strings.Contains(got, "PJSIP/echopbx_t002_101") {
		t.Fatalf("no link rows:\n%s", got)
	}

	w.want(204, w.bob, "DELETE", "/v1/extensions/"+id, w.b, "")
	if got := w.rows(contextA, "*2*101"); got != "" {
		t.Fatalf("rows of a deleted extension:\n%s", got)
	}
	// The number is reused, with the same endpoint id. Nobody chose this one.
	w.create(w.bob, w.b, "101")
	if got := w.rows(contextA, "*2*101"); got != "" {
		t.Errorf("a reused number inherited access:\n%s", got)
	}
	if got := w.chosen(w.b, link); len(got) != 0 {
		t.Errorf("still chosen: %v", got)
	}
}

func TestDeleteRefusedWhenLinkRowsCannotBeRemoved(t *testing.T) {
	w := deviceWorld(t)
	id, _ := w.create(w.bob, w.b, "101")
	link := w.seedLink(w.a, w.b)
	w.expose(w.b, link, w.bob, id)

	w.breakDialplanWrites()
	w.want(502, w.bob, "DELETE", "/v1/extensions/"+id, w.b, "")
	if got := w.value(`SELECT count(*)::text FROM extensions WHERE id=$1`, id); got != "1" {
		t.Error("the extension was deleted with its rows left")
	}
	if got := w.endpoints(); got != "echopbx_t002_101" {
		t.Errorf("endpoints: %q", got)
	}
	w.mendDialplanWrites()
	w.want(204, w.bob, "DELETE", "/v1/extensions/"+id, w.b, "")
	if got := w.rows(contextA, "*2*101"); got != "" {
		t.Errorf("rows after the retry:\n%s", got)
	}
}

func TestDeviceSwitchRewritesPeerRows(t *testing.T) {
	w := deviceWorld(t)
	id, _ := w.create(w.bob, w.b, "101")
	link := w.seedLink(w.a, w.b)
	w.expose(w.b, link, w.bob, id)

	w.devices(w.bob, w.b, id, `{"externalSipEnabled":true}`)
	if got := w.rows(contextA, "*2*101"); !strings.Contains(got, "PJSIP/echopbx_t002_101&PJSIP/echopbx_t002_101_sip") {
		t.Errorf("external SIP on:\n%s", got)
	}
	w.devices(w.bob, w.b, id, `{"softphoneEnabled":false,"externalSipEnabled":false}`)
	if got := w.rows(contextA, "*2*101"); got != "" {
		t.Errorf("no device on:\n%s", got)
	}
	w.devices(w.bob, w.b, id, `{"softphoneEnabled":true}`)
	if got := w.rows(contextA, "*2*101"); got == "" {
		t.Error("the row did not come back")
	}

	// With tenant contexts off the devices stay in Asterisk, and so must the rows.
	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	w.devices(w.bob, w.b, id, `{"softphoneEnabled":false}`)
	if got := w.rows(contextA, "*2*101"); got != "" {
		t.Errorf("switched off with tenant contexts off:\n%s", got)
	}
}

func TestDeletedTenantNumberIsClean(t *testing.T) {
	w := deviceWorld(t)
	a, _ := w.create(w.alice, w.a, "101")
	b, _ := w.create(w.bob, w.b, "101")
	link := w.seedLink(w.a, w.b)
	w.expose(w.a, link, w.alice, a)
	w.expose(w.b, link, w.bob, b)
	if w.linkRows(contextA) != "*2*101" || w.linkRows(contextB) != "*1*101" {
		t.Fatalf("rows: %q %q", w.linkRows(contextA), w.linkRows(contextB))
	}
	// Gone behind the gateway's back, so that only the tenant deletion can clean.
	w.exec(`DELETE FROM extensions WHERE id=$1`, b)
	root := w.root("root@example.test")
	w.want(204, root, "DELETE", "/v1/platform/tenants/"+w.b, "", "")

	next, err := w.repo.CreateTenant(context.Background(), "Gamma")
	if err != nil {
		t.Fatal(err)
	}
	if next.Number != 2 {
		t.Fatalf("number %d", next.Number)
	}
	if got := w.linkRows(contextA); got != "" {
		t.Errorf("tenant 1 still names number 2: %s", got)
	}
	if got := w.linkRows(contextB); got != "" {
		t.Errorf("the deleted tenant's rows: %s", got)
	}
	links, err := w.repo.Links(context.Background(), w.a)
	if err != nil || len(links) != 0 {
		t.Errorf("links: %v %v", links, err)
	}
}

func TestTenantStaysWhenPeerRowsCannotBeRemoved(t *testing.T) {
	w := deviceWorld(t)
	b, _ := w.create(w.bob, w.b, "101")
	link := w.seedLink(w.a, w.b)
	w.expose(w.b, link, w.bob, b)
	w.exec(`DELETE FROM extensions WHERE id=$1`, b)
	root := w.root("root@example.test")

	w.breakDialplanWrites()
	w.want(502, root, "DELETE", "/v1/platform/tenants/"+w.b, "", "")
	if got := w.value(`SELECT count(*)::text FROM tenant_links`); got != "1" {
		t.Error("the link was deleted with rows left")
	}
}

func TestResyncRestoresAndRemovesLinkRows(t *testing.T) {
	w := deviceWorld(t)
	b, _ := w.create(w.bob, w.b, "101")
	link := w.seedLink(w.a, w.b)
	w.expose(w.b, link, w.bob, b)
	want := w.rows(contextA, "*2*101")

	if _, err := w.rt.Migrator.Exec(`DELETE FROM extensions WHERE context='echopbx-internal' AND exten='*2*101'`); err != nil {
		t.Fatal(err)
	}
	w.finished(w.resync(context.Background()))
	if got := w.rows(contextA, "*2*101"); got != want {
		t.Errorf("not restored:\n%s", got)
	}

	if err := w.repo.MarkLinkRevoked(context.Background(), w.a, link); err != nil {
		t.Fatal(err)
	}
	w.breakDialplanWrites()
	ctx, cancel := context.WithCancel(context.Background())
	done := w.resync(ctx)
	time.Sleep(300 * time.Millisecond)
	cancel()
	w.finished(done)
	if got := w.value(`SELECT count(*)::text FROM tenant_links`); got != "1" {
		t.Error("a revoked link was forgotten with its rows left")
	}

	w.mendDialplanWrites()
	w.finished(w.resync(context.Background()))
	if got := w.rows(contextA, "*2*101"); got != "" {
		t.Errorf("revoked rows left:\n%s", got)
	}
	if got := w.value(`SELECT count(*)::text FROM tenant_links`); got != "0" {
		t.Error("the revoked link is still there")
	}
}

func TestLinkRowsStayBetweenTheTwo(t *testing.T) {
	w := deviceWorld(t)
	gamma, err := w.repo.CreateTenant(context.Background(), "Gamma")
	if err != nil {
		t.Fatal(err)
	}
	carol := w.person("carol@example.test", gamma.ID, "owner")
	a, _ := w.create(w.alice, w.a, "101")
	b, _ := w.create(w.bob, w.b, "101")
	c, _ := w.create(carol, gamma.ID, "101")
	ab, bc := w.seedLink(w.a, w.b), w.seedLink(w.b, gamma.ID)
	w.expose(w.a, ab, w.alice, a)
	w.expose(w.b, ab, w.bob, b)
	w.expose(w.b, bc, w.bob, b)
	w.expose(gamma.ID, bc, carol, c)
	for contextName, want := range map[string][]string{
		contextA:                {"*2*101"},
		contextB:                {"*1*101", "*3*101"},
		"echopbx-t003-internal": {"*2*101"},
	} {
		got := strings.Split(w.linkRows(contextName), ",")
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v want %v", contextName, got, want)
		}
	}
}
