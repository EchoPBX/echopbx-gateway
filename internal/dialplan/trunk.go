package dialplan

import (
	"fmt"
	"regexp"
	"strings"
)

// LineGroup is the Asterisk channel group that counts the calls on one GXW4108
// line. Only generated rows set it.
const LineGroup = "echopbx-line"

// OutboundExtension is the pattern that outside calls are dialled through: a 0
// followed by the number, which the 0 is stripped from.
const OutboundExtension = "_0X."

var inboundContextPattern = regexp.MustCompile(`^echopbx-t[0-9]{3}-inbound$`)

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
