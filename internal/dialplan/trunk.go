package dialplan

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// LineGroup is the Asterisk channel group that counts the calls on one PSTN gateway
// line. Only generated rows set it.
const LineGroup = "echopbx-line"

// OutboundExtension is the pattern that outside calls are dialled through: a 0
// followed by the number, which the 0 is stripped from.
const OutboundExtension = "_0X."

// ErrLineGoto refuses a line destination that would leave its number.
var ErrLineGoto = errors.New("a line cannot ring a number whose route jumps elsewhere")

var (
	inboundContextPattern = regexp.MustCompile(`^echopbx-t[0-9]{3}-inbound$`)
	lineUserPattern       = regexp.MustCompile(`^8[0-9]{9}$`)
	callerPattern         = regexp.MustCompile(`^echopbx_(t[0-9]{3}_)?[0-9]{2,12}(_sip)?$`)
	// copiedPattern is what a destination step may carry into an inbound
	// context. It leaves out $, so nothing copied is evaluated by Asterisk.
	copiedPattern = regexp.MustCompile(`^[A-Za-z0-9_./,@'+*#& -]*$`)
	// callerCheck reads the caller named by an outbound allow-list step.
	callerCheck = regexp.MustCompile(`^\$\["\$\{CHANNEL\(endpoint\)\}" = "([^"]+)"\]\?[0-9]+$`)
)

// InboundContext is the context where a tenant's PSTN gateway lines deliver incoming calls.
func InboundContext(tenantNumber int) string {
	return fmt.Sprintf("echopbx-t%03d-inbound", tenantNumber)
}

// IsInboundContext reports whether name is an inbound context. EchoPBX writes
// these itself, so no tenant may create or edit one.
func IsInboundContext(name string) bool { return inboundContextPattern.MatchString(name) }

// ReservedExtension reports whether an extension is a pattern that EchoPBX
// generates for lines, outside calls and calls between tenants. Tenants may not
// create, change or remove those in their phone context.
func ReservedExtension(extension string) bool {
	return strings.HasPrefix(extension, "_0") || strings.HasPrefix(extension, "_X") || strings.HasPrefix(extension, "_.") || strings.HasPrefix(extension, "_*")
}

// InboundApps builds the rows one line's incoming calls run: it marks the line
// busy, runs the destination's compiled and expanded steps, and hangs up.
func InboundApps(line string, destination []Application) ([]Application, error) {
	if !lineUserPattern.MatchString(line) {
		return nil, invalid("not a line SIP user")
	}
	var apps []Application
	add := func(app, data string) {
		apps = append(apps, Application{Priority: len(apps) + 1, App: app, AppData: data})
	}
	add("Set", "GROUP("+LineGroup+")="+line)
	for _, step := range destination {
		data := step.AppData
		switch step.App {
		case "Dial":
			rewritten, err := lineDial(data)
			if err != nil {
				return nil, err
			}
			data = rewritten
		case "Answer", "Playback", "Wait", "Hangup", "NoOp":
			if !copiedPattern.MatchString(data) {
				return nil, invalid("a line cannot ring a number whose route has unsupported characters")
			}
		case "Goto":
			return nil, ErrLineGoto
		default:
			return nil, invalid("a line cannot run the application " + step.App)
		}
		add(step.App, data)
	}
	add("Hangup", "")
	return apps, nil
}

// lineDial lets a line ring only an extension's own devices, and adds the i
// option so a phone cannot forward the caller elsewhere.
func lineDial(data string) (string, error) {
	targets, timeout, hasTimeout := strings.Cut(data, ",")
	seconds := defaultDialSecs
	if hasTimeout {
		var err error
		if seconds, err = strconv.Atoi(timeout); err != nil || seconds < 5 || seconds > 120 {
			return "", invalid("a line cannot use these dial options")
		}
	}
	if _, ok := dialedEndpoint(targets); !ok {
		return "", invalid("a line can only ring an EchoPBX extension")
	}
	return fmt.Sprintf("%s,%d,i", targets, seconds), nil
}

// OutboundApps builds the rows of OutboundExtension for one tenant: only the
// listed endpoints may dial, and only through the listed lines, tried in order.
// Without lines or callers there are no rows.
func OutboundApps(lines, callers []string) ([]Application, error) {
	if len(lines) == 0 || len(callers) == 0 {
		return nil, nil
	}
	for _, line := range lines {
		if !lineUserPattern.MatchString(line) {
			return nil, invalid("not a line SIP user")
		}
	}
	for _, caller := range callers {
		if !callerPattern.MatchString(caller) {
			return nil, invalid("not an extension endpoint")
		}
	}
	// Priorities: the number, the transfer check, one check per caller, the
	// refusal, two checks on the number, five rows per line, then the last
	// release, Congestion and Hangup.
	const perLine = 5
	start := len(callers) + 4
	firstLine := start + 2
	release := firstLine + perLine*len(lines)
	hangup := release + 2

	var apps []Application
	add := func(app, data string) {
		apps = append(apps, Application{Priority: len(apps) + 1, App: app, AppData: data})
	}
	jump := func(condition string, priority int) {
		add("GotoIf", fmt.Sprintf("$[%s]?%d", condition, priority))
	}
	add("Set", "ECHOPBX_N=${FILTER(0-9,${EXTEN:1})}")
	// A blind transfer lets one phone send another's channel here, so it is
	// refused whoever the channel belongs to.
	jump("${LEN(${BLINDTRANSFER})} > 0", hangup)
	// The channel's own endpoint is checked, not the caller ID, so a trunk call
	// that is transferred here is refused.
	for _, caller := range callers {
		jump(`"${CHANNEL(endpoint)}" = "`+caller+`"`, start)
	}
	add("Hangup", "")
	jump("${LEN(${ECHOPBX_N})} != ${LEN(${EXTEN:1})}", hangup)
	// 99 is the gateway's prefix for choosing a port.
	jump(`"${ECHOPBX_N:0:2}" = "99"`, hangup)
	free := "GROUP(" + LineGroup + ")=none"
	for i, line := range lines {
		// Joining a group leaves the previous one, so a skipped line is released here.
		add("Set", "GROUP("+LineGroup+")="+line)
		jump("${GROUP_COUNT("+line+"@"+LineGroup+")} > 1", firstLine+perLine*(i+1))
		// Only the first row sets the number, and the checks follow it. Entered
		// anywhere later, the pattern has no number and so no destination.
		add("Dial", "${IF($[${LEN(${ECHOPBX_N})} > 0]?PJSIP/${ECHOPBX_N}@"+line+")},60,i")
		add("Set", free)
		jump(`$["${DIALSTATUS}" != "CHANUNAVAIL"] & $["${DIALSTATUS}" != "CONGESTION"] & $["${DIALSTATUS}" != "BUSY"]`, hangup)
	}
	// Congestion waits for the caller to hang up.
	add("Set", free)
	add("Congestion", "")
	add("Hangup", "")
	return apps, nil
}

// GeneratedTarget reports whether EchoPBX may write generated rows to an
// extension: a line's own inbound context, or the outbound pattern in an
// EchoPBX context. Nothing else may receive generated rows.
func GeneratedTarget(contextName, extension string) error {
	if IsInboundContext(contextName) && lineUserPattern.MatchString(extension) {
		return nil
	}
	if ValidContext(contextName) && strings.HasPrefix(contextName, "echopbx-") && extension == OutboundExtension {
		return nil
	}
	return invalid("generated rows belong only to a line's inbound context or the outbound pattern")
}

// VerifyGenerated reports whether apps is exactly what this file's generators
// produce for the target. Realtime writes of generated rows rely on it, so no
// other code can put rows there.
func VerifyGenerated(contextName, extension string, apps []Application) error {
	if err := GeneratedTarget(contextName, extension); err != nil {
		return err
	}
	for i, app := range apps {
		if app.Priority != i+1 {
			return invalid("generated priorities must be continuous from 1")
		}
	}
	if IsInboundContext(contextName) {
		return verifyInbound(contextName, extension, apps)
	}
	return verifyOutbound(apps)
}

func verifyInbound(contextName, line string, apps []Application) error {
	if len(apps) < 2 {
		return invalid("a line's inbound rows need at least a Set and a Hangup")
	}
	if apps[0].App != "Set" || apps[0].AppData != "GROUP("+LineGroup+")="+line {
		return invalid("a line's inbound rows must start by marking the line busy")
	}
	if last := apps[len(apps)-1]; last.App != "Hangup" || last.AppData != "" {
		return invalid("a line's inbound rows must end by hanging up")
	}
	for _, app := range apps[1 : len(apps)-1] {
		switch app.App {
		case "Dial":
			// lineDial adds ",i" and a timeout; rebuilding it must give the same row.
			if !strings.HasSuffix(app.AppData, ",i") {
				return invalid("a line's Dial must use the i option")
			}
			rewritten, err := lineDial(strings.TrimSuffix(app.AppData, ",i"))
			if err != nil || rewritten != app.AppData {
				return invalid("a line's Dial does not match the generator")
			}
		case "Answer", "Playback", "Wait", "NoOp", "Hangup":
			if !copiedPattern.MatchString(app.AppData) {
				return invalid("a line's inbound row has unsupported characters")
			}
		case "Goto":
			// The only jump a line makes is into a flow of its own tenant.
			own := regexp.MustCompile("^" + strings.TrimSuffix(contextName, "inbound") + "flows,f[0-9]+,1$")
			if !own.MatchString(app.AppData) {
				return ErrLineGoto
			}
		default:
			return invalid("a line cannot run the application " + app.App)
		}
	}
	return nil
}

// verifyOutbound regenerates the outbound pattern from the lines and callers
// its rows name, and requires an exact match.
func verifyOutbound(apps []Application) error {
	const lineSet = "GROUP(" + LineGroup + ")="
	var lines, callers []string
	for _, app := range apps {
		if app.App == "Set" && strings.HasPrefix(app.AppData, lineSet) && app.AppData != lineSet+"none" {
			lines = append(lines, strings.TrimPrefix(app.AppData, lineSet))
		}
		if app.App == "GotoIf" {
			if m := callerCheck.FindStringSubmatch(app.AppData); m != nil {
				callers = append(callers, m[1])
			}
		}
	}
	want, err := OutboundApps(lines, callers)
	if err != nil {
		return err
	}
	if len(want) == 0 && len(apps) == 0 {
		return nil
	}
	if !reflect.DeepEqual(want, apps) {
		return invalid("outbound rows do not match the generator")
	}
	return nil
}

// FlowInboundApps sends one line's incoming calls into a flow.
func FlowInboundApps(line string, tenantNumber, key int) ([]Application, error) {
	if !lineUserPattern.MatchString(line) {
		return nil, invalid("not a line SIP user")
	}
	return []Application{
		{Priority: 1, App: "Set", AppData: "GROUP(" + LineGroup + ")=" + line},
		{Priority: 2, App: "Goto", AppData: FlowJump(tenantNumber, key)},
		{Priority: 3, App: "Hangup"},
	}, nil
}
