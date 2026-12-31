package ari

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"go.uber.org/zap"
)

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

func newReloadTestClient(t *testing.T, url string, fake bool) *Client {
	t.Helper()
	cfg := &config.Config{}
	cfg.ARI.URL = url
	cfg.ARI.Username = "echopbx-dev"
	cfg.ARI.Password = "ari-secret"
	cfg.ARI.Fake = fake
	c, err := NewClient(cfg, zap.NewNop(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReloadDialplanPutsPBXConfigModuleWithBasicAuth(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusOK} {
		var gotMethod, gotPath string
		var gotUser, gotPass string
		var gotOK bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath = r.Method, r.URL.Path
			gotUser, gotPass, gotOK = r.BasicAuth()
			w.WriteHeader(status)
		}))
		c := newReloadTestClient(t, srv.URL+"/ari", false)
		if err := c.ReloadDialplan(context.Background()); err != nil {
			t.Fatalf("status %d: unexpected error: %v", status, err)
		}
		srv.Close()
		if gotMethod != http.MethodPut || gotPath != "/ari/asterisk/modules/pbx_config.so" {
			t.Fatalf("status %d: got %s %s", status, gotMethod, gotPath)
		}
		if !gotOK || gotUser != "echopbx-dev" || gotPass != "ari-secret" {
			t.Fatalf("status %d: basic auth not sent", status)
		}
	}
}

func TestReloadDialplanFailureIsErrorWithoutCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	c := newReloadTestClient(t, srv.URL+"/ari", false)
	err := c.ReloadDialplan(context.Background())
	if err == nil {
		t.Fatal("expected HTTP 403 to be an error")
	}
	if strings.Contains(err.Error(), "ari-secret") || strings.Contains(err.Error(), "echopbx-dev") {
		t.Fatalf("error leaks credentials: %v", err)
	}
}

func TestReloadDialplanRequiresConfiguredARI(t *testing.T) {
	c := newReloadTestClient(t, "", false)
	if err := c.ReloadDialplan(context.Background()); err == nil {
		t.Fatal("expected unconfigured ARI to be an error")
	}
}

func TestReloadDialplanFakeModeSucceedsWithoutRequest(t *testing.T) {
	c := newReloadTestClient(t, "", true)
	if err := c.ReloadDialplan(context.Background()); err != nil {
		t.Fatalf("fake ARI reload should succeed: %v", err)
	}
}
