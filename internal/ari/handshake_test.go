package ari

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/events"
	"go.uber.org/zap"
)

// An Asterisk that takes the connection and never answers must not hold the
// event loop for good.
func TestASilentEventConnectionIsGivenUp(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 10)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	old := handshakeTimeout
	if old != 10*time.Second {
		t.Fatalf("handshake timeout is %s", old)
	}
	handshakeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = old })

	cfg := &config.Config{}
	cfg.ARI.URL, cfg.ARI.App = "http://"+ln.Addr().String(), "test"
	c, err := NewClient(cfg, zap.NewNop(), events.NewBus())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { c.Run(ctx); close(stopped) }()
	t.Cleanup(func() { cancel(); <-stopped })
	for attempt := range 2 {
		select {
		case conn := <-accepted:
			t.Cleanup(func() { _ = conn.Close() })
		case <-time.After(5 * time.Second):
			t.Fatalf("attempt %d never came", attempt+1)
		}
	}
}
