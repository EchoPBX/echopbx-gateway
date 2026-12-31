package httpserver

import (
	"context"
	"slices"
	"strings"
	"testing"
)

type apiLink struct {
	ID, State, Direction string
	PeerNumber           int
	PeerName             string
	MyExtensionIDs       []string `json:"myExtensionIds"`
	PeerExtensions       []struct{ Number, Name string }
}

// linkAPIWorld has a third tenant, so that there is someone a link is not for.
type linkAPIWorld struct {
	*contextWorld
	c     string
	carol person
}

func newLinkAPIWorld(t *testing.T) *linkAPIWorld {
	t.Helper()
	w := &linkAPIWorld{contextWorld: deviceWorld(t)}
	gamma, err := w.repo.CreateTenant(context.Background(), "Gamma")
	if err != nil {
		t.Fatal(err)
	}
	w.c = gamma.ID
	w.carol = w.person("carol@example.test", w.c, "owner")
	return w
}

// ask sends a request from A to B through the API.
func (w *linkAPIWorld) ask() string {
	w.t.Helper()
	return decode[apiLink](w.t, w.want(201, w.alice, "POST", "/v1/tenant-links", w.a, `{"tenantNumber":2}`)).ID
}

func (w *linkAPIWorld) linked() string {
	w.t.Helper()
	id := w.ask()
	w.want(204, w.bob, "POST", "/v1/tenant-links/"+id+"/accept", w.b, "")
	return id
}

func (w *linkAPIWorld) choose(status int, who person, tenantID, linkID string, extensionIDs ...string) string {
	w.t.Helper()
	body := `{"extensionIds":[]}`
	if len(extensionIDs) > 0 {
		body = `{"extensionIds":["` + strings.Join(extensionIDs, `","`) + `"]}`
	}
	return w.want(status, who, "PUT", "/v1/tenant-links/"+linkID+"/extensions", tenantID, body)
}

func (w *linkAPIWorld) list(who person, tenantID string) []apiLink {
	w.t.Helper()
	return decode[[]apiLink](w.t, w.want(200, who, "GET", "/v1/tenant-links", tenantID, ""))
}

func (w *linkAPIWorld) linkState() string {
	w.t.Helper()
	return w.value(`SELECT coalesce(string_agg(state, ','),'') FROM tenant_links`)
}

func TestLinkNeedsTheTargetsAdmin(t *testing.T) {
	w := newLinkAPIWorld(t)
	b, _ := w.create(w.bob, w.b, "101")
	root := w.root("root@example.test")
	agent := w.person("agent@example.test", w.b, "agent")
	// A platform admin who is only an agent of B is no administrator of B.
	rootAgent := w.person("root-agent@example.test", w.b, "agent")
	w.exec(`UPDATE users SET platform_admin=TRUE WHERE id=$1`, rootAgent.id)
	// A custom role does not count, whatever it grants.
	w.exec(`INSERT INTO roles(tenant_id,name,description) VALUES($1,'ops','x')`, w.b)
	w.exec(`INSERT INTO role_permissions(tenant_id,role_name,permission) VALUES($1,'ops','extensions.manage')`, w.b)
	ops := w.person("ops@example.test", w.b, "ops")

	id := w.ask()
	if got := w.linkRows(contextA); got != "" {
		t.Fatalf("callable before acceptance: %s", got)
	}
	accept := "/v1/tenant-links/" + id + "/accept"
	w.want(403, w.alice, "POST", accept, w.a, "")
	w.want(404, w.carol, "POST", accept, w.c, "")
	for _, who := range []person{root, rootAgent, agent, ops} {
		w.want(403, who, "POST", accept, w.b, "")
		w.want(403, who, "DELETE", "/v1/tenant-links/"+id, w.b, "")
	}
	w.choose(409, w.alice, w.a, id)
	if got := w.linkState(); got != "pending" {
		t.Fatalf("state %q", got)
	}
	w.want(204, w.bob, "POST", accept, w.b, "")
	w.want(409, w.bob, "POST", accept, w.b, "")
	for _, who := range []person{root, rootAgent, agent, ops} {
		w.choose(403, who, w.b, id, b)
		w.want(403, who, "POST", "/v1/tenant-links", w.b, `{"tenantNumber":3}`)
	}
	// Only administrators see the links at all.
	w.want(403, agent, "GET", "/v1/tenant-links", w.b, "")
	w.want(403, ops, "GET", "/v1/tenant-links", w.b, "")
	// Nor may they revoke an accepted one.
	w.want(403, agent, "DELETE", "/v1/tenant-links/"+id, w.b, "")
	w.want(403, ops, "DELETE", "/v1/tenant-links/"+id, w.b, "")

	// A tenant that is not a party learns nothing.
	w.want(404, w.carol, "DELETE", "/v1/tenant-links/"+id, w.c, "")
	w.choose(404, w.carol, w.c, id)
	w.want(404, root, "DELETE", "/v1/tenant-links/"+id, w.c, "")
	w.want(404, w.bob, "DELETE", "/v1/tenant-links/not-a-uuid", w.b, "")
	if got := w.list(w.carol, w.c); len(got) != 0 {
		t.Errorf("carol sees %+v", got)
	}
	// The console's origin is required.
	if got := w.from("https://evil.example", w.bob, "DELETE", "/v1/tenant-links/"+id, w.b, "").Code; got != 403 {
		t.Errorf("foreign origin: %d", got)
	}
}

func TestPlatformAdminCannotChooseOrRequest(t *testing.T) {
	w := newLinkAPIWorld(t)
	a, _ := w.create(w.alice, w.a, "101")
	root := w.root("root@example.test")
	w.want(403, root, "POST", "/v1/tenant-links", w.a, `{"tenantNumber":2}`)
	id := w.linked()
	w.choose(403, root, w.a, id, a)
	if got := w.list(root, w.a); len(got) != 1 || got[0].ID != id {
		t.Errorf("a platform admin may view: %+v", got)
	}
	w.choose(204, w.alice, w.a, id, a)
	w.want(204, root, "DELETE", "/v1/tenant-links/"+id, w.a, "")
	if w.linkRows(contextB) != "" || w.linkState() != "" {
		t.Error("not revoked")
	}
}

func TestLinkRequests(t *testing.T) {
	w := newLinkAPIWorld(t)
	w.want(400, w.alice, "POST", "/v1/tenant-links", w.a, `{"tenantNumber":1}`)
	w.want(400, w.alice, "POST", "/v1/tenant-links", w.a, `{}`)
	w.want(400, w.alice, "POST", "/v1/tenant-links", w.a, `{"tenantNumber":1000}`)
	w.want(404, w.alice, "POST", "/v1/tenant-links", w.a, `{"tenantNumber":99}`)
	id := w.ask()
	w.want(409, w.alice, "POST", "/v1/tenant-links", w.a, `{"tenantNumber":2}`)
	w.want(409, w.bob, "POST", "/v1/tenant-links", w.b, `{"tenantNumber":1}`)

	// The sender learns the other tenant's name only after acceptance.
	out := w.list(w.alice, w.a)
	if len(out) != 1 || out[0].Direction != "outgoing" || out[0].PeerNumber != 2 || out[0].PeerName != "" || out[0].State != "pending" {
		t.Errorf("outgoing: %+v", out)
	}
	if body := w.want(200, w.alice, "GET", "/v1/tenant-links", w.a, ""); strings.Contains(body, "Beta") || !strings.Contains(body, `"myExtensionIds":[]`) || !strings.Contains(body, `"peerExtensions":[]`) {
		t.Errorf("outgoing body: %s", body)
	}
	in := w.list(w.bob, w.b)
	if len(in) != 1 || in[0].Direction != "incoming" || in[0].PeerNumber != 1 || in[0].PeerName == "" {
		t.Errorf("incoming: %+v", in)
	}
	// Rejecting and cancelling remove the request, which may then be made again.
	w.want(204, w.bob, "DELETE", "/v1/tenant-links/"+id, w.b, "")
	id = w.ask()
	w.want(204, w.alice, "DELETE", "/v1/tenant-links/"+id, w.a, "")
	if got := w.linkState(); got != "" {
		t.Errorf("left: %s", got)
	}
	w.ask()
}

func TestNothingIsCallableByDefault(t *testing.T) {
	w := newLinkAPIWorld(t)
	a, _ := w.create(w.alice, w.a, "101")
	b, _ := w.create(w.bob, w.b, "101")
	w.create(w.bob, w.b, "102")
	id := w.linked()
	if w.linkRows(contextA) != "" || w.linkRows(contextB) != "" {
		t.Fatalf("callable before anything was chosen: %q %q", w.linkRows(contextA), w.linkRows(contextB))
	}
	w.choose(204, w.bob, w.b, id, b)
	if w.linkRows(contextA) != "*2*101" || w.linkRows(contextB) != "" {
		t.Errorf("after B chose: %q %q", w.linkRows(contextA), w.linkRows(contextB))
	}
	// Only the number and name of what was chosen are shown to the other side.
	body := w.want(200, w.alice, "GET", "/v1/tenant-links", w.a, "")
	if !strings.Contains(body, `"peerName":"Beta"`) || !strings.Contains(body, `"peerExtensions":[{"number":"101","name":"Desk"}]`) || strings.Contains(body, b) || strings.Contains(body, "102") {
		t.Errorf("A's view: %s", body)
	}
	if got := w.list(w.bob, w.b); !slices.Equal(got[0].MyExtensionIDs, []string{b}) || len(got[0].PeerExtensions) != 0 {
		t.Errorf("B's view: %+v", got)
	}
	w.choose(204, w.alice, w.a, id, a)
	if w.linkRows(contextA) != "*2*101" || w.linkRows(contextB) != "*1*101" {
		t.Errorf("after A chose: %q %q", w.linkRows(contextA), w.linkRows(contextB))
	}

	// Another tenant's extension, or none at all, changes nothing.
	w.choose(400, w.alice, w.a, id, b)
	w.choose(400, w.alice, w.a, id, "nonsense")
	w.want(400, w.alice, "PUT", "/v1/tenant-links/"+id+"/extensions", w.a, `{}`)
	if got := w.chosen(w.a, id); !slices.Equal(got, []string{a}) {
		t.Errorf("A's list: %v", got)
	}

	// Taking one back that Asterisk cannot be told about is reported.
	w.breakDialplanWrites()
	w.choose(502, w.bob, w.b, id)
	w.mendDialplanWrites()
	w.choose(204, w.bob, w.b, id)
	if got := w.linkRows(contextA); got != "" {
		t.Errorf("still callable: %s", got)
	}
}

func TestRevokeFromEitherSide(t *testing.T) {
	w := newLinkAPIWorld(t)
	a, _ := w.create(w.alice, w.a, "101")
	b, _ := w.create(w.bob, w.b, "101")
	for _, side := range []struct {
		who    person
		tenant string
	}{{w.alice, w.a}, {w.bob, w.b}} {
		id := w.linked()
		if got := w.list(w.alice, w.a); len(got[0].MyExtensionIDs) != 0 || len(got[0].PeerExtensions) != 0 {
			t.Errorf("a new link starts with extensions: %+v", got)
		}
		w.choose(204, w.alice, w.a, id, a)
		w.choose(204, w.bob, w.b, id, b)
		w.want(204, side.who, "DELETE", "/v1/tenant-links/"+id, side.tenant, "")
		if w.linkRows(contextA) != "" || w.linkRows(contextB) != "" || w.linkState() != "" {
			t.Fatalf("left: %q %q %q", w.linkRows(contextA), w.linkRows(contextB), w.linkState())
		}
		w.want(404, side.who, "DELETE", "/v1/tenant-links/"+id, side.tenant, "")
	}
}

func TestRevokeThatCannotWriteIsNotReportedDone(t *testing.T) {
	w := newLinkAPIWorld(t)
	b, _ := w.create(w.bob, w.b, "101")
	id := w.linked()
	w.choose(204, w.bob, w.b, id, b)

	w.breakDialplanWrites()
	w.want(502, w.alice, "DELETE", "/v1/tenant-links/"+id, w.a, "")
	if got := w.linkState(); got != "revoked" {
		t.Fatalf("state %q", got)
	}
	if got := w.list(w.alice, w.a); len(got) != 1 || got[0].State != "revoked" || len(got[0].PeerExtensions) != 0 {
		t.Errorf("listing: %+v", got)
	}
	// A revoked link is not brought back.
	w.want(409, w.bob, "POST", "/v1/tenant-links/"+id+"/accept", w.b, "")
	w.choose(409, w.bob, w.b, id, b)
	w.want(409, w.alice, "POST", "/v1/tenant-links", w.a, `{"tenantNumber":2}`)

	w.mendDialplanWrites()
	w.want(204, w.alice, "DELETE", "/v1/tenant-links/"+id, w.a, "")
	if w.linkRows(contextA) != "" || w.linkState() != "" {
		t.Errorf("left: %q %q", w.linkRows(contextA), w.linkState())
	}
}

func TestLinksNeedTenantContexts(t *testing.T) {
	w := newLinkAPIWorld(t)
	b, _ := w.create(w.bob, w.b, "101")
	id := w.linked()
	w.choose(204, w.bob, w.b, id, b)
	pending := decode[apiLink](t, w.want(201, w.carol, "POST", "/v1/tenant-links", w.c, `{"tenantNumber":2}`)).ID

	w.srv.cfg.AsteriskRealtime.TenantContexts = false
	w.want(409, w.alice, "POST", "/v1/tenant-links", w.a, `{"tenantNumber":3}`)
	w.want(409, w.bob, "POST", "/v1/tenant-links/"+pending+"/accept", w.b, "")
	w.choose(409, w.bob, w.b, id)
	// Taking access away always works.
	w.want(204, w.alice, "DELETE", "/v1/tenant-links/"+id, w.a, "")
	w.want(204, w.bob, "DELETE", "/v1/tenant-links/"+pending, w.b, "")
	if w.linkRows(contextA) != "" || w.linkState() != "" {
		t.Errorf("left: %q %q", w.linkRows(contextA), w.linkState())
	}
}
