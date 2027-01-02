package dialplan

import (
	"errors"
	"testing"
)

func TestFlowRefusesDotDot(t *testing.T) {
	const path = "custom/../echopbx/t002/x"
	for name, node := range map[string]FlowNode{
		"play":          {ID: "n", Type: "play", Sound: path},
		"menu":          {ID: "n", Type: "menu", Sound: path, Seconds: 5},
		"ask":           {ID: "n", Type: "ask", Sound: path, Digits: 1, Tries: 1, Seconds: 5},
		"invalid sound": {ID: "n", Type: "ask", InvalidSound: path, Digits: 1, Tries: 1, Seconds: 5},
		// A block that plays nothing still may not store such a name.
		"unused field": {ID: "n", Type: "hangup", Sound: path},
	} {
		graph := FlowGraph{Nodes: []FlowNode{{ID: "start", Type: "start"}, node}}
		if err := ValidateFlow(graph); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFlowRowsRefuseDotDot(t *testing.T) {
	const path = "custom/../echopbx/t002/x"
	for app, data := range map[string]string{"Playback": path, "Read": "ECHOPBX_D," + path + ",1,,1,5"} {
		rows := map[string][]Application{"f1n1": {{Priority: 1, App: app, AppData: data}}}
		if err := VerifyFlowRows("echopbx-t001-flows", rows); err == nil {
			t.Errorf("%s %s was accepted", app, data)
		}
	}
}
