package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

const (
	linksNeedContexts = "calls between tenants need tenant contexts to be on"
	linkNotWritten    = "the change was saved but Asterisk could not be updated; try again"
)

// linkView is a link as the request's tenant sees it.
type linkView struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	Direction string `json:"direction"`
	// PeerName is empty while a request this tenant sent is unanswered.
	PeerNumber     int                        `json:"peerNumber"`
	PeerName       string                     `json:"peerName"`
	MyExtensionIDs []string                   `json:"myExtensionIds"`
	PeerExtensions []extensions.PeerExtension `json:"peerExtensions"`
}

func (s *Server) viewLink(ctx context.Context, tenantID string, link extensions.TenantLink) (linkView, error) {
	view := linkView{ID: link.ID, State: link.State, Direction: "incoming", PeerExtensions: []extensions.PeerExtension{}}
	peer := link.Requester
	if link.Requester.ID == tenantID {
		view.Direction, peer = "outgoing", link.Target
	}
	view.PeerNumber = peer.Number
	if view.Direction == "incoming" || link.State != "pending" {
		view.PeerName = peer.Name
	}
	var err error
	if view.MyExtensionIDs, err = s.extensions.LinkExtensionIDs(ctx, tenantID, link.ID); err != nil {
		return view, err
	}
	// Nothing of the other side's is callable unless the link is accepted.
	if link.State == "accepted" {
		view.PeerExtensions, err = s.extensions.LinkExtensions(ctx, peer.ID, link.ID)
	}
	return view, err
}

// requireOwnAdmin asks the memberships themselves, because the request's role is
// "owner" for any platform admin, and only the tenant's own administrators may
// open it to another tenant. Ask while holding asteriskMu, which revocations of
// a membership also hold.
func (s *Server) requireOwnAdmin(w http.ResponseWriter, r *http.Request) (string, bool) {
	userID, ok := s.sessionUserID(w, r)
	if !ok {
		return "", false
	}
	memberships, err := s.extensions.Memberships(r.Context(), userID)
	if err != nil {
		s.log.Warn("verify tenant administrator failed", zap.Error(err))
		http.Error(w, "unable to verify access", http.StatusInternalServerError)
		return "", false
	}
	tenantID := requestTenant(r).Tenant.ID
	for _, m := range memberships {
		if m.TenantID == tenantID && (m.Role == "owner" || m.Role == "admin") {
			return userID, true
		}
	}
	http.Error(w, "only an administrator who belongs to this tenant can do this", http.StatusForbidden)
	return "", false
}

// requestLink loads the link in the path, which the request's tenant must be a
// party to.
func (s *Server) requestLink(w http.ResponseWriter, r *http.Request) (extensions.TenantLink, bool) {
	link, err := s.extensions.Link(r.Context(), requestTenant(r).Tenant.ID, chi.URLParam(r, "id"))
	if err != nil {
		s.writeLinkError(w, r, err)
		return link, false
	}
	return link, true
}

func (s *Server) writeLinkError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case errors.Is(err, extensions.ErrLinkSelf), errors.Is(err, extensions.ErrLinkExtension):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, extensions.ErrLinkState):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, extensions.ErrLinkExists):
		http.Error(w, err.Error()+"; if they asked first, accept their request", http.StatusConflict)
	default:
		s.log.Warn("tenant link request failed", zap.Error(err))
		http.Error(w, "unable to complete the request", http.StatusInternalServerError)
	}
}

func (s *Server) listTenantLinks(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	tenantID := requestTenant(r).Tenant.ID
	links, err := s.extensions.Links(r.Context(), tenantID)
	if err != nil {
		s.writeLinkError(w, r, err)
		return
	}
	out := make([]linkView, 0, len(links))
	for _, link := range links {
		view, err := s.viewLink(r.Context(), tenantID, link)
		// Removed since it was listed.
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			s.writeLinkError(w, r, err)
			return
		}
		out = append(out, view)
	}
	writeJSON(w, out)
}

func (s *Server) createTenantLink(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) {
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	userID, ok := s.requireOwnAdmin(w, r)
	if !ok {
		return
	}
	var input struct {
		TenantNumber int `json:"tenantNumber"`
	}
	if err := decodeJSON(w, r, &input); err != nil || input.TenantNumber < 1 || input.TenantNumber > 999 {
		http.Error(w, "tenantNumber must be between 1 and 999", http.StatusBadRequest)
		return
	}
	if !s.cfg.AsteriskRealtime.TenantContexts {
		http.Error(w, linksNeedContexts, http.StatusConflict)
		return
	}
	tenantID := requestTenant(r).Tenant.ID
	link, err := s.extensions.CreateLink(r.Context(), tenantID, input.TenantNumber, userID)
	if err != nil {
		s.writeLinkError(w, r, err)
		return
	}
	view, err := s.viewLink(r.Context(), tenantID, link)
	if err != nil {
		s.writeLinkError(w, r, err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, view)
}

// acceptTenantLink writes nothing to Asterisk: neither side has chosen an
// extension yet.
func (s *Server) acceptTenantLink(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) {
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	userID, ok := s.requireOwnAdmin(w, r)
	if !ok {
		return
	}
	link, ok := s.requestLink(w, r)
	if !ok {
		return
	}
	tenantID := requestTenant(r).Tenant.ID
	if link.Target.ID != tenantID {
		http.Error(w, "only the tenant that was asked can accept", http.StatusForbidden)
		return
	}
	if !s.cfg.AsteriskRealtime.TenantContexts {
		http.Error(w, linksNeedContexts, http.StatusConflict)
		return
	}
	if err := s.extensions.AcceptLink(r.Context(), tenantID, link.ID, userID); err != nil {
		s.writeLinkError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteTenantLink cancels or rejects a request, or revokes a link. A platform
// admin may revoke, which only takes access away, but not answer a request.
func (s *Server) deleteTenantLink(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) {
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	link, ok := s.requestLink(w, r)
	if !ok {
		return
	}
	tc := requestTenant(r)
	if link.State == "pending" || !tc.PlatformAdmin {
		if _, ok := s.requireOwnAdmin(w, r); !ok {
			return
		}
	}
	// A client that goes away must not leave a revocation half made.
	ctx := context.WithoutCancel(r.Context())
	if link.State == "pending" {
		if err := s.extensions.DeleteLink(ctx, tc.Tenant.ID, link.ID); err != nil {
			s.writeLinkError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Marked first: from here on nothing writes these rows again, so a failure
	// below, or a crash, is finished by a retry or at startup.
	if err := s.extensions.MarkLinkRevoked(ctx, tc.Tenant.ID, link.ID); err != nil {
		s.writeLinkError(w, r, err)
		return
	}
	if err := s.finishRevoke(ctx, link); err != nil {
		s.log.Warn("revoke tenant link failed", zap.String("link_id", link.ID), zap.Error(err))
		http.Error(w, "calls are not yet blocked in Asterisk; revoke again", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setTenantLinkExtensions(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) {
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	if _, ok := s.requireOwnAdmin(w, r); !ok {
		return
	}
	link, ok := s.requestLink(w, r)
	if !ok {
		return
	}
	var input struct {
		ExtensionIDs *[]string `json:"extensionIds"`
	}
	// A missing list is not taken to mean an empty one.
	if err := decodeJSON(w, r, &input); err != nil || input.ExtensionIDs == nil {
		http.Error(w, "extensionIds is required", http.StatusBadRequest)
		return
	}
	if !s.cfg.AsteriskRealtime.TenantContexts {
		http.Error(w, linksNeedContexts, http.StatusConflict)
		return
	}
	tenantID := requestTenant(r).Tenant.ID
	if err := s.extensions.SetLinkExtensions(r.Context(), tenantID, link.ID, *input.ExtensionIDs); err != nil {
		s.writeLinkError(w, r, err)
		return
	}
	peer := link.Requester
	if peer.ID == tenantID {
		peer = link.Target
	}
	if err := s.writeLinks(r.Context(), peer, ""); err != nil {
		s.log.Warn("write link extensions failed", zap.String("link_id", link.ID), zap.Error(err))
		http.Error(w, linkNotWritten, http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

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
