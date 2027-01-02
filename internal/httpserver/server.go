package httpserver

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/jwt"
	"github.com/EchoPBX/echopbx-gateway/internal/linestatus"
	"github.com/EchoPBX/echopbx-gateway/internal/oidc"
	"github.com/EchoPBX/echopbx-gateway/internal/secrets"
	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
	"github.com/EchoPBX/echopbx-sdk"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
)

type Server struct {
	cfg           *config.Config
	log           *zap.Logger
	bus           sdk.Bus
	r             *chi.Mux
	jwt           *jwt.Validator
	jwtErr        error
	serviceStatus func() any
	lineMonitor   interface {
		Status(context.Context, []string) map[string]linestatus.Status
	}
	extensions         *extensions.Repository
	assignedExtensions interface {
		AssignedForUser(context.Context, string, string, string) (extensions.Extension, error)
		ListProvisionedForUser(context.Context, string, string) ([]extensions.Extension, error)
	}
	softphoneCredentials interface {
		AssignedSoftphoneCredential(context.Context, string, string, string) (extensions.Extension, extensions.SoftphoneCredential, error)
	}
	realtimeProjector interface {
		ProvisionEndpoint(context.Context, asteriskrealtime.Endpoint) error
		RemoveEndpoint(context.Context, string) error
		RemoveDevice(context.Context, string) error
		RevokeEndpoint(context.Context, string, string) error
		ListDialplan(context.Context) ([]asteriskrealtime.DialplanRule, error)
		ReplaceDialplan(context.Context, string, string, []asteriskrealtime.DialplanPriority) error
		DeleteDialplan(context.Context, string, string) error
		ReplaceGenerated(context.Context, string, string, []dialplan.Application) error
		ReplaceLinks(context.Context, string, map[string][]dialplan.Application) error
		ReplaceFlows(context.Context, string, map[string][]dialplan.Application) error
		ProvisionCarrier(context.Context, asteriskrealtime.Carrier) error
		SyncContexts(context.Context, []string) error
		DeleteTenantDialplan(context.Context, int) error
		HasLineAccount(context.Context, string, string, string) (bool, error)
		SetMohSuggest(context.Context, []string, string) error
	}
	dialplanReloader interface{ ReloadDialplan(context.Context) error }
	// queueEngine is nil until the queues run.
	queueEngine queueEngine
	// asteriskMu serialises configuration changes that reach Asterisk, so a
	// context sync or tenant deletion never interleaves with a publish.
	asteriskMu       sync.Mutex
	sipSockets       sipSockets
	sipWebSocketDial func(context.Context, string) (*websocket.Conn, error)
	secretBox        *secrets.Box
	loginMu          sync.Mutex
	loginAttempts    map[string][]time.Time
	oidcMu           sync.Mutex
	oidcStates       map[string]oidcAuthState
	musicReloader    interface{ ReloadMusic(context.Context) error }
	// syncMu guards what the sound sync program last reported and what Asterisk
	// has reloaded since the gateway started. musicReloadMu keeps two reports
	// from reloading at once.
	syncMu        sync.Mutex
	syncReport    sounds.Report
	syncReportAt  time.Time
	reloadedMusic string
	musicReloadMu sync.Mutex
}

type oidcAuthState struct {
	nonce, verifier string
	expiresAt       time.Time
}

func New(cfg *config.Config, log *zap.Logger, bus sdk.Bus) *Server {
	v, jwtErr := jwt.NewValidator(cfg.Auth.JWTPublicKeys, cfg.Auth.Issuer, cfg.Auth.Audience)
	secretBox, _ := secrets.New(cfg.SecretEncryptionKey)
	r := chi.NewRouter()
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins: cfg.HTTP.AllowedOrigins,
		AllowedMethods: []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders: []string{"Accept", "Authorization", "Content-Type", tenantHeader},
	}))
	s := &Server{cfg: cfg, log: log, bus: bus, r: r, jwt: v, jwtErr: jwtErr, secretBox: secretBox, loginAttempts: make(map[string][]time.Time), oidcStates: make(map[string]oidcAuthState)}
	// Until main sets one that can ask Asterisk, every line is "unknown".
	s.lineMonitor = linestatus.New(nil, time.Now)
	s.routes()
	return s
}

func (s *Server) Router() http.Handler { return s.r }
func (s *Server) Reload(cfg *config.Config) {
	s.cfg = cfg
	s.secretBox, _ = secrets.New(cfg.SecretEncryptionKey)
}
func (s *Server) SetServiceStatus(provider func() any) { s.serviceStatus = provider }
func (s *Server) SetLineMonitor(monitor interface {
	Status(context.Context, []string) map[string]linestatus.Status
}) {
	s.lineMonitor = monitor
}
func (s *Server) SetExtensionRepository(repo *extensions.Repository) {
	s.extensions = repo
	s.assignedExtensions = repo
	s.softphoneCredentials = repo
	repo.OnRevoke(s.revokeCredentials)
}
func (s *Server) SetRealtimeProjector(projector interface {
	ProvisionEndpoint(context.Context, asteriskrealtime.Endpoint) error
	RemoveEndpoint(context.Context, string) error
	RemoveDevice(context.Context, string) error
	RevokeEndpoint(context.Context, string, string) error
	ListDialplan(context.Context) ([]asteriskrealtime.DialplanRule, error)
	ReplaceDialplan(context.Context, string, string, []asteriskrealtime.DialplanPriority) error
	DeleteDialplan(context.Context, string, string) error
	ReplaceGenerated(context.Context, string, string, []dialplan.Application) error
	ReplaceLinks(context.Context, string, map[string][]dialplan.Application) error
	ReplaceFlows(context.Context, string, map[string][]dialplan.Application) error
	ProvisionCarrier(context.Context, asteriskrealtime.Carrier) error
	SyncContexts(context.Context, []string) error
	DeleteTenantDialplan(context.Context, int) error
	HasLineAccount(context.Context, string, string, string) (bool, error)
	SetMohSuggest(context.Context, []string, string) error
}) {
	s.realtimeProjector = projector
}

func (s *Server) routes() {
	s.r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// The desk polls this after sign-in. The development route below stays
	// unauthenticated and loopback-only so a laptop can see the same payload
	// before a session exists.
	// Ordinary users see only a provider-agnostic up/down signal. Detailed
	// infrastructure diagnostics are deliberately restricted to administrators.
	s.r.Get("/v1/status", s.auth(s.writePublicStatus))
	s.r.Get("/v1/system/state", s.auth(s.writeSystemState))
	s.r.Get("/v1/dev/status", func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.HTTP.DevMode || !remoteIsLoopback(r.RemoteAddr) {
			http.NotFound(w, r)
			return
		}
		s.writeServiceStatus(w, r)
	})

	s.r.Get("/v1/info", s.auth(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{"name": "echopbx-gateway", "time": time.Now().UTC()}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	s.r.Get("/v1/auth/login", s.oidcLogin)
	s.r.Get("/v1/auth/callback", s.oidcCallback)
	s.r.Post("/v1/auth/login", s.login) // local password fallback is disabled once OIDC is configured
	// Logout is a guarded same-origin navigation so the browser can follow the
	// Gateway's redirect to the identity provider without form submission quirks.
	s.r.Get("/v1/auth/logout", s.logout)
	s.r.Post("/v1/auth/logout", s.logout) // retain POST compatibility for API clients
	s.r.Get("/v1/auth/provider", func(w http.ResponseWriter, r *http.Request) {
		provider := "local"
		if s.cfg.Auth.OIDCIssuer != "" {
			provider = "keycloak"
		} else if !s.cfg.HTTP.DevMode {
			provider = "unavailable"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"provider": provider})
	})
	s.r.Get("/v1/auth/me", s.auth(s.me))
	s.platformRoutes()
	s.inviteRoutes()
	s.r.Get("/v1/permissions", s.tenantRoute(s.listPermissions))
	s.r.Get("/v1/roles", s.tenantRoute(s.listRoles))
	s.r.Get("/v1/roles/assignable", s.tenantRoute(s.listAssignableRoles))
	s.r.Post("/v1/roles", s.tenantRoute(s.createRole))
	s.r.Put("/v1/roles/{roleName}", s.tenantRoute(s.updateRole))
	s.r.Delete("/v1/roles/{roleName}", s.tenantRoute(s.deleteRole))

	s.r.Get("/v1/calls", s.tenantRoute(s.listMyCalls))
	s.r.Get("/v1/me/calls", s.tenantRoute(s.listMyCalls))
	s.r.Post("/v1/me/calls", s.tenantRoute(s.recordMyCall))
	s.r.Get("/v1/me/contacts", s.tenantRoute(s.listMyContacts))
	s.r.Post("/v1/me/contacts", s.tenantRoute(s.saveMyContact))
	s.r.Delete("/v1/me/contacts/{contactID}", s.tenantRoute(s.deleteMyContact))

	s.r.Get("/v1/me/extensions", s.tenantRoute(s.listMyExtensions))
	s.r.Get("/v1/me/extensions/{extensionID}/softphone", s.tenantRoute(s.softphoneConfig))
	// Tracked before anything is authorised, so that a revocation committing
	// meanwhile still finds the socket.
	s.r.Get("/v1/softphone/ws", s.auth(s.trackSIPSocket(s.requireTenant(s.sipWebSocketProxy))))
	s.r.Get("/v1/extensions", s.tenantRoute(s.listExtensions))
	s.r.Post("/v1/extensions", s.tenantRoute(s.createExtension))
	s.r.Put("/v1/extensions/{extensionID}", s.tenantRoute(s.renameExtension))
	s.r.Patch("/v1/extensions/{extensionID}", s.tenantRoute(s.updateExtension))
	s.r.Post("/v1/extensions/{extensionID}/sip-account", s.tenantRoute(s.newSIPAccount))
	s.r.Post("/v1/extensions/{extensionID}/provision", s.tenantRoute(s.provisionExtension))
	s.r.Delete("/v1/extensions/{extensionID}", s.tenantRoute(s.deleteExtension))
	s.r.Get("/v1/dialplan", s.tenantRoute(s.listDialplan))
	s.r.Post("/v1/dialplan/contexts", s.tenantRoute(s.createDialplanContext))
	s.r.Delete("/v1/dialplan/contexts/{context}", s.tenantRoute(s.deleteDialplanContext))
	s.r.Get("/v1/dialplan/{context}/{extension}", s.tenantRoute(s.getDialplanRoute))
	s.r.Put("/v1/dialplan/{context}/{extension}", s.tenantRoute(s.saveDialplanRoute))
	s.r.Delete("/v1/dialplan/{context}/{extension}", s.tenantRoute(s.deleteDialplanRoute))
	s.r.Get("/v1/call-flows", s.tenantRoute(s.listFlows))
	s.r.Post("/v1/call-flows", s.tenantRoute(s.saveFlow))
	s.r.Put("/v1/call-flows/{flowID}", s.tenantRoute(s.saveFlow))
	s.r.Delete("/v1/call-flows/{flowID}", s.tenantRoute(s.deleteFlow))
	s.r.Get("/v1/queues", s.tenantRoute(s.listQueues))
	s.r.Post("/v1/queues", s.tenantRoute(s.saveQueue))
	s.r.Get("/v1/queues/candidates", s.tenantRoute(s.listQueueCandidates))
	s.r.Put("/v1/queues/{queueID}", s.tenantRoute(s.saveQueue))
	s.r.Delete("/v1/queues/{queueID}", s.tenantRoute(s.deleteQueue))
	s.r.Put("/v1/queues/{queueID}/members/{extensionID}", s.tenantRoute(s.setQueueMember))
	s.r.Get("/v1/me/queues", s.tenantRoute(s.listMyQueues))
	s.r.Put("/v1/me/queues/{queueID}/extensions/{extensionID}", s.tenantRoute(s.setMyQueue))
	s.soundSyncRoutes()
	s.r.Get("/v1/sounds", s.tenantRoute(s.listSounds))
	s.r.Post("/v1/sounds", s.tenantRoute(s.addSound))
	s.r.Put("/v1/sounds/{soundID}/audio", s.tenantRoute(s.replaceSound))
	s.r.Get("/v1/sounds/{soundID}/audio", s.tenantRoute(s.soundAudio))
	s.r.Patch("/v1/sounds/{soundID}", s.tenantRoute(s.renameSound))
	s.r.Delete("/v1/sounds/{soundID}", s.tenantRoute(s.deleteSound))
	s.r.Get("/v1/music", s.tenantRoute(s.listMusic))
	s.r.Put("/v1/music/hold", s.tenantRoute(s.chooseHoldMusic))
	s.r.Post("/v1/music", s.tenantRoute(s.saveCollection))
	s.r.Put("/v1/music/{collectionID}", s.tenantRoute(s.saveCollection))
	s.r.Delete("/v1/music/{collectionID}", s.tenantRoute(s.deleteCollection))
	s.r.Get("/v1/gateways", s.tenantRoute(s.listGateways))
	s.r.Post("/v1/gateways", s.tenantRoute(s.createGateway))
	s.r.Put("/v1/gateways/{gatewayID}", s.tenantRoute(s.updateGateway))
	s.r.Delete("/v1/gateways/{gatewayID}", s.tenantRoute(s.deleteGateway))
	s.r.Get("/v1/sip-trunks", s.tenantRoute(s.listSIPTrunks))
	s.r.Post("/v1/sip-trunks", s.tenantRoute(s.createSIPTrunk))
	s.r.Get("/v1/sip-trunks/status", s.tenantRoute(s.lineStatus))
	s.r.Put("/v1/sip-trunks/{trunkID}", s.tenantRoute(s.updateSIPTrunk))
	s.r.Delete("/v1/sip-trunks/{trunkID}", s.tenantRoute(s.deleteSIPTrunk))
	s.r.Post("/v1/sip-trunks/{trunkID}/sip-account", s.tenantRoute(s.newLineAccount))
	s.r.Post("/v1/sip-trunks/{trunkID}/provision", s.tenantRoute(s.provisionLine))
	s.r.Get("/v1/tenant-links", s.tenantRoute(s.listTenantLinks))
	s.r.Post("/v1/tenant-links", s.tenantRoute(s.createTenantLink))
	s.r.Post("/v1/tenant-links/{id}/accept", s.tenantRoute(s.acceptTenantLink))
	s.r.Delete("/v1/tenant-links/{id}", s.tenantRoute(s.deleteTenantLink))
	s.r.Put("/v1/tenant-links/{id}/extensions", s.tenantRoute(s.setTenantLinkExtensions))
	s.r.Get("/v1/users", s.tenantRoute(s.listUsers))
	s.r.Get("/v1/users/{userID}", s.tenantRoute(s.getUser))
	s.r.Get("/v1/users/{userID}/extensions", s.tenantRoute(s.listUserExtensions))
	s.r.Put("/v1/users/{userID}/extensions/{extensionID}", s.tenantRoute(s.assignExtension))
	s.r.Delete("/v1/users/{userID}/extensions/{extensionID}", s.tenantRoute(s.unassignExtension))
	s.r.Put("/v1/users/{userID}/role", s.tenantRoute(s.setUserRole))
	s.r.Delete("/v1/users/{userID}", s.tenantRoute(s.deleteUser))
	s.r.Get("/v1/users/{userID}/calls", s.tenantRoute(s.listUserCalls))
	s.r.Get("/v1/users/{userID}/contacts", s.tenantRoute(s.listUserContacts))
	s.r.Post("/v1/users/{userID}/contacts", s.tenantRoute(s.saveUserContact))
	s.r.Put("/v1/users/{userID}/contacts/{contactID}", s.tenantRoute(s.updateUserContact))
	s.r.Delete("/v1/users/{userID}/contacts/{contactID}", s.tenantRoute(s.deleteUserContact))

	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		return origin == "http://localhost:5173" || origin == "http://127.0.0.1:5173"
	}}
	s.r.Get("/v1/events", func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.HTTP.DevMode || !remoteIsLoopback(r.RemoteAddr) {
			http.NotFound(w, r)
			return
		}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			s.log.Warn("ws upgrade failed", zap.Error(err))
			return
		}

		// suscripción al bus
		ch := s.bus.Subscribe()

		// escritor: empuja eventos al cliente
		go func() {
			defer func() {
				s.bus.Unsubscribe(ch)
				_ = conn.Close()
			}()
			for ev := range ch {
				// si el cliente se fue, WriteJSON devolverá error y salimos
				if err := conn.WriteJSON(ev); err != nil {
					s.log.Debug("ws write error", zap.Error(err))
					return
				}
			}
		}()

		// lector mínimo para detectar cierre del cliente (control frames)
		conn.SetReadLimit(1024)
		_ = conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		conn.SetPongHandler(func(string) error {
			_ = conn.SetReadDeadline(time.Now().Add(60 * time.Second))
			return nil
		})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				// cualquier error de lectura implica cierre del lado cliente
				return
			}
		}
	})
}

func (s *Server) writeServiceStatus(w http.ResponseWriter, _ *http.Request) {
	status := map[string]any{"service": "running", "time": time.Now().UTC()}
	if s.serviceStatus != nil {
		if details, ok := s.serviceStatus().(map[string]any); ok {
			for key, value := range details {
				status[key] = value
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}

func (s *Server) writePublicStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"state": s.publicState(), "service": "EchoPBX", "time": time.Now().UTC()})
}

// publicState sums up the components in one word, so that everyone can be told
// something is wrong without being told what EchoPBX is made of.
func (s *Server) publicState() string {
	if s.serviceStatus == nil {
		return "up"
	}
	var components map[string]struct {
		State string `json:"state"`
	}
	encoded, err := json.Marshal(s.serviceStatus())
	if err != nil || json.Unmarshal(encoded, &components) != nil {
		return "up"
	}
	for _, component := range components {
		if component.State == "disconnected" || component.State == "unavailable" {
			return "degraded"
		}
	}
	return "up"
}

func (s *Server) writeSystemState(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlatformAdmin(w, r) {
		return
	}
	s.writeServiceStatus(w, r)
}

func (s *Server) listPermissions(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "system.roles.manage") {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(extensions.AvailablePermissions)
}

func (s *Server) listRoles(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "system.roles.manage") {
		return
	}
	if s.extensions == nil {
		http.Error(w, "role service unavailable", http.StatusServiceUnavailable)
		return
	}
	roles, err := s.extensions.ListRoles(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.log.Warn("list roles failed", zap.Error(err))
		http.Error(w, "unable to load roles", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(roles)
}

func (s *Server) listAssignableRoles(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "users.manage") {
		return
	}
	if s.extensions == nil {
		http.Error(w, "role service unavailable", http.StatusServiceUnavailable)
		return
	}
	roles, err := s.extensions.ListRoles(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.log.Warn("list assignable roles failed", zap.Error(err))
		http.Error(w, "unable to load roles", http.StatusInternalServerError)
		return
	}
	type option struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	out := make([]option, 0, len(roles))
	for _, role := range roles {
		out = append(out, option{Name: role.Name, Description: role.Description})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) setUserRole(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) || !s.requirePermission(w, r, "users.manage") {
		return
	}
	if s.extensions == nil {
		http.Error(w, "user service unavailable", http.StatusServiceUnavailable)
		return
	}
	userID := chi.URLParam(r, "userID")
	if !uuidPattern.MatchString(userID) {
		http.Error(w, "invalid user id", http.StatusBadRequest)
		return
	}
	var input struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&input); err != nil {
		http.Error(w, "invalid role assignment", http.StatusBadRequest)
		return
	}
	input.Role = strings.TrimSpace(input.Role)
	if !roleNamePattern.MatchString(input.Role) {
		http.Error(w, "invalid role name", http.StatusBadRequest)
		return
	}
	tc := requestTenant(r)
	if err := s.withRevocation(r.Context(), func(ctx context.Context) error {
		return s.extensions.SetUserRole(ctx, tc.Tenant.ID, userID, input.Role, tc.Role)
	}); err != nil {
		s.writeMemberError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteUser removes the membership; the account stays.
func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) || !s.requirePermission(w, r, "users.manage") {
		return
	}
	userID := chi.URLParam(r, "userID")
	if !uuidPattern.MatchString(userID) {
		http.Error(w, "invalid user id", http.StatusBadRequest)
		return
	}
	actorID, ok := s.sessionUserID(w, r)
	if !ok {
		return
	}
	if actorID == userID {
		http.Error(w, "you cannot remove yourself", http.StatusConflict)
		return
	}
	if s.extensions == nil {
		http.Error(w, "user service unavailable", http.StatusServiceUnavailable)
		return
	}
	tc := requestTenant(r)
	if err := s.withRevocation(r.Context(), func(ctx context.Context) error {
		return s.extensions.RemoveMember(ctx, tc.Tenant.ID, userID, tc.Role)
	}); err != nil {
		s.writeMemberError(w, r, err)
		return
	}
	s.sipSockets.closeUser(userID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeMemberError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, extensions.ErrRevocation):
		s.writeRevocationError(w, err)
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case errors.Is(err, extensions.ErrRoleUnknown):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, extensions.ErrOwnerOnly), errors.Is(err, extensions.ErrAdminOnly), errors.Is(err, extensions.ErrPermissionNotHeld):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, extensions.ErrLastOwner):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		s.log.Warn("change tenant member failed", zap.Error(err))
		http.Error(w, "unable to change the member", http.StatusInternalServerError)
	}
}

type roleRequest struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Permissions []string `json:"permissions"`
}

var roleNamePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{1,39}$`)

func (s *Server) saveRole(w http.ResponseWriter, r *http.Request, name string, create bool) {
	if !s.requireConfigOrigin(w, r, false) || !s.requirePermission(w, r, "system.roles.manage") {
		return
	}
	if s.extensions == nil {
		http.Error(w, "role service unavailable", http.StatusServiceUnavailable)
		return
	}
	var body roleRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		http.Error(w, "invalid role body", http.StatusBadRequest)
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	body.Description = strings.TrimSpace(body.Description)
	if create {
		name = body.Name
	} else {
		name = strings.TrimSpace(name)
	}
	if !roleNamePattern.MatchString(name) {
		http.Error(w, "invalid role name", http.StatusBadRequest)
		return
	}
	if !create && name != body.Name && body.Name != "" {
		http.Error(w, "role name cannot be changed", http.StatusBadRequest)
		return
	}
	allowed := map[string]bool{}
	for _, p := range extensions.AvailablePermissions {
		allowed[p] = true
	}
	for _, p := range body.Permissions {
		if !allowed[p] {
			http.Error(w, "unknown permission", http.StatusBadRequest)
			return
		}
	}
	tc := requestTenant(r)
	if err := s.extensions.CheckPermissionGrant(r.Context(), tc.Tenant.ID, tc.Role, body.Permissions); err != nil {
		s.writeMemberError(w, r, err)
		return
	}
	var err error
	if create {
		err = s.extensions.CreateRole(r.Context(), requestTenant(r).Tenant.ID, name, body.Description, body.Permissions)
	} else {
		err = s.withRevocation(r.Context(), func(ctx context.Context) error {
			return s.extensions.UpdateRole(ctx, tc.Tenant.ID, name, body.Description, body.Permissions)
		})
	}
	if errors.Is(err, extensions.ErrRevocation) {
		s.writeRevocationError(w, err)
		return
	}
	if errors.Is(err, extensions.ErrRoleExists) {
		http.Error(w, "a role with this name already exists", http.StatusConflict)
		return
	}
	if errors.Is(err, extensions.ErrSystemRole) {
		if create {
			http.Error(w, "system role names are reserved", http.StatusConflict)
		} else {
			http.Error(w, "system roles cannot be changed", http.StatusConflict)
		}
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log.Warn("save role failed", zap.Error(err))
		http.Error(w, "unable to save role", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *Server) createRole(w http.ResponseWriter, r *http.Request) { s.saveRole(w, r, "", true) }
func (s *Server) updateRole(w http.ResponseWriter, r *http.Request) {
	s.saveRole(w, r, chi.URLParam(r, "roleName"), false)
}
func (s *Server) deleteRole(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) || !s.requirePermission(w, r, "system.roles.manage") {
		return
	}
	if s.extensions == nil {
		http.Error(w, "role service unavailable", http.StatusServiceUnavailable)
		return
	}
	err := s.extensions.DeleteRole(r.Context(), requestTenant(r).Tenant.ID, chi.URLParam(r, "roleName"))
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, extensions.ErrSystemRole) {
		http.Error(w, "system roles cannot be deleted", http.StatusConflict)
		return
	}
	if errors.Is(err, extensions.ErrRoleInUse) {
		http.Error(w, "roles assigned to users cannot be deleted", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "unable to delete role", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := s.sessionClaims(r)
		if claims == nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), claimsContextKey{}, map[string]any(claims))))
	}
}

type claimsContextKey struct{}

// sessionClaims returns who is signed in, or nil.
func (s *Server) sessionClaims(r *http.Request) map[string]any {
	tok := r.Header.Get("Authorization")
	var claims map[string]any
	if strings.HasPrefix(tok, "Bearer ") && s.jwt != nil && s.jwtErr == nil {
		parsed, err := s.jwt.Verify(strings.TrimPrefix(tok, "Bearer "))
		if err == nil {
			claims = map[string]any(parsed)
		}
	}
	if claims == nil {
		cookie, err := r.Cookie("echopbx_session")
		if err == nil && s.extensions != nil {
			user, lookupErr := s.extensions.UserForSession(r.Context(), cookie.Value)
			if lookupErr == nil {
				claims = map[string]any{"sub": user.ID, "email": user.Email, "name": user.Name}
			}
		}
	}
	return claims
}

func (s *Server) oidcClient() oidc.Client {
	return oidc.Client{Issuer: s.cfg.Auth.OIDCIssuer, ClientID: s.cfg.Auth.OIDCClientID, ClientSecret: s.cfg.Auth.OIDCSecret, RedirectURL: s.cfg.Auth.OIDCRedirect}
}

func (s *Server) loginURL(failed bool) string {
	target := strings.TrimRight(s.cfg.Auth.OIDCConsole, "/")
	if failed {
		return target + "/login?login=failed"
	}
	return target + "/"
}

func (s *Server) oidcLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Auth.OIDCIssuer == "" {
		http.Error(w, "Keycloak sign-in is not configured", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	client := s.oidcClient()
	provider, err := client.Discover(ctx)
	if err != nil {
		s.log.Warn("Keycloak discovery failed", zap.Error(err))
		http.Error(w, "sign-in provider is unavailable", http.StatusServiceUnavailable)
		return
	}
	state, err := oidc.RandomString(32)
	if err != nil {
		http.Error(w, "unable to start sign-in", http.StatusInternalServerError)
		return
	}
	nonce, err := oidc.RandomString(32)
	if err != nil {
		http.Error(w, "unable to start sign-in", http.StatusInternalServerError)
		return
	}
	verifier, err := oidc.RandomString(48)
	if err != nil {
		http.Error(w, "unable to start sign-in", http.StatusInternalServerError)
		return
	}
	s.oidcMu.Lock()
	now := time.Now()
	for key, value := range s.oidcStates {
		if now.After(value.expiresAt) {
			delete(s.oidcStates, key)
		}
	}
	s.oidcStates[state] = oidcAuthState{nonce: nonce, verifier: verifier, expiresAt: now.Add(5 * time.Minute)}
	s.oidcMu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "echopbx_oidc_state", Value: state, Path: "/v1/auth/callback", HttpOnly: true, Secure: s.secureCookiesEnabled(), SameSite: http.SameSiteLaxMode, MaxAge: 300})
	http.Redirect(w, r, client.AuthorizationURL(provider, state, nonce, verifier), http.StatusFound)
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	clearOIDCCookie := func() {
		http.SetCookie(w, &http.Cookie{Name: "echopbx_oidc_state", Value: "", Path: "/v1/auth/callback", HttpOnly: true, Secure: s.secureCookiesEnabled(), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	}
	if r.URL.Query().Get("error") != "" {
		clearOIDCCookie()
		http.Redirect(w, r, s.loginURL(true), http.StatusFound)
		return
	}
	cookie, cookieErr := r.Cookie("echopbx_oidc_state")
	state, code := r.URL.Query().Get("state"), r.URL.Query().Get("code")
	if cookieErr != nil || len(state) < 32 || state != cookie.Value || len(code) == 0 || len(code) > 2048 {
		clearOIDCCookie()
		http.Redirect(w, r, s.loginURL(true), http.StatusFound)
		return
	}
	s.oidcMu.Lock()
	request, found := s.oidcStates[state]
	delete(s.oidcStates, state)
	s.oidcMu.Unlock()
	clearOIDCCookie()
	if !found || time.Now().After(request.expiresAt) {
		http.Redirect(w, r, s.loginURL(true), http.StatusFound)
		return
	}
	if s.extensions == nil {
		http.Error(w, "authentication service unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	client := s.oidcClient()
	provider, err := client.Discover(ctx)
	if err != nil {
		s.log.Warn("Keycloak discovery failed during callback", zap.Error(err))
		http.Redirect(w, r, s.loginURL(true), http.StatusFound)
		return
	}
	identity, err := client.Exchange(ctx, provider, code, request.verifier, request.nonce)
	if err != nil {
		s.log.Warn("Keycloak token validation failed", zap.Error(err))
		http.Redirect(w, r, s.loginURL(true), http.StatusFound)
		return
	}
	user, err := s.extensions.LinkOIDCIdentity(ctx, identity.Subject, identity.Email, identity.Name, identity.EmailVerified)
	if err != nil {
		if errors.Is(err, extensions.ErrOIDCUserNotLinked) {
			s.log.Warn("Keycloak identity was not accepted")
		} else {
			s.log.Warn("Keycloak account linking failed", zap.Error(err))
		}
		http.Redirect(w, r, s.loginURL(true), http.StatusFound)
		return
	}
	sessionToken, err := s.extensions.CreateSession(ctx, user.ID, identity.IDToken)
	if err != nil {
		s.log.Warn("create OIDC session failed", zap.Error(err))
		http.Redirect(w, r, s.loginURL(true), http.StatusFound)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "echopbx_session", Value: sessionToken, Path: "/", HttpOnly: true, Secure: s.secureCookiesEnabled(), SameSite: http.SameSiteLaxMode, MaxAge: 8 * 60 * 60})
	if len(identity.IDToken) <= 3800 {
		http.SetCookie(w, &http.Cookie{Name: "echopbx_oidc_id_token", Value: identity.IDToken, Path: "/v1/auth/logout", HttpOnly: true, Secure: s.secureCookiesEnabled(), SameSite: http.SameSiteLaxMode, MaxAge: 8 * 60 * 60})
	}
	http.Redirect(w, r, s.loginURL(false), http.StatusFound)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.localSignIn() {
		http.Error(w, "use Keycloak sign-in", http.StatusNotFound)
		return
	}
	if s.extensions == nil {
		http.Error(w, "authentication service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.allowedBrowserOrigin(r) {
		http.Error(w, "origin denied", http.StatusForbidden)
		return
	}
	clientIP := s.clientAddress(r)
	if !s.allowLoginAttempt(clientIP, time.Now()) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many login attempts", http.StatusTooManyRequests)
		return
	}
	var input struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || len(input.Email) > 254 || len(input.Password) == 0 || len(input.Password) > 72 {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}
	user, ok, err := s.extensions.Authenticate(r.Context(), input.Email, input.Password)
	if err != nil {
		s.log.Warn("login lookup failed", zap.Error(err))
		http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		http.Error(w, "invalid email or password", http.StatusUnauthorized)
		return
	}
	s.clearLoginAttempts(clientIP)
	token, err := s.extensions.CreateSession(r.Context(), user.ID, "")
	if err != nil {
		s.log.Warn("create session failed", zap.Error(err))
		http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	s.setSessionCookie(w, token)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(user)
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{Name: "echopbx_session", Value: token, Path: "/", HttpOnly: true, Secure: s.secureCookiesEnabled(), SameSite: http.SameSiteLaxMode, MaxAge: 8 * 60 * 60})
}

// localSignIn reports whether accounts may use a password here.
func (s *Server) localSignIn() bool { return s.cfg.Auth.OIDCIssuer == "" && s.cfg.HTTP.DevMode }

func (s *Server) clientAddress(r *http.Request) string {
	if s.isTrustedProxy(r.RemoteAddr) {
		forwarded := r.Header.Values("X-Forwarded-For")
		if len(forwarded) == 1 && !strings.Contains(forwarded[0], ",") {
			if ip := net.ParseIP(strings.TrimSpace(forwarded[0])); ip != nil {
				return ip.String()
			}
		}
	}
	return remoteAddressHost(r.RemoteAddr)
}

func remoteAddressHost(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err == nil {
		return host
	}
	return remote
}
func (s *Server) allowLoginAttempt(ip string, now time.Time) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	cutoff := now.Add(-time.Minute)
	recent := make([]time.Time, 0, 6)
	for _, at := range s.loginAttempts[ip] {
		if at.After(cutoff) {
			recent = append(recent, at)
		}
	}
	if len(recent) >= 6 {
		s.loginAttempts[ip] = recent
		return false
	}
	if len(s.loginAttempts) > 4096 {
		for key, attempts := range s.loginAttempts {
			if len(attempts) == 0 || attempts[len(attempts)-1].Before(cutoff) {
				delete(s.loginAttempts, key)
			}
		}
	}
	recent = append(recent, now)
	s.loginAttempts[ip] = recent
	return true
}
func (s *Server) clearLoginAttempts(ip string) {
	s.loginMu.Lock()
	delete(s.loginAttempts, ip)
	s.loginMu.Unlock()
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	// Browsers commonly omit Origin on same-origin GETs. When present it must
	// match the configured console origin; cross-origin reads are additionally
	// blocked by the same-origin/CORS policy and the session cookie is same-site.
	if (r.Header.Get("Origin") != "" && !s.allowedBrowserOrigin(r)) || (r.Header.Get("Origin") == "" && !s.allowedSameOriginBrowserRequest(r)) {
		http.Error(w, "origin denied", http.StatusForbidden)
		return
	}
	idTokenHint := ""
	if idToken, err := r.Cookie("echopbx_oidc_id_token"); err == nil {
		idTokenHint = idToken.Value
	}
	if c, err := r.Cookie("echopbx_session"); err == nil && s.extensions != nil {
		if hint, err := s.extensions.OIDCLogoutHint(r.Context(), c.Value); err != nil {
			s.log.Warn("load OIDC logout hint failed", zap.Error(err))
		} else if hint != "" {
			idTokenHint = hint
		}
		if err := s.extensions.DeleteSession(r.Context(), c.Value); err != nil {
			s.log.Warn("delete application session during logout failed", zap.Error(err))
		}
	}
	http.SetCookie(w, &http.Cookie{Name: "echopbx_session", Value: "", Path: "/", HttpOnly: true, Secure: s.secureCookiesEnabled(), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	http.SetCookie(w, &http.Cookie{Name: "echopbx_oidc_id_token", Value: "", Path: "/v1/auth/logout", HttpOnly: true, Secure: s.secureCookiesEnabled(), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	consoleURL := s.logoutConsoleURL(r)
	loginURL := strings.TrimRight(consoleURL, "/") + "/login"
	if s.cfg.Auth.OIDCIssuer == "" {
		http.Redirect(w, r, loginURL, http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	provider, err := s.oidcClient().Discover(ctx)
	if err == nil && provider.EndSessionEndpoint != "" {
		logoutURL, parseErr := keycloakLogoutURL(provider.EndSessionEndpoint, s.cfg.Auth.OIDCClientID, loginURL, idTokenHint)
		if parseErr == nil {
			http.Redirect(w, r, logoutURL, http.StatusSeeOther)
			return
		}
	}
	if err != nil {
		s.log.Warn("OIDC discovery failed during logout; ending local session only", zap.Error(err))
	}
	http.Redirect(w, r, loginURL, http.StatusSeeOther)
}

// keycloakLogoutURL builds an RP-initiated logout. id_token_hint lets Keycloak
// end the SSO session even when the browser does not send the identity cookie.
func keycloakLogoutURL(endpoint, clientID, postLogout, idToken string) (string, error) {
	logoutURL, err := url.Parse(endpoint)
	if err != nil || logoutURL.Scheme == "" || logoutURL.Host == "" {
		return "", errors.New("invalid end session endpoint")
	}
	query := logoutURL.Query()
	query.Set("client_id", clientID)
	if idToken != "" {
		query.Set("id_token_hint", idToken)
	}
	query.Set("post_logout_redirect_uri", postLogout)
	logoutURL.RawQuery = query.Encode()
	return logoutURL.String(), nil
}

// logoutConsoleURL keeps the redirect on the same local hostname the user
// opened. This matters because localhost and 127.0.0.1 have separate cookies.
func (s *Server) logoutConsoleURL(r *http.Request) string {
	if origin := r.Header.Get("Origin"); origin != "" && s.allowedBrowserOrigin(r) {
		return strings.TrimRight(origin, "/")
	}
	if referrer, err := url.Parse(r.Referer()); err == nil && referrer.Scheme != "" && referrer.Host != "" && referrer.User == nil {
		origin := referrer.Scheme + "://" + referrer.Host
		for _, allowed := range s.cfg.HTTP.AllowedOrigins {
			if origin == allowed {
				return origin
			}
		}
	}
	return strings.TrimRight(s.cfg.Auth.OIDCConsole, "/")
}

func (s *Server) allowedBrowserOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	for _, allowed := range s.cfg.HTTP.AllowedOrigins {
		if origin != "" && origin == allowed {
			return true
		}
	}
	return false
}

// allowedSameOriginBrowserRequest handles sensitive same-origin GET requests,
// which browsers may send without an Origin header. Fetch Metadata is preferred;
// Referer is a fallback for browsers that do not send Sec-Fetch-Site.
func (s *Server) allowedSameOriginBrowserRequest(r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		return s.allowedBrowserOrigin(r)
	}
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" {
		return site == "same-origin"
	}
	referrer, err := url.Parse(r.Referer())
	if err != nil || referrer.Scheme == "" || referrer.Host == "" || referrer.User != nil {
		return false
	}
	referrerOrigin := referrer.Scheme + "://" + referrer.Host
	for _, allowed := range s.cfg.HTTP.AllowedOrigins {
		if referrerOrigin == allowed {
			return true
		}
	}
	return false
}

func (s *Server) secureCookiesEnabled() bool {
	return s.cfg.HTTP.TLS.Enabled || len(s.cfg.HTTP.TrustedProxyCIDRs) > 0
}

// isSecureRequest trusts forwarded HTTPS only when the immediate peer is an
// explicitly configured proxy. Never trust X-Forwarded-Proto from browsers.
// Traefik reports a TLS WebSocket upgrade as "wss"; that hop is still TLS.
// A mixed chain such as "https,http" stays rejected.
func (s *Server) isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !s.isTrustedProxy(r.RemoteAddr) {
		return false
	}
	forwardedProto := r.Header.Values("X-Forwarded-Proto")
	if len(forwardedProto) != 1 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(forwardedProto[0])) {
	case "https", "wss":
		return true
	default:
		return false
	}
}

func (s *Server) isTrustedProxy(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, cidr := range s.cfg.HTTP.TrustedProxyCIDRs {
		_, network, err := net.ParseCIDR(cidr)
		if err == nil && network.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) secureTransportAllowed(r *http.Request) bool {
	return s.isSecureRequest(r) || (s.cfg.HTTP.DevMode && remoteIsLoopback(r.RemoteAddr))
}

// sipWebSocketProxy keeps browser SIP signaling on the EchoPBX edge. The
// browser never receives or dials the private Asterisk WebSocket address.
func (s *Server) sipWebSocketProxy(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "calls.register_extension") {
		return
	}
	if !s.secureTransportAllowed(r) {
		http.Error(w, "secure transport required", http.StatusForbidden)
		return
	}
	if !s.allowedBrowserOrigin(r) {
		http.Error(w, "origin denied", http.StatusForbidden)
		return
	}
	if !websocket.IsWebSocketUpgrade(r) || !hasWebSocketProtocol(r, "sip") {
		http.Error(w, "SIP WebSocket subprotocol required", http.StatusBadRequest)
		return
	}
	if s.assignedExtensions == nil {
		http.Error(w, "softphone service unavailable", http.StatusServiceUnavailable)
		return
	}
	claims, _ := r.Context().Value(claimsContextKey{}).(map[string]any)
	userID, _ := claims["sub"].(string)
	tc := requestTenant(r)
	if tc == nil || !uuidPattern.MatchString(userID) {
		http.Error(w, "valid user session required", http.StatusUnauthorized)
		return
	}
	assigned, err := s.assignedExtensions.ListProvisionedForUser(r.Context(), tc.Tenant.ID, userID)
	if err != nil {
		s.log.Warn("load assigned phone extensions for SIP proxy failed", zap.Error(err))
		http.Error(w, "unable to verify phone extension access", http.StatusInternalServerError)
		return
	}
	if !slices.ContainsFunc(assigned, func(e extensions.Extension) bool { return e.SoftphoneEnabled }) {
		http.Error(w, "an active assigned extension is required for SIP signaling", http.StatusForbidden)
		return
	}
	upstreamURL := s.cfg.Asterisk.SIPWebSocketURL
	if upstreamURL == "" {
		http.Error(w, "SIP signaling proxy is not configured", http.StatusServiceUnavailable)
		return
	}

	upstream, err := url.Parse(upstreamURL)
	if err != nil {
		s.log.Error("invalid Asterisk SIP WebSocket upstream", zap.Error(err))
		http.Error(w, "SIP signaling proxy is unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	upstreamConn, err := s.dialSIPWebSocket(ctx, upstream.String())
	cancel()
	if err != nil {
		s.log.Warn("Asterisk SIP WebSocket dial failed", zap.Error(err))
		http.Error(w, "SIP signaling upstream is unavailable", http.StatusBadGateway)
		return
	}

	upgrader := websocket.Upgrader{
		Subprotocols: []string{"sip"},
		CheckOrigin:  func(req *http.Request) bool { return s.allowedBrowserOrigin(req) },
	}
	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = upstreamConn.Close()
		return
	}
	socket, _ := r.Context().Value(sipSocketKey{}).(*sipSocket)
	if !socket.attach(clientConn, upstreamConn) {
		return
	}
	proxyWebSocketPair(clientConn, upstreamConn, s.permissionGranted(r.Context(), tc, "calls.make_call"))
}

func (s *Server) dialSIPWebSocket(ctx context.Context, endpoint string) (*websocket.Conn, error) {
	if s.sipWebSocketDial != nil {
		return s.sipWebSocketDial(ctx, endpoint)
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
		Subprotocols:     []string{"sip"},
		TLSClientConfig:  &tls.Config{MinVersion: tls.VersionTLS12},
	}
	// Do not forward the browser's Origin or credentials to the private Asterisk hop.
	conn, _, err := dialer.DialContext(ctx, endpoint, nil)
	return conn, err
}

func hasWebSocketProtocol(r *http.Request, protocol string) bool {
	for _, value := range websocket.Subprotocols(r) {
		if value == protocol {
			return true
		}
	}
	return false
}

func proxyWebSocketPair(client, upstream *websocket.Conn, canPlaceCalls bool) {
	const maxSIPMessage = 1 << 20
	var writeMu sync.Mutex
	client.SetReadLimit(maxSIPMessage)
	upstream.SetReadLimit(maxSIPMessage)
	client.SetPingHandler(func(data string) error {
		return upstream.WriteControl(websocket.PingMessage, []byte(data), time.Now().Add(10*time.Second))
	})
	upstream.SetPingHandler(func(data string) error {
		return client.WriteControl(websocket.PingMessage, []byte(data), time.Now().Add(10*time.Second))
	})
	client.SetPongHandler(func(data string) error {
		return upstream.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(10*time.Second))
	})
	upstream.SetPongHandler(func(data string) error {
		return client.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(10*time.Second))
	})
	writeMessage := func(dst *websocket.Conn, messageType int, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return dst.WriteMessage(messageType, payload)
	}

	copyFrames := func(dst, src *websocket.Conn, done chan<- error) {
		for {
			messageType, payload, err := src.ReadMessage()
			if err != nil {
				done <- err
				return
			}
			if src == client && !canPlaceCalls && startsCall(payload) {
				if err := writeMessage(client, websocket.TextMessage, sipForbiddenResponse(payload)); err != nil {
					done <- err
					return
				}
				continue
			}
			if err := writeMessage(dst, messageType, payload); err != nil {
				done <- err
				return
			}
		}
	}
	done := make(chan error, 2)
	go copyFrames(upstream, client, done)
	go copyFrames(client, upstream, done)
	<-done
	_ = client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	_ = upstream.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	_ = client.Close()
	_ = upstream.Close()
}

func isSIPInvite(payload []byte) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(string(payload))), "INVITE ")
}

// startsCall reports whether a request can ring a number: INVITE places a call,
// REFER sends the other party of one somewhere else.
func startsCall(payload []byte) bool {
	method, _, _ := strings.Cut(strings.TrimSpace(string(payload)), " ")
	return isSIPInvite(payload) || strings.EqualFold(method, "REFER")
}

func sipForbiddenResponse(request []byte) []byte {
	headers := map[string]string{}
	for _, line := range strings.Split(string(request), "\r\n") {
		if line == "" {
			break
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "via", "from", "to", "call-id", "cseq":
			headers[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
		}
	}
	var response strings.Builder
	response.WriteString("SIP/2.0 403 Forbidden\r\n")
	for _, header := range []struct{ key, name string }{{"via", "Via"}, {"from", "From"}, {"to", "To"}, {"call-id", "Call-ID"}, {"cseq", "CSeq"}} {
		value := headers[header.key]
		if header.key == "to" && value != "" && !strings.Contains(strings.ToLower(value), ";tag=") {
			value += fmt.Sprintf(";tag=echo-%x", time.Now().UnixNano())
		}
		if value != "" {
			response.WriteString(header.name + ": " + value + "\r\n")
		}
	}
	response.WriteString("Content-Length: 0\r\n\r\n")
	return []byte(response.String())
}

type softphoneConfigResponse struct {
	ExtensionID           string             `json:"extensionId"`
	Extension             string             `json:"extension"`
	WebSocketURL          string             `json:"websocketUrl"`
	SIPURI                string             `json:"sipUri"`
	AuthorizationUsername string             `json:"authorizationUsername"`
	AuthorizationPassword string             `json:"authorizationPassword"`
	TURNServers           []config.ICEServer `json:"turnServers"`
}

func (s *Server) softphoneTURNServers(userID, extensionID string) ([]config.ICEServer, error) {
	servers := make([]config.ICEServer, len(s.cfg.Softphone.TURNServers))
	for i, configured := range s.cfg.Softphone.TURNServers {
		servers[i] = configured
		servers[i].URLs = append([]string(nil), configured.URLs...)
	}
	if s.cfg.Softphone.TURNSharedSecret == "" {
		return servers, nil
	}
	ttl := s.cfg.Softphone.TURNCredentialTTLSeconds
	if ttl == 0 {
		ttl = 8 * 60 * 60
	}
	subject := fmt.Sprintf("echopbx-%s-%s", userID, extensionID)
	username, credential, err := secrets.TURNRESTCredential(
		[]byte(s.cfg.Softphone.TURNSharedSecret), subject, time.Now().Add(time.Duration(ttl)*time.Second),
	)
	if err != nil {
		return nil, err
	}
	for i := range servers {
		servers[i].Username = username
		servers[i].Credential = credential
	}
	return servers, nil
}

func (s *Server) softphoneConfig(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "calls.register_extension") {
		return
	}
	if s.assignedExtensions == nil {
		http.Error(w, "softphone service unavailable", http.StatusServiceUnavailable)
		return
	}
	// SIP digest credentials are secrets. Only serve them over TLS, except for
	// the explicitly loopback-bound local development server.
	if !s.secureTransportAllowed(r) {
		http.Error(w, "secure transport required", http.StatusForbidden)
		return
	}
	if !s.allowedSameOriginBrowserRequest(r) {
		http.Error(w, "origin denied", http.StatusForbidden)
		return
	}
	claims, _ := r.Context().Value(claimsContextKey{}).(map[string]any)
	userID, _ := claims["sub"].(string)
	extensionID := chi.URLParam(r, "extensionID")
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(extensionID) {
		http.Error(w, "invalid user or extension id", http.StatusBadRequest)
		return
	}
	tc := requestTenant(r)
	extension, err := s.assignedExtensions.AssignedForUser(r.Context(), tc.Tenant.ID, userID, extensionID)
	if err == sql.ErrNoRows {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log.Warn("load assigned phone extension failed", zap.Error(err))
		http.Error(w, "unable to load extension", http.StatusInternalServerError)
		return
	}
	var credential config.SIPCredential
	configured := false
	// Static development credentials are keyed by number, so only tenant 1's.
	if s.cfg.HTTP.DevMode && tc.Tenant.Number == 1 {
		credential, configured = s.cfg.Softphone.Credentials[extension.Number]
	}
	if s.softphoneCredentials != nil && s.secretBox != nil {
		persistedExtension, persisted, credentialErr := s.softphoneCredentials.AssignedSoftphoneCredential(r.Context(), tc.Tenant.ID, userID, extensionID)
		if credentialErr == nil {
			password, decryptErr := s.secretBox.Open(persisted.Ciphertext)
			if decryptErr != nil {
				s.log.Warn("decrypt extension SIP credential failed", zap.Error(decryptErr))
				http.Error(w, "softphone credential is unavailable", http.StatusServiceUnavailable)
				return
			}
			extension = persistedExtension
			credential = config.SIPCredential{Username: persisted.Username, Password: string(password)}
			for i := range password {
				password[i] = 0
			}
			configured = true
		} else if !errors.Is(credentialErr, sql.ErrNoRows) {
			s.log.Warn("load encrypted extension SIP credential failed", zap.Error(credentialErr))
			http.Error(w, "softphone credential is unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	if s.cfg.Softphone.WebSocketURL == "" || s.cfg.Softphone.SIPDomain == "" || s.cfg.Asterisk.SIPWebSocketURL == "" || !configured {
		http.Error(w, "softphone is not configured for this extension", http.StatusServiceUnavailable)
		return
	}
	turnServers, err := s.softphoneTURNServers(userID, extension.ID)
	if err != nil {
		s.log.Warn("mint TURN credentials failed", zap.Error(err))
		http.Error(w, "softphone media relay credentials are unavailable", http.StatusServiceUnavailable)
		return
	}
	// Checked again now that the password has been read.
	if allowed, err := s.stillGranted(r.Context(), userID, tc.Tenant.ID, "calls.register_extension"); err != nil {
		s.log.Warn("verify softphone access failed", zap.Error(err))
		http.Error(w, "unable to verify access", http.StatusInternalServerError)
		return
	} else if !allowed {
		http.Error(w, "permission denied", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(softphoneConfigResponse{
		ExtensionID: extension.ID, Extension: extension.Number,
		WebSocketURL:          s.cfg.Softphone.WebSocketURL,
		SIPURI:                "sip:" + credential.Username + "@" + s.cfg.Softphone.SIPDomain,
		AuthorizationUsername: credential.Username, AuthorizationPassword: credential.Password,
		TURNServers: turnServers,
	})
}

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == "/v1/extensions" && r.Method == http.MethodGet {
		return s.requireAnyPermission(w, r, "extensions.manage", "users.manage")
	}
	permission := ""
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/v1/users"):
		permission = "users.manage"
	case strings.HasPrefix(path, "/v1/extensions"):
		permission = "extensions.manage"
	case strings.HasPrefix(path, "/v1/dialplan"), strings.HasPrefix(path, "/v1/call-flows"):
		permission = "dialplans.manage"
	case strings.HasPrefix(path, "/v1/sip-trunks"), strings.HasPrefix(path, "/v1/gateways"):
		permission = "trunks.manage"
	}
	if permission != "" {
		return s.requirePermission(w, r, permission)
	}
	if !requestTenant(r).isAdmin() {
		http.Error(w, "administrator role required", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) requirePermission(w http.ResponseWriter, r *http.Request, permission string) bool {
	return s.requireAnyPermission(w, r, permission)
}

func (s *Server) requireAnyPermission(w http.ResponseWriter, r *http.Request, permissions ...string) bool {
	tc := requestTenant(r)
	for _, permission := range permissions {
		if s.permissionGranted(r.Context(), tc, permission) {
			return true
		}
	}
	http.Error(w, "permission denied", http.StatusForbidden)
	return false
}

// permissionGranted answers for the role in the request's tenant. Without a
// resolved tenant nothing is granted.
func (s *Server) permissionGranted(ctx context.Context, tc *tenantContext, permission string) bool {
	if tc == nil {
		return false
	}
	if tc.isAdmin() {
		return true
	}
	// Repository-less tests/dev instances cannot resolve custom grants; actual
	// protected handlers still fail closed when they require configured data.
	if s.extensions == nil {
		return true
	}
	allowed, err := s.extensions.HasPermission(ctx, tc.Tenant.ID, tc.Role, permission)
	return err == nil && allowed
}

func (s *Server) requireExtensionAdmin(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	claims, _ := r.Context().Value(claimsContextKey{}).(map[string]any)
	actor, _ := claims["sub"].(string)
	if !s.requireAdmin(w, r) {
		return "", "", false
	}
	userID, extensionID := chi.URLParam(r, "userID"), chi.URLParam(r, "extensionID")
	if !uuidPattern.MatchString(actor) || !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(extensionID) {
		http.Error(w, "invalid user or extension id", http.StatusBadRequest)
		return "", "", false
	}
	return userID, extensionID, true
}

func (s *Server) assignExtension(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) {
		return
	}
	if s.extensions == nil {
		http.Error(w, "extension service unavailable", http.StatusServiceUnavailable)
		return
	}
	userID, extensionID, ok := s.requireExtensionAdmin(w, r)
	if !ok {
		return
	}
	claims, _ := r.Context().Value(claimsContextKey{}).(map[string]any)
	actor, _ := claims["sub"].(string)
	created, err := s.extensions.Assign(r.Context(), requestTenant(r).Tenant.ID, userID, extensionID, actor)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log.Warn("assign extension failed", zap.Error(err))
		http.Error(w, "unable to assign extension", http.StatusInternalServerError)
		return
	}
	if !created {
		http.Error(w, "assignment already exists", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) unassignExtension(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) {
		return
	}
	if s.extensions == nil {
		http.Error(w, "extension service unavailable", http.StatusServiceUnavailable)
		return
	}
	userID, extensionID, ok := s.requireExtensionAdmin(w, r)
	if !ok {
		return
	}
	var deleted bool
	err := s.withRevocation(r.Context(), func(ctx context.Context) (err error) {
		deleted, err = s.extensions.Unassign(ctx, requestTenant(r).Tenant.ID, userID, extensionID)
		return err
	})
	if errors.Is(err, extensions.ErrRevocation) {
		s.writeRevocationError(w, err)
		return
	}
	if err != nil {
		s.log.Warn("unassign extension failed", zap.Error(err))
		http.Error(w, "unable to unassign extension", http.StatusInternalServerError)
		return
	}
	if !deleted {
		http.NotFound(w, r)
		return
	}
	s.sipSockets.closeUser(userID)
	w.WriteHeader(http.StatusNoContent)
}

func remoteIsLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
