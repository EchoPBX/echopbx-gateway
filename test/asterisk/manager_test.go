//go:build asterisk

package asterisk_test

import (
	"context"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
	"go.uber.org/zap"
)

// go-live.md writes deny before permit in the gateway's AMI user: the other way
// round, the login is refused from every address.
func TestManagerAddressRulesLastMatchWins(t *testing.T) {
	l := newLab(t)
	login := func(user string) bool {
		client := ami.New(l.pbxAMI, user, secret, zap.NewNop())
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); client.Run(ctx) }()
		defer func() { cancel(); <-done }()
		deadline := time.Now().Add(3 * time.Second)
		for !client.Connected() && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		return client.Connected()
	}
	if !login("denyfirst") {
		t.Error("deny then permit: the login was refused")
	}
	if login("denylast") {
		t.Error("permit then deny: the login was accepted")
	}
}
