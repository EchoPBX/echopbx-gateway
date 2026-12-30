package dialplan

import (
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// linkExtensionPattern is a call to another tenant: * then the tenant number
// (1-999, no leading zero), * then the extension (2-12 digits).
var linkExtensionPattern = regexp.MustCompile(`^\*[1-9][0-9]{0,2}\*[0-9]{2,12}$`)

var (
	linkNumberPattern = regexp.MustCompile(`^[0-9]{2,12}$`)
	// linkCallerCheck reads the caller's tenant from the endpoint check.
	linkCallerCheck = regexp.MustCompile(`^\$\{REGEX\("\^echopbx_(?:t([0-9]{3})_)?\[0-9\]\+`)
	// linkDial reads the targets of the Dial row.
	linkDial   = regexp.MustCompile(`\?(PJSIP/[^)]*)\)\},30,i$`)
	linkTarget = regexp.MustCompile(`^PJSIP/echopbx_(?:t([0-9]{3})_)?([0-9]{2,12})(_sip)?$`)
	// tenantContextName is a context of a tenant after the first.
	tenantContextName = regexp.MustCompile(`^echopbx-t([0-9]{3})-`)
)

// IsLinkExtension reports whether extension is a literal call between tenants,
// such as *12*101. EchoPBX generates these rows; tenants do not see them.
func IsLinkExtension(extension string) bool { return linkExtensionPattern.MatchString(extension) }

// LinkRoute is one extension of tenant Callee that tenant Caller may dial, with
// the devices it has switched on.
type LinkRoute struct {
	Caller, Callee      int
	Number              string
	Softphone, External bool
}

// Extension is what the caller dials.
func (r LinkRoute) Extension() string { return fmt.Sprintf("*%d*%s", r.Callee, r.Number) }

// endpointPrefix starts the PJSIP ids of a tenant's extensions, as
// CreateExtension makes them.
func endpointPrefix(tenantNumber int) string {
	if tenantNumber == 1 {
		return "echopbx_"
	}
	return fmt.Sprintf("echopbx_t%03d_", tenantNumber)
}

// LinkApps builds the rows of one call between tenants: only the caller
// tenant's own extension endpoints may dial, and only the target's devices are
// rung. A target with no device on has no rows.
func LinkApps(r LinkRoute) ([]Application, error) {
	if r.Caller == r.Callee || r.Caller < 1 || r.Caller > 999 || r.Callee < 1 || r.Callee > 999 || !linkNumberPattern.MatchString(r.Number) {
		return nil, invalid("not a call between two tenants")
	}
	var targets []string
	endpoint := endpointPrefix(r.Callee) + r.Number
	if r.Softphone {
		targets = append(targets, "PJSIP/"+endpoint)
	}
	if r.External {
		targets = append(targets, "PJSIP/"+ExternalEndpoint(endpoint))
	}
	if len(targets) == 0 {
		return nil, nil
	}
	prefix := endpointPrefix(r.Caller)
	own := func(value string) string {
		return `${REGEX("^` + prefix + `[0-9]+(_sip)?$" ` + value + `)}`
	}
	// The number is the part after the last underscore of the prefix.
	shown := fmt.Sprintf("*%d*${CUT(ECHOPBX_E,_,%d)}", r.Caller, strings.Count(prefix, "_")+1)

	var apps []Application
	add := func(app, data string) {
		apps = append(apps, Application{Priority: len(apps) + 1, App: app, AppData: data})
	}
	add("Set", "ECHOPBX_E=${CHANNEL(endpoint)}")
	// A blind transfer lets one phone send another's channel here.
	add("GotoIf", "$[${LEN(${BLINDTRANSFER})} > 0]?8")
	add("GotoIf", own("${ECHOPBX_E}")+"?5")
	add("Hangup", "")
	add("Set", "CALLERID(num)="+shown)
	add("Set", "CALLERID(name)="+shown)
	// A goto can enter at any row, so the Dial checks the channel again: entered
	// here by a trunk, Local or transferred channel, it has no destination.
	add("Dial", "${IF($["+own("${CHANNEL(endpoint)}")+" & (${LEN(${BLINDTRANSFER})} = 0)]?"+strings.Join(targets, "&")+")},30,i")
	add("Hangup", "")
	return apps, nil
}

// VerifyLink reports whether apps is exactly what LinkApps produces for this
// context and extension. Realtime writes of link rows rely on it.
func VerifyLink(contextName, extension string, apps []Application) error {
	mismatch := invalid("link rows do not match the generator")
	if len(apps) < 7 {
		return mismatch
	}
	check := linkCallerCheck.FindStringSubmatch(apps[2].AppData)
	dial := linkDial.FindStringSubmatch(apps[6].AppData)
	if check == nil || dial == nil {
		return mismatch
	}
	route := LinkRoute{Caller: 1}
	if check[1] != "" {
		route.Caller, _ = strconv.Atoi(check[1])
	}
	for _, target := range strings.Split(dial[1], "&") {
		m := linkTarget.FindStringSubmatch(target)
		if m == nil {
			return mismatch
		}
		route.Callee = 1
		if m[1] != "" {
			route.Callee, _ = strconv.Atoi(m[1])
		}
		route.Number = m[2]
		if m[3] == "" {
			route.Softphone = true
		} else {
			route.External = true
		}
	}
	want, err := LinkApps(route)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(want, apps) || extension != route.Extension() {
		return mismatch
	}
	// The rows belong in the caller's own phone context and nowhere else.
	owner := 1
	if m := tenantContextName.FindStringSubmatch(contextName); m != nil {
		owner, _ = strconv.Atoi(m[1])
		if contextName != fmt.Sprintf("echopbx-t%03d-internal", owner) {
			return invalid("link rows belong only to a phone context")
		}
	}
	if !ValidContext(contextName) || owner != route.Caller {
		return invalid("link rows belong only to the caller's phone context")
	}
	return nil
}
