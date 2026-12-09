package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/events"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func TestOwnCallRecordRejectsInvalidInputBeforeStorage(t *testing.T) {
	s := New(&config.Config{}, zap.NewNop(), events.NewBus())
	owner := map[string]any{"sub": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "role": "owner"}
	started := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	ended := time.Now().UTC().Format(time.RFC3339)
	tooEarly := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	valid := `{"extensionId":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","direction":"outgoing","remoteNumber":"8000","startedAt":"` + started + `","endedAt":"` + ended + `","disposition":"answered"}`

	cases := []struct {
		name string
		body string
		want int
	}{
		{"malformed number", strings.Replace(valid, "8000", "nope", 1), http.StatusBadRequest},
		{"unknown disposition", strings.Replace(valid, "answered", "busy", 1), http.StatusBadRequest},
		{"ended before it started", strings.Replace(valid, `"endedAt":"`+ended, `"endedAt":"`+tooEarly, 1), http.StatusBadRequest},
		{"valid record still needs the database", valid, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/me/calls", strings.NewReader(tc.body))
			req = req.WithContext(context.WithValue(req.Context(), claimsContextKey{}, owner))
			resp := httptest.NewRecorder()
			s.recordMyCall(resp, req)
			if resp.Code != tc.want {
				t.Fatalf("status=%d want %d body=%s", resp.Code, tc.want, resp.Body.String())
			}
		})
	}
}

func TestAddressBookRequiresANameAndNumber(t *testing.T) {
	s := New(&config.Config{}, zap.NewNop(), events.NewBus())
	req := httptest.NewRequest(http.MethodPost, "/v1/me/contacts", strings.NewReader(`{"name":" ","number":"1"}`))
	req = req.WithContext(context.WithValue(req.Context(), claimsContextKey{}, map[string]any{"sub": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "role": "agent"}))
	resp := httptest.NewRecorder()
	s.saveMyContact(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestCallListRejectsABadDateBeforeStorage(t *testing.T) {
	s := New(&config.Config{}, zap.NewNop(), events.NewBus())
	req := httptest.NewRequest(http.MethodGet, "/v1/me/calls?from=yesterday", nil)
	req = req.WithContext(context.WithValue(req.Context(), claimsContextKey{}, map[string]any{"sub": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "role": "owner"}))
	resp := httptest.NewRecorder()
	s.listMyCalls(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestOnlyTheOwnerCanReadAnotherUsersDesk(t *testing.T) {
	s := New(&config.Config{}, zap.NewNop(), events.NewBus())
	userID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	for _, role := range []string{"admin", "agent", "supervisor"} {
		req := userDeskRequest(http.MethodGet, "/v1/users/"+userID+"/calls", userID, role)
		resp := httptest.NewRecorder()
		s.listUserCalls(resp, req)
		if resp.Code != http.StatusForbidden {
			t.Fatalf("role %s status=%d", role, resp.Code)
		}
	}
	req := userDeskRequest(http.MethodGet, "/v1/users/"+userID+"/contacts", userID, "owner")
	resp := httptest.NewRecorder()
	s.listUserContacts(resp, req)
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("owner status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func userDeskRequest(method, target, userID, role string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("userID", userID)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
	ctx = context.WithValue(ctx, claimsContextKey{}, map[string]any{"sub": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "role": role})
	return req.WithContext(ctx)
}

func TestOnlyTheOwnerCanChangeAnotherUsersAddressBook(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.AllowedOrigins = []string{"http://127.0.0.1:5173"}
	s := New(cfg, zap.NewNop(), events.NewBus())
	userID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	req := userDeskRequest(http.MethodPost, "/v1/users/"+userID+"/contacts", userID, "admin")
	req.Header.Set("Origin", "http://127.0.0.1:5173")
	resp := httptest.NewRecorder()
	s.saveUserContact(resp, req)
	if resp.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestDeleteUserRefusesTheSignedInAccount(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.AllowedOrigins = []string{"http://127.0.0.1:5173"}
	s := New(cfg, zap.NewNop(), events.NewBus())
	userID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	req := userDeskRequest(http.MethodDelete, "/v1/users/"+userID, userID, "owner")
	req.Header.Set("Origin", "http://127.0.0.1:5173")
	resp := httptest.NewRecorder()
	s.deleteUser(resp, req)
	if resp.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestOwnCallsRequireAUserID(t *testing.T) {
	s := New(&config.Config{}, zap.NewNop(), events.NewBus())
	req := httptest.NewRequest(http.MethodGet, "/v1/me/calls", nil)
	req = req.WithContext(context.WithValue(req.Context(), claimsContextKey{}, map[string]any{"role": "owner"}))
	resp := httptest.NewRecorder()
	s.listMyCalls(resp, req)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}
