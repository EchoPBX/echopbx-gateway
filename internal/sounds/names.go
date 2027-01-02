// Package sounds holds the naming rules and audio checks shared by the
// gateway and the sound sync program.
package sounds

import (
	"fmt"
	"strings"
)

const (
	promptPrefix = "echopbx/"
	classPrefix  = "echopbx-"
)

// PromptName returns the Asterisk sound name for a tenant prompt,
// e.g. "echopbx/t001/0a1b2c3d000040008000000000000001".
func PromptName(tenant int, id string) string {
	return promptPrefix + tenantDir(tenant) + "/" + hexID(id)
}

// PromptFile returns the file path of a tenant prompt relative to the sound
// root, e.g. "t001/0a1b2c3d000040008000000000000001.wav16".
func PromptFile(tenant int, id string) string {
	return tenantDir(tenant) + "/" + hexID(id) + ".wav16"
}

// TrackFile returns the file path of a music track relative to the music root,
// e.g. "echopbx-t012-m3/0a1b2c3d000040008000000000000001.wav16".
func TrackFile(tenant, key int, id string) string {
	return ClassName(tenant, key) + "/" + hexID(id) + ".wav16"
}

// ClassName returns the music-on-hold class name for a tenant class key,
// e.g. "echopbx-t012-m3".
func ClassName(tenant, key int) string {
	return fmt.Sprintf("%st%03d-m%d", classPrefix, tenant, key)
}

// Reserved reports whether a name belongs to EchoPBX and must not be
// created or changed by users. Case is ignored, as Asterisk ignores it when it
// looks up a music class.
func Reserved(name string) bool {
	name = strings.ToLower(name)
	return strings.HasPrefix(name, promptPrefix) || strings.HasPrefix(name, classPrefix)
}

func tenantDir(tenant int) string {
	return fmt.Sprintf("t%03d", tenant)
}

// hexID keeps only the lower-case hex digits of id, so the result can never
// contain a path separator or a dot.
func hexID(id string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(id) {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
