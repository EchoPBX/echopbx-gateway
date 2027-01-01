//go:build asterisk

// What Asterisk can say about an outside line's registration, asked with only
// the rights of pbx/manager.conf.
package asterisk_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
	"github.com/EchoPBX/echopbx-gateway/internal/linestatus"
	"go.uber.org/zap"
)

const (
	line      = "echopbx_line_1" // registers
	wrongLine = "echopbx_line_2" // the gateway has the wrong password
)

// startMonitor returns once Asterisk has answered, so events are flowing.
func startMonitor(t *testing.T, l *lab) *linestatus.Monitor {
	t.Helper()
	client := ami.New(l.pbxAMI, secret, secret, zap.NewNop())
	monitor := linestatus.New(client, time.Now)
	client.OnEvent(monitor.Observe)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); client.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "Asterisk to answer", func() bool { return statusOf(monitor, line).Registration != "unknown" })
	return monitor
}

func statusOf(m *linestatus.Monitor, username string) linestatus.Status {
	return m.Status(context.Background(), []string{username})[username]
}

func TestAMIReportsARegisteredContact(t *testing.T) {
	l := newLab(t)
	monitor := startMonitor(t, l)

	var got linestatus.Status
	eventually(t, "a registration with a measured round trip", func() bool {
		got = statusOf(monitor, line)
		return got.Registration == "registered" && got.RoundTripMillis != nil
	})
	host, port, err := net.SplitHostPort(got.Address)
	if err != nil || net.ParseIP(host) == nil || port != "5060" {
		t.Errorf("address = %q", got.Address)
	}
	if got.Device != "Asterisk PBX 24.0.0" {
		t.Errorf("device = %q", got.Device)
	}
	if got.ExpiresAt == nil || time.Until(*got.ExpiresAt) < time.Minute || time.Until(*got.ExpiresAt) > time.Hour+time.Minute {
		t.Errorf("expires at %v", got.ExpiresAt)
	}
	if *got.RoundTripMillis < 0 || *got.RoundTripMillis > 1000 {
		t.Errorf("round trip = %d ms", *got.RoundTripMillis)
	}
	if s := statusOf(monitor, wrongLine); s.Registration != "unregistered" {
		t.Errorf("never registered = %+v", s)
	}
	if s := statusOf(monitor, "echopbx_line_9"); s.Registration != "unknown" {
		t.Errorf("no such account = %+v", s)
	}

	t.Cleanup(func() { l.register(t, line, true) })
	l.register(t, line, false)
	eventually(t, "the line to be unregistered", func() bool { return statusOf(monitor, line).Registration == "unregistered" })
	l.register(t, line, true)
	eventually(t, "the line to be registered again", func() bool { return statusOf(monitor, line).Registration == "registered" })
	// The challenges of a good registration are not failures.
	if s := statusOf(monitor, line); len(s.Failures) != 0 {
		t.Errorf("failures of a good line = %+v", s.Failures)
	}
}

func TestAWrongPasswordIsReportedWithAccountAndAddress(t *testing.T) {
	l := newLab(t)
	monitor := startMonitor(t, l)
	var registered linestatus.Status
	eventually(t, "the good line", func() bool { // an earlier test may have just re-registered it
		registered = statusOf(monitor, line)
		return registered.Address != ""
	})

	l.register(t, wrongLine, true)
	var got linestatus.Status
	eventually(t, "the refused attempt", func() bool {
		got = statusOf(monitor, wrongLine)
		return len(got.Failures) > 0
	})
	failure := got.Failures[0]
	if failure.Reason != "wrong_password" || time.Since(failure.At) > time.Minute {
		t.Errorf("failure = %+v", failure)
	}
	// The gateway's address, as the good line on the same phone shows it.
	if failure.Address != registered.Address {
		t.Errorf("address = %q, want %q", failure.Address, registered.Address)
	}
	if got.Registration != "unregistered" {
		t.Errorf("registration = %q", got.Registration)
	}
	if s := statusOf(monitor, line); len(s.Failures) != 0 {
		t.Errorf("another line got the failure: %+v", s.Failures)
	}
}
