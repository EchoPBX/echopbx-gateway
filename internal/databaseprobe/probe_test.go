package databaseprobe

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
)

func TestBuildConnectionStringEscapesCredentialsAndCarriesTLSSettings(t *testing.T) {
	cfg := config.Config{}
	cfg.Database.Host = "db.internal"
	cfg.Database.Port = 5432
	cfg.Database.Name = "echopbx"
	cfg.Database.User = "echo@pbx"
	cfg.Database.Password = "p@ss:/?#word"
	cfg.Database.SSLMode = "verify-full"

	parsed, err := url.Parse(buildConnectionString(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := parsed.Scheme, "postgres"; got != want {
		t.Fatalf("scheme = %q, want %q", got, want)
	}
	if got, want := parsed.User.Username(), cfg.Database.User; got != want {
		t.Fatalf("username = %q, want %q", got, want)
	}
	password, ok := parsed.User.Password()
	if !ok || password != cfg.Database.Password {
		t.Fatalf("password round-trip failed")
	}
	if got, want := parsed.Query().Get("sslmode"), "verify-full"; got != want {
		t.Fatalf("sslmode = %q, want %q", got, want)
	}
	if got, want := parsed.Query().Get("connect_timeout"), "3"; got != want {
		t.Fatalf("connect_timeout = %q, want %q", got, want)
	}
}

func TestProbeCheckRecordsSuccessWithoutExposingConnectionDetails(t *testing.T) {
	cfg := configuredDatabase()
	p := New(cfg)
	p.query = func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("database probe query has no timeout")
		}
		return nil
	}
	p.check(context.Background())

	status := p.Status()
	if status.State != "connected" || status.Method != "select_1" || status.CheckedAt.IsZero() {
		t.Fatalf("unexpected success status: %+v", status)
	}
}

func TestProbeCheckRecordsUnavailableWithoutExposingDriverError(t *testing.T) {
	p := New(configuredDatabase())
	p.query = func(context.Context) error { return errors.New("connection failed: secret detail") }
	p.check(context.Background())

	status := p.Status()
	if status.State != "unavailable" || status.Method != "select_1" || status.CheckedAt.IsZero() {
		t.Fatalf("unexpected failure status: %+v", status)
	}
}

func TestUnconfiguredProbeDoesNotRunOrClaimSuccess(t *testing.T) {
	p := New(config.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	p.Run(ctx)

	if got := p.Status().State; got != "not_configured" {
		t.Fatalf("state = %q, want not_configured", got)
	}
}

func configuredDatabase() config.Config {
	cfg := config.Config{}
	cfg.Database.Host = "127.0.0.1"
	cfg.Database.Port = 5432
	cfg.Database.Name = "echopbx"
	cfg.Database.User = "echopbx"
	cfg.Database.Password = "test-password"
	cfg.Database.SSLMode = "require"
	return cfg
}
