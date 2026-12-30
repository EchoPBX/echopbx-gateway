package dialplan

import "testing"

func TestIsLinkExtension(t *testing.T) {
	for _, ext := range []string{"*2*2001", "*999*101", "*1*00", "*1*123456789012"} {
		if !IsLinkExtension(ext) {
			t.Fatalf("%s should be a link extension", ext)
		}
	}
	for _, ext := range []string{"*02*101", "*0*101", "*2*1", "*2*1234567890123", "2*101", "*2*101#", "_*2*X.", "*2*", "**2*101", "*2*10a"} {
		if IsLinkExtension(ext) {
			t.Fatalf("%s should not be a link extension", ext)
		}
	}
}

func TestLinkPatternsAreReserved(t *testing.T) {
	for _, ext := range []string{"_*2*X.", "_*X.", "_*"} {
		if !ReservedExtension(ext) {
			t.Fatalf("%s should be reserved", ext)
		}
	}
	// A literal link extension is a route like any other; only the generated rows
	// are kept out of the tenant's view.
	if ReservedExtension("*2*101") {
		t.Fatal("*2*101 should not be a reserved pattern")
	}
}
