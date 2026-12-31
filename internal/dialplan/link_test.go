package dialplan

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestIsLinkExtension(t *testing.T) {
	for _, ext := range []string{"*2*2001", "*999*101", "*1*00", "*1*123456789012"} {
		if !IsLinkExtension(ext) {
			t.Fatalf("%s should be a link extension", ext)
		}
	}
	for _, ext := range []string{"*02*101", "*0*101", "*2*1", "*2*1234567890123", "2*101", "*2*101#", "_*2*X.", "*2*", "**2*101", "*2*10a"} {
		if IsLinkExtension(ext) {
			t.Fatalf("%s should not be a link extension", ext)
		}
	}
}

func TestLinkPatternsAreReserved(t *testing.T) {
	for _, ext := range []string{"_*2*X.", "_*X.", "_*"} {
		if !ReservedExtension(ext) {
			t.Fatalf("%s should be reserved", ext)
		}
	}
	// A literal link extension is a route like any other; only the generated rows
	// are kept out of the tenant's view.
	if ReservedExtension("*2*101") {
		t.Fatal("*2*101 should not be a reserved pattern")
	}
}

var bothDevices = LinkRoute{Caller: 2, Callee: 12, Number: "101", Softphone: true, External: true}

func linkRows(t *testing.T, r LinkRoute) []Application {
	t.Helper()
	apps, err := LinkApps(r)
	if err != nil {
		t.Fatalf("LinkApps(%+v): %v", r, err)
	}
	return apps
}

func TestLinkApps(t *testing.T) {
	// The Dial row checks the channel itself, so a goto into the middle of the
	// rows reaches nothing that the first rows would have refused.
	guard := `${IF($[${REGEX("^echopbx_t002_[0-9]+(_sip)?$" ${CHANNEL(endpoint)})} & (${LEN(${BLINDTRANSFER})} = 0)]?`
	want := []Application{
		{1, "Set", "ECHOPBX_E=${CHANNEL(endpoint)}"},
		{2, "GotoIf", "$[${LEN(${BLINDTRANSFER})} > 0]?8"},
		{3, "GotoIf", `${REGEX("^echopbx_t002_[0-9]+(_sip)?$" ${ECHOPBX_E})}?5`},
		{4, "Hangup", ""},
		{5, "Set", "CALLERID(num)=*2*${CUT(ECHOPBX_E,_,3)}"},
		{6, "Set", "CALLERID(name)=*2*${CUT(ECHOPBX_E,_,3)}"},
		{7, "Dial", guard + "PJSIP/echopbx_t012_101&PJSIP/echopbx_t012_101_sip)},30,i"},
		{8, "Hangup", ""},
	}
	if got := linkRows(t, bothDevices); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows:\n%q\nwant:\n%q", got, want)
	}
	if got := bothDevices.Extension(); got != "*12*101" {
		t.Fatalf("extension: %s", got)
	}

	first := linkRows(t, LinkRoute{Caller: 1, Callee: 2, Number: "2001", Softphone: true})
	if first[2].AppData != `${REGEX("^echopbx_[0-9]+(_sip)?$" ${ECHOPBX_E})}?5` || first[4].AppData != "CALLERID(num)=*1*${CUT(ECHOPBX_E,_,2)}" {
		t.Fatalf("tenant 1 as caller: %q", first)
	}
	if !strings.HasSuffix(first[6].AppData, "?PJSIP/echopbx_t002_2001)},30,i") {
		t.Fatalf("softphone only: %s", first[6].AppData)
	}
	toFirst := linkRows(t, LinkRoute{Caller: 2, Callee: 1, Number: "101", External: true})
	if !strings.HasSuffix(toFirst[6].AppData, "?PJSIP/echopbx_101_sip)},30,i") {
		t.Fatalf("tenant 1 as callee: %s", toFirst[6].AppData)
	}

	if got := linkRows(t, LinkRoute{Caller: 2, Callee: 12, Number: "101"}); got != nil {
		t.Fatalf("no device on: %q", got)
	}
	for _, r := range []LinkRoute{
		{Caller: 2, Callee: 2, Number: "101", Softphone: true},
		{Caller: 0, Callee: 2, Number: "101", Softphone: true},
		{Caller: 2, Callee: 1000, Number: "101", Softphone: true},
		{Caller: 2, Callee: 12, Number: "1", Softphone: true},
		{Caller: 2, Callee: 12, Number: "1234567890123", Softphone: true},
		{Caller: 2, Callee: 12, Number: "10a", Softphone: true},
	} {
		if _, err := LinkApps(r); err == nil {
			t.Fatalf("%+v should be refused", r)
		}
	}
}

func TestLinkRegexAdmitsOnlyTheCallersExtensions(t *testing.T) {
	rows := linkRows(t, bothDevices)
	quoted := regexp.MustCompile(`REGEX\("([^"]+)"`)
	// Both the check at the start and the one on the Dial row.
	for _, row := range []Application{rows[2], rows[6]} {
		m := quoted.FindStringSubmatch(row.AppData)
		if m == nil {
			t.Fatalf("no pattern in %s", row.AppData)
		}
		admits := regexp.MustCompile(m[1])
		for _, endpoint := range []string{"echopbx_t002_2001", "echopbx_t002_2001_sip"} {
			if !admits.MatchString(endpoint) {
				t.Fatalf("%s should be admitted by %s", endpoint, m[1])
			}
		}
		// "" is a Local channel; 8000000001 is a line.
		for _, endpoint := range []string{"", "8000000001", "echopbx_2001", "echopbx_t003_2001", "echopbx_t012_101"} {
			if admits.MatchString(endpoint) {
				t.Fatalf("%q should be refused by %s", endpoint, m[1])
			}
		}
	}
}

func TestVerifyLinkRefusesAnyChange(t *testing.T) {
	const context = "echopbx-t002-internal"
	if err := VerifyLink(context, "*12*101", linkRows(t, bothDevices)); err != nil {
		t.Fatalf("generated rows: %v", err)
	}
	fromFirst := LinkRoute{Caller: 1, Callee: 2, Number: "2001", External: true}
	if err := VerifyLink("echopbx-internal", "*2*2001", linkRows(t, fromFirst)); err != nil {
		t.Fatalf("tenant 1 rows: %v", err)
	}

	changed := map[string]func([]Application) []Application{
		"another tenant's target": func(a []Application) []Application {
			a[6].AppData = strings.Replace(a[6].AppData, "echopbx_t012_101_sip", "echopbx_t003_101_sip", 1)
			return a
		},
		"transfer option": func(a []Application) []Application { a[6].AppData += "T"; return a },
		"unguarded Dial": func(a []Application) []Application {
			a[6].AppData = "PJSIP/echopbx_t012_101&PJSIP/echopbx_t012_101_sip,30,i"
			return a
		},
		"no BLINDTRANSFER row": func(a []Application) []Application { return append(a[:1], a[2:]...) },
		"short":                func(a []Application) []Application { return a[:3] },
		"empty":                func([]Application) []Application { return nil },
	}
	for name, change := range changed {
		if err := VerifyLink(context, "*12*101", change(linkRows(t, bothDevices))); err == nil {
			t.Fatalf("%s should be refused", name)
		}
	}
	for _, target := range []struct{ context, extension string }{
		{context, "*12*102"},
		{"echopbx-t003-internal", "*12*101"},
		{"echopbx-internal", "*12*101"},
		{"echopbx-t002-inbound", "*12*101"},
		{"from-trunk", "*12*101"},
	} {
		if err := VerifyLink(target.context, target.extension, linkRows(t, bothDevices)); err == nil {
			t.Fatalf("%s %s should be refused", target.context, target.extension)
		}
	}
	// Tenant 1's rows belong in no other tenant's context.
	for _, name := range []string{"echopbx-t002-internal", "echopbx-t002-inbound", "echopbx-t002-sales"} {
		if err := VerifyLink(name, "*2*2001", linkRows(t, fromFirst)); err == nil {
			t.Fatalf("tenant 1 rows in %s should be refused", name)
		}
	}
}
