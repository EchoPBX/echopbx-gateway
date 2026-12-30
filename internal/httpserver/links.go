package httpserver

import (
	"context"
	"errors"
	"fmt"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
)

// writeLinks makes the link rows of one tenant's phone context match the
// database, so that a revocation, a deleted extension and a device switch are
// all applied the same way. excludeTenantID, when not empty, is a tenant about
// to be deleted. The caller holds asteriskMu.
func (s *Server) writeLinks(ctx context.Context, tenant extensions.Tenant, excludeTenantID string) error {
	if s.realtimeProjector == nil {
		return errors.New("Asterisk Realtime database is not configured")
	}
	// A client that goes away must not leave removed access in Asterisk.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revocationTimeout)
	defer cancel()
	targets, err := s.extensions.LinkTargets(ctx, tenant.ID, excludeTenantID)
	if err != nil {
		return fmt.Errorf("list link targets: %w", err)
	}
	routes := map[string][]dialplan.Application{}
	for _, target := range targets {
		apps, err := dialplan.LinkApps(target)
		if err != nil {
			return err
		}
		if apps != nil {
			routes[target.Extension()] = apps
		}
	}
	if err := s.realtimeProjector.ReplaceLinks(ctx, s.linePhoneContext(tenant), routes); err != nil {
		return fmt.Errorf("write the links of tenant %d: %w", tenant.Number, err)
	}
	return nil
}

// syncPeers rewrites the link rows of every tenant that may still name this one,
// whether or not it was given the extension that changed, so that a retry also
// cleans up. The caller holds asteriskMu.
func (s *Server) syncPeers(ctx context.Context, tenant extensions.Tenant) error {
	if s.extensions == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revocationTimeout)
	defer cancel()
	peers, err := s.extensions.LinkPeers(ctx, tenant.ID)
	if err != nil {
		return fmt.Errorf("list linked tenants: %w", err)
	}
	var failed []error
	for _, peer := range peers {
		failed = append(failed, s.writeLinks(ctx, peer, ""))
	}
	return errors.Join(failed...)
}

// finishRevoke removes a revoked link once neither side's rows name the other.
// Until then the link stays, so that it can be tried again. The caller holds
// asteriskMu.
func (s *Server) finishRevoke(ctx context.Context, link extensions.TenantLink) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revocationTimeout)
	defer cancel()
	if err := errors.Join(s.writeLinks(ctx, link.Requester, ""), s.writeLinks(ctx, link.Target, "")); err != nil {
		return err
	}
	return s.extensions.DeleteLink(ctx, link.Requester.ID, link.ID)
}

// resyncTenantLinks rewrites a linked tenant's rows and finishes revocations
// that a crash or a failed write left half done. The caller holds asteriskMu.
func (s *Server) resyncTenantLinks(ctx context.Context, tenant extensions.Tenant) error {
	links, err := s.extensions.Links(ctx, tenant.ID)
	if err != nil {
		return fmt.Errorf("list links: %w", err)
	}
	var failed []error
	linked := false
	for _, link := range links {
		switch link.State {
		case "accepted":
			linked = true
		case "revoked":
			failed = append(failed, s.finishRevoke(ctx, link))
		}
	}
	if linked {
		failed = append(failed, s.writeLinks(ctx, tenant, ""))
	}
	return errors.Join(failed...)
}
