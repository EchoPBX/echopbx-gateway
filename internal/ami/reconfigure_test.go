package ami

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
)

func redirect(c *Client, within time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	return c.Redirect(ctx, "PJSIP/x-1", "ctx", "s")
}

// login reads the next login a server saw, then the Redirect.
func login(t *testing.T, f *fakeAMI) string {
	t.Helper()
	first := f.next(t)
	if first["Action"] != "Login" {
		t.Fatalf("first action %v", first)
	}
	if second := f.next(t); second["Action"] != "Redirect" {
		t.Fatalf("second action %v", second)
	}
	return first["Username"] + " " + first["Secret"]
}

func TestSettingsCanBeChangedWhileRunning(t *testing.T) {
	ok := func(map[string]string) string { return "Success" }
	one, two := newFakeAMI(t, ok), newFakeAMI(t, ok)

	// Without settings nothing is dialled and actions fail at once.
	c := New("", "", "", zap.NewNop())
	run(t, c)
	unconfigured := func() {
		t.Helper()
		start := time.Now()
		if err := redirect(c, 5*time.Second); err == nil || time.Since(start) > time.Second {
			t.Fatalf("unconfigured: %v after %s", err, time.Since(start))
		}
	}
	unconfigured()

	c.Reconfigure(one.addr, "u1", "s1")
	connected(t, c)
	if err := redirect(c, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := login(t, one); got != "u1 s1" {
		t.Errorf("logged in as %q", got)
	}

	// The same settings keep the connection.
	c.Reconfigure(one.addr, "u1", "s1")
	connected(t, c)
	if err := redirect(c, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if a := one.next(t); a["Action"] != "Redirect" {
		t.Errorf("logged in again: %v", a)
	}

	c.Reconfigure(two.addr, "u2", "s2")
	connected(t, c)
	if err := redirect(c, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := login(t, two); got != "u2 s2" {
		t.Errorf("logged in as %q", got)
	}
	if len(one.actions) != 0 {
		t.Errorf("the old server was used: %v", <-one.actions)
	}

	c.Reconfigure("", "", "")
	unconfigured()
}
