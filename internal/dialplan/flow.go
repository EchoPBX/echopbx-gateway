package dialplan

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A call flow is a graph of blocks drawn in the console. Each block compiles to
// one extension of the tenant's flow context, and the lines between them to
// Gotos, so any shape that can be drawn can be run.

// flowTarget is one device a flow may ring.
const flowTarget = `PJSIP/echopbx_(t[0-9]{3}_)?[0-9]{2,12}(_sip)?`

const (
	maxFlowNodes = 60
	// maxHops ends a call that keeps going round a loop.
	maxHops     = 200
	flowHangup  = "hangup"
	flowContext = `^echopbx-t[0-9]{3}-flows$`
)

type FlowNode struct {
	ID   string  `json:"id"`
	Type string  `json:"type"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	// Extensions are the numbers a ring block rings together.
	Extensions []string `json:"extensions,omitempty"`
	// Seconds is how long a ring block rings or a menu waits for a key.
	Seconds int    `json:"seconds,omitempty"`
	Sound   string `json:"sound,omitempty"`
	// From, To, Days and Timezone are when an hours block is open.
	From     string   `json:"from,omitempty"`
	To       string   `json:"to,omitempty"`
	Days     []string `json:"days,omitempty"`
	Timezone string   `json:"timezone,omitempty"`
	// Digits, Tries and InvalidSound shape an ask block; a repeat block uses
	// Tries as the number of times round.
	Digits       int    `json:"digits,omitempty"`
	Tries        int    `json:"tries,omitempty"`
	InvalidSound string `json:"invalidSound,omitempty"`
	// Variable is where an ask block stores a good entry, and what an if block
	// looks at.
	Variable string `json:"variable,omitempty"`
	// Check, Operator and Value are what an if block asks.
	Check    string `json:"check,omitempty"`
	Operator string `json:"operator,omitempty"`
	Value    string `json:"value,omitempty"`
	// Line, Number and CallerID say how a call block dials outside. {name} in
	// the caller ID stands for the variable of that name.
	Line     string `json:"line,omitempty"`
	Number   string `json:"number,omitempty"`
	CallerID string `json:"callerId,omitempty"`
	// Queue, Priority and After shape a queue block. After are the seconds of
	// waiting at which its events run.
	Queue    string `json:"queue,omitempty"`
	Priority int    `json:"priority,omitempty"`
	After    []int  `json:"after,omitempty"`
}

// Outside is what a flow needs to call out: the endpoints allowed to, and the
// tenant's own lines.
type Outside struct {
	Callers  []string
	Carriers map[string]bool
}

// variableName is the variable a block names. Flows saved before variables had
// names use "digits".
func (n FlowNode) variableName() string {
	if n.Variable == "" {
		return "digits"
	}
	return n.Variable
}

// stored reads a variable's digits.
func stored(name string) string { return "${FILTER(0-9,${ECHOPBX_V_" + name + "})}" }

// CarrierEndpoint is the Asterisk id of an outside line that calls go out on.
func CarrierEndpoint(lineID string) string {
	id := strings.ReplaceAll(strings.ToLower(lineID), "-", "")
	return "echopbx_c" + id[:min(20, len(id))]
}

// DialsOutside reports whether a flow can place an outside call.
func DialsOutside(graph FlowGraph) bool {
	return slices.ContainsFunc(graph.Nodes, func(n FlowNode) bool { return n.Type == "call" })
}

type FlowEdge struct {
	From string `json:"from"`
	Out  string `json:"out"`
	To   string `json:"to"`
}

type FlowGraph struct {
	Nodes []FlowNode `json:"nodes"`
	Edges []FlowEdge `json:"edges"`
}

var flowOutputs = map[string][]string{
	"start": {"next"}, "ring": {"noanswer"}, "play": {"next"}, "hours": {"open", "closed"},
	"menu": {"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "none"}, "hangup": {},
	"ask": {"ok", "failed"}, "repeat": {"again", "done"}, "if": {"yes", "no"}, "call": {"noanswer"},
	"queue": {"nobody", "full", "unavailable"}, "back": {}, "leave": {"next"},
}

// outputs are a block's exits; a queue block also has one per event.
func (n FlowNode) outputs() []string {
	out := flowOutputs[n.Type]
	if n.Type == "queue" {
		out = slices.Clone(out)
		for _, seconds := range n.After {
			out = append(out, afterOutput+strconv.Itoa(seconds))
		}
	}
	return out
}

var (
	flowContextPattern = regexp.MustCompile(flowContext)
	flowIDPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
	flowNumberPattern  = regexp.MustCompile(`^[0-9]{2,12}$`)
	timePattern        = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	zonePattern        = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+/-]{0,40}$`)
	digitsPattern      = regexp.MustCompile(`^\+?[0-9]{1,20}$`)
	callerIDPattern    = regexp.MustCompile(`^\+?[0-9]{0,20}(\{[a-z][a-z0-9_]{0,19}\}[0-9]{0,20}){0,4}$`)
	variablePattern    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,19}$`)
	placeholderPattern = regexp.MustCompile(`\{([a-z0-9_]+)\}`)
	lineIDPattern      = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	weekdays           = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
)

// FlowContext is where a tenant's flows run. Only EchoPBX writes it: phones are
// not in it, and only its call blocks dial outside.
func FlowContext(tenantNumber int) string { return fmt.Sprintf("echopbx-t%03d-flows", tenantNumber) }

func IsFlowContext(name string) bool { return flowContextPattern.MatchString(name) }

// FlowEntry is the extension a call enters a flow at.
func FlowEntry(key int) string { return "f" + strconv.Itoa(key) }

// FlowJump sends a call into a flow from a phone context or a line.
func FlowJump(tenantNumber, key int) string {
	return fmt.Sprintf("%s,%s,1", FlowContext(tenantNumber), FlowEntry(key))
}

// Devices reports an extension's endpoint and which of its devices are on. An
// extension that no longer exists has no endpoint.
type Devices func(number string) (endpointID string, softphone, external bool, err error)

// ValidateFlow checks that a graph can be compiled.
func ValidateFlow(graph FlowGraph) error {
	if len(graph.Nodes) > maxFlowNodes {
		return invalid("a flow can have at most 60 blocks")
	}
	nodes := map[string]FlowNode{}
	starts := 0
	saved := map[string]bool{}
	for _, node := range graph.Nodes {
		if node.Type == "ask" {
			saved[node.variableName()] = true
		}
	}
	for _, node := range graph.Nodes {
		if !flowIDPattern.MatchString(node.ID) || nodes[node.ID].Type != "" {
			return invalid("every block needs its own id")
		}
		if _, known := flowOutputs[node.Type]; !known {
			return invalid("unknown block " + strconv.Quote(node.Type))
		}
		nodes[node.ID] = node
		// ".." would reach out of the tenant's own sound folder. Every block is
		// checked, whether or not it plays anything.
		if strings.Contains(node.Sound, "..") || strings.Contains(node.InvalidSound, "..") {
			return invalid(`a sound name cannot contain ".."`)
		}
		switch node.Type {
		case "start":
			starts++
		case "ring":
			if len(node.Extensions) == 0 || len(node.Extensions) > 20 || slices.ContainsFunc(node.Extensions, func(n string) bool { return !flowNumberPattern.MatchString(n) }) {
				return invalid("choose who a ring block rings")
			}
			if node.Seconds < 5 || node.Seconds > 120 {
				return invalid("ring for 5 to 120 seconds")
			}
		case "play":
			if !mediaPattern.MatchString(node.Sound) {
				return invalid("a message block needs a sound name without spaces")
			}
		case "menu":
			if node.Sound != "" && !mediaPattern.MatchString(node.Sound) {
				return invalid("a menu's sound name cannot have spaces")
			}
			if node.Seconds < 1 || node.Seconds > 30 {
				return invalid("a menu waits 1 to 30 seconds")
			}
		case "ask":
			// "caller" already means the caller's number.
			if !variablePattern.MatchString(node.variableName()) || node.variableName() == "caller" {
				return invalid("name a variable with lower-case letters, digits or _, starting with a letter; not “caller”")
			}
			for _, sound := range []string{node.Sound, node.InvalidSound} {
				if sound != "" && !mediaPattern.MatchString(sound) {
					return invalid("a sound name cannot have spaces")
				}
			}
			if node.Digits < 1 || node.Digits > 20 {
				return invalid("ask for 1 to 20 digits")
			}
			if node.Tries < 1 || node.Tries > 10 {
				return invalid("allow 1 to 10 tries")
			}
			if node.Seconds < 1 || node.Seconds > 30 {
				return invalid("wait 1 to 30 seconds for the digits")
			}
		case "repeat":
			if node.Tries < 1 || node.Tries > 20 {
				return invalid("repeat 1 to 20 times")
			}
		case "if":
			if node.Check == "variable" && !saved[node.variableName()] {
				return invalid("no block saves the variable " + strconv.Quote(node.variableName()))
			}
			if (node.Check != "variable" && node.Check != "caller") || (node.Operator != "is" && node.Operator != "starts") || !digitsPattern.MatchString(node.Value) {
				return invalid("say what a check block compares with: digits, with an optional + in front")
			}
		case "call":
			if !lineIDPattern.MatchString(node.Line) {
				return invalid("choose the line a call goes out on")
			}
			if !digitsPattern.MatchString(node.Number) {
				return invalid("enter the number to call: digits, with an optional + in front")
			}
			if !callerIDPattern.MatchString(node.CallerID) {
				return invalid("a caller ID is digits, with an optional + in front and up to four {variables}")
			}
			for _, match := range placeholderPattern.FindAllStringSubmatch(node.CallerID, -1) {
				if !saved[match[1]] {
					return invalid("no block saves the variable " + strconv.Quote(match[1]))
				}
			}
			if node.Seconds < 5 || node.Seconds > 120 {
				return invalid("let it ring for 5 to 120 seconds")
			}
		case "queue":
			if err := validateQueueBlock(node); err != nil {
				return err
			}
		case "hours":
			if !timePattern.MatchString(node.From) || !timePattern.MatchString(node.To) {
				return invalid("opening hours need a start and an end time, such as 09:00")
			}
			if len(node.Days) == 0 || slices.ContainsFunc(node.Days, func(d string) bool { return !slices.Contains(weekdays, d) }) {
				return invalid("choose the days that are open")
			}
			if _, err := time.LoadLocation(node.Timezone); err != nil || !zonePattern.MatchString(node.Timezone) {
				return invalid("unknown time zone")
			}
		}
	}
	if starts != 1 {
		return invalid("a flow has exactly one start")
	}
	used := map[string]bool{}
	for _, edge := range graph.Edges {
		from, to := nodes[edge.From], nodes[edge.To].Type
		if from.Type == "" || to == "" || to == "start" || !slices.Contains(from.outputs(), edge.Out) {
			return invalid("a connection joins blocks that cannot be joined")
		}
		if used[edge.From+" "+edge.Out] {
			return invalid("an exit can only lead to one block")
		}
		used[edge.From+" "+edge.Out] = true
	}
	_, err := branchBlocks(graph)
	return err
}

// CompileFlow builds the extensions of one flow. Ids from the console never
// reach Asterisk: blocks are numbered in order.
func CompileFlow(tenantNumber, key int, graph FlowGraph, devices Devices, outside Outside, queues QueueRefs) (map[string][]Application, error) {
	if err := ValidateFlow(graph); err != nil {
		return nil, err
	}
	inside, err := branchBlocks(graph)
	if err != nil {
		return nil, err
	}
	name := blockNames(key, graph)
	exits := exitNames(graph, name)
	context := FlowContext(tenantNumber)
	label := func(exten string) string {
		if exten == "" {
			exten = flowHangup
		}
		return context + "," + exten + ",1"
	}
	out := map[string][]Application{flowHangup: {{Priority: 1, App: "Hangup"}}}
	index := 0
	for _, node := range graph.Nodes {
		var apps []Application
		add := func(app, data string) {
			apps = append(apps, Application{Priority: len(apps) + 1, App: app, AppData: data})
		}
		// Inside an event branch a line that was not drawn goes back to waiting.
		exit := func(output string) string {
			to := exits[node.ID+" "+output]
			// What follows a leave block has no turn to go back to.
			if to == "" && inside[node.ID] && node.Type != "leave" {
				to = queueBack
			}
			return label(to)
		}
		if node.Type == "start" {
			add("Goto", exit("next"))
			out[FlowEntry(key)] = apps
			continue
		}
		index++
		// A back block is the return itself: lines to it jump straight there.
		if node.Type == "back" {
			continue
		}
		// at is a row of this block, to jump back or ahead to.
		at := func(priority int) string { return fmt.Sprintf("%s,%s,%d", context, name[node.ID], priority) }
		add("Set", "ECHOPBX_H=$[0${ECHOPBX_H}+1]")
		add("GotoIf", fmt.Sprintf("$[${ECHOPBX_H} > %d]?%s", maxHops, label(flowHangup)))
		switch node.Type {
		case "ring":
			var targets []string
			for _, number := range node.Extensions {
				endpoint, softphone, external, err := devices(number)
				if err != nil {
					return nil, err
				}
				if endpoint != "" && softphone {
					targets = append(targets, "PJSIP/"+endpoint)
				}
				if endpoint != "" && external {
					targets = append(targets, "PJSIP/"+ExternalEndpoint(endpoint))
				}
			}
			if len(targets) > 0 {
				dial := strings.Join(targets, "&")
				// A long list is built up in a variable, a few targets a row,
				// because Asterisk's rows are short.
				if len(dial) > 200 {
					before := ""
					for group := range slices.Chunk(targets, 6) {
						add("Set", "ECHOPBX_T="+before+strings.Join(group, "&"))
						before = "${ECHOPBX_T}&"
					}
					dial = "${ECHOPBX_T}"
				}
				add("Dial", fmt.Sprintf("%s,%d,i", dial, node.Seconds))
			}
			add("Goto", exit("noanswer"))
		case "play":
			add("Answer", "")
			add("Playback", node.Sound)
			if next := exit("next"); next == label(flowHangup) {
				add("Hangup", "")
			} else {
				add("Goto", next)
			}
		case "menu":
			add("Answer", "")
			add("Read", fmt.Sprintf("ECHOPBX_D,%s,1,,1,%d", node.Sound, node.Seconds))
			for _, digit := range flowOutputs["menu"][:10] {
				if exits[node.ID+" "+digit] != "" {
					add("GotoIf", fmt.Sprintf(`$["${ECHOPBX_D}" = "%s"]?%s`, digit, exit(digit)))
				}
			}
			add("Goto", exit("none"))
		case "hours":
			add("GotoIfTime", fmt.Sprintf("%s-%s,%s,*,*,%s?%s", node.From, node.To, strings.Join(node.Days, "&"), node.Timezone, exit("open")))
			add("Goto", exit("closed"))
		case "hangup":
			add("Hangup", "")
		case "queue":
			_, ok := queues.Keys[node.Queue]
			if !ok || queues.App == "" {
				return nil, invalid("a queue block uses a queue that is not there")
			}
			add("Answer", "")
			add("Stasis", fmt.Sprintf("%s,queue,%d,%s", queues.App, key, name[node.ID]))
			// Reached when Stasis fails, and when the gateway cannot read the
			// queue's exits and hands the call back.
			add("Goto", exit("unavailable"))
			maps.Copy(out, BackRows(queues.App))
		case "leave":
			again := len(apps) + 1
			add("Stasis", fmt.Sprintf("%s,leave,%d,%s", queues.App, key, name[node.ID]))
			// With the gateway away the turn is still open, and going on would let
			// it pull the caller back later: wait with music and try again.
			add("GotoIf", fmt.Sprintf(`$["${STASISSTATUS}" = "FAILED"]?%d`, again+3))
			add("Goto", exit("next"))
			add("MusicOnHold", "default,5")
			add("Goto", at(again))
		case "ask":
			add("Answer", "")
			add("Wait", "1")
			add("Set", "ECHOPBX_TRY=0")
			again := len(apps) + 1
			add("Set", "ECHOPBX_TRY=$[${ECHOPBX_TRY}+1]")
			add("Read", fmt.Sprintf("ECHOPBX_C,%s,%d,,1,%d", node.Sound, node.Digits, node.Seconds))
			// The store comes after the retry rows.
			store := len(apps) + 4
			if node.InvalidSound != "" {
				store++
			}
			add("GotoIf", fmt.Sprintf(`$[${LEN(${ECHOPBX_C})} = %d & "${FILTER(0-9,${ECHOPBX_C})}" = "${ECHOPBX_C}"]?%s`, node.Digits, at(store)))
			add("GotoIf", fmt.Sprintf("$[${ECHOPBX_TRY} >= %d]?%s", node.Tries, exit("failed")))
			if node.InvalidSound != "" {
				add("Playback", node.InvalidSound)
			}
			add("Goto", at(again))
			add("Set", "ECHOPBX_V_"+node.variableName()+"=${FILTER(0-9,${ECHOPBX_C})}")
			add("Goto", exit("ok"))
		case "repeat":
			count := fmt.Sprintf("ECHOPBX_R%d", index)
			add("Set", fmt.Sprintf("%s=$[0${%s}+1]", count, count))
			add("GotoIf", fmt.Sprintf("$[${%s} <= %d]?%s", count, node.Tries, exit("again")))
			// Reaching the block again later starts a new round.
			add("Set", count+"=0")
			add("Goto", exit("done"))
		case "if":
			source := stored(node.variableName())
			if node.Check == "caller" {
				source = "${FILTER(0-9+,${CALLERID(num)})}"
			}
			if node.Operator == "starts" {
				source = fmt.Sprintf("%s:0:%d}", strings.TrimSuffix(source, "}"), len(node.Value))
			}
			// The x keeps an empty value from breaking the expression.
			add("GotoIf", fmt.Sprintf(`$["x%s" = "x%s"]?%s`, source, node.Value, exit("yes")))
			add("Goto", exit("no"))
		case "call":
			if !outside.Carriers[node.Line] {
				return nil, invalid("a call block uses a line that is not there")
			}
			// As for outside calls dialled from a phone: a transfer could bring
			// anyone's call here, so the channel's own endpoint is checked.
			// A refused caller who still has a turn goes back to waiting.
			refused := label(flowHangup)
			if inside[node.ID] {
				refused = label(queueBack)
			}
			add("GotoIf", "$[${LEN(${BLINDTRANSFER})} > 0]?"+refused)
			start := len(apps) + len(outside.Callers) + 2
			for _, caller := range outside.Callers {
				if !callerPattern.MatchString(caller) {
					return nil, invalid("not an extension endpoint")
				}
				add("GotoIf", fmt.Sprintf(`$["${CHANNEL(endpoint)}" = "%s"]?%s`, caller, at(start)))
			}
			if inside[node.ID] {
				add("Goto", refused)
			} else {
				add("Hangup", "")
			}
			if node.CallerID != "" {
				shown := placeholderPattern.ReplaceAllStringFunc(node.CallerID, func(p string) string { return stored(p[1 : len(p)-1]) })
				add("Set", "CALLERID(num)="+shown)
				add("Set", "CALLERID(name)="+shown)
			}
			add("Dial", fmt.Sprintf("PJSIP/%s@%s,%d,i", node.Number, CarrierEndpoint(node.Line), node.Seconds))
			add("GotoIf", `$["${DIALSTATUS}" = "ANSWER"]?`+label(flowHangup))
			add("Goto", exit("noanswer"))
		}
		out[name[node.ID]] = apps
	}
	return out, nil
}

// flowRows is everything CompileFlow writes. Anything else is refused at the
// Realtime write, so no other code can put rows in a flow context.
var flowRows = func() map[string]*regexp.Regexp {
	const (
		// jump is a row of the same context.
		jump    = `echopbx-t[0-9]{3}-flows,(f[0-9]+n[0-9]+|hangup|qback),[0-9]{1,3}`
		app     = `[A-Za-z0-9_.-]{1,64}`
		block   = `[0-9]{1,9},f[0-9]+n[0-9]+`
		sound   = `[A-Za-z0-9][A-Za-z0-9_./-]{0,63}`
		entered = `\$\{FILTER\(0-9,\$\{ECHOPBX_C\}\)\}`
		saved   = `\$\{FILTER\(0-9,\$\{ECHOPBX_V_[a-z][a-z0-9_]{0,19}\}\)\}`
		targets = flowTarget + `(&` + flowTarget + `)*`
	)
	exactly := func(alternatives ...string) *regexp.Regexp {
		return regexp.MustCompile(`^(` + strings.Join(alternatives, "|") + `)$`)
	}
	conditions := []string{
		`\$\{ECHOPBX_H\} > 200`,
		`"\$\{ECHOPBX_D\}" = "[0-9]"`,
		`\$\{LEN\(\$\{ECHOPBX_C\}\)\} = [0-9]{1,2} & "` + entered + `" = "\$\{ECHOPBX_C\}"`,
		`\$\{ECHOPBX_TRY\} >= [0-9]{1,2}`,
		`\$\{ECHOPBX_R[0-9]+\} <= [0-9]{1,2}`,
		`"x(` + saved + `|\$\{FILTER\(0-9,\$\{ECHOPBX_V_[a-z][a-z0-9_]{0,19}\}\):0:[0-9]{1,2}\}|\$\{FILTER\(0-9\+,\$\{CALLERID\(num\)\}\)(:0:[0-9]{1,2})?\})" = "x\+?[0-9]{1,20}"`,
		`\$\{LEN\(\$\{BLINDTRANSFER\}\)\} > 0`,
		`"\$\{CHANNEL\(endpoint\)\}" = "echopbx_(t[0-9]{3}_)?[0-9]{2,12}(_sip)?"`,
		`"\$\{DIALSTATUS\}" = "ANSWER"`,
	}
	return map[string]*regexp.Regexp{
		"Answer":   exactly(""),
		"Hangup":   exactly(""),
		"Wait":     exactly("1"),
		"Playback": exactly(sound),
		"Set": exactly(
			`ECHOPBX_H=\$\[0\$\{ECHOPBX_H\}\+1\]`,
			`ECHOPBX_T=(\$\{ECHOPBX_T\}&)?`+targets,
			`ECHOPBX_TRY=(0|\$\[\$\{ECHOPBX_TRY\}\+1\])`,
			`ECHOPBX_R[0-9]+=(0|\$\[0\$\{ECHOPBX_R[0-9]+\}\+1\])`,
			`ECHOPBX_V_[a-z][a-z0-9_]{0,19}=`+entered,
			`CALLERID\((num|name)\)=\+?[0-9]{0,20}(`+saved+`[0-9]{0,20}){0,4}`,
		),
		"Goto": exactly(jump, `1`),
		"GotoIf": exactly(`\$\[(`+strings.Join(conditions, "|")+`)\]\?`+jump,
			// Within one extension: the retries of qback and of a leave block, and a
			// phone code's refusal.
			`\$\["\$\{STASISSTATUS\}" = "FAILED"\]\?(4|6)`, `\$\[\$\{LEN\(\$\{BLINDTRANSFER\}\)\} > 0\]\?4`),
		"Stasis": exactly(app+`,(queue|leave),`+block, app+`,direct,[0-9]{1,9}`, app+`,back`,
			app+`,member,(join|leave|pause),[0-9]{1,9}`),
		"MusicOnHold": exactly(`default,5`),
		"GotoIfTime":  exactly(`[0-9:]{5}-[0-9:]{5},[a-z&]{3,27},\*,\*,[A-Za-z][A-Za-z0-9_+/-]{0,40}\?` + jump),
		"Read":        exactly(`ECHOPBX_D,(`+sound+`)?,1,,1,[0-9]{1,2}`, `ECHOPBX_C,(`+sound+`)?,[0-9]{1,2},,1,[0-9]{1,2}`),
		"Dial":        exactly(`(\$\{ECHOPBX_T\}|`+targets+`),[0-9]{1,3},i`, `PJSIP/\+?[0-9]{1,20}@echopbx_c[0-9a-f]{20},[0-9]{1,3},i`),
	}
}()

// VerifyFlowRows reports whether rows may be written to a flow context.
func VerifyFlowRows(contextName string, rows map[string][]Application) error {
	if !IsFlowContext(contextName) {
		return invalid("not a flow context")
	}
	for exten, apps := range rows {
		if !regexp.MustCompile(`^(f[0-9]+(n[0-9]+)?|hangup|qback|[qjlp][0-9]+)$`).MatchString(exten) {
			return invalid("not a flow extension")
		}
		for i, app := range apps {
			pattern := flowRows[app.App]
			plays := app.App == "Playback" || app.App == "Read"
			if app.Priority != i+1 || pattern == nil || !pattern.MatchString(app.AppData) || plays && strings.Contains(app.AppData, "..") {
				return invalid("a flow cannot run " + app.App)
			}
		}
	}
	return nil
}
