package dialplan

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

const (
	supportQueue = "11111111-1111-4111-8111-111111111111"
	backupQueue  = "22222222-2222-4222-8222-222222222222"
	flows2       = "echopbx-t002-flows"
)

var testQueues = QueueRefs{App: "echopbx", Keys: map[string]int{supportQueue: 4, backupQueue: 5}}

func queueBlock(after ...int) FlowNode {
	return FlowNode{ID: "q", Type: "queue", Queue: supportQueue, Priority: 5, After: after}
}

// flowOf is a start wired to the first block, and the given lines.
func flowOf(nodes []FlowNode, edges ...FlowEdge) FlowGraph {
	return FlowGraph{
		Nodes: append([]FlowNode{{ID: "start", Type: "start"}}, nodes...),
		Edges: append([]FlowEdge{{From: "start", Out: "next", To: nodes[0].ID}}, edges...),
	}
}

func compileQueues(t *testing.T, graph FlowGraph) map[string][]Application {
	t.Helper()
	got, err := CompileFlow(2, 7, graph, allSoftphones, Outside{}, testQueues)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyFlowRows(flows2, got); err != nil {
		t.Fatalf("the compiler's own rows are refused: %v", err)
	}
	for i, apps := range got {
		for n, app := range apps {
			if app.Priority != n+1 {
				t.Fatalf("%s: priority %d at row %d", i, app.Priority, n+1)
			}
		}
	}
	return got
}

// block is a block's rows after the hop count every block starts with.
func blockBody(t *testing.T, got map[string][]Application, exten string) string {
	t.Helper()
	if len(got[exten]) < 2 || got[exten][0].AppData != "ECHOPBX_H=$[0${ECHOPBX_H}+1]" {
		t.Fatalf("%s has no hop limit: %s", exten, rows(got[exten]))
	}
	return rows(got[exten][2:])
}

func jump(exten string) string { return flows2 + "," + exten + ",1" }

func TestAQueueBlockEntersStasis(t *testing.T) {
	graph := flowOf([]FlowNode{queueBlock(), {ID: "sorry", Type: "play", Sound: "sorry"}},
		FlowEdge{From: "q", Out: "unavailable", To: "sorry"})
	got := compileQueues(t, graph)
	// The row after Stasis is where a failed or continued call lands.
	want := "Answer() Stasis(echopbx,queue,7,f7n1) Goto(" + jump("f7n2") + ")"
	if b := blockBody(t, got, "f7n1"); b != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	graph.Edges = graph.Edges[:1]
	if b := blockBody(t, compileQueues(t, graph), "f7n1"); b != "Answer() Stasis(echopbx,queue,7,f7n1) Goto("+jump("hangup")+")" {
		t.Errorf("unconnected unavailable: %s", b)
	}
	back := `Stasis(echopbx,back) GotoIf($["${STASISSTATUS}" = "FAILED"]?4) Hangup() MusicOnHold(default,5) Goto(1)`
	if rows(got["qback"]) != back || rows(BackRows("echopbx")["qback"]) != back {
		t.Errorf("qback: %s", rows(got["qback"]))
	}
}

func TestAQueueBlockNeedsAQueueThatIsThere(t *testing.T) {
	for name, refs := range map[string]QueueRefs{
		"no queues": {}, "another queue": {App: "echopbx", Keys: map[string]int{backupQueue: 5}},
		"no application": {Keys: testQueues.Keys},
	} {
		_, err := CompileFlow(2, 7, flowOf([]FlowNode{queueBlock()}), allSoftphones, Outside{}, refs)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, spoil := range map[string]func(*FlowNode){
		"no queue":     func(n *FlowNode) { n.Queue = "" },
		"not an id":    func(n *FlowNode) { n.Queue = "support),System(true" },
		"priority 0":   func(n *FlowNode) { n.Priority = 0 },
		"priority 11":  func(n *FlowNode) { n.Priority = 11 },
		"after 4":      func(n *FlowNode) { n.After = []int{4} },
		"after 3601":   func(n *FlowNode) { n.After = []int{3601} },
		"after twice":  func(n *FlowNode) { n.After = []int{60, 60} },
		"after eleven": func(n *FlowNode) { n.After = []int{5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15} },
	} {
		node := queueBlock()
		spoil(&node)
		if ValidateFlow(flowOf([]FlowNode{node})) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := ValidateFlow(flowOf([]FlowNode{queueBlock(5, 6, 7, 8, 9, 10, 11, 12, 13, 3600)})); err != nil {
		t.Error(err)
	}
}

func TestAfterEventsAreOutputs(t *testing.T) {
	graph := flowOf([]FlowNode{queueBlock(60), {ID: "p", Type: "play", Sound: "hold-on"}},
		FlowEdge{From: "q", Out: "after:60", To: "p"})
	compileQueues(t, graph)
	graph.Edges[1].Out = "after:45"
	if ValidateFlow(graph) == nil {
		t.Error("an event the block does not have was accepted")
	}
}

func TestUnconnectedExitsInsideABranchReturnToWaiting(t *testing.T) {
	blocks := []FlowNode{
		{ID: "play", Type: "play", Sound: "hold-on"},
		{ID: "ring", Type: "ring", Extensions: []string{"2001"}, Seconds: 20},
		{ID: "menu", Type: "menu", Seconds: 5},
		{ID: "hours", Type: "hours", From: "09:00", To: "18:00", Days: []string{"mon"}, Timezone: "UTC"},
		{ID: "ask", Type: "ask", Digits: 2, Tries: 2, Seconds: 5},
		{ID: "repeat", Type: "repeat", Tries: 2},
		{ID: "if", Type: "if", Check: "caller", Operator: "is", Value: "1"},
		{ID: "call", Type: "call", Line: "0a1b2c3d-0000-4000-8000-000000000001", Number: "600", Seconds: 20},
	}
	line := Outside{Carriers: map[string]bool{blocks[7].Line: true}, Callers: []string{"echopbx_t002_2001"}}
	for _, node := range blocks {
		graph := flowOf([]FlowNode{queueBlock(60), node}, FlowEdge{From: "q", Out: "after:60", To: node.ID})
		got, err := CompileFlow(2, 7, graph, allSoftphones, line, testQueues)
		if err != nil {
			t.Fatal(err)
		}
		if err := VerifyFlowRows(flows2, got); err != nil {
			t.Fatalf("%s: %v", node.Type, err)
		}
		body := blockBody(t, got, "f7n2")
		if !strings.Contains(body, jump("qback")) {
			t.Errorf("%s does not go back to waiting: %s", node.Type, body)
		}
		// Only a call that was placed and answered is over.
		rest := strings.Replace(body, `GotoIf($["${DIALSTATUS}" = "ANSWER"]?`+jump("hangup")+`)`, "", 1)
		if strings.Contains(rest, jump("hangup")) || strings.Contains(rest, "Hangup()") {
			t.Errorf("%s hangs up a waiting caller: %s", node.Type, body)
		}
	}
}

func TestBackIsAJumpToTheReturn(t *testing.T) {
	graph := flowOf([]FlowNode{queueBlock(60), {ID: "p", Type: "play", Sound: "hold-on"}, {ID: "b", Type: "back"}},
		FlowEdge{From: "q", Out: "after:60", To: "p"}, FlowEdge{From: "p", Out: "next", To: "b"})
	got := compileQueues(t, graph)
	if b := blockBody(t, got, "f7n2"); b != "Answer() Playback(hold-on) Goto("+jump("qback")+")" {
		t.Errorf("got %s", b)
	}
	if _, ok := got["f7n3"]; ok {
		t.Error("a back block has rows of its own")
	}
}

func TestARefusedCallInABranchGoesBackToWaiting(t *testing.T) {
	call := FlowNode{ID: "call", Type: "call", Line: "0a1b2c3d-0000-4000-8000-000000000001", Number: "600", Seconds: 20}
	line := Outside{Carriers: map[string]bool{call.Line: true}, Callers: []string{"echopbx_t002_2001"}}
	got, err := CompileFlow(2, 7, flowOf([]FlowNode{queueBlock(60), call}, FlowEdge{From: "q", Out: "after:60", To: "call"}),
		allSoftphones, line, testQueues)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyFlowRows(flows2, got); err != nil {
		t.Fatal(err)
	}
	want := `GotoIf($[${LEN(${BLINDTRANSFER})} > 0]?` + jump("qback") + `) ` +
		`GotoIf($["${CHANNEL(endpoint)}" = "echopbx_t002_2001"]?` + flows2 + `,f7n2,6) ` +
		`Goto(` + jump("qback") + `) ` +
		`Dial(PJSIP/600@` + CarrierEndpoint(call.Line) + `,20,i) ` +
		`GotoIf($["${DIALSTATUS}" = "ANSWER"]?` + jump("hangup") + `) Goto(` + jump("qback") + `)`
	if b := blockBody(t, got, "f7n2"); b != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
}

func TestBackOutsideABranchIsRefused(t *testing.T) {
	for name, graph := range map[string]FlowGraph{
		"back after start":  flowOf([]FlowNode{{ID: "b", Type: "back"}}),
		"leave after start": flowOf([]FlowNode{{ID: "l", Type: "leave"}}),
		"back on nobody": flowOf([]FlowNode{queueBlock(), {ID: "b", Type: "back"}},
			FlowEdge{From: "q", Out: "nobody", To: "b"}),
		"back after leave": flowOf([]FlowNode{queueBlock(60), {ID: "l", Type: "leave"}, {ID: "b", Type: "back"}},
			FlowEdge{From: "q", Out: "after:60", To: "l"}, FlowEdge{From: "l", Out: "next", To: "b"}),
	} {
		if err := ValidateFlow(graph); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestABlockCannotBeInsideAndOutsideABranch(t *testing.T) {
	shared := FlowNode{ID: "p", Type: "play", Sound: "hold-on"}
	for name, graph := range map[string]FlowGraph{
		"full and after": flowOf([]FlowNode{queueBlock(60), shared},
			FlowEdge{From: "q", Out: "full", To: "p"}, FlowEdge{From: "q", Out: "after:60", To: "p"}),
		"back to the queue": flowOf([]FlowNode{queueBlock(60), shared},
			FlowEdge{From: "q", Out: "after:60", To: "p"}, FlowEdge{From: "p", Out: "next", To: "q"}),
		// Entering a queue would give up the turn without saying so.
		"another queue in a branch": flowOf([]FlowNode{queueBlock(60), {ID: "q2", Type: "queue", Queue: backupQueue, Priority: 1}},
			FlowEdge{From: "q", Out: "after:60", To: "q2"}),
	} {
		if err := ValidateFlow(graph); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAfterLeaveThePathIsOrdinaryAgain(t *testing.T) {
	graph := flowOf([]FlowNode{
		queueBlock(60), {ID: "l", Type: "leave"},
		{ID: "q2", Type: "queue", Queue: backupQueue, Priority: 10, After: []int{30}},
		{ID: "p", Type: "play", Sound: "bye"},
	},
		FlowEdge{From: "q", Out: "after:60", To: "l"}, FlowEdge{From: "l", Out: "next", To: "q2"},
		FlowEdge{From: "q2", Out: "full", To: "p"})
	got := compileQueues(t, graph)
	// While the gateway is away the turn cannot be given up, so the caller hears
	// music and it is tried again, without counting another hop.
	leave := func(next string) string {
		return `Stasis(echopbx,leave,7,f7n2) GotoIf($["${STASISSTATUS}" = "FAILED"]?6) Goto(` + jump(next) +
			`) MusicOnHold(default,5) Goto(` + flows2 + `,f7n2,3)`
	}
	if b := blockBody(t, got, "f7n2"); b != leave("f7n3") {
		t.Errorf("leave: %s", b)
	}
	if b := blockBody(t, got, "f7n4"); b != "Answer() Playback(bye) Hangup()" {
		t.Errorf("after leave: %s", b)
	}
	graph.Edges = graph.Edges[:2]
	if b := blockBody(t, compileQueues(t, graph), "f7n2"); b != leave("hangup") {
		t.Errorf("unconnected leave: %s", b)
	}
}

func TestQueueNodesAndExitsAreFoundAgain(t *testing.T) {
	graph := flowOf([]FlowNode{
		{ID: "p", Type: "play", Sound: "welcome"}, queueBlock(60, 120, 180),
		{ID: "full", Type: "hangup"}, {ID: "p2", Type: "play", Sound: "hold-on"}, {ID: "b", Type: "back"},
	},
		FlowEdge{From: "p", Out: "next", To: "q"}, FlowEdge{From: "q", Out: "full", To: "full"},
		FlowEdge{From: "q", Out: "after:60", To: "p2"}, FlowEdge{From: "q", Out: "after:120", To: "b"})

	node, ok := QueueNode(graph, 7, "f7n2")
	if !ok || node.ID != "q" || node.Queue != supportQueue {
		t.Errorf("QueueNode = %+v %v", node, ok)
	}
	for _, exten := range []string{"f7n1", "f8n2", "f7", "qback", "f7n99"} {
		if _, ok := QueueNode(graph, 7, exten); ok {
			t.Errorf("%s is not a queue block", exten)
		}
	}

	nobody, full, unavailable, back, after, ok := QueueExits(2, 7, graph, "q")
	if !ok || nobody != "" || full != jump("f7n3") || unavailable != "" || back != jump("qback") {
		t.Errorf("exits: %q %q %q %q %v", nobody, full, unavailable, back, ok)
	}
	// An event that leads nowhere is no event.
	if !maps.Equal(after, map[int]string{60: jump("f7n4"), 120: jump("qback")}) {
		t.Errorf("after = %v", after)
	}
	if _, _, _, _, _, ok := QueueExits(2, 7, graph, "p"); ok {
		t.Error("a message block has queue exits")
	}
}

func TestDirectAndPhoneCodeRows(t *testing.T) {
	got := QueueRows("echopbx", 4)
	code := func(action string) string {
		return "GotoIf($[${LEN(${BLINDTRANSFER})} > 0]?4) Answer() Stasis(echopbx,member," + action + ",4) Hangup()"
	}
	want := map[string]string{
		"q4": "Answer() Stasis(echopbx,direct,4) Hangup()",
		"j4": code("join"), "l4": code("leave"), "p4": code("pause"),
	}
	if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
		t.Fatalf("extensions %v", got)
	}
	for exten, expected := range want {
		if rows(got[exten]) != expected {
			t.Errorf("%s:\n got %s\nwant %s", exten, rows(got[exten]), expected)
		}
	}
	if err := VerifyFlowRows(flows2, got); err != nil {
		t.Error(err)
	}
}

func TestOnlyTheseStasisRowsAreAllowed(t *testing.T) {
	for name, app := range map[string]Application{
		"member leg":        {App: "Stasis", AppData: "x,attempt,1"},
		"extra argument":    {App: "Stasis", AppData: "a,back,extra"},
		"no arguments":      {App: "Stasis", AppData: "a"},
		"unknown action":    {App: "Stasis", AppData: "a,member,remove,1"},
		"caller's variable": {App: "Stasis", AppData: "a,direct,${CALLERID(num)}"},
		"other music":       {App: "MusicOnHold", AppData: "default"},
		"forever":           {App: "MusicOnHold", AppData: "default,99999"},
		"other status":      {App: "GotoIf", AppData: `$["${STASISSTATUS}" = "SUCCESS"]?4`},
		"other row":         {App: "GotoIf", AppData: `$["${STASISSTATUS}" = "FAILED"]?1`},
		"goto a priority":   {App: "Goto", AppData: "4"},
	} {
		app.Priority = 1
		if VerifyFlowRows(flows2, map[string][]Application{"qback": {app}}) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for _, exten := range []string{"q", "x4", "qback2", "_q."} {
		if VerifyFlowRows(flows2, map[string][]Application{exten: {{Priority: 1, App: "Hangup"}}}) == nil {
			t.Errorf("extension %s was accepted", exten)
		}
	}
}
