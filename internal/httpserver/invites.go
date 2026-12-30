package httpserver

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func (s *Server) inviteRoutes() {
	s.r.Get("/v1/invites", s.tenantRoute(s.listInvites))
	s.r.Post("/v1/invites", s.tenantRoute(s.createTenantInvite))
	s.r.Delete("/v1/invites/{id}", s.tenantRoute(s.deleteInvite))
	// Accepting needs no tenant, and may need no session.
	s.r.Get("/v1/invite/{token}", s.showInvite)
	s.r.Post("/v1/invite/{token}/accept", s.acceptInvite)
}

func (s *Server) listInvites(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "users.manage") {
		return
	}
	invites, err := s.extensions.ListInvites(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeInviteError(w, r, err)
		return
	}
	writeJSON(w, invites)
}

func (s *Server) createTenantInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) || !s.requirePermission(w, r, "users.manage") {
		return
	}
	var input struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid invite", http.StatusBadRequest)
		return
	}
	tc := requestTenant(r)
	role := strings.TrimSpace(input.Role)
	if err := s.extensions.CheckRoleGrant(r.Context(), tc.Tenant.ID, tc.Role, role); err != nil {
		s.writeMemberError(w, r, err)
		return
	}
	s.createInvite(w, r, input.Email, []extensions.InviteGrant{{TenantID: tc.Tenant.ID, Role: role}})
}

func (s *Server) createPlatformInvite(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email   string                   `json:"email"`
		Tenants []extensions.InviteGrant `json:"tenants"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid invite", http.StatusBadRequest)
		return
	}
	s.createInvite(w, r, input.Email, input.Tenants)
}

// createInvite answers with the token, which cannot be read again. The caller
// has checked that the sender may grant these roles.
func (s *Server) createInvite(w http.ResponseWriter, r *http.Request, email string, grants []extensions.InviteGrant) {
	actorID, ok := s.sessionUserID(w, r)
	if !ok {
		return
	}
	invite, token, err := s.extensions.CreateInvite(r.Context(), email, actorID, grants)
	if err != nil {
		s.writeInviteError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store, private")
	writeJSONStatus(w, http.StatusCreated, struct {
		ID        string    `json:"id"`
		Email     string    `json:"email"`
		ExpiresAt time.Time `json:"expiresAt"`
		Token     string    `json:"token"`
	}{invite.ID, invite.Email, invite.ExpiresAt, token})
}

func (s *Server) deleteInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) || !s.requirePermission(w, r, "users.manage") {
		return
	}
	if err := s.extensions.DeleteInvite(r.Context(), requestTenant(r).Tenant.ID, chi.URLParam(r, "id")); err != nil {
		s.writeInviteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) showInvite(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "invite service unavailable", http.StatusServiceUnavailable)
		return
	}
	invite, err := s.extensions.InviteByToken(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		s.writeInviteError(w, r, err)
		return
	}
	type grant struct {
		Name string `json:"name"`
		Role string `json:"role"`
	}
	tenants := make([]grant, 0, len(invite.Grants))
	for _, g := range invite.Grants {
		tenants = append(tenants, grant{g.TenantName, g.Role})
	}
	w.Header().Set("Cache-Control", "no-store, private")
	writeJSON(w, struct {
		Email         string  `json:"email"`
		Tenants       []grant `json:"tenants"`
		AccountExists bool    `json:"accountExists"`
		LocalSignup   bool    `json:"localSignup"`
	}{invite.Email, tenants, invite.AccountExists, s.localSignIn() && !invite.AccountExists})
}

// acceptInvite adds the signed-in account to the invite's tenants. Without a
// session, and only with local sign-in, it creates the invited account.
func (s *Server) acceptInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) {
		return
	}
	// Counted apart from password sign-in and never reset, so that accepting
	// cannot be used to clear the sign-in limit.
	if !s.allowLoginAttempt("invite "+s.clientAddress(r), time.Now()) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many attempts", http.StatusTooManyRequests)
		return
	}
	if s.extensions == nil {
		http.Error(w, "invite service unavailable", http.StatusServiceUnavailable)
		return
	}
	token := chi.URLParam(r, "token")
	if claims := s.sessionClaims(r); claims != nil {
		userID, _ := claims["sub"].(string)
		if !uuidPattern.MatchString(userID) {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		if err := s.extensions.AcceptInvite(r.Context(), token, userID); err != nil {
			s.writeInviteError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	invite, err := s.extensions.InviteByToken(r.Context(), token)
	if err != nil {
		s.writeInviteError(w, r, err)
		return
	}
	if !s.localSignIn() || invite.AccountExists {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	var input struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "enter a name and a password", http.StatusBadRequest)
		return
	}
	user, err := s.extensions.AcceptInviteNewUser(r.Context(), token, input.Name, input.Password)
	if err != nil {
		s.writeInviteError(w, r, err)
		return
	}
	session, err := s.extensions.CreateSession(r.Context(), user.ID, "")
	if err != nil {
		// The account exists now, so signing in with the password still works.
		s.log.Warn("create session for invited account failed", zap.Error(err))
		http.Error(w, "account created; sign in to continue", http.StatusServiceUnavailable)
		return
	}
	s.setSessionCookie(w, session)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeInviteError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, extensions.ErrInviteInvalid):
		http.NotFound(w, r)
	case errors.Is(err, extensions.ErrInviteEmailMismatch):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, extensions.ErrInviteAccountExists):
		http.Error(w, err.Error(), http.StatusUnauthorized)
	case errors.Is(err, extensions.ErrInviteEmail), errors.Is(err, extensions.ErrInviteGrant),
		errors.Is(err, extensions.ErrInviteName), errors.Is(err, extensions.ErrInvitePassword):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		s.log.Warn("invite request failed", zap.Error(err))
		http.Error(w, "unable to complete the request", http.StatusInternalServerError)
	}
}
