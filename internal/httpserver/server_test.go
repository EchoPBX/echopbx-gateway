package httpserver

import (
	"bufio"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/events"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/secrets"
	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
)

func TestDevelopmentStatusIsLoopbackOnly(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.SetServiceStatus(func() any {
		return map[string]any{
			"asterisk_ari":      map[string]string{"state": "connected"},
			"asterisk_realtime": map[string]string{"state": "disconnected", "last_error": "missing required column"},
		}
	})

	local := httptest.NewRequest("GET", "/v1/dev/status", nil)
	local.RemoteAddr = "127.0.0.1:1234"
	localResponse := httptest.NewRecorder()
	s.Router().ServeHTTP(localResponse, local)
	if localResponse.Code != 200 {
		t.Fatalf("local status code = %d, want 200", localResponse.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(localResponse.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["service"] != "running" {
		t.Fatalf("service status = %v", body["service"])
	}
	realtime, ok := body["asterisk_realtime"].(map[string]any)
	if !ok || realtime["last_error"] != "missing required column" {
		t.Fatalf("Asterisk Realtime diagnostic was not exposed to local dev status: %#v", body["asterisk_realtime"])
	}

	remote := httptest.NewRequest("GET", "/v1/dev/status", nil)
	remote.RemoteAddr = "192.0.2.3:1234"
	remoteResponse := httptest.NewRecorder()
	s.Router().ServeHTTP(remoteResponse, remote)
	if remoteResponse.Code != 404 {
		t.Fatalf("remote status code = %d, want 404", remoteResponse.Code)
	}
}

func TestProductionStatusRequiresASession(t *testing.T) {
	cfg := &config.Config{}
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.SetServiceStatus(func() any {
		return map[string]any{"asterisk_ari": map[string]string{"state": "connected"}}
	})

	anonymous := httptest.NewRecorder()
	s.Router().ServeHTTP(anonymous, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if anonymous.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status code = %d, want 401", anonymous.Code)
	}

	recorder := httptest.NewRecorder()
	s.writeServiceStatus(recorder, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status payload code = %d", recorder.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ari, ok := body["asterisk_ari"].(map[string]any)
	if !ok || ari["state"] != "connected" {
		t.Fatalf("status payload = %#v", body)
	}
}

func TestPublicStatusDoesNotExposeInfrastructureComponents(t *testing.T) {
	cfg := &config.Config{}
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.SetServiceStatus(func() any {
		return map[string]any{"asterisk_ari": map[string]string{"state": "connected"}, "database": map[string]string{"state": "connected"}}
	})
	recorder := httptest.NewRecorder()
	s.writePublicStatus(recorder, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["state"] != "up" || body["asterisk_ari"] != nil || body["database"] != nil {
		t.Fatalf("public status exposed component details: %#v", body)
	}
}

func TestSIPInvitePermissionDenialBuilds403Response(t *testing.T) {
	request := []byte("INVITE sip:1002@example.test SIP/2.0\r\nVia: SIP/2.0/WSS client.invalid;branch=z9hG4bK-1\r\nFrom: <sip:1001@example.test>;tag=a\r\nTo: <sip:1002@example.test>\r\nCall-ID: call-1\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n")
	if !isSIPInvite(request) {
		t.Fatal("INVITE was not detected")
	}
	response := string(sipForbiddenResponse(request))
	for _, expected := range []string{"SIP/2.0 403 Forbidden", "Via: SIP/2.0/WSS", "Call-ID: call-1", "CSeq: 1 INVITE", "Content-Length: 0"} {
		if !strings.Contains(response, expected) {
			t.Fatalf("403 response missing %q: %s", expected, response)
		}
	}
}

func TestLogoutAllowsGuardedSameOriginNavigation(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{"http://localhost:5173"}
	s := New(cfg, zap.NewNop(), events.NewBus())
	req := httptest.NewRequest(http.MethodGet, "/v1/auth/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(&http.Cookie{Name: "echopbx_session", Value: "test-session"})
	response := httptest.NewRecorder()
	s.Router().ServeHTTP(response, req)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("logout status=%d body=%s, want %d", response.Code, response.Body.String(), http.StatusSeeOther)
	}
	if got := response.Header().Get("Location"); got != "/login" {
		t.Fatalf("logout redirect=%q, want /login", got)
	}
	foundClearedSession := false
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "echopbx_session" && cookie.MaxAge < 0 {
			foundClearedSession = true
		}
	}
	if !foundClearedSession {
		t.Fatal("logout response did not clear the application session cookie")
	}
}

func TestLogoutKeepsCurrentAllowedConsoleHostname(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{"http://localhost:5173", "http://127.0.0.1:5173"}
	cfg.Auth.OIDCConsole = "http://localhost:5173"
	s := New(cfg, zap.NewNop(), events.NewBus())
	req := httptest.NewRequest(http.MethodGet, "/v1/auth/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Referer", "http://127.0.0.1:5173/")
	response := httptest.NewRecorder()
	s.Router().ServeHTTP(response, req)
	if got, want := response.Header().Get("Location"), "http://127.0.0.1:5173/login"; got != want {
		t.Fatalf("logout redirect=%q, want %q", got, want)
	}
}

func TestKeycloakLogoutURLIncludesIDTokenHint(t *testing.T) {
	got, err := keycloakLogoutURL(
		"https://identity.example.test/realms/EchoPBX/protocol/openid-connect/logout",
		"echopbx-gateway",
		"http://127.0.0.1:5173/login",
		"header.payload.sig",
	)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("client_id") != "echopbx-gateway" || query.Get("id_token_hint") != "header.payload.sig" || query.Get("post_logout_redirect_uri") != "http://127.0.0.1:5173/login" {
		t.Fatalf("logout query = %#v", query)
	}
}

func TestKeycloakProviderModeDisablesLocalPasswordLogin(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{"http://127.0.0.1:5173"}
	cfg.Auth.OIDCIssuer = "https://identity.example.test/realms/EchoPBX"
	s := New(cfg, zap.NewNop(), events.NewBus())

	providerReq := httptest.NewRequest(http.MethodGet, "/v1/auth/provider", nil)
	providerResp := httptest.NewRecorder()
	s.Router().ServeHTTP(providerResp, providerReq)
	if providerResp.Code != http.StatusOK || !strings.Contains(providerResp.Body.String(), `"provider":"keycloak"`) {
		t.Fatalf("provider mode response=%d %s", providerResp.Code, providerResp.Body.String())
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/v1/auth/login", strings.NewReader(`{"email":"owner@example.test","password":"secret"}`))
	loginReq.Header.Set("Origin", "http://127.0.0.1:5173")
	loginResp := httptest.NewRecorder()
	s.Router().ServeHTTP(loginResp, loginReq)
	if loginResp.Code != http.StatusNotFound {
		t.Fatalf("local password login status=%d; want 404 when Keycloak is configured", loginResp.Code)
	}
}

type assignedExtensionStub struct {
	extension   extensions.Extension
	provisioned []extensions.Extension
	err         error
}

func (s assignedExtensionStub) AssignedForUser(context.Context, string, string, string) (extensions.Extension, error) {
	return s.extension, s.err
}

func (s assignedExtensionStub) ListProvisionedForUser(context.Context, string, string) ([]extensions.Extension, error) {
	return s.provisioned, s.err
}

type softphoneCredentialStub struct {
	extension  extensions.Extension
	credential extensions.SoftphoneCredential
	err        error
}

func (s softphoneCredentialStub) AssignedSoftphoneCredential(context.Context, string, string, string) (extensions.Extension, extensions.SoftphoneCredential, error) {
	return s.extension, s.credential, s.err
}

func TestExtensionAdminAuthorizationAndUUIDValidation(t *testing.T) {
	cases := []struct {
		name, role, userID, extID string
		want                      int
	}{
		{"owner can assign", "owner", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", 204},
		{"agent denied", "agent", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", 403},
		{"malformed id rejected", "admin", "not-a-uuid", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			s := New(cfg, zap.NewNop(), events.NewBus())
			r := chi.NewRouter()
			r.Get("/users/{userID}/extensions/{extensionID}", func(w http.ResponseWriter, req *http.Request) {
				req = req.WithContext(actingAs(req.Context(), "cccccccc-cccc-4ccc-8ccc-cccccccccccc", tc.role))
				_, _, ok := s.requireExtensionAdmin(w, req)
				if ok {
					w.WriteHeader(204)
				}
			})
			resp := httptest.NewRecorder()
			r.ServeHTTP(resp, httptest.NewRequest("GET", "/users/"+tc.userID+"/extensions/"+tc.extID, nil))
			if resp.Code != tc.want {
				t.Fatalf("status=%d want %d body=%s", resp.Code, tc.want, resp.Body.String())
			}
		})
	}
}

func TestExtensionAssignmentMutationsRequireAllowedOrigin(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.AllowedOrigins = []string{"https://console.example.test"}
	s := New(cfg, zap.NewNop(), events.NewBus())
	route := chi.NewRouteContext()
	route.URLParams.Add("userID", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	route.URLParams.Add("extensionID", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")

	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"assign", s.assignExtension},
		{"unassign", s.unassignExtension},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/", nil)
			req.Header.Set("Origin", "https://attacker.example")
			req = req.WithContext(actingAs(req.Context(), "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "owner"))
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
			resp := httptest.NewRecorder()
			tc.handler.ServeHTTP(resp, req)
			if resp.Code != http.StatusForbidden {
				t.Fatalf("untrusted origin status=%d; want 403 (body=%s)", resp.Code, resp.Body.String())
			}
		})
	}
}

func TestLoginAttemptsAreRateLimitedAndExpire(t *testing.T) {
	cfg := &config.Config{}
	s := New(cfg, zap.NewNop(), events.NewBus())
	now := time.Now()
	for i := 0; i < 6; i++ {
		if !s.allowLoginAttempt("192.0.2.1", now) {
			t.Fatalf("attempt %d unexpectedly limited", i+1)
		}
	}
	if s.allowLoginAttempt("192.0.2.1", now) {
		t.Fatal("seventh attempt should be limited")
	}
	if !s.allowLoginAttempt("192.0.2.1", now.Add(61*time.Second)) {
		t.Fatal("attempt should be allowed after window expires")
	}
}

func TestSoftphoneConfigRequiresSecureOriginAndAssignment(t *testing.T) {
	const userID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const extensionID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{"http://localhost:5173"}
	cfg.Softphone.WebSocketURL = "wss://console.example.test/v1/softphone/ws"
	cfg.Asterisk.SIPWebSocketURL = "ws://192.0.2.10:8088/ws"
	cfg.Softphone.SIPDomain = "sip.example.test"
	cfg.Softphone.TURNServers = []config.ICEServer{{URLs: []string{"turns:turn.example.test:5349"}}}
	cfg.Softphone.Credentials = map[string]config.SIPCredential{"1001": {Username: "1001", Password: "a-long-secret-value"}}
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.assignedExtensions = assignedExtensionStub{extension: extensions.Extension{ID: extensionID, Number: "1001", Name: "Front desk"}}

	request := func(remote, origin string) *http.Request {
		req := httptest.NewRequest("GET", "/v1/me/extensions/"+extensionID+"/softphone", nil)
		req.RemoteAddr = remote
		req.Header.Set("Origin", origin)
		route := chi.NewRouteContext()
		route.URLParams.Add("extensionID", extensionID)
		ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
		ctx = actingAs(ctx, userID, "owner")
		return req.WithContext(ctx)
	}

	denied := httptest.NewRecorder()
	s.softphoneConfig(denied, request("192.0.2.10:1234", "http://localhost:5173"))
	if denied.Code != http.StatusForbidden {
		t.Fatalf("remote plaintext request status=%d, want 403", denied.Code)
	}

	unassigned := New(cfg, zap.NewNop(), events.NewBus())
	unassigned.assignedExtensions = assignedExtensionStub{err: sql.ErrNoRows}
	notFound := httptest.NewRecorder()
	unassigned.softphoneConfig(notFound, request("127.0.0.1:1234", "http://localhost:5173"))
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("unassigned extension status=%d, want 404", notFound.Code)
	}

	response := httptest.NewRecorder()
	s.softphoneConfig(response, request("127.0.0.1:1234", "http://localhost:5173"))
	if response.Code != http.StatusOK {
		t.Fatalf("assigned extension status=%d, want 200: %s", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store, private" {
		t.Fatalf("Cache-Control=%q, want no-store, private", got)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["authorizationPassword"] != "a-long-secret-value" || body["sipUri"] != "sip:1001@sip.example.test" {
		t.Fatalf("unexpected softphone config response: %#v", body)
	}
	if body["websocketUrl"] != "wss://console.example.test/v1/softphone/ws" {
		t.Fatalf("browser should receive only the EchoPBX WSS endpoint, got %#v", body["websocketUrl"])
	}

	// Same-origin GET/fetch requests can omit Origin; accept only when Fetch
	// Metadata confirms same-origin, while explicitly cross-site requests fail.
	sameOrigin := request("127.0.0.1:1234", "")
	sameOrigin.Header.Set("Sec-Fetch-Site", "same-origin")
	sameOriginResponse := httptest.NewRecorder()
	s.softphoneConfig(sameOriginResponse, sameOrigin)
	if sameOriginResponse.Code != http.StatusOK {
		t.Fatalf("same-origin fetch without Origin status=%d, want 200: %s", sameOriginResponse.Code, sameOriginResponse.Body.String())
	}
	referrerRequest := request("127.0.0.1:1234", "")
	referrerRequest.Header.Set("Referer", "http://localhost:5173/call-desk")
	referrerResponse := httptest.NewRecorder()
	s.softphoneConfig(referrerResponse, referrerRequest)
	if referrerResponse.Code != http.StatusOK {
		t.Fatalf("same-origin Referer fallback status=%d, want 200: %s", referrerResponse.Code, referrerResponse.Body.String())
	}

	crossSite := request("127.0.0.1:1234", "")
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	crossSiteResponse := httptest.NewRecorder()
	s.softphoneConfig(crossSiteResponse, crossSite)
	if crossSiteResponse.Code != http.StatusForbidden {
		t.Fatalf("cross-site fetch without Origin status=%d, want 403", crossSiteResponse.Code)
	}
}

func TestSoftphoneConfigFailsClosedWhenEncryptedCredentialLookupFails(t *testing.T) {
	const userID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const extensionID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{"http://localhost:5173"}
	cfg.Softphone.WebSocketURL = "wss://console.example.test/v1/softphone/ws"
	cfg.Asterisk.SIPWebSocketURL = "ws://192.0.2.10:8088/ws"
	cfg.Softphone.SIPDomain = "sip.example.test"
	cfg.Softphone.TURNServers = []config.ICEServer{{URLs: []string{"turns:turn.example.test:5349"}, Username: "static-user", Credential: "static-turn-secret"}}
	cfg.Softphone.Credentials = map[string]config.SIPCredential{"1001": {Username: "1001", Password: "a-long-static-secret"}}
	cfg.SecretEncryptionKey = []byte("0123456789abcdef0123456789abcdef")
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.assignedExtensions = assignedExtensionStub{extension: extensions.Extension{ID: extensionID, Number: "1001", Name: "Front desk", ProvisioningState: "active"}}
	s.softphoneCredentials = softphoneCredentialStub{err: errors.New("database query failed")}
	req := httptest.NewRequest(http.MethodGet, "/v1/me/extensions/"+extensionID+"/softphone", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", "http://localhost:5173")
	route := chi.NewRouteContext()
	route.URLParams.Add("extensionID", extensionID)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
	ctx = actingAs(ctx, userID, "owner")
	response := httptest.NewRecorder()
	s.softphoneConfig(response, req.WithContext(ctx))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("credential lookup error status=%d, want 503; response=%s", response.Code, response.Body.String())
	}
}

func TestSoftphoneConfigUsesEncryptedAssignedExtensionCredential(t *testing.T) {
	const userID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const extensionID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{"http://localhost:5173"}
	cfg.Softphone.WebSocketURL = "wss://console.example.test/v1/softphone/ws"
	cfg.Asterisk.SIPWebSocketURL = "ws://192.0.2.10:8088/ws"
	cfg.Softphone.SIPDomain = "sip.example.test"
	cfg.Softphone.TURNServers = []config.ICEServer{{URLs: []string{"turns:turn.example.test:5349"}}}
	box, err := secrets.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := box.Seal([]byte("generated-long-sip-secret"))
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.secretBox = box
	s.assignedExtensions = assignedExtensionStub{extension: extensions.Extension{ID: extensionID, Number: "1001", Name: "Front desk", ProvisioningState: "active"}}
	s.softphoneCredentials = softphoneCredentialStub{
		extension:  extensions.Extension{ID: extensionID, Number: "1001", Name: "Front desk", ProvisioningState: "active"},
		credential: extensions.SoftphoneCredential{Username: "echopbx_1001", Ciphertext: ciphertext},
	}
	req := httptest.NewRequest("GET", "/v1/me/extensions/"+extensionID+"/softphone", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", "http://localhost:5173")
	route := chi.NewRouteContext()
	route.URLParams.Add("extensionID", extensionID)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
	ctx = actingAs(ctx, userID, "owner")
	response := httptest.NewRecorder()
	s.softphoneConfig(response, req.WithContext(ctx))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["authorizationUsername"] != "echopbx_1001" || body["authorizationPassword"] != "generated-long-sip-secret" || body["sipUri"] != "sip:echopbx_1001@sip.example.test" {
		t.Fatalf("unexpected persisted credential response: %#v", body)
	}
}

func TestSoftphoneConfigMintsScopedEphemeralTURNCredentials(t *testing.T) {
	const userID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const extensionID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	sharedSecret := "0123456789abcdef0123456789abcdef"
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{"http://localhost:5173"}
	cfg.Asterisk.SIPWebSocketURL = "ws://192.0.2.10:8088/ws"
	cfg.Softphone.WebSocketURL = "ws://localhost:8080/v1/softphone/ws"
	cfg.Softphone.SIPDomain = "sip.example.test"
	cfg.Softphone.TURNSharedSecret = sharedSecret
	cfg.Softphone.TURNCredentialTTLSeconds = 3600
	cfg.Softphone.TURNServers = []config.ICEServer{{URLs: []string{"turns:turn.example.test:5349"}}}
	cfg.Softphone.Credentials = map[string]config.SIPCredential{"1001": {Username: "1001", Password: "a-long-static-sip-password"}}
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.assignedExtensions = assignedExtensionStub{extension: extensions.Extension{ID: extensionID, Number: "1001", Name: "Front desk"}}
	req := httptest.NewRequest(http.MethodGet, "/v1/me/extensions/"+extensionID+"/softphone", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", "http://localhost:5173")
	route := chi.NewRouteContext()
	route.URLParams.Add("extensionID", extensionID)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
	ctx = actingAs(ctx, userID, "owner")
	response := httptest.NewRecorder()
	s.softphoneConfig(response, req.WithContext(ctx))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body softphoneConfigResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.TURNServers) != 1 {
		t.Fatalf("TURN server count=%d", len(body.TURNServers))
	}
	turn := body.TURNServers[0]
	expiryText, subject, ok := strings.Cut(turn.Username, ":")
	if !ok || subject != "echopbx-"+userID+"-"+extensionID {
		t.Fatalf("TURN username is not scoped to the assigned user/extension: %q", turn.Username)
	}
	expiry, err := strconv.ParseInt(expiryText, 10, 64)
	if err != nil || expiry < time.Now().Add(59*time.Minute).Unix() || expiry > time.Now().Add(61*time.Minute).Unix() {
		t.Fatalf("TURN credential expiry=%q is not within the configured TTL", expiryText)
	}
	_, expectedCredential, err := secrets.TURNRESTCredential([]byte(sharedSecret), subject, time.Unix(expiry, 0))
	if err != nil || turn.Credential != expectedCredential {
		t.Fatalf("TURN credential does not match ephemeral shared-secret HMAC: %v", err)
	}
	if strings.Contains(turn.Credential, sharedSecret) || response.Header().Get("Cache-Control") != "no-store, private" {
		t.Fatal("TURN shared secret must not be returned or cached")
	}
}

func TestSIPWebSocketProxyRequiresAuthentication(t *testing.T) {
	const browserOrigin = "http://localhost:5173"
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{browserOrigin}
	s := New(cfg, zap.NewNop(), events.NewBus())

	// An unauthenticated upgrade is rejected before the proxy can connect upstream.
	unauthReq := httptest.NewRequest(http.MethodGet, "/v1/softphone/ws", nil)
	unauthReq.Header.Set("Origin", browserOrigin)
	unauthReq.Header.Set("Connection", "Upgrade")
	unauthReq.Header.Set("Upgrade", "websocket")
	unauthReq.Header.Set("Sec-WebSocket-Version", "13")
	unauthReq.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	unauthReq.Header.Set("Sec-WebSocket-Protocol", "sip")
	unauthResp := httptest.NewRecorder()
	s.Router().ServeHTTP(unauthResp, unauthReq)
	if unauthResp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated proxy status=%d, want 401", unauthResp.Code)
	}
}

func TestSecureRequestTrustsOnlyConfiguredForwardingProxy(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.TrustedProxyCIDRs = []string{"10.20.0.0/16"}
	s := New(cfg, zap.NewNop(), events.NewBus())
	cases := []struct {
		name, remote, proto string
		want                bool
	}{
		{"trusted proxy HTTPS", "10.20.1.15:8080", "https", true},
		{"trusted proxy WSS", "10.20.1.15:8080", "wss", true},
		{"untrusted peer spoof", "192.0.2.4:8080", "wss", false},
		{"trusted proxy plaintext", "10.20.1.15:8080", "http", false},
		{"ambiguous forwarded chain", "10.20.1.15:8080", "https,http", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remote
			req.Header.Set("X-Forwarded-Proto", tc.proto)
			if got := s.isSecureRequest(req); got != tc.want {
				t.Fatalf("isSecureRequest=%v want %v", got, tc.want)
			}
		})
	}
	tlsRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	tlsRequest.TLS = &tls.ConnectionState{}
	if !s.isSecureRequest(tlsRequest) {
		t.Fatal("direct TLS request must be recognized as secure")
	}
	if !s.secureCookiesEnabled() {
		t.Fatal("trusted proxy TLS deployment must issue Secure session cookies")
	}
	forwardedClient := httptest.NewRequest(http.MethodGet, "/", nil)
	forwardedClient.RemoteAddr = "10.20.1.15:8080"
	forwardedClient.Header.Set("X-Forwarded-For", "203.0.113.25")
	if got := s.clientAddress(forwardedClient); got != "203.0.113.25" {
		t.Fatalf("trusted proxy client address=%q", got)
	}
	spoofedClient := httptest.NewRequest(http.MethodGet, "/", nil)
	spoofedClient.RemoteAddr = "192.0.2.4:8080"
	spoofedClient.Header.Set("X-Forwarded-For", "203.0.113.25")
	if got := s.clientAddress(spoofedClient); got != "192.0.2.4" {
		t.Fatalf("untrusted forwarded client address used: %q", got)
	}
	ambiguousClient := httptest.NewRequest(http.MethodGet, "/", nil)
	ambiguousClient.RemoteAddr = "10.20.1.15:8080"
	ambiguousClient.Header.Set("X-Forwarded-For", "203.0.113.25, 10.20.0.5")
	if got := s.clientAddress(ambiguousClient); got != "10.20.1.15" {
		t.Fatalf("ambiguous forwarded client address used: %q", got)
	}
}

func TestSIPWebSocketProxyChecksOriginAndSIPProtocol(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{"http://localhost:5173"}
	s := New(cfg, zap.NewNop(), events.NewBus())
	request := func(origin string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/v1/softphone/ws", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Origin", origin)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		return req.WithContext(actingAs(req.Context(), "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "owner"))
	}

	deniedOrigin := httptest.NewRecorder()
	s.sipWebSocketProxy(deniedOrigin, request("https://attacker.example"))
	if deniedOrigin.Code != http.StatusForbidden {
		t.Fatalf("unapproved Origin status=%d, want 403", deniedOrigin.Code)
	}
	missingSIPProtocol := httptest.NewRecorder()
	s.sipWebSocketProxy(missingSIPProtocol, request("http://localhost:5173"))
	if missingSIPProtocol.Code != http.StatusBadRequest {
		t.Fatalf("missing SIP subprotocol status=%d, want 400", missingSIPProtocol.Code)
	}
}

func TestSIPWebSocketProxyRequiresAnActiveAssignedExtension(t *testing.T) {
	const origin = "http://localhost:5173"
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{origin}
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.assignedExtensions = assignedExtensionStub{}
	req := httptest.NewRequest(http.MethodGet, "/v1/softphone/ws", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", origin)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Sec-WebSocket-Protocol", "sip")
	req = req.WithContext(actingAs(req.Context(), "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "owner"))
	resp := httptest.NewRecorder()
	s.sipWebSocketProxy(resp, req)
	if resp.Code != http.StatusForbidden {
		t.Fatalf("unassigned user SIP proxy status=%d; want 403", resp.Code)
	}
}

func TestProxyWebSocketPairRelaysSIPFrames(t *testing.T) {
	browserProxy, browserClient := newPipeWebSocketPair(t)
	asteriskProxy, asteriskPeer := newPipeWebSocketPair(t)
	done := make(chan struct{})
	go func() {
		proxyWebSocketPair(browserProxy, asteriskProxy, true)
		close(done)
	}()
	defer func() {
		_ = browserClient.Close()
		_ = asteriskPeer.Close()
		<-done
	}()
	if err := browserClient.WriteMessage(websocket.TextMessage, []byte("REGISTER sip.example.test")); err != nil {
		t.Fatal(err)
	}
	typ, message, err := asteriskPeer.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.TextMessage || string(message) != "REGISTER sip.example.test" {
		t.Fatalf("Asterisk received type=%d message=%q", typ, message)
	}
	if err := asteriskPeer.WriteMessage(websocket.TextMessage, []byte("SIP/2.0 200 OK")); err != nil {
		t.Fatal(err)
	}
	typ, message, err = browserClient.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.TextMessage || string(message) != "SIP/2.0 200 OK" {
		t.Fatalf("browser received type=%d message=%q", typ, message)
	}
}

func TestSIPWebSocketProxyUpgradesAndRelaysToAsterisk(t *testing.T) {
	const origin = "http://localhost:5173"
	cfg := &config.Config{}
	cfg.HTTP.DevMode = true
	cfg.HTTP.AllowedOrigins = []string{origin}
	cfg.Asterisk.SIPWebSocketURL = "ws://asterisk.internal:8088/ws"
	s := New(cfg, zap.NewNop(), events.NewBus())
	s.assignedExtensions = assignedExtensionStub{provisioned: []extensions.Extension{{ID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", Number: "1001", ProvisioningState: "active", SoftphoneEnabled: true}}}
	asteriskSide, asteriskClient := newPipeWebSocketPair(t)
	s.sipWebSocketDial = func(_ context.Context, endpoint string) (*websocket.Conn, error) {
		if endpoint != cfg.Asterisk.SIPWebSocketURL {
			t.Errorf("upstream endpoint=%q, want %q", endpoint, cfg.Asterisk.SIPWebSocketURL)
		}
		return asteriskSide, nil
	}
	browser := startPipeWebSocketHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "127.0.0.1:1234"
		r = r.WithContext(actingAs(r.Context(), "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "owner"))
		s.sipWebSocketProxy(w, r)
	}))
	defer browser.Close()
	defer asteriskClient.Close()

	if browser.Subprotocol() != "sip" {
		t.Fatalf("browser subprotocol=%q, want sip", browser.Subprotocol())
	}
	if err := browser.WriteMessage(websocket.TextMessage, []byte("INVITE sip:1002@example.test SIP/2.0")); err != nil {
		t.Fatal(err)
	}
	typ, message, err := asteriskClient.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.TextMessage || string(message) != "INVITE sip:1002@example.test SIP/2.0" {
		t.Fatalf("Asterisk received type=%d message=%q", typ, message)
	}
	if err := asteriskClient.WriteMessage(websocket.TextMessage, []byte("SIP/2.0 100 Trying")); err != nil {
		t.Fatal(err)
	}
	typ, message, err = browser.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.TextMessage || string(message) != "SIP/2.0 100 Trying" {
		t.Fatalf("browser received type=%d message=%q", typ, message)
	}
}

type pipeResponseWriter struct {
	conn net.Conn
	rw   *bufio.ReadWriter
	code int
	head http.Header
}

func (w *pipeResponseWriter) Header() http.Header         { return w.head }
func (w *pipeResponseWriter) WriteHeader(code int)        { w.code = code }
func (w *pipeResponseWriter) Write(p []byte) (int, error) { return w.rw.Write(p) }
func (w *pipeResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, w.rw, nil
}

func newPipeWebSocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	serverRaw, clientRaw := net.Pipe()
	t.Cleanup(func() { _ = serverRaw.Close(); _ = clientRaw.Close() })
	type result struct {
		conn *websocket.Conn
		err  error
	}
	accepted := make(chan result, 1)
	go func() {
		reader := bufio.NewReader(serverRaw)
		req, err := http.ReadRequest(reader)
		if err != nil {
			accepted <- result{err: err}
			return
		}
		upgrader := websocket.Upgrader{Subprotocols: []string{"sip"}, CheckOrigin: func(*http.Request) bool { return true }}
		writer := &pipeResponseWriter{conn: serverRaw, rw: bufio.NewReadWriter(reader, bufio.NewWriter(serverRaw)), head: make(http.Header)}
		conn, err := upgrader.Upgrade(writer, req, nil)
		accepted <- result{conn: conn, err: err}
	}()
	endpoint, _ := url.Parse("ws://echopbx.test/ws")
	client, _, err := websocket.NewClient(clientRaw, endpoint, http.Header{"Sec-WebSocket-Protocol": []string{"sip"}}, 1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	if server.err != nil {
		t.Fatal(server.err)
	}
	if client.Subprotocol() != "sip" || server.conn.Subprotocol() != "sip" {
		t.Fatalf("SIP subprotocol not negotiated: client=%q server=%q", client.Subprotocol(), server.conn.Subprotocol())
	}
	return server.conn, client
}

func startPipeWebSocketHandler(t *testing.T, handler http.Handler) *websocket.Conn {
	t.Helper()
	serverRaw, clientRaw := net.Pipe()
	t.Cleanup(func() { _ = serverRaw.Close(); _ = clientRaw.Close() })
	go func() {
		reader := bufio.NewReader(serverRaw)
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		req.RemoteAddr = "127.0.0.1:1234"
		writer := &pipeResponseWriter{conn: serverRaw, rw: bufio.NewReadWriter(reader, bufio.NewWriter(serverRaw)), head: make(http.Header)}
		handler.ServeHTTP(writer, req)
	}()
	endpoint, _ := url.Parse("ws://echopbx.test/v1/softphone/ws")
	client, _, err := websocket.NewClient(clientRaw, endpoint, http.Header{
		"Origin":                 []string{"http://localhost:5173"},
		"Sec-WebSocket-Protocol": []string{"sip"},
	}, 1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// actingAs is the context the auth and tenant middleware leave for a handler:
// a signed-in account with a role in tenant 1.
func actingAs(ctx context.Context, userID, role string) context.Context {
	ctx = context.WithValue(ctx, claimsContextKey{}, map[string]any{"sub": userID})
	return context.WithValue(ctx, tenantContextKey{}, &tenantContext{Tenant: extensions.Tenant{ID: "dddddddd-dddd-4ddd-8ddd-dddddddddddd", Number: 1, Name: "Default"}, Role: role})
}

func TestProxyRefusesCallingAndTransferringWithoutPermission(t *testing.T) {
	for _, method := range []string{"INVITE", "REFER"} {
		t.Run(method, func(t *testing.T) {
			browserProxy, browserClient := newPipeWebSocketPair(t)
			asteriskProxy, asteriskPeer := newPipeWebSocketPair(t)
			done := make(chan struct{})
			go func() {
				proxyWebSocketPair(browserProxy, asteriskProxy, false)
				close(done)
			}()
			defer func() {
				_ = browserClient.Close()
				_ = asteriskPeer.Close()
				<-done
			}()
			request := method + " sip:1002@example.test SIP/2.0\r\nCall-ID: call-1\r\nCSeq: 2 " + method + "\r\nContent-Length: 0\r\n\r\n"
			if err := browserClient.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
				t.Fatal(err)
			}
			_ = browserClient.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, message, err := browserClient.ReadMessage()
			if err != nil {
				t.Fatalf("no refusal for %s: %v", method, err)
			}
			if !strings.HasPrefix(string(message), "SIP/2.0 403 Forbidden") {
				t.Fatalf("browser received %q", message)
			}
		})
	}
}

func TestPublicStatusSaysWhenSomethingIsDownWithoutNamingIt(t *testing.T) {
	for state, want := range map[string]string{"connected": "up", "checking": "up", "not_configured": "up", "disconnected": "degraded", "unavailable": "degraded"} {
		s := New(&config.Config{}, zap.NewNop(), events.NewBus())
		s.SetServiceStatus(func() any {
			return map[string]any{"database": map[string]string{"state": "connected"}, "asterisk_ari": map[string]string{"state": state, "last_error": "secret detail"}}
		})
		recorder := httptest.NewRecorder()
		s.writePublicStatus(recorder, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
		var body map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["state"] != want || len(body) != 3 {
			t.Fatalf("component %s: status=%v, want only state=%q, service and time", state, body, want)
		}
	}
}
