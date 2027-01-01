package ami

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

// fakeAMI accepts connections and answers actions with reply; "" closes the
// connection instead of answering.
type fakeAMI struct {
	addr    string
	actions chan map[string]string
}

func newFakeAMI(t *testing.T, reply func(map[string]string) string) *fakeAMI {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	f := &fakeAMI{addr: ln.Addr().String(), actions: make(chan map[string]string, 100)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = conn.Write([]byte("Asterisk Call Manager/11.0.0\r\n"))
				r := bufio.NewReader(conn)
				for {
					action := map[string]string{}
					for {
						line, err := r.ReadString('\n')
						if err != nil {
							return
						}
						line = strings.TrimRight(line, "\r\n")
						if line == "" {
							break
						}
						k, v, _ := strings.Cut(line, ": ")
						action[k] = v
					}
					f.actions <- action
					response := reply(action)
					if response == "" {
						return
					}
					// An unrelated event first: it must not be taken for the answer.
					_, _ = conn.Write([]byte("Event: FullyBooted\r\nStatus: Fully Booted\r\n\r\n" +
						"Response: " + response + "\r\nActionID: " + action["ActionID"] + "\r\nMessage: from the server\r\n\r\n"))
				}
			}()
		}
	}()
	return f
}

func (f *fakeAMI) next(t *testing.T) map[string]string {
	t.Helper()
	select {
	case a := <-f.actions:
		return a
	case <-time.After(5 * time.Second):
		t.Fatal("no action arrived")
		return nil
	}
}

func run(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { c.Run(ctx); close(stopped) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return")
		}
	})
}

func within(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestRedirectLogsInAndReconnects(t *testing.T) {
	var redirects atomic.Int32
	f := newFakeAMI(t, func(a map[string]string) string {
		if a["Action"] == "Redirect" {
			if redirects.Add(1) == 2 {
				return "" // the connection drops
			}
		}
		return "Success"
	})
	c := New(f.addr, "echopbx", "ami-secret", zap.NewNop())
	run(t, c)
	connected(t, c)

	if err := c.Redirect(within(t, 5*time.Second), "PJSIP/caller-00000001", "echopbx-t001-flows", "qback"); err != nil {
		t.Fatal(err)
	}
	login := f.next(t)
	if login["Action"] != "Login" || login["Username"] != "echopbx" || login["Secret"] != "ami-secret" || login["Events"] != "off" {
		t.Fatalf("login = %v", login)
	}
	got := f.next(t)
	for k, v := range map[string]string{"Action": "Redirect", "Channel": "PJSIP/caller-00000001",
		"Context": "echopbx-t001-flows", "Exten": "qback", "Priority": "1"} {
		if got[k] != v {
			t.Fatalf("redirect %s = %q, want %q", k, got[k], v)
		}
	}

	if err := c.Redirect(within(t, 5*time.Second), "PJSIP/a-1", "ctx", "s"); err == nil {
		t.Fatal("a Redirect cut off by a dropped connection succeeded")
	}
	f.next(t)
	connected(t, c)
	if err := c.Redirect(within(t, 5*time.Second), "PJSIP/b-2", "ctx", "s"); err != nil {
		t.Fatalf("after the reconnect: %v", err)
	}
	if a := f.next(t); a["Action"] != "Login" {
		t.Fatalf("want a new login, got %v", a)
	}
}

func TestRedirectReportsARefusal(t *testing.T) {
	f := newFakeAMI(t, func(a map[string]string) string {
		if a["Action"] == "Redirect" {
			return "Error"
		}
		return "Success"
	})
	c := New(f.addr, "echopbx", "ami-secret", zap.NewNop())
	run(t, c)
	connected(t, c)
	err := c.Redirect(within(t, 5*time.Second), "PJSIP/a-1", "ctx", "s")
	if err == nil || !strings.Contains(err.Error(), "from the server") {
		t.Fatalf("err = %v", err)
	}
}

func TestRedirectWithABadLoginGivesUpWithoutLeakingTheSecret(t *testing.T) {
	f := newFakeAMI(t, func(map[string]string) string { return "Error" })
	c := New(f.addr, "echopbx", "ami-secret", zap.NewNop())
	run(t, c)
	err := c.Redirect(within(t, 300*time.Millisecond), "PJSIP/a-1", "ctx", "s")
	if err == nil || strings.Contains(err.Error(), "ami-secret") {
		t.Fatalf("err = %v", err)
	}
	for len(f.actions) > 0 {
		if a := <-f.actions; a["Action"] != "Login" {
			t.Fatalf("sent %v without being logged in", a)
		}
	}
}

func TestRedirectRefusesLineBreaks(t *testing.T) {
	f := newFakeAMI(t, func(map[string]string) string { return "Success" })
	c := New(f.addr, "echopbx", "ami-secret", zap.NewNop())
	run(t, c)
	connected(t, c)
	const inject = "x\r\n\r\nAction: Originate"
	for _, args := range [][3]string{
		{inject, "ctx", "s"}, {"PJSIP/a-1", inject, "s"}, {"PJSIP/a-1", "ctx", inject},
		{"PJSIP/a-1\n", "ctx", "s"}, {"PJSIP/a-1", "ctx\r", "s"}, {"", "ctx", "s"},
	} {
		if err := c.Redirect(within(t, time.Second), args[0], args[1], args[2]); err == nil {
			t.Fatalf("%q was accepted", args)
		}
	}
	if err := c.Redirect(within(t, 5*time.Second), "PJSIP/a-1", "ctx", "s"); err != nil {
		t.Fatal(err)
	}
	f.next(t) // login
	if a := f.next(t); a["Channel"] != "PJSIP/a-1" {
		t.Fatalf("something else was sent first: %v", a)
	}
}
