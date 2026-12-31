package httpserver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"go.uber.org/zap"
)

const maxResyncDelay = 5 * time.Minute

// ResyncLines rewrites every tenant's line and link dialplans, because a crash
// between saving a change and writing Asterisk leaves stale rows, among them a
// removed outside-call permission or a revoked link. It tries again, waiting longer each time, until it
// succeeds or ctx ends, so run it aside at startup.
func (s *Server) ResyncLines(ctx context.Context, retry time.Duration) {
	if s.extensions == nil || s.realtimeProjector == nil {
		return
	}
	for ctx.Err() == nil {
		err := s.resyncLinesOnce(ctx)
		if err == nil {
			return
		}
		s.log.Warn("resync lines failed, will retry", zap.Duration("in", retry), zap.Error(err))
		select {
		case <-ctx.Done():
		case <-time.After(retry):
		}
		retry = min(2*retry, maxResyncDelay)
	}
}

func (s *Server) resyncLinesOnce(ctx context.Context) error {
	tenants, err := s.extensions.ListTenants(ctx)
	if err != nil {
		return fmt.Errorf("list tenants: %w", err)
	}
	var failed []error
	for _, summary := range tenants {
		if ctx.Err() != nil {
			break
		}
		if err := s.resyncTenantLines(ctx, extensions.Tenant{ID: summary.ID, Number: summary.Number}); err != nil {
			failed = append(failed, fmt.Errorf("tenant %d: %w", summary.Number, err))
		}
	}
	return errors.Join(failed...)
}

// resyncTenantLines holds asteriskMu for one tenant at a time, so that requests
// are not kept waiting for all of them.
func (s *Server) resyncTenantLines(ctx context.Context, tenant extensions.Tenant) error {
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	// Each is attempted even when the other fails: both can take access away.
	linkErr := errors.Join(s.resyncTenantLinks(ctx, tenant), s.publishCarriers(ctx, tenant), s.writeFlows(ctx, tenant))
	written, err := s.writeTrunks(ctx, tenant, "")
	if err != nil {
		return errors.Join(linkErr, err)
	}
	return errors.Join(linkErr, s.restoreLines(ctx, tenant, written))
}

// restoreLines marks active again those lines in error whose dialplan has just
// been written and which Asterisk can otherwise use: it holds their account and
// has loaded the contexts. The others stay in error until they are provisioned.
// The caller holds asteriskMu.
func (s *Server) restoreLines(ctx context.Context, tenant extensions.Tenant, written []extensions.Line) error {
	var usable []extensions.Line
	for _, line := range written {
		if line.State != "error" || s.secretBox == nil {
			continue
		}
		password, err := s.secretBox.Open(line.Ciphertext)
		if err != nil {
			s.log.Warn("decrypt line credential failed", zap.String("line_id", line.ID), zap.Error(err))
			continue
		}
		found, err := s.realtimeProjector.HasLineAccount(ctx, line.Username, string(password), dialplan.InboundContext(tenant.Number))
		clear(password)
		if err != nil {
			return fmt.Errorf("look for the line's account: %w", err)
		}
		if found {
			usable = append(usable, line)
		}
	}
	if len(usable) == 0 {
		return nil
	}
	if err := s.syncContexts(ctx); err != nil {
		return err
	}
	for _, line := range usable {
		if err := s.extensions.SetTrunkState(ctx, tenant.ID, line.ID, "active"); err != nil {
			return fmt.Errorf("record the line as active: %w", err)
		}
	}
	return nil
}
