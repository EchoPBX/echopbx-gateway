package dialplan

import "strings"

// A route names an extension. What Asterisk dials is every device the extension
// has switched on: the softphone under the extension's endpoint id and the
// external SIP account under that id with ExternalSuffix.
const (
	ExternalSuffix = "_sip"
	// noDevice marks the NoOp published for an extension with no device, so the
	// step neither rings a removed endpoint nor is lost on import. A note typed
	// in the editor cannot contain a comma, so it cannot collide.
	noDevice = "echopbx-off,"
)

// ExternalEndpoint is the PJSIP id of an extension's external SIP account.
func ExternalEndpoint(endpointID string) string { return endpointID + ExternalSuffix }

// Expand rewrites the Dial steps of compiled applications into what Asterisk
// has to ring for the devices that are switched on.
func Expand(apps []Application, devices func(endpointID string) (softphone, external bool, err error)) ([]Application, error) {
	out := make([]Application, len(apps))
	for i, app := range apps {
		out[i] = app
		if app.App != "Dial" {
			continue
		}
		target, timeout, hasTimeout := strings.Cut(app.AppData, ",")
		endpointID := strings.TrimPrefix(target, "PJSIP/")
		softphone, external, err := devices(endpointID)
		if err != nil {
			return nil, err
		}
		var targets []string
		if softphone {
			targets = append(targets, "PJSIP/"+endpointID)
		}
		if external {
			targets = append(targets, "PJSIP/"+ExternalEndpoint(endpointID))
		}
		data := strings.Join(targets, "&")
		if len(targets) == 0 {
			out[i].App, data = "NoOp", noDevice+endpointID
		}
		if hasTimeout {
			data += "," + timeout
		}
		out[i].AppData = data
	}
	return out, nil
}

// dialedEndpoint reads a Dial target list as the one extension it rings.
func dialedEndpoint(targets string) (string, bool) {
	var endpointID string
	seen := map[string]bool{}
	for _, target := range strings.Split(targets, "&") {
		name, ok := strings.CutPrefix(target, "PJSIP/")
		base := strings.TrimSuffix(name, ExternalSuffix)
		if !ok || seen[name] || !endpointPattern.MatchString(base) || (endpointID != "" && base != endpointID) {
			return "", false
		}
		seen[name], endpointID = true, base
	}
	return endpointID, true
}
