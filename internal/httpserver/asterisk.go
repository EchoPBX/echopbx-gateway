package httpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"go.uber.org/zap"
)

// SetDialplanReloader sets how Asterisk is told to re-read its contexts.
func (s *Server) SetDialplanReloader(reloader interface{ ReloadDialplan(context.Context) error }) {
	s.dialplanReloader = reloader
}

// inAsterisk reports whether a tenant's objects are written to Asterisk
// Realtime. Tenants other than the first need their own contexts there.
func (s *Server) inAsterisk(tenant extensions.Tenant) bool {
	return tenant.Number == 1 || s.cfg.AsteriskRealtime.TenantContexts
}

// ownsUnmanagedContexts reports whether the tenant sees, adopts and jumps into
// Asterisk contexts EchoPBX did not create. Only the first tenant ever does.
func ownsUnmanagedContexts(tenant extensions.Tenant) bool { return tenant.Number == 1 }

// phoneContext is where a tenant's extensions are dialled, or empty when the
// tenant is not in Asterisk.
func (s *Server) phoneContext(tenant extensions.Tenant) string {
	switch {
	case tenant.Number == 1:
		return s.cfg.AsteriskRealtime.PJSIPContext
	case s.inAsterisk(tenant):
		return tenantContextPrefix(tenant.Number) + "internal"
	}
	return ""
}

// tenantContextPrefix starts the name of every context of a tenant after the first.
func tenantContextPrefix(number int) string { return fmt.Sprintf("echopbx-t%03d-", number) }

// hasRealtimeRules reports whether Asterisk still has a matching route. Turning
// tenant contexts off leaves what was published, so deletions have to look. A
// failed read is logged and counts as nothing, so that an installation which
// never turned them on does not depend on Realtime for other tenants.
func (s *Server) hasRealtimeRules(ctx context.Context, match func(asteriskrealtime.DialplanRule) bool) bool {
	rules, err := s.realtimeProjector.ListDialplan(ctx)
	if err != nil {
		s.log.Warn("look for leftover Asterisk routes failed", zap.Error(err))
		return false
	}
	return slices.ContainsFunc(rules, match)
}

// clearTenantRoutes removes the Realtime routes of a tenant after the first,
// whether or not tenant contexts are on: tenant numbers are reused.
func (s *Server) clearTenantRoutes(ctx context.Context, number int) error {
	if s.realtimeProjector == nil || number < 2 {
		return nil
	}
	if !s.cfg.AsteriskRealtime.TenantContexts && !s.hasRealtimeRules(ctx, func(rule asteriskrealtime.DialplanRule) bool {
		return strings.HasPrefix(rule.Context, tenantContextPrefix(number))
	}) {
		return nil
	}
	return s.realtimeProjector.DeleteTenantDialplan(ctx, number)
}

// declaresContexts reports whether EchoPBX writes ast_config.
func (s *Server) declaresContexts() bool {
	return s.cfg.AsteriskRealtime.TenantContexts && s.realtimeProjector != nil && s.extensions != nil
}

// SyncAsteriskContexts declares every context to Asterisk. It does nothing
// unless tenant contexts are on.
func (s *Server) SyncAsteriskContexts(ctx context.Context) error {
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	return s.syncContexts(ctx)
}

// syncContexts writes the context rows and reloads the dialplan. It always
// reloads, because an earlier reload of the same rows may have failed. The
// caller holds asteriskMu, so the names read here are still current when
// Asterisk loads them.
func (s *Server) syncContexts(ctx context.Context) error {
	if !s.declaresContexts() {
		return nil
	}
	names, err := s.extensions.AsteriskContextNames(ctx)
	if err != nil {
		return fmt.Errorf("list dialplan contexts: %w", err)
	}
	// The configured phone context is declared in extensions.conf.
	names = slices.DeleteFunc(names, func(name string) bool {
		return name == s.cfg.AsteriskRealtime.PJSIPContext || !dialplan.ValidContext(name)
	})
	if err := s.realtimeProjector.SyncContexts(ctx, names); err != nil {
		return fmt.Errorf("write Asterisk contexts: %w", err)
	}
	if s.dialplanReloader == nil {
		return errors.New("Asterisk dialplan reload is not configured")
	}
	return s.dialplanReloader.ReloadDialplan(ctx)
}

// trySyncContexts is for changes that are safe to leave for the next sync.
func (s *Server) trySyncContexts(ctx context.Context, change string) {
	if err := s.syncContexts(ctx); err != nil {
		s.log.Warn("update Asterisk contexts failed", zap.String("after", change), zap.Error(err))
	}
}

// publishTenantRoutes writes every stored route of a tenant, including those
// saved before tenant contexts were on.
func (s *Server) publishTenantRoutes(ctx context.Context, tenantID string) error {
	_, routes, err := s.extensions.ListDialplan(ctx, tenantID)
	if err != nil {
		if missingDialplanTable(err) {
			return nil
		}
		return err
	}
	for _, route := range routes {
		// A route that does not compile must not block the tenant's extensions.
		if _, err := dialplan.Compile(route); err != nil {
			s.log.Warn("stored dialplan route cannot be published", zap.String("context", route.Context), zap.String("extension", route.Extension), zap.Error(err))
			continue
		}
		if err := s.publishDialplan(ctx, tenantID, route); err != nil {
			return err
		}
	}
	return nil
}
