package ari

import "testing"

func TestWebsocketURL(t *testing.T) {
	u, err := websocketURL("http://192.168.1.33:8088/ari", "echopbx-dev")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := u.Scheme, "ws"; got != want {
		t.Fatalf("scheme = %q, want %q", got, want)
	}
	if got, want := u.Path, "/ari/events"; got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	if got, want := u.Query().Get("app"), "echopbx-dev"; got != want {
		t.Fatalf("app = %q, want %q", got, want)
	}
}

func TestWebsocketURLRejectsUnsupportedScheme(t *testing.T) {
	if _, err := websocketURL("ftp://192.168.1.33:8088", "echopbx-dev"); err == nil {
		t.Fatal("expected unsupported scheme to fail")
	}
}
