package asteriskrealtime

import (
	"context"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/testdb"
)

func mustLink(t *testing.T, r dialplan.LinkRoute) []dialplan.Application {
	t.Helper()
	apps, err := dialplan.LinkApps(r)
	if err != nil || apps == nil {
		t.Fatalf("LinkApps(%+v): %v", r, err)
	}
	return apps
}

func rowsOf(t *testing.T, db *testdb.DB, contextName, extension string) int {
	t.Helper()
	var n int
	if err := db.Migrator.QueryRow(`SELECT count(*) FROM extensions WHERE context=$1 AND exten=$2`, contextName, extension).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReplaceLinksWritesAndRemoves(t *testing.T) {
	p, db := newScratch(t, true)
	ctx := context.Background()
	const c = "echopbx-internal"
	to2 := mustLink(t, dialplan.LinkRoute{Caller: 1, Callee: 2, Number: "101", Softphone: true})
	to3 := mustLink(t, dialplan.LinkRoute{Caller: 1, Callee: 3, Number: "101", Softphone: true, External: true})

	if err := p.ReplaceLinks(ctx, c, map[string][]dialplan.Application{"*2*101": to2, "*3*101": to3}); err != nil {
		t.Fatal(err)
	}
	if rowsOf(t, db, c, "*2*101") != len(to2) || rowsOf(t, db, c, "*3*101") != len(to3) {
		t.Fatalf("rows after write: %s", dump(t, db, configRows))
	}
	if err := p.ReplaceLinks(ctx, c, map[string][]dialplan.Application{"*3*101": to3}); err != nil {
		t.Fatal(err)
	}
	if rowsOf(t, db, c, "*2*101") != 0 || rowsOf(t, db, c, "*3*101") != len(to3) {
		t.Fatal("replacing with one route did not remove the other")
	}
	if err := p.ReplaceLinks(ctx, c, nil); err != nil {
		t.Fatal(err)
	}
	if rowsOf(t, db, c, "*3*101") != 0 {
		t.Fatal("a nil map did not remove every link row")
	}
}

func TestReplaceLinksLeavesOtherRowsAlone(t *testing.T) {
	p, db := newScratch(t, true)
	ctx := context.Background()
	const c = "echopbx-internal"
	if _, err := db.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) VALUES
		($1,'*5*101',1,'NoOp','hand made'),
		($1,'2001',1,'Dial','PJSIP/echopbx_2001')`, c); err != nil {
		t.Fatal(err)
	}
	to2 := mustLink(t, dialplan.LinkRoute{Caller: 1, Callee: 2, Number: "101", Softphone: true})
	for _, routes := range []map[string][]dialplan.Application{{"*2*101": to2}, nil} {
		if err := p.ReplaceLinks(ctx, c, routes); err != nil {
			t.Fatal(err)
		}
		if rowsOf(t, db, c, "*5*101") != 1 || rowsOf(t, db, c, "2001") != 1 {
			t.Fatalf("a link write touched other rows: %s", dump(t, db, configRows))
		}
	}
	if rowsOf(t, db, c, "*2*101") != 0 {
		t.Fatal("link row left after a nil map")
	}
}

func TestReplaceLinksRefusesOwnedExtensionAndChangesNothing(t *testing.T) {
	p, db := newScratch(t, true)
	ctx := context.Background()
	const c = "echopbx-internal"
	if _, err := db.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) VALUES ($1,'*5*101',1,'NoOp','hand made')`, c); err != nil {
		t.Fatal(err)
	}
	to2 := mustLink(t, dialplan.LinkRoute{Caller: 1, Callee: 2, Number: "101", Softphone: true})
	to5 := mustLink(t, dialplan.LinkRoute{Caller: 1, Callee: 5, Number: "101", Softphone: true})
	if err := p.ReplaceLinks(ctx, c, map[string][]dialplan.Application{"*2*101": to2}); err != nil {
		t.Fatal(err)
	}
	before := dump(t, db, configRows)
	err := p.ReplaceLinks(ctx, c, map[string][]dialplan.Application{"*2*101": to2, "*5*101": to5})
	if err == nil {
		t.Fatal("wrote onto a row EchoPBX does not own")
	}
	if dump(t, db, configRows) != before || rowsOf(t, db, c, "*5*101") != 1 {
		t.Fatalf("a refused write changed rows: %v", err)
	}
}

func TestReplaceLinksRefusesUnverifiableRoutes(t *testing.T) {
	p, db := newScratch(t, true)
	ctx := context.Background()
	const c = "echopbx-internal"
	tampered := mustLink(t, dialplan.LinkRoute{Caller: 1, Callee: 2, Number: "101", Softphone: true})
	tampered[6].AppData = strings.Replace(tampered[6].AppData, "PJSIP/echopbx_t002_101", "PJSIP/echopbx_t002_102", 1)
	valid := mustLink(t, dialplan.LinkRoute{Caller: 1, Callee: 2, Number: "101", Softphone: true})
	for name, routes := range map[string]map[string][]dialplan.Application{
		"tampered rows":        {"*2*101": tampered},
		"wrong extension":      {"*2*102": valid},
		"not a link extension": {"2001": valid},
		"invalid context rows": {"*2*101": valid},
	} {
		contextName := c
		if name == "invalid context rows" {
			contextName = "default"
		}
		if err := p.ReplaceLinks(ctx, contextName, routes); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if rowsOf(t, db, c, "*2*101") != 0 || rowsOf(t, db, c, "*2*102") != 0 || rowsOf(t, db, "default", "*2*101") != 0 {
		t.Fatalf("a refused write left rows: %s", dump(t, db, configRows))
	}
}
