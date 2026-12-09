package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/events"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func TestSaveDialplanRejectsAForeignContextBeforeStorage(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.AllowedOrigins = []string{"http://127.0.0.1:5173"}
	cfg.AsteriskRealtime.PJSIPContext = "echopbx-internal"
	s := New(cfg, zap.NewNop(), events.NewBus())
	req := dialplanRequest(http.MethodPut, "/v1/dialplan/from-trunk/100", "from-trunk", "100", `{"name":"Outside","steps":[{"kind":"hangup"}]}`)
	resp := httptest.NewRecorder()
	s.saveDialplanRoute(resp, req)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "echopbx-") {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestSaveDialplanNeedsStorageAfterTheRouteIsValid(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.AllowedOrigins = []string{"http://127.0.0.1:5173"}
	cfg.AsteriskRealtime.PJSIPContext = "echopbx-internal"
	s := New(cfg, zap.NewNop(), events.NewBus())
	req := dialplanRequest(http.MethodPut, "/v1/dialplan/echopbx-internal/100", "echopbx-internal", "100", `{"name":"Desk","steps":[{"kind":"hangup"}]}`)
	resp := httptest.NewRecorder()
	s.saveDialplanRoute(resp, req)
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func dialplanRequest(method, target, contextName, extension, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Origin", "http://127.0.0.1:5173")
	route := chi.NewRouteContext()
	route.URLParams.Add("context", contextName)
	route.URLParams.Add("extension", extension)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
	ctx = context.WithValue(ctx, claimsContextKey{}, map[string]any{"sub": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "role": "owner"})
	return req.WithContext(ctx)
}
