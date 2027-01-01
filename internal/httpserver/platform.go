package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func (s *Server) platformRoutes() {
	s.r.Get("/v1/platform/tenants", s.platformRoute(s.listTenants))
	s.r.Post("/v1/platform/tenants", s.platformRoute(s.createTenant))
	s.r.Put("/v1/platform/tenants/{tenantID}", s.platformRoute(s.renameTenant))
	s.r.Delete("/v1/platform/tenants/{tenantID}", s.platformRoute(s.deleteTenant))
	s.r.Get("/v1/platform/users", s.platformRoute(s.listAccounts))
	s.r.Put("/v1/platform/users/{userID}", s.platformRoute(s.setPlatformAdmin))
	s.r.Delete("/v1/platform/users/{userID}", s.platformRoute(s.deleteAccount))
	s.r.Post("/v1/platform/invites", s.platformRoute(s.createPlatformInvite))
}

// platformRoute requires a platform admin, and the console's origin for anything
// that changes data.
func (s *Server) platformRoute(next http.HandlerFunc) http.HandlerFunc {
	return s.auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && !s.requireConfigOrigin(w, r, false) {
			return
		}
		if !s.requirePlatformAdmin(w, r) {
			return
		}
		next(w, r)
	})
}

func (s *Server) listTenants(w http.ResponseWriter, r *http.Request) {
	tenants, err := s.extensions.ListTenants(r.Context())
	if err != nil {
		s.writePlatformError(w, r, err)
		return
	}
	writeJSON(w, tenants)
}

type tenantInput struct {
	Name string `json:"name"`
}

func (s *Server) createTenant(w http.ResponseWriter, r *http.Request) {
	var input tenantInput
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid tenant", http.StatusBadRequest)
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	tenant, err := s.extensions.CreateTenant(r.Context(), input.Name)
	if err != nil {
		s.writePlatformError(w, r, err)
		return
	}
	// Numbers are reused. Clear what an earlier deletion may have left.
	if err := s.clearTenantRoutes(r.Context(), tenant.Number); err != nil {
		s.log.Warn("clear leftover Asterisk routes failed", zap.Int("tenant", tenant.Number), zap.Error(err))
	}
	s.trySyncContexts(r.Context(), "create tenant")
	writeJSONStatus(w, http.StatusCreated, tenant)
}

func (s *Server) renameTenant(w http.ResponseWriter, r *http.Request) {
	var input tenantInput
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid tenant", http.StatusBadRequest)
		return
	}
	id := chi.URLParam(r, "tenantID")
	if err := s.extensions.RenameTenant(r.Context(), id, input.Name); err != nil {
		s.writePlatformError(w, r, err)
		return
	}
	tenant, err := s.extensions.TenantByID(r.Context(), id)
	if err != nil {
		s.writePlatformError(w, r, err)
		return
	}
	writeJSON(w, tenant)
}

func (s *Server) deleteTenant(w http.ResponseWriter, r *http.Request) {
	// Its waiting callers must be let go. Runs after the lock is released.
	defer s.reloadQueues(r.Context())
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	id := chi.URLParam(r, "tenantID")
	// Read before the deletion, which removes the links with the tenant.
	var peers []extensions.Tenant
	if uuidPattern.MatchString(id) {
		var err error
		if peers, err = s.extensions.LinkPeers(r.Context(), id); err != nil {
			s.writePlatformError(w, r, err)
			return
		}
	}
	var cleanupFailed bool
	err := s.extensions.DeleteTenant(r.Context(), id, func(number int) error {
		err := s.clearTenantRoutes(r.Context(), number)
		// Numbers are reused, so no other tenant may go on dialling this one.
		// Nothing here writes tenant_links: this transaction holds those rows.
		for _, peer := range peers {
			if err == nil {
				err = s.writeLinks(r.Context(), peer, id)
			}
		}
		cleanupFailed = err != nil
		return err
	})
	if cleanupFailed {
		s.log.Warn("remove tenant routes from Asterisk failed", zap.Error(err))
		http.Error(w, "unable to remove the tenant's routes from Asterisk, so the tenant was not deleted", http.StatusBadGateway)
		return
	}
	if err != nil {
		s.writePlatformError(w, r, err)
		return
	}
	s.trySyncContexts(r.Context(), "delete tenant")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.extensions.ListAccounts(r.Context())
	if err != nil {
		s.writePlatformError(w, r, err)
		return
	}
	writeJSON(w, accounts)
}

func (s *Server) setPlatformAdmin(w http.ResponseWriter, r *http.Request) {
	var input struct {
		PlatformAdmin *bool `json:"platformAdmin"`
	}
	if err := decodeJSON(w, r, &input); err != nil || input.PlatformAdmin == nil {
		http.Error(w, "platformAdmin is required", http.StatusBadRequest)
		return
	}
	if err := s.withRevocation(r.Context(), func(ctx context.Context) error {
		return s.extensions.SetPlatformAdmin(ctx, chi.URLParam(r, "userID"), *input.PlatformAdmin)
	}); err != nil {
		s.writePlatformError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	actorID, ok := s.sessionUserID(w, r)
	if !ok {
		return
	}
	userID := chi.URLParam(r, "userID")
	if actorID == userID {
		http.Error(w, "you cannot delete yourself", http.StatusConflict)
		return
	}
	if err := s.withRevocation(r.Context(), func(ctx context.Context) error {
		return s.extensions.DeleteAccount(ctx, userID)
	}); err != nil {
		s.writePlatformError(w, r, err)
		return
	}
	s.sipSockets.closeUser(userID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writePlatformError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, extensions.ErrRevocation):
		s.writeRevocationError(w, err)
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case errors.Is(err, extensions.ErrTenantName):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, extensions.ErrTenantExists), errors.Is(err, extensions.ErrTenantInUse), errors.Is(err, extensions.ErrTenantLimit),
		errors.Is(err, extensions.ErrLastPlatformAdmin), errors.Is(err, extensions.ErrLastOwner):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		s.log.Warn("platform request failed", zap.Error(err))
		http.Error(w, "unable to complete the request", http.StatusInternalServerError)
	}
}

func writeJSONStatus(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
