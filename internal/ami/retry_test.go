package ami

import (
	"net"
	"testing"
	"time"

	"go.uber.org/zap"
)

// connected waits for the client's login.
func connected(t *testing.T, c *Client) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !c.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("not connected")
		}
		time.Sleep(time.Millisecond)
	}
}

// The queues call Redirect on their one goroutine: it must not wait for a login.
func TestRedirectFailsAtOnceWhenNotConnected(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // accepts, never says anything
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	c := New(ln.Addr().String(), "echopbx", "ami-secret", zap.NewNop())
	run(t, c)
	start := time.Now()
	if err := redirect(c, 5*time.Second); err == nil {
		t.Fatal("redirected without a connection")
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("failed after %s", took)
	}
	if c.Connected() {
		t.Fatal("says it is connected")
	}
}

func TestRejectedLoginsBackOff(t *testing.T) {
	f := newFakeAMI(t, func(map[string]string) string { return "Error" })
	c := New(f.addr, "echopbx", "ami-secret", zap.NewNop())
	if c.retry != time.Second || c.retryRejected != 30*time.Second {
		t.Fatalf("retries after %s, at most %s", c.retry, c.retryRejected)
	}
	c.retry, c.retryRejected = 20*time.Millisecond, 160*time.Millisecond
	run(t, c)
	var at []time.Time
	for range 7 {
		f.next(t)
		at = append(at, time.Now())
	}
	// 20, 40, 80, 160, then no longer.
	for i, least := range []time.Duration{20, 40, 80, 160, 160, 160} {
		if got := at[i+1].Sub(at[i]); got < least*time.Millisecond {
			t.Errorf("attempt %d came after %s, want %s", i+2, got, least*time.Millisecond)
		}
	}
	if got := at[6].Sub(at[5]); got > time.Second {
		t.Errorf("the pause was not capped: %s", got)
	}
}

// New settings are tried at once and start the pauses over.
func TestNewSettingsEndTheBackOff(t *testing.T) {
	f := newFakeAMI(t, func(a map[string]string) string {
		if a["Action"] == "Login" && a["Secret"] != "right" {
			return "Error"
		}
		return "Success"
	})
	c := New(f.addr, "echopbx", "wrong", zap.NewNop())
	c.retry, c.retryRejected = time.Hour, time.Hour
	run(t, c)
	f.next(t)
	c.Reconfigure(f.addr, "echopbx", "right")
	connected(t, c)
	if err := redirect(c, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}
