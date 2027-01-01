package dialplan

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// A queue block hands the call to the gateway with Stasis(). Its events run as
// ordinary flow blocks, which end by going back to waiting (qback) or by
// leaving the queue.

const (
	// queueBack is the extension of a flow context that returns a caller to
	// waiting.
	queueBack   = "qback"
	afterOutput = "after:"
	maxAfter    = 10
)

// QueueRefs is what a flow needs to use queues: the ARI application and the key
// of each of the tenant's queues.
type QueueRefs struct {
	App  string
	Keys map[string]int // queue id → key
}

func validateQueueBlock(node FlowNode) error {
	if !lineIDPattern.MatchString(node.Queue) {
		return invalid("choose the queue callers are sent to")
	}
	if node.Priority < 1 || node.Priority > 10 {
		return invalid("a queue priority is 1 to 10")
	}
	if len(node.After) > maxAfter {
		return invalid("a queue block can have at most 10 timed events")
	}
	for i, seconds := range node.After {
		if seconds < 5 || seconds > 3600 || slices.Contains(node.After[:i], seconds) {
			return invalid("timed events are 5 to 3600 seconds of waiting, each time once")
		}
	}
	return nil
}

// branchBlocks reports which blocks run inside an event branch, where the
// caller still holds a turn. A branch starts at an event of a queue block and
// ends at a leave block. A block is either in a branch or not, never both.
func branchBlocks(graph FlowGraph) (map[string]bool, error) {
	types := map[string]string{}
	start := ""
	for _, node := range graph.Nodes {
		types[node.ID] = node.Type
		if node.Type == "start" {
			start = node.ID
		}
	}
	type visit struct {
		id     string
		inside bool
	}
	seen := map[visit]bool{}
	next := []visit{{id: start}}
	inside := map[string]bool{}
	for len(next) > 0 {
		v := next[len(next)-1]
		next = next[:len(next)-1]
		if seen[v] {
			continue
		}
		seen[v] = true
		if seen[visit{v.id, !v.inside}] {
			return nil, invalid("a block cannot be reached both from a queue event and from outside one")
		}
		switch kind := types[v.id]; {
		case v.inside:
			if kind == "queue" {
				return nil, invalid("leave the queue before sending the caller to a queue again")
			}
			inside[v.id] = true
		case kind == "back" || kind == "leave":
			return nil, invalid("back to waiting and leave queue only follow a queue event")
		}
		for _, edge := range graph.Edges {
			if edge.From == v.id {
				event := types[v.id] == "queue" && strings.HasPrefix(edge.Out, afterOutput)
				next = append(next, visit{edge.To, types[v.id] != "leave" && (v.inside || event)})
			}
		}
	}
	return inside, nil
}

// blockNames gives every block its extension: blocks are numbered in order,
// and back blocks all are the one return.
func blockNames(key int, graph FlowGraph) map[string]string {
	name := map[string]string{}
	n := 0
	for _, node := range graph.Nodes {
		if node.Type == "start" {
			continue
		}
		n++
		name[node.ID] = fmt.Sprintf("%sn%d", FlowEntry(key), n)
		if node.Type == "back" {
			name[node.ID] = queueBack
		}
	}
	return name
}

// exitNames maps "block output" to the extension its line leads to.
func exitNames(graph FlowGraph, name map[string]string) map[string]string {
	exits := map[string]string{}
	for _, edge := range graph.Edges {
		exits[edge.From+" "+edge.Out] = name[edge.To]
	}
	return exits
}

// QueueNode finds the queue block behind an extension of flow key.
func QueueNode(graph FlowGraph, key int, exten string) (FlowNode, bool) {
	name := blockNames(key, graph)
	for _, node := range graph.Nodes {
		if node.Type == "queue" && name[node.ID] == exten {
			return node, true
		}
	}
	return FlowNode{}, false
}

// QueueExits says where a queue block sends its callers, each written as
// "context,extension,1". An exit with no line is empty, which hangs up; an
// event with no line is left out. back is where a caller is sent to return to
// waiting.
func QueueExits(tenantNumber, key int, graph FlowGraph, nodeID string) (nobody, full, unavailable, back string, after map[int]string, ok bool) {
	i := slices.IndexFunc(graph.Nodes, func(n FlowNode) bool { return n.ID == nodeID && n.Type == "queue" })
	if i < 0 {
		return "", "", "", "", nil, false
	}
	exits := exitNames(graph, blockNames(key, graph))
	label := func(exten string) string {
		if exten == "" {
			return ""
		}
		return FlowContext(tenantNumber) + "," + exten + ",1"
	}
	at := func(output string) string { return label(exits[nodeID+" "+output]) }
	after = map[int]string{}
	for _, seconds := range graph.Nodes[i].After {
		if to := at(afterOutput + strconv.Itoa(seconds)); to != "" {
			after[seconds] = to
		}
	}
	return at("nobody"), at("full"), at("unavailable"), label(queueBack), after, true
}

// rowsOf numbers applications from priority 1.
func rowsOf(apps ...Application) []Application {
	for i := range apps {
		apps[i].Priority = i + 1
	}
	return apps
}

// QueueRows are a queue's own extensions in the flow context: q<key> for its
// number, and j<key>, l<key> and p<key> for the phone codes that join, leave
// and pause.
func QueueRows(app string, queueKey int) map[string][]Application {
	key := strconv.Itoa(queueKey)
	out := map[string][]Application{"q" + key: rowsOf(
		Application{App: "Answer"},
		Application{App: "Stasis", AppData: app + ",direct," + key},
		Application{App: "Hangup"},
	)}
	for exten, action := range map[string]string{"j": "join", "l": "leave", "p": "pause"} {
		out[exten+key] = rowsOf(
			// A blind transfer would change the queues of someone else's phone.
			Application{App: "GotoIf", AppData: "$[${LEN(${BLINDTRANSFER})} > 0]?4"},
			Application{App: "Answer"},
			Application{App: "Stasis", AppData: app + ",member," + action + "," + key},
			Application{App: "Hangup"},
		)
	}
	return out
}

// BackRows is the return to waiting. While the gateway is away the caller hears
// music and it is tried again; a call the gateway hands back has no turn left,
// and ends.
func BackRows(app string) map[string][]Application {
	return map[string][]Application{queueBack: rowsOf(
		Application{App: "Stasis", AppData: app + ",back"},
		Application{App: "GotoIf", AppData: `$["${STASISSTATUS}" = "FAILED"]?4`},
		Application{App: "Hangup"},
		Application{App: "MusicOnHold", AppData: "default,5"},
		Application{App: "Goto", AppData: "1"},
	)}
}
