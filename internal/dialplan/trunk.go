package dialplan

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// LineGroup is the Asterisk channel group that counts the calls on one GXW4108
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
)

// InboundContext is the context where a tenant's GXW4108 lines deliver incoming calls.
func InboundContext(tenantNumber int) string {
	return fmt.Sprintf("echopbx-t%03d-inbound", tenantNumber)
}

// IsInboundContext reports whether name is an inbound context. EchoPBX writes
// these itself, so no tenant may create or edit one.
func IsInboundContext(name string) bool { return inboundContextPattern.MatchString(name) }

// ReservedExtension reports whether an extension is a pattern that EchoPBX
// generates for lines and outside calls. Tenants may not create, change or
// remove those in their phone context.
func ReservedExtension(extension string) bool {
	return strings.HasPrefix(extension, "_0") || strings.HasPrefix(extension, "_X") || strings.HasPrefix(extension, "_.")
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
		add("Dial", "PJSIP/${ECHOPBX_N}@"+line+",60,i")
		add("Set", free)
		jump(`$["${DIALSTATUS}" != "CHANUNAVAIL"] & $["${DIALSTATUS}" != "CONGESTION"] & $["${DIALSTATUS}" != "BUSY"]`, hangup)
	}
	// Congestion waits for the caller to hang up.
	add("Set", free)
	add("Congestion", "")
	add("Hangup", "")
	return apps, nil
}
