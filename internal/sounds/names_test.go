package sounds

import "testing"

func TestNames(t *testing.T) {
	const id = "0a1b2c3d-0000-4000-8000-000000000001"
	if got, want := PromptName(1, id), "echopbx/t001/0a1b2c3d000040008000000000000001"; got != want {
		t.Errorf("PromptName = %q, want %q", got, want)
	}
	if got, want := PromptFile(1, id), "t001/0a1b2c3d000040008000000000000001.wav16"; got != want {
		t.Errorf("PromptFile = %q, want %q", got, want)
	}
	if got, want := ClassName(12, 3), "echopbx-t012-m3"; got != want {
		t.Errorf("ClassName = %q, want %q", got, want)
	}
}

func TestReserved(t *testing.T) {
	cases := map[string]bool{
		"echopbx/t001/abc": true,
		"echopbx-t001-m3":  true,
		"custom-hold":      false,
		"echopbx":          false,
		"my echopbx-x":     false,
	}
	for name, want := range cases {
		if got := Reserved(name); got != want {
			t.Errorf("Reserved(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestPromptIDIsSanitised(t *testing.T) {
	if got, want := PromptFile(1, "../../a.b"), "t001/ab.wav16"; got != want {
		t.Errorf("PromptFile traversal = %q, want %q", got, want)
	}
	if got, want := PromptName(1, "../"), "echopbx/t001/"; got != want {
		t.Errorf("PromptName traversal = %q, want %q", got, want)
	}
	if got, want := PromptName(1, "0A1B2C3D-000040008000000000000001"), "echopbx/t001/0a1b2c3d000040008000000000000001"; got != want {
		t.Errorf("PromptName uppercase = %q, want %q", got, want)
	}
}

// Asterisk finds a music class whatever its case.
func TestReservedIgnoresCase(t *testing.T) {
	for _, name := range []string{"ECHOPBX-t001-m3", "EchoPBX-T001-M3", "ECHOPBX/t001/abc"} {
		if !Reserved(name) {
			t.Errorf("Reserved(%q) = false", name)
		}
	}
}
