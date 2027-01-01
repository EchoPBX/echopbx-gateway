package dialplan

import (
	"strings"
	"testing"
)

const carrierID = "11111111-2222-3333-4444-555555555555"

func outside() Outside {
	return Outside{Callers: []string{"echopbx_2001", "echopbx_2001_sip"}, Carriers: map[string]bool{carrierID: true}}
}

// menu8000 is extension 8000 of the hand-written dialplan this replaces.
func menu8000() FlowGraph {
	return FlowGraph{
		Nodes: []FlowNode{
			{ID: "start", Type: "start"},
			{ID: "ask", Type: "ask", Sound: "custom/ask-last-four", InvalidSound: "custom/invalid-digits", Digits: 4, Tries: 3, Seconds: 8},
			{ID: "call", Type: "call", Line: carrierID, Number: "8000", CallerID: "+34600000{digits}", Seconds: 60},
		},
		Edges: []FlowEdge{{From: "start", Out: "next", To: "ask"}, {From: "ask", Out: "ok", To: "call"}},
	}
}

// block returns the rows of an extension without the two that count hops.
func block(t *testing.T, got map[string][]Application, exten string) string {
	t.Helper()
	if len(got[exten]) < 2 {
		t.Fatalf("no extension %s in %v", exten, got)
	}
	return rows(got[exten][2:])
}

func TestAskingForDigitsBehavesLikeTheHandWrittenMenu(t *testing.T) {
	got, err := CompileFlow(1, 4, menu8000(), allSoftphones, outside(), QueueRefs{})
	if err != nil {
		t.Fatal(err)
	}
	const c = "echopbx-t001-flows"
	want := "Answer() Wait(1) Set(ECHOPBX_TRY=0) " +
		"Set(ECHOPBX_TRY=$[${ECHOPBX_TRY}+1]) " +
		"Read(ECHOPBX_C,custom/ask-last-four,4,,1,8) " +
		`GotoIf($[${LEN(${ECHOPBX_C})} = 4 & "${FILTER(0-9,${ECHOPBX_C})}" = "${ECHOPBX_C}"]?` + c + `,f4n1,12) ` +
		"GotoIf($[${ECHOPBX_TRY} >= 3]?" + c + ",hangup,1) " +
		"Playback(custom/invalid-digits) " +
		"Goto(" + c + ",f4n1,6) " +
		// Only a good entry is stored.
		"Set(ECHOPBX_V_digits=${FILTER(0-9,${ECHOPBX_C})}) " +
		"Goto(" + c + ",f4n2,1)"
	if got := block(t, got, "f4n1"); got != want {
		t.Errorf("ask:\n got %s\nwant %s", got, want)
	}
	// The retry jumps back to the row that counts the try.
	if app := got["f4n1"][5]; app.AppData != "ECHOPBX_TRY=$[${ECHOPBX_TRY}+1]" {
		t.Errorf("priority 6 is %+v", app)
	}
	const endpoint = "echopbx_c11111111222233334444"
	want = "GotoIf($[${LEN(${BLINDTRANSFER})} > 0]?" + c + ",hangup,1) " +
		`GotoIf($["${CHANNEL(endpoint)}" = "echopbx_2001"]?` + c + `,f4n2,7) ` +
		`GotoIf($["${CHANNEL(endpoint)}" = "echopbx_2001_sip"]?` + c + `,f4n2,7) ` +
		"Hangup() " +
		"Set(CALLERID(num)=+34600000${FILTER(0-9,${ECHOPBX_V_digits})}) " +
		"Set(CALLERID(name)=+34600000${FILTER(0-9,${ECHOPBX_V_digits})}) " +
		"Dial(PJSIP/8000@" + endpoint + ",60,i) " +
		`GotoIf($["${DIALSTATUS}" = "ANSWER"]?` + c + `,hangup,1) ` +
		"Goto(" + c + ",hangup,1)"
	if got := block(t, got, "f4n2"); got != want {
		t.Errorf("call:\n got %s\nwant %s", got, want)
	}
	if app := got["f4n2"][6]; app.App != "Set" {
		t.Errorf("priority 7 is %+v", app)
	}
	if err := VerifyFlowRows(c, got); err != nil {
		t.Errorf("the compiler's own rows are refused: %v", err)
	}
}

func TestNobodyAllowedToDialOutsideMeansNobodyDoes(t *testing.T) {
	got, err := CompileFlow(1, 4, menu8000(), allSoftphones, Outside{Carriers: map[string]bool{carrierID: true}}, QueueRefs{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(block(t, got, "f4n2"), "CHANNEL") || !strings.Contains(rows(got["f4n2"][:4]), "Hangup()") {
		t.Errorf("anyone can dial: %s", rows(got["f4n2"]))
	}
}

func TestLoopsAndConditions(t *testing.T) {
	graph := FlowGraph{
		Nodes: []FlowNode{
			{ID: "start", Type: "start"},
			{ID: "if", Type: "if", Check: "caller", Operator: "starts", Value: "+351"},
			{ID: "again", Type: "repeat", Tries: 2},
			{ID: "say", Type: "play", Sound: "custom/invalid-digits"},
			{ID: "same", Type: "if", Check: "variable", Variable: "pin", Operator: "is", Value: "0000"},
			{ID: "ask", Type: "ask", Variable: "pin", Digits: 4, Tries: 1, Seconds: 5},
		},
		Edges: []FlowEdge{
			{From: "start", Out: "next", To: "if"},
			{From: "if", Out: "yes", To: "again"},
			{From: "again", Out: "again", To: "say"},
			{From: "say", Out: "next", To: "again"},
			{From: "again", Out: "done", To: "same"},
		},
	}
	got, err := CompileFlow(1, 1, graph, allSoftphones, Outside{}, QueueRefs{})
	if err != nil {
		t.Fatal(err)
	}
	const c = "echopbx-t001-flows"
	for exten, want := range map[string]string{
		"f1n1": `GotoIf($["x${FILTER(0-9+,${CALLERID(num)}):0:4}" = "x+351"]?` + c + `,f1n2,1) Goto(` + c + `,hangup,1)`,
		"f1n2": "Set(ECHOPBX_R2=$[0${ECHOPBX_R2}+1]) GotoIf($[${ECHOPBX_R2} <= 2]?" + c + ",f1n3,1) Set(ECHOPBX_R2=0) Goto(" + c + ",f1n4,1)",
		"f1n4": `GotoIf($["x${FILTER(0-9,${ECHOPBX_V_pin})}" = "x0000"]?` + c + `,hangup,1) Goto(` + c + `,hangup,1)`,
	} {
		if got := block(t, got, exten); got != want {
			t.Errorf("%s:\n got %s\nwant %s", exten, got, want)
		}
	}
	if err := VerifyFlowRows(c, got); err != nil {
		t.Errorf("the compiler's own rows are refused: %v", err)
	}
}

func TestNewBlocksRefuseBadSettings(t *testing.T) {
	ask := FlowNode{ID: "a", Type: "ask", Digits: 4, Tries: 3, Seconds: 8}
	call := FlowNode{ID: "a", Type: "call", Line: carrierID, Number: "8000", Seconds: 60}
	for name, change := range map[string]func() FlowNode{
		"no digits":              func() FlowNode { n := ask; n.Digits = 0; return n },
		"endless tries":          func() FlowNode { n := ask; n.Tries = 99; return n },
		"sound with space":       func() FlowNode { n := ask; n.InvalidSound = "two words"; return n },
		"repeat nothing":         func() FlowNode { return FlowNode{ID: "a", Type: "repeat"} },
		"check anything":         func() FlowNode { return FlowNode{ID: "a", Type: "if", Check: "env", Operator: "is", Value: "1"} },
		"value injects":          func() FlowNode { return FlowNode{ID: "a", Type: "if", Check: "caller", Operator: "is", Value: `1"]`} },
		"number injects":         func() FlowNode { n := call; n.Number = "1@evil"; return n },
		"caller id injects":      func() FlowNode { n := call; n.CallerID = "${SHELL(x)}"; return n },
		"digits nobody asks for": func() FlowNode { n := call; n.CallerID = "+1{digits}"; return n },
		"bad variable name":      func() FlowNode { n := ask; n.Variable = "a}b"; return n },
		"variable called caller": func() FlowNode { n := ask; n.Variable = "caller"; return n },
		"unsaved variable": func() FlowNode {
			return FlowNode{ID: "a", Type: "if", Check: "variable", Variable: "nope", Operator: "is", Value: "1"}
		},
		"no line": func() FlowNode { n := call; n.Line = ""; return n },
	} {
		graph := FlowGraph{Nodes: []FlowNode{{ID: "start", Type: "start"}, change()}}
		if err := ValidateFlow(graph); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := CompileFlow(1, 4, menu8000(), allSoftphones, Outside{}, QueueRefs{}); err == nil {
		t.Error("calls through a line this tenant does not have")
	}
}

func TestAFlowContextOnlyRunsWhatTheCompilerWrites(t *testing.T) {
	for app, data := range map[string]string{
		"Dial":   "PJSIP/1234@twilio-dev,60,i",
		"Set":    "CALLERID(num)=${SHELL(id)}",
		"GotoIf": "$[1]?internal,9000,1",
		"Goto":   "internal,9000,1",
	} {
		if err := VerifyFlowRows("echopbx-t001-flows", map[string][]Application{"f1n1": {{Priority: 1, App: app, AppData: data}}}); err == nil {
			t.Errorf("%s(%s) is accepted", app, data)
		}
	}
}

func TestEachAskKeepsItsOwnVariable(t *testing.T) {
	graph := menu8000()
	graph.Nodes[1].Variable = "prefix"
	graph.Nodes = append(graph.Nodes, FlowNode{ID: "second", Type: "ask", Variable: "last4", Digits: 4, Tries: 1, Seconds: 5})
	graph.Nodes[2].CallerID = "+34{prefix}00{last4}"
	graph.Edges = []FlowEdge{{From: "start", Out: "next", To: "ask"}, {From: "ask", Out: "ok", To: "second"}, {From: "second", Out: "ok", To: "call"}}
	got, err := CompileFlow(1, 4, graph, allSoftphones, outside(), QueueRefs{})
	if err != nil {
		t.Fatal(err)
	}
	const want = "Set(CALLERID(num)=+34${FILTER(0-9,${ECHOPBX_V_prefix})}00${FILTER(0-9,${ECHOPBX_V_last4})})"
	if got := rows(got["f4n2"]); !strings.Contains(got, want) {
		t.Errorf("call: %s", got)
	}
	if !strings.Contains(rows(got["f4n1"]), "Set(ECHOPBX_V_prefix=") || !strings.Contains(rows(got["f4n3"]), "Set(ECHOPBX_V_last4=") {
		t.Errorf("asks: %s / %s", rows(got["f4n1"]), rows(got["f4n3"]))
	}
	if err := VerifyFlowRows("echopbx-t001-flows", got); err != nil {
		t.Errorf("the compiler's own rows are refused: %v", err)
	}
	// Four of the longest names still fit a row.
	long := strings.Repeat("a", 20)
	graph.Nodes[1].Variable, graph.Nodes[3].Variable = long, long
	graph.Nodes[2].CallerID = "+12345678901234567890" + strings.Repeat("{"+long+"}", 4)
	got, err = CompileFlow(1, 4, graph, allSoftphones, outside(), QueueRefs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range got["f4n2"] {
		if len(app.AppData) > 256 {
			t.Errorf("%d characters: %s", len(app.AppData), app.AppData)
		}
	}
	graph.Nodes[2].CallerID += "{" + long + "}"
	if ValidateFlow(graph) == nil {
		t.Error("five variables are accepted")
	}
}
