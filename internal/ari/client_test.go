package ari

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/events"
	"github.com/gorilla/websocket"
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

// eventServer is an ARI event socket that sends n numbered events per
// connection and then closes it, or holds it open.
func eventServer(t *testing.T, n int, hold bool) *httptest.Server {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for i := 0; i < n; i++ {
			if err := conn.WriteJSON(map[string]any{"type": "Test", "n": i}); err != nil {
				return
			}
		}
		if hold {
			<-done
		}
	}))
	t.Cleanup(func() { close(done); srv.Close() })
	return srv
}

func runClient(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { c.Run(ctx); close(stopped) }()
	t.Cleanup(func() {
		cancel()
		c.Close()
		<-stopped
	})
}

func TestEveryEventReachesTheHandler(t *testing.T) {
	const total = 1000
	srv := eventServer(t, total, true)
	bus := events.NewBus()
	published := bus.Subscribe() // never read: the bus drops what does not fit
	defer bus.Unsubscribe(published)
	c := newReloadTestClient(t, srv.URL, false)
	c.bus = bus
	got := make(chan int, total)
	connected := 0
	c.OnConnect(func() { connected++ })
	c.SetHandler(func(ev map[string]any) {
		if connected != 1 {
			t.Errorf("an event arrived before OnConnect")
		}
		time.Sleep(100 * time.Microsecond)
		got <- int(ev["n"].(float64))
	})
	runClient(t, c)
	for want := 0; want < total; want++ {
		select {
		case n := <-got:
			if n != want {
				t.Fatalf("event %d, want %d", n, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d events arrived", want, total)
		}
	}
}

func TestOnConnectRunsAgainAfterAReconnect(t *testing.T) {
	srv := eventServer(t, 0, false)
	c := newReloadTestClient(t, srv.URL, false)
	c.bus = events.NewBus()
	connected := make(chan struct{}, 10)
	c.OnConnect(func() { connected <- struct{}{} })
	runClient(t, c)
	for i := 0; i < 2; i++ {
		select {
		case <-connected:
		case <-time.After(5 * time.Second):
			t.Fatalf("connection %d never happened", i+1)
		}
	}
}

func TestReloadMusicPutsMusicOnHoldModule(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if err := newReloadTestClient(t, srv.URL+"/ari", false).ReloadMusic(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got != "PUT /ari/asterisk/modules/res_musiconhold.so" {
		t.Fatalf("got %s", got)
	}
	if err := newReloadTestClient(t, "", true).ReloadMusic(context.Background()); err != nil {
		t.Fatalf("fake ARI reload should succeed: %v", err)
	}
}
