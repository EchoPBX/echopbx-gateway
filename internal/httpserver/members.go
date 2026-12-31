package httpserver

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "user service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	items, err := s.extensions.ListUsers(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.log.Warn("list users failed", zap.Error(err))
		http.Error(w, "unable to load users", http.StatusInternalServerError)
		return
	}
	writeJSON(w, items)
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "user service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	userID := chi.URLParam(r, "userID")
	if !uuidPattern.MatchString(userID) {
		http.Error(w, "invalid user id", http.StatusBadRequest)
		return
	}
	user, ok := s.tenantMember(w, r, userID)
	if !ok {
		return
	}
	writeJSON(w, user)
}

func (s *Server) listUserExtensions(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "extension service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	userID := chi.URLParam(r, "userID")
	if !uuidPattern.MatchString(userID) {
		http.Error(w, "invalid user id", http.StatusBadRequest)
		return
	}
	if _, ok := s.tenantMember(w, r, userID); !ok {
		return
	}
	items, err := s.extensions.ListForUser(r.Context(), requestTenant(r).Tenant.ID, userID)
	if err != nil {
		s.log.Warn("list user extensions failed", zap.Error(err))
		http.Error(w, "unable to load extensions", http.StatusInternalServerError)
		return
	}
	writeJSON(w, items)
}

func (s *Server) listExtensions(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "extension service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	items, err := s.extensions.ListEnabled(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.log.Warn("list extensions failed", zap.Error(err))
		http.Error(w, "unable to load extensions", http.StatusInternalServerError)
		return
	}
	writeJSON(w, items)
}

func (s *Server) listMyExtensions(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "calls.register_extension") {
		return
	}
	if s.extensions == nil {
		http.Error(w, "extension service unavailable", http.StatusServiceUnavailable)
		return
	}
	userID, ok := s.sessionUserID(w, r)
	if !ok {
		return
	}
	items, err := s.extensions.ListProvisionedForUser(r.Context(), requestTenant(r).Tenant.ID, userID)
	if err != nil {
		s.log.Warn("list user extensions failed", zap.Error(err))
		http.Error(w, "unable to load extensions", http.StatusInternalServerError)
		return
	}
	writeJSON(w, items)
}
