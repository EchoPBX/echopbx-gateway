package dialplan

import "regexp"

// linkExtensionPattern is a call to another tenant: * then the tenant number
// (1-999, no leading zero), * then the extension (2-12 digits).
var linkExtensionPattern = regexp.MustCompile(`^\*[1-9][0-9]{0,2}\*[0-9]{2,12}$`)

// IsLinkExtension reports whether extension is a literal call between tenants,
// such as *12*101. EchoPBX generates these rows; tenants do not see them.
func IsLinkExtension(extension string) bool { return linkExtensionPattern.MatchString(extension) }
