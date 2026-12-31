package httpserver

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func (s *Server) listMyCalls(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.requireOwnCalls(w, r, false)
	if !ok {
		return
	}
	limit, offset, from, to, err := callListQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.ensureCallStore(w) {
		return
	}
	records, total, err := s.extensions.ListCalls(r.Context(), requestTenant(r).Tenant.ID, userID, limit, offset, from, to)
	if err != nil {
		s.log.Warn("list calls failed", zap.Error(err))
		http.Error(w, "unable to load calls", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"calls": records, "total": total})
}

func callListQuery(r *http.Request) (limit, offset int, from, to *time.Time, err error) {
	limit = 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil || parsed < 1 || parsed > 100 {
			return 0, 0, nil, nil, errors.New("limit must be between 1 and 100")
		}
		limit = parsed
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil || parsed < 0 || parsed > 10000 {
			return 0, 0, nil, nil, errors.New("offset must be between 0 and 10000")
		}
		offset = parsed
	}
	from, err = optionalTimestamp(r.URL.Query().Get("from"))
	if err != nil {
		return 0, 0, nil, nil, errors.New("from must be an RFC3339 time")
	}
	to, err = optionalTimestamp(r.URL.Query().Get("to"))
	if err != nil {
		return 0, 0, nil, nil, errors.New("to must be an RFC3339 time")
	}
	if from != nil && to != nil && !to.After(*from) {
		return 0, 0, nil, nil, errors.New("the end date must be after the start date")
	}
	return limit, offset, from, to, nil
}

func optionalTimestamp(raw string) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func (s *Server) recordMyCall(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.requireOwnCalls(w, r, true)
	if !ok {
		return
	}
	var body struct {
		ExtensionID  string    `json:"extensionId"`
		Direction    string    `json:"direction"`
		RemoteNumber string    `json:"remoteNumber"`
		StartedAt    time.Time `json:"startedAt"`
		EndedAt      time.Time `json:"endedAt"`
		Disposition  string    `json:"disposition"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		http.Error(w, "invalid call record", http.StatusBadRequest)
		return
	}
	number, err := extensions.NormalizeDialNumber(body.RemoteNumber)
	// A caller may hide their number; the call still belongs in the history.
	if body.RemoteNumber == "anonymous" && body.Direction == "incoming" {
		number, err = body.RemoteNumber, nil
	}
	if err != nil || !uuidPattern.MatchString(body.ExtensionID) || !extensions.ValidCallDirection(body.Direction) || !extensions.ValidCallDisposition(body.Disposition) {
		http.Error(w, "enter a valid call record", http.StatusBadRequest)
		return
	}
	if body.StartedAt.IsZero() || body.EndedAt.IsZero() || body.EndedAt.Before(body.StartedAt) {
		http.Error(w, "enter a valid call time", http.StatusBadRequest)
		return
	}
	now := time.Now()
	if body.StartedAt.After(now.Add(2*time.Minute)) || body.StartedAt.Before(now.Add(-7*24*time.Hour)) || body.EndedAt.Sub(body.StartedAt) > 12*time.Hour {
		http.Error(w, "call time is outside the allowed window", http.StatusBadRequest)
		return
	}
	if !s.ensureCallStore(w) {
		return
	}
	record, err := s.extensions.RecordCall(r.Context(), requestTenant(r).Tenant.ID, userID, body.ExtensionID, body.Direction, number, body.Disposition, body.StartedAt.UTC(), body.EndedAt.UTC())
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "extension is not assigned to this account", http.StatusForbidden)
		return
	}
	if err != nil {
		s.log.Warn("record call failed", zap.Error(err))
		http.Error(w, "unable to store call", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(record)
}

func (s *Server) listMyContacts(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.requireAddressBook(w, r)
	if !ok || !s.ensureCallStore(w) {
		return
	}
	contacts, err := s.extensions.ListContacts(r.Context(), requestTenant(r).Tenant.ID, userID)
	if err != nil {
		s.log.Warn("list contacts failed", zap.Error(err))
		http.Error(w, "unable to load address book", http.StatusInternalServerError)
		return
	}
	writeJSON(w, contacts)
}

func (s *Server) saveMyContact(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.requireAddressBook(w, r)
	if !ok {
		return
	}
	var body struct {
		Name   string `json:"name"`
		Number string `json:"number"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		http.Error(w, "invalid contact", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Name)
	number, err := extensions.NormalizeDialNumber(body.Number)
	if err != nil || name == "" || utf8.RuneCountInString(name) > 80 {
		http.Error(w, "enter a name and a valid number", http.StatusBadRequest)
		return
	}
	if !s.ensureCallStore(w) {
		return
	}
	contact, err := s.extensions.SaveContact(r.Context(), requestTenant(r).Tenant.ID, userID, name, number)
	if err != nil {
		s.log.Warn("save contact failed", zap.Error(err))
		http.Error(w, "unable to save contact", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(contact)
}

func (s *Server) deleteMyContact(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.requireAddressBook(w, r)
	if !ok {
		return
	}
	contactID := chi.URLParam(r, "contactID")
	if !uuidPattern.MatchString(contactID) {
		http.Error(w, "invalid contact id", http.StatusBadRequest)
		return
	}
	if !s.ensureCallStore(w) {
		return
	}
	deleted, err := s.extensions.DeleteContact(r.Context(), requestTenant(r).Tenant.ID, userID, contactID)
	if err != nil {
		s.log.Warn("delete contact failed", zap.Error(err))
		http.Error(w, "unable to delete contact", http.StatusInternalServerError)
		return
	}
	if !deleted {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listUserCalls(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.ownerUserID(w, r)
	if !ok {
		return
	}
	limit, offset, from, to, err := callListQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.ensureCallStore(w) {
		return
	}
	if !s.isTenantMember(w, r, userID) {
		return
	}
	records, total, err := s.extensions.ListCalls(r.Context(), requestTenant(r).Tenant.ID, userID, limit, offset, from, to)
	if err != nil {
		s.log.Warn("list user calls failed", zap.Error(err))
		http.Error(w, "unable to load calls", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"calls": records, "total": total})
}

func (s *Server) listUserContacts(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.ownerUserID(w, r)
	if !ok || !s.ensureCallStore(w) || !s.isTenantMember(w, r, userID) {
		return
	}
	contacts, err := s.extensions.ListContacts(r.Context(), requestTenant(r).Tenant.ID, userID)
	if err != nil {
		s.log.Warn("list user contacts failed", zap.Error(err))
		http.Error(w, "unable to load address book", http.StatusInternalServerError)
		return
	}
	writeJSON(w, contacts)
}

func (s *Server) saveUserContact(w http.ResponseWriter, r *http.Request) {
	userID, name, number, ok := s.ownerContactChange(w, r)
	if !ok || !s.ensureCallStore(w) || !s.isTenantMember(w, r, userID) {
		return
	}
	contact, err := s.extensions.SaveContact(r.Context(), requestTenant(r).Tenant.ID, userID, name, number)
	if err != nil {
		s.log.Warn("save user contact failed", zap.Error(err))
		http.Error(w, "unable to save contact", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(contact)
}

func (s *Server) updateUserContact(w http.ResponseWriter, r *http.Request) {
	userID, name, number, ok := s.ownerContactChange(w, r)
	if !ok {
		return
	}
	contactID := chi.URLParam(r, "contactID")
	if !uuidPattern.MatchString(contactID) {
		http.Error(w, "invalid contact id", http.StatusBadRequest)
		return
	}
	if !s.ensureCallStore(w) || !s.isTenantMember(w, r, userID) {
		return
	}
	contact, err := s.extensions.UpdateContact(r.Context(), requestTenant(r).Tenant.ID, userID, contactID, name, number)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, extensions.ErrContactExists) {
		http.Error(w, "that number is already in this address book", http.StatusConflict)
		return
	}
	if err != nil {
		s.log.Warn("update user contact failed", zap.Error(err))
		http.Error(w, "unable to update contact", http.StatusInternalServerError)
		return
	}
	writeJSON(w, contact)
}

func (s *Server) deleteUserContact(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) {
		return
	}
	userID, ok := s.ownerUserID(w, r)
	if !ok {
		return
	}
	contactID := chi.URLParam(r, "contactID")
	if !uuidPattern.MatchString(contactID) {
		http.Error(w, "invalid contact id", http.StatusBadRequest)
		return
	}
	if !s.ensureCallStore(w) || !s.isTenantMember(w, r, userID) {
		return
	}
	deleted, err := s.extensions.DeleteContact(r.Context(), requestTenant(r).Tenant.ID, userID, contactID)
	if err != nil {
		s.log.Warn("delete user contact failed", zap.Error(err))
		http.Error(w, "unable to delete contact", http.StatusInternalServerError)
		return
	}
	if !deleted {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) ownerContactChange(w http.ResponseWriter, r *http.Request) (userID, name, number string, ok bool) {
	if !s.requireConfigOrigin(w, r, false) {
		return "", "", "", false
	}
	userID, ok = s.ownerUserID(w, r)
	if !ok {
		return "", "", "", false
	}
	var body struct {
		Name   string `json:"name"`
		Number string `json:"number"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		http.Error(w, "invalid contact", http.StatusBadRequest)
		return "", "", "", false
	}
	name = strings.TrimSpace(body.Name)
	number, err := extensions.NormalizeDialNumber(body.Number)
	if err != nil || name == "" || utf8.RuneCountInString(name) > 80 {
		http.Error(w, "enter a name and a valid number", http.StatusBadRequest)
		return "", "", "", false
	}
	return userID, name, number, true
}

func (s *Server) ownerUserID(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !requestTenant(r).isOwner() {
		http.Error(w, "owner access is required", http.StatusForbidden)
		return "", false
	}
	userID := chi.URLParam(r, "userID")
	if !uuidPattern.MatchString(userID) {
		http.Error(w, "invalid user id", http.StatusBadRequest)
		return "", false
	}
	return userID, true
}

func (s *Server) tenantMember(w http.ResponseWriter, r *http.Request, userID string) (extensions.User, bool) {
	user, err := s.extensions.GetUser(r.Context(), requestTenant(r).Tenant.ID, userID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return user, false
	}
	if err != nil {
		s.log.Warn("load user failed", zap.Error(err))
		http.Error(w, "unable to load user", http.StatusInternalServerError)
		return user, false
	}
	return user, true
}

func (s *Server) isTenantMember(w http.ResponseWriter, r *http.Request, userID string) bool {
	_, ok := s.tenantMember(w, r, userID)
	return ok
}

func (s *Server) requireOwnCalls(w http.ResponseWriter, r *http.Request, write bool) (string, bool) {
	permissions := []string{"calls.make_call", "calls.register_extension", "calls.history.view"}
	if write {
		permissions = []string{"calls.make_call", "calls.register_extension"}
	}
	if !s.requireAnyPermission(w, r, permissions...) {
		return "", false
	}
	return s.sessionUserID(w, r)
}

func (s *Server) requireAddressBook(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !s.requirePermission(w, r, "calls.make_call") {
		return "", false
	}
	return s.sessionUserID(w, r)
}

func (s *Server) sessionUserID(w http.ResponseWriter, r *http.Request) (string, bool) {
	claims, _ := r.Context().Value(claimsContextKey{}).(map[string]any)
	userID, _ := claims["sub"].(string)
	if !uuidPattern.MatchString(userID) {
		http.Error(w, "token subject is not a valid user id", http.StatusUnauthorized)
		return "", false
	}
	return userID, true
}

func (s *Server) ensureCallStore(w http.ResponseWriter) bool {
	if s.extensions == nil {
		http.Error(w, "call service unavailable", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
