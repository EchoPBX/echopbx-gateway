package linestatus

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
	"go.uber.org/zap"
)

// slowAMI answers every action, each after delay, and counts the connections.
func slowAMI(t *testing.T, delay time.Duration) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	connections := &atomic.Int32{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer conn.Close()
				_, _ = conn.Write([]byte("Asterisk Call Manager/11.0.0\r\n"))
				r := bufio.NewReader(conn)
				id := ""
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					if k, v, _ := strings.Cut(line, ": "); k == "ActionID" {
						id = v
					}
					if line != "" {
						continue
					}
					if id != "login" {
						time.Sleep(delay)
					}
					_, _ = conn.Write([]byte("Response: Success\r\nActionID: " + id + "\r\nValue: 1\r\n\r\n"))
				}
			}()
		}
	}()
	return ln.Addr().String(), connections
}

// The connection is shared with the queues: a Status that runs out of time must
// not take it down.
func TestRunningOutOfTimeKeepsTheConnection(t *testing.T) {
	addr, connections := slowAMI(t, 40*time.Millisecond)
	client := ami.New(addr, "echopbx", "ami-secret", zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); client.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	within, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if _, err := client.Action(within, "Ping", nil); err != nil {
		t.Fatal(err)
	}

	m := New(client, time.Now)
	m.budget = 100 * time.Millisecond // runs out in the middle of an action
	lines := []string{"8000000001", "8000000002", "8000000003"}
	got := m.Status(context.Background(), lines)
	if got[lines[2]].Registration != "unknown" {
		t.Fatalf("the budget did not run out: %+v", got)
	}
	if _, err := client.Action(within, "Ping", nil); err != nil {
		t.Fatal(err)
	}
	if n := connections.Load(); n != 1 {
		t.Fatalf("%d connections: the first was closed", n)
	}
}
