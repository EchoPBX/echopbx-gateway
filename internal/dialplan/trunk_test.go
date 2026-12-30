package dialplan

import "testing"

func TestInboundContextNames(t *testing.T) {
	if got := InboundContext(1); got != "echopbx-t001-inbound" {
		t.Fatalf("tenant 1: %s", got)
	}
	if got := InboundContext(42); got != "echopbx-t042-inbound" {
		t.Fatalf("tenant 42: %s", got)
	}
	for _, name := range []string{"echopbx-t001-inbound", "echopbx-t999-inbound"} {
		if !IsInboundContext(name) {
			t.Fatalf("%s should be an inbound context", name)
		}
	}
	for _, name := range []string{"echopbx-inbound", "echopbx-t01-inbound", "echopbx-t001-inbound-x", "echopbx-t001-internal", "xechopbx-t001-inbound"} {
		if IsInboundContext(name) {
			t.Fatalf("%s should not be an inbound context", name)
		}
	}
}

func TestReservedExtensionPatterns(t *testing.T) {
	for _, ext := range []string{"_0X.", "_0.", "_X.", "_."} {
		if !ReservedExtension(ext) {
			t.Fatalf("%s should be reserved", ext)
		}
	}
	for _, ext := range []string{"_9X.", "_1X.", "0112", "100", "_NXXXXXX"} {
		if ReservedExtension(ext) {
			t.Fatalf("%s should not be reserved", ext)
		}
	}
	if LineGroup != "echopbx-line" || OutboundExtension != "_0X." {
		t.Fatalf("constants drifted: %s %s", LineGroup, OutboundExtension)
	}
}
