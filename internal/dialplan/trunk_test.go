package dialplan

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestInboundContextNames(t *testing.T) {
	if got := InboundContext(1); got != "echopbx-t001-inbound" {
		t.Fatalf("tenant 1: %s", got)
	}
	if got := InboundContext(42); got != "echopbx-t042-inbound" {
		t.Fatalf("tenant 42: %s", got)
	}
	for _, name := range []string{"echopbx-t001-inbound", "echopbx-t999-inbound"} {
		if !IsInboundContext(name) {
			t.Fatalf("%s should be an inbound context", name)
		}
	}
	for _, name := range []string{"echopbx-inbound", "echopbx-t01-inbound", "echopbx-t001-inbound-x", "echopbx-t001-internal", "xechopbx-t001-inbound"} {
		if IsInboundContext(name) {
			t.Fatalf("%s should not be an inbound context", name)
		}
	}
}

func TestReservedExtensionPatterns(t *testing.T) {
	for _, ext := range []string{"_0X.", "_0.", "_X.", "_.", "_*X."} {
		if !ReservedExtension(ext) {
			t.Fatalf("%s should be reserved", ext)
		}
	}
	for _, ext := range []string{"_9X.", "_1X.", "0112", "100", "_NXXXXXX"} {
		if ReservedExtension(ext) {
			t.Fatalf("%s should not be reserved", ext)
		}
	}
	if LineGroup != "echopbx-line" || OutboundExtension != "_0X." {
		t.Fatalf("constants drifted: %s %s", LineGroup, OutboundExtension)
	}
}

const (
	lineA = "8000000001"
	lineB = "8000000002"
)

func numbered(pairs ...[2]string) []Application {
	apps := make([]Application, len(pairs))
	for i, pair := range pairs {
		apps[i] = Application{Priority: i + 1, App: pair[0], AppData: pair[1]}
	}
	return apps
}

// assertStorable checks the realtime appdata column, which holds 256 characters.
func assertStorable(t *testing.T, apps []Application) {
	t.Helper()
	for _, app := range apps {
		if len(app.AppData) > 256 {
			t.Fatalf("priority %d is %d bytes", app.Priority, len(app.AppData))
		}
	}
}

func TestOutboundAppsExact(t *testing.T) {
	got, err := OutboundApps([]string{lineA, lineB}, []string{"echopbx_2001"})
	if err != nil {
		t.Fatal(err)
	}
	const tryNext = `$[$["${DIALSTATUS}" != "CHANUNAVAIL"] & $["${DIALSTATUS}" != "CONGESTION"] & $["${DIALSTATUS}" != "BUSY"]]?19`
	const release = "GROUP(echopbx-line)=none"
	want := numbered(
		[2]string{"Set", `ECHOPBX_N=${FILTER(0-9,${EXTEN:1})}`},
		[2]string{"GotoIf", `$[${LEN(${BLINDTRANSFER})} > 0]?19`},
		[2]string{"GotoIf", `$["${CHANNEL(endpoint)}" = "echopbx_2001"]?5`},
		[2]string{"Hangup", ""},
		[2]string{"GotoIf", `$[${LEN(${ECHOPBX_N})} != ${LEN(${EXTEN:1})}]?19`},
		[2]string{"GotoIf", `$["${ECHOPBX_N:0:2}" = "99"]?19`},
		[2]string{"Set", "GROUP(echopbx-line)=8000000001"},
		[2]string{"GotoIf", `$[${GROUP_COUNT(8000000001@echopbx-line)} > 1]?12`},
		[2]string{"Dial", `${IF($[${LEN(${ECHOPBX_N})} > 0]?PJSIP/${ECHOPBX_N}@8000000001)},60,i`},
		[2]string{"Set", release},
		[2]string{"GotoIf", tryNext},
		[2]string{"Set", "GROUP(echopbx-line)=8000000002"},
		[2]string{"GotoIf", `$[${GROUP_COUNT(8000000002@echopbx-line)} > 1]?17`},
		[2]string{"Dial", `${IF($[${LEN(${ECHOPBX_N})} > 0]?PJSIP/${ECHOPBX_N}@8000000002)},60,i`},
		[2]string{"Set", release},
		[2]string{"GotoIf", tryNext},
		[2]string{"Set", release},
		[2]string{"Congestion", ""},
		[2]string{"Hangup", ""},
	)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
	assertStorable(t, got)
}

// Asterisk can enter these rows part-way: a route's goto may name a priority,
// and a 0... route that runs out of steps carries on in the pattern at the next
// one. Both skip the caller check, so no Dial may have a destination unless the
// first row has set the number.
func TestOutboundDialsNothingWhenEnteredPastTheFirstRow(t *testing.T) {
	got, err := OutboundApps([]string{lineA, lineB}, []string{"echopbx_2001"})
	if err != nil {
		t.Fatal(err)
	}
	dials := 0
	for _, app := range got {
		if app.App != "Dial" {
			continue
		}
		dials++
		if !strings.HasPrefix(app.AppData, "${IF($[${LEN(${ECHOPBX_N})} > 0]?PJSIP/") {
			t.Errorf("priority %d dials without the number being set: %s", app.Priority, app.AppData)
		}
	}
	if dials != 2 {
		t.Fatalf("%d Dial rows", dials)
	}
}

func TestOutboundAppsSendsEveryCallerPastTheRefusal(t *testing.T) {
	got, err := OutboundApps([]string{lineA}, []string{"echopbx_2001", "echopbx_t002_2001_sip"})
	if err != nil {
		t.Fatal(err)
	}
	if got[2].AppData != `$["${CHANNEL(endpoint)}" = "echopbx_2001"]?6` || got[3].AppData != `$["${CHANNEL(endpoint)}" = "echopbx_t002_2001_sip"]?6` {
		t.Fatalf("callers: %#v", got[2:4])
	}
	if got[4].App != "Hangup" || got[5].App != "GotoIf" {
		t.Fatalf("refusal must sit between the allow-list and the dialling: %#v", got)
	}
}

func TestOutboundAppsEmpty(t *testing.T) {
	for _, input := range [][2][]string{{nil, {"echopbx_2001"}}, {{lineA}, nil}, {nil, nil}} {
		got, err := OutboundApps(input[0], input[1])
		if err != nil || got != nil {
			t.Fatalf("%v: %v %v", input, got, err)
		}
	}
}

func TestOutboundAppsRejectsUnsafeNames(t *testing.T) {
	for _, name := range []string{"x&PJSIP/y", "echopbx_2001)", "8000000001&PJSIP/8000000002", "8000000001\n", `echopbx_2001" | "1`, ""} {
		if _, err := OutboundApps([]string{name}, []string{"echopbx_2001"}); err == nil {
			t.Fatalf("line %q was accepted", name)
		}
		if _, err := OutboundApps([]string{lineA}, []string{name}); err == nil {
			t.Fatalf("caller %q was accepted", name)
		}
	}
}

func TestInboundAppsRingsWithoutForwarding(t *testing.T) {
	got, err := InboundApps(lineA, numbered([2]string{"Answer", ""}, [2]string{"Dial", "PJSIP/echopbx_2001&PJSIP/echopbx_2001_sip,20"}, [2]string{"Dial", "PJSIP/echopbx_t002_2001_sip"}))
	if err != nil {
		t.Fatal(err)
	}
	want := numbered(
		[2]string{"Set", "GROUP(echopbx-line)=8000000001"},
		[2]string{"Answer", ""},
		[2]string{"Dial", "PJSIP/echopbx_2001&PJSIP/echopbx_2001_sip,20,i"},
		[2]string{"Dial", "PJSIP/echopbx_t002_2001_sip,30,i"},
		[2]string{"Hangup", ""},
	)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
	assertStorable(t, got)
}

func TestInboundAppsFromACompiledRoute(t *testing.T) {
	compiled, err := Compile(Route{Context: "echopbx-internal", Extension: "2001", Steps: []Step{
		{Kind: "noop", Text: "front desk"}, {Kind: "wait", Seconds: 1}, {Kind: "playback", Media: "hello-world"},
		{Kind: "dial", EndpointID: "echopbx_2001"}, {Kind: "hangup", Cause: 17},
	}})
	if err != nil {
		t.Fatal(err)
	}
	expanded, err := Expand(compiled, func(string) (bool, bool, error) { return false, false, nil })
	if err != nil {
		t.Fatal(err)
	}
	got, err := InboundApps(lineA, expanded)
	if err != nil {
		t.Fatal(err)
	}
	want := numbered(
		[2]string{"Set", "GROUP(echopbx-line)=8000000001"},
		[2]string{"NoOp", "front desk"},
		[2]string{"Wait", "1"},
		[2]string{"Playback", "hello-world"},
		[2]string{"NoOp", "echopbx-off,echopbx_2001"},
		[2]string{"Hangup", "17"},
		[2]string{"Hangup", ""},
	)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}

func TestInboundAppsWithoutADestinationHangsUp(t *testing.T) {
	got, err := InboundApps(lineA, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := numbered([2]string{"Set", "GROUP(echopbx-line)=8000000001"}, [2]string{"Hangup", ""}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}

func TestInboundAppsRefusesGoto(t *testing.T) {
	got, err := InboundApps(lineA, numbered([2]string{"Goto", "echopbx-internal,0612345678,1"}))
	if !errors.Is(err, ErrLineGoto) || got != nil {
		t.Fatalf("%v %v", got, err)
	}
}

func TestInboundAppsRefusesTrunkTarget(t *testing.T) {
	for _, data := range []string{
		"PJSIP/8000000002", "PJSIP/0612345678@8000000001", "PJSIP/echopbx_2001&PJSIP/8000000002",
		"PJSIP/echopbx_2001@8000000001", "Local/0612345678@echopbx-internal", "PJSIP/${EXTEN}",
		"PJSIP/echopbx_2001,30,T", "PJSIP/echopbx_2001,", "",
	} {
		if got, err := InboundApps(lineA, numbered([2]string{"Dial", data})); err == nil {
			t.Fatalf("%q was accepted: %#v", data, got)
		}
	}
}

// A note or other argument is copied past the publishing filter, so it must not
// reach Asterisk with anything it would evaluate.
func TestInboundAppsRefusesUnsafeSteps(t *testing.T) {
	for _, step := range [][2]string{
		{"NoOp", "${SHELL(id)}"}, {"Playback", "$[1]"}, {"Wait", "1\n"}, {"System", "id"},
		{"Set", "x=1"}, {"GotoIf", "1?2"},
	} {
		if got, err := InboundApps(lineA, numbered(step)); err == nil {
			t.Fatalf("%v was accepted: %#v", step, got)
		}
	}
	if _, err := InboundApps("x&PJSIP/y", nil); err == nil {
		t.Fatal("unsafe line name was accepted")
	}
}

func TestVerifyGeneratedAcceptsGeneratorOutput(t *testing.T) {
	inbound, err := InboundApps(lineA, numbered([2]string{"Answer", ""}, [2]string{"Dial", "PJSIP/echopbx_2001&PJSIP/echopbx_2001_sip,20"}, [2]string{"Hangup", ""}))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyGenerated("echopbx-t001-inbound", lineA, inbound); err != nil {
		t.Fatalf("inbound: %v", err)
	}
	empty, err := InboundApps(lineA, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyGenerated("echopbx-t001-inbound", lineA, empty); err != nil {
		t.Fatalf("empty destination: %v", err)
	}
	outbound, err := OutboundApps([]string{lineA, lineB}, []string{"echopbx_2001", "echopbx_t001_2002_sip"})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyGenerated("echopbx-internal", OutboundExtension, outbound); err != nil {
		t.Fatalf("outbound: %v", err)
	}
	if err := VerifyGenerated("echopbx-internal", OutboundExtension, nil); err != nil {
		t.Fatalf("no lines or callers: %v", err)
	}
}

func TestVerifyGeneratedRefusesHandWrittenOrEditedRows(t *testing.T) {
	inbound, err := InboundApps(lineA, numbered([2]string{"Answer", ""}, [2]string{"Dial", "PJSIP/echopbx_2001"}, [2]string{"Hangup", ""}))
	if err != nil {
		t.Fatal(err)
	}
	outbound, err := OutboundApps([]string{lineA}, []string{"echopbx_2001"})
	if err != nil {
		t.Fatal(err)
	}
	editedDial := append([]Application(nil), inbound...)
	editedDial[2].AppData = "PJSIP/echopbx_2001,30,i&PJSIP/8000000002"
	noOption := append([]Application(nil), inbound...)
	noOption[2].AppData = "PJSIP/echopbx_2001,30"
	withGoto := append([]Application(nil), inbound...)
	withGoto = append(withGoto[:len(withGoto)-1], Application{Priority: 3, App: "Goto", AppData: "echopbx-internal,2001,1"}, Application{Priority: 4, App: "Hangup"})
	trunkDial := append([]Application(nil), inbound...)
	trunkDial[2].AppData = "PJSIP/8000000002,30,i"
	wrongLine := append([]Application(nil), inbound...)
	wrongLine[0].AppData = "GROUP(echopbx-line)=" + lineB
	gap := append([]Application(nil), inbound...)
	gap[2].Priority = 5
	cases := []struct {
		name, context, extension string
		apps                     []Application
	}{
		{"edited dial target", "echopbx-t001-inbound", lineA, editedDial},
		{"dial without the i option", "echopbx-t001-inbound", lineA, noOption},
		{"goto added", "echopbx-t001-inbound", lineA, withGoto},
		{"dial to a trunk", "echopbx-t001-inbound", lineA, trunkDial},
		{"set for another line", "echopbx-t001-inbound", lineA, wrongLine},
		{"priority gap", "echopbx-t001-inbound", lineA, gap},
		{"inbound rows under another line", "echopbx-t001-inbound", lineB, inbound},
		{"outbound with an extra row", "echopbx-internal", OutboundExtension, append(append([]Application(nil), outbound...), Application{Priority: len(outbound) + 1, App: "NoOp", AppData: "x"})},
		{"outbound with a line removed", "echopbx-internal", OutboundExtension, outbound[:len(outbound)-1]},
		{"outbound with a caller that is not an endpoint", "echopbx-internal", OutboundExtension, replaceAppData(outbound, "echopbx_2001", "x&PJSIP/y")},
		{"outbound with a caller smuggled into the check", "echopbx-internal", OutboundExtension, replaceAppData(outbound, "echopbx_2001", "echopbx_2001\"]?9 Set(x=1")},
		{"outbound with a Dial to a trunk", "echopbx-internal", OutboundExtension, replaceAppData(outbound, lineA+")},60,i", lineA+")},60,i&PJSIP/x")},
		{"inbound rows in the phone context", "echopbx-internal", lineA, inbound},
		{"reserved pattern elsewhere", "echopbx-internal", "_9X.", outbound},
		{"outbound in a non-echopbx context", "internal", OutboundExtension, outbound},
	}
	for _, tc := range cases {
		if err := VerifyGenerated(tc.context, tc.extension, tc.apps); err == nil {
			t.Errorf("%s: expected refusal", tc.name)
		}
	}
	if err := GeneratedTarget("echopbx-t001-inbound", "2001"); err == nil {
		t.Error("a non-line extension must not be a generated target")
	}
	if err := GeneratedTarget("echopbx-t002-inbound", lineA); err != nil {
		t.Errorf("tenant 2 inbound is a valid generated target: %v", err)
	}
}

func replaceAppData(apps []Application, from, to string) []Application {
	out := append([]Application(nil), apps...)
	for i := range out {
		if strings.Contains(out[i].AppData, from) {
			out[i].AppData = strings.Replace(out[i].AppData, from, to, 1)
		}
	}
	return out
}
