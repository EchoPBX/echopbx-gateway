package dialplan

import (
	"fmt"
	"strings"
	"testing"
)

func allSoftphones(number string) (string, bool, bool, error) {
	if number == "999" {
		return "", false, false, nil // no such extension any more
	}
	return "echopbx_" + number, true, number == "2002", nil
}

func sample() FlowGraph {
	return FlowGraph{
		Nodes: []FlowNode{
			{ID: "start", Type: "start"},
			{ID: "hours", Type: "hours", From: "09:00", To: "18:00", Days: []string{"mon", "tue", "fri"}, Timezone: "Europe/Madrid"},
			{ID: "menu", Type: "menu", Sound: "custom/welcome", Seconds: 5},
			{ID: "ring", Type: "ring", Extensions: []string{"2001", "2002"}, Seconds: 25},
			{ID: "closed", Type: "play", Sound: "vm-goodbye"},
		},
		Edges: []FlowEdge{
			{From: "start", Out: "next", To: "hours"},
			{From: "hours", Out: "open", To: "menu"},
			{From: "hours", Out: "closed", To: "closed"},
			{From: "menu", Out: "1", To: "ring"},
			{From: "menu", Out: "none", To: "ring"},
			{From: "ring", Out: "noanswer", To: "menu"},
		},
	}
}

func rows(apps []Application) string {
	var out []string
	for _, a := range apps {
		out = append(out, a.App+"("+a.AppData+")")
	}
	return strings.Join(out, " ")
}

func TestAFlowCompilesToOneExtensionPerBlock(t *testing.T) {
	got, err := CompileFlow(2, 7, sample(), allSoftphones, Outside{}, QueueRefs{})
	if err != nil {
		t.Fatal(err)
	}
	const c = "echopbx-t002-flows"
	want := map[string]string{
		"f7":   "Goto(" + c + ",f7n1,1)",
		"f7n1": "GotoIfTime(09:00-18:00,mon&tue&fri,*,*,Europe/Madrid?" + c + ",f7n2,1) Goto(" + c + ",f7n4,1)",
		"f7n2": `Answer() Read(ECHOPBX_D,custom/welcome,1,,1,5) GotoIf($["${ECHOPBX_D}" = "1"]?` + c + `,f7n3,1) Goto(` + c + `,f7n3,1)`,
		"f7n3": "Dial(PJSIP/echopbx_2001&PJSIP/echopbx_2002&PJSIP/echopbx_2002_sip,25,i) Goto(" + c + ",f7n2,1)",
		"f7n4": "Answer() Playback(vm-goodbye) Hangup()",
	}
	for exten, expected := range want {
		apps := got[exten]
		// Every block first counts the hop, so a drawn loop ends.
		if strings.HasPrefix(exten, "f7n") {
			if len(apps) < 2 || apps[0].AppData != "ECHOPBX_H=$[0${ECHOPBX_H}+1]" || apps[1].AppData != `$[${ECHOPBX_H} > 200]?`+c+`,hangup,1` {
				t.Fatalf("%s has no hop limit: %s", exten, rows(apps))
			}
			apps = apps[2:]
		}
		if rows(apps) != expected {
			t.Errorf("%s:\n got %s\nwant %s", exten, rows(apps), expected)
		}
	}
	if rows(got["hangup"]) != "Hangup()" || len(got) != len(want)+1 {
		t.Errorf("extensions: %v", got)
	}
	if err := VerifyFlowRows("echopbx-t002-flows", got); err != nil {
		t.Errorf("the compiler's own rows are refused: %v", err)
	}
}

func TestARingWithNobodyLeftGoesStraightOn(t *testing.T) {
	graph := FlowGraph{Nodes: []FlowNode{{ID: "start", Type: "start"}, {ID: "r", Type: "ring", Extensions: []string{"999"}, Seconds: 20}},
		Edges: []FlowEdge{{From: "start", Out: "next", To: "r"}}}
	got, err := CompileFlow(1, 3, graph, allSoftphones, Outside{}, QueueRefs{})
	if err != nil {
		t.Fatal(err)
	}
	if body := rows(got["f3n1"][2:]); body != "Goto(echopbx-t001-flows,hangup,1)" {
		t.Errorf("got %s", body)
	}
}

func TestFlowsThatCannotBePublishedAreRefused(t *testing.T) {
	bad := map[string]func(*FlowGraph){
		"no start":                 func(g *FlowGraph) { g.Nodes = g.Nodes[1:] },
		"unknown block":            func(g *FlowGraph) { g.Nodes[3].Type = "system" },
		"sound with a command":     func(g *FlowGraph) { g.Nodes[4].Sound = "a),System(rm" },
		"ring with nobody":         func(g *FlowGraph) { g.Nodes[3].Extensions = nil },
		"number that is a channel": func(g *FlowGraph) { g.Nodes[3].Extensions = []string{"PJSIP/x@twilio"} },
		"bad time":                 func(g *FlowGraph) { g.Nodes[1].From = "25:00" },
		"bad day":                  func(g *FlowGraph) { g.Nodes[1].Days = []string{"funday"} },
		"bad time zone":            func(g *FlowGraph) { g.Nodes[1].Timezone = "x?y" },
		"exit the block lacks":     func(g *FlowGraph) { g.Edges[5].Out = "busy" },
		"two targets for one exit": func(g *FlowGraph) { g.Edges = append(g.Edges, FlowEdge{From: "start", Out: "next", To: "ring"}) },
		"edge to nothing":          func(g *FlowGraph) { g.Edges[0].To = "gone" },
		"two blocks, one id":       func(g *FlowGraph) { g.Nodes[4].ID = "ring" },
	}
	for name, spoil := range bad {
		graph := sample()
		spoil(&graph)
		if _, err := CompileFlow(1, 1, graph, allSoftphones, Outside{}, QueueRefs{}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestOnlyFlowRowsGoIntoAFlowContext(t *testing.T) {
	for name, app := range map[string]Application{
		"outside dial": {Priority: 1, App: "Dial", AppData: "PJSIP/112@8000000000,30,i"},
		"shell":        {Priority: 1, App: "System", AppData: "true"},
		"escape":       {Priority: 1, App: "Goto", AppData: "echopbx-t001-internal,_0X.,1"},
	} {
		if VerifyFlowRows("echopbx-t001-flows", map[string][]Application{"f1": {app}}) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if VerifyFlowRows("echopbx-internal", nil) == nil {
		t.Error("a phone context was accepted")
	}
}

func TestRingingManyPeopleFitsAsterisksRows(t *testing.T) {
	var people []string
	for i := range 20 {
		people = append(people, fmt.Sprintf("%d", 2001+i))
	}
	graph := FlowGraph{Nodes: []FlowNode{{ID: "start", Type: "start"}, {ID: "r", Type: "ring", Extensions: people, Seconds: 20}},
		Edges: []FlowEdge{{From: "start", Out: "next", To: "r"}}}
	got, err := CompileFlow(999, 1, graph, func(n string) (string, bool, bool, error) { return "echopbx_t999_" + n, true, true, nil }, Outside{}, QueueRefs{})
	if err != nil {
		t.Fatal(err)
	}
	// Asterisk's appdata column holds 256 characters.
	rung := 0
	for _, app := range got["f1n1"] {
		if len(app.AppData) > 256 {
			t.Errorf("%s is %d characters", app.App, len(app.AppData))
		}
		rung += strings.Count(app.AppData, "PJSIP/")
	}
	if rung != 40 || !strings.Contains(rows(got["f1n1"]), "Dial(${ECHOPBX_T},20,i)") {
		t.Errorf("rang %d devices: %s", rung, rows(got["f1n1"]))
	}
	if err := VerifyFlowRows("echopbx-t999-flows", got); err != nil {
		t.Error(err)
	}
}
