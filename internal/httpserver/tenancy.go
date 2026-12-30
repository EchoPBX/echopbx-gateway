package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"go.uber.org/zap"
)

const tenantHeader = "X-EchoPBX-Tenant"

// tenantContext is the tenant a request acts in and the caller's role there.
// It is read from the database on every request.
type tenantContext struct {
	Tenant        extensions.Tenant
	Role          string
	PlatformAdmin bool
}

type tenantContextKey struct{}

func requestTenant(r *http.Request) *tenantContext {
	tc, _ := r.Context().Value(tenantContextKey{}).(*tenantContext)
	return tc
}

func (tc *tenantContext) isOwner() bool {
	return tc != nil && strings.EqualFold(tc.Role, "owner")
}

func (tc *tenantContext) isAdmin() bool {
	return tc != nil && (tc.isOwner() || strings.EqualFold(tc.Role, "admin"))
}

var errTenantDenied = errors.New("not a member of this tenant")

// access is what the signed-in account may act in.
type access struct {
	platformAdmin bool
	memberships   []extensions.Membership
}

func (s *Server) loadAccess(ctx context.Context, userID string) (access, error) {
	admin, err := s.extensions.IsPlatformAdmin(ctx, userID)
	if err != nil {
		return access{}, err
	}
	memberships, err := s.extensions.Memberships(ctx, userID)
	return access{platformAdmin: admin, memberships: memberships}, err
}

// resolveTenant picks the requested tenant, or the only one a member belongs to
// when none is requested. It returns nil, nil when a tenant must be named, and
// errTenantDenied for a tenant the account may not use. Platform admins act as
// owner in every tenant.
func (s *Server) resolveTenant(ctx context.Context, a access, requested string) (*tenantContext, error) {
	if requested == "" {
		if a.platformAdmin || len(a.memberships) != 1 {
			return nil, nil
		}
		requested = a.memberships[0].TenantID
	}
	var tc *tenantContext
	for _, m := range a.memberships {
		if strings.EqualFold(m.TenantID, requested) {
			tc = &tenantContext{Tenant: extensions.Tenant{ID: m.TenantID, Number: m.TenantNumber, Name: m.TenantName}, Role: m.Role}
		}
	}
	if a.platformAdmin {
		if tc == nil {
			tenant, err := s.extensions.TenantByID(ctx, requested)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errTenantDenied
			}
			if err != nil {
				return nil, err
			}
			tc = &tenantContext{Tenant: tenant}
		}
		tc.Role, tc.PlatformAdmin = "owner", true
	}
	if tc == nil {
		return nil, errTenantDenied
	}
	return tc, nil
}

// stillGranted asks the database again, for secrets about to leave: a revocation
// may have committed since the request was authorised.
func (s *Server) stillGranted(ctx context.Context, userID, tenantID string, permissions ...string) (bool, error) {
	if s.extensions == nil {
		return true, nil
	}
	account, err := s.loadAccess(ctx, userID)
	if err != nil {
		return false, err
	}
	tc, err := s.resolveTenant(ctx, account, tenantID)
	if errors.Is(err, errTenantDenied) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, permission := range permissions {
		if !s.permissionGranted(ctx, tc, permission) {
			return false, nil
		}
	}
	return true, nil
}

// tenantRoute requires a session and a tenant the caller may use.
func (s *Server) tenantRoute(next http.HandlerFunc) http.HandlerFunc {
	return s.auth(s.requireTenant(next))
}

func (s *Server) requireTenant(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := s.sessionUserID(w, r)
		if !ok {
			return
		}
		if s.extensions == nil {
			http.Error(w, "tenant service unavailable", http.StatusServiceUnavailable)
			return
		}
		requested := r.Header.Get(tenantHeader)
		// Browsers cannot set headers on a WebSocket.
		if requested == "" && r.URL.Path == "/v1/softphone/ws" {
			requested = r.URL.Query().Get("tenant")
		}
		account, err := s.loadAccess(r.Context(), userID)
		var tc *tenantContext
		if err == nil {
			tc, err = s.resolveTenant(r.Context(), account, requested)
		}
		switch {
		case errors.Is(err, errTenantDenied):
			http.Error(w, err.Error(), http.StatusForbidden)
		case err != nil:
			s.log.Warn("resolve tenant failed", zap.Error(err))
			http.Error(w, "unable to verify tenant access", http.StatusInternalServerError)
		case tc == nil:
			http.Error(w, "tenant required", http.StatusBadRequest)
		default:
			next(w, r.WithContext(context.WithValue(r.Context(), tenantContextKey{}, tc)))
		}
	}
}

func (s *Server) requirePlatformAdmin(w http.ResponseWriter, r *http.Request) bool {
	userID, ok := s.sessionUserID(w, r)
	if !ok {
		return false
	}
	if s.extensions == nil {
		http.Error(w, "account service unavailable", http.StatusServiceUnavailable)
		return false
	}
	admin, err := s.extensions.IsPlatformAdmin(r.Context(), userID)
	if err != nil {
		s.log.Warn("verify platform admin failed", zap.Error(err))
		http.Error(w, "unable to verify access", http.StatusInternalServerError)
		return false
	}
	if !admin {
		http.Error(w, "platform administrator required", http.StatusForbidden)
		return false
	}
	return true
}

type sessionResponse struct {
	Sub           string                  `json:"sub"`
	Email         string                  `json:"email"`
	Name          string                  `json:"name"`
	PlatformAdmin bool                    `json:"platformAdmin"`
	Memberships   []extensions.Membership `json:"memberships"`
	Tenant        *extensions.Tenant      `json:"tenant"`
	Role          string                  `json:"role"`
	Permissions   []string                `json:"permissions"`
}

// me describes the account and, when one is selected, its tenant. A tenant the
// account may not use is reported as none, so a stale choice is not an error.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	claims, _ := r.Context().Value(claimsContextKey{}).(map[string]any)
	out := sessionResponse{Memberships: []extensions.Membership{}, Permissions: []string{}}
	out.Sub, _ = claims["sub"].(string)
	out.Email, _ = claims["email"].(string)
	out.Name, _ = claims["name"].(string)
	if s.extensions != nil && uuidPattern.MatchString(out.Sub) {
		fail := func(err error) {
			s.log.Warn("load session tenant failed", zap.Error(err))
			http.Error(w, "unable to load the session", http.StatusInternalServerError)
		}
		account, err := s.loadAccess(r.Context(), out.Sub)
		if err != nil {
			fail(err)
			return
		}
		out.PlatformAdmin, out.Memberships = account.platformAdmin, account.memberships
		tc, err := s.resolveTenant(r.Context(), account, r.Header.Get(tenantHeader))
		if err != nil && !errors.Is(err, errTenantDenied) {
			fail(err)
			return
		}
		if tc != nil {
			out.Tenant, out.Role = &tc.Tenant, tc.Role
			if tc.isAdmin() {
				out.Permissions = extensions.AvailablePermissions
			} else if out.Permissions, err = s.extensions.PermissionsForRole(r.Context(), tc.Tenant.ID, tc.Role); err != nil {
				fail(err)
				return
			}
		}
	}
	writeJSON(w, out)
}
