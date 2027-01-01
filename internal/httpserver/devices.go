package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/secrets"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

// removeDisabledDevices takes switched-off devices out of Asterisk.
func (s *Server) removeDisabledDevices(ctx context.Context, data extensions.ProvisioningData) error {
	if !data.Softphone {
		if err := s.realtimeProjector.RemoveDevice(ctx, data.EndpointID); err != nil {
			return err
		}
	}
	if !data.External {
		return s.realtimeProjector.RemoveDevice(ctx, dialplan.ExternalEndpoint(data.EndpointID))
	}
	return nil
}

// publishRoutesRinging republishes every stored route that dials an extension,
// after its devices changed.
func (s *Server) publishRoutesRinging(ctx context.Context, tenantID, endpointID string) error {
	_, routes, err := s.extensions.ListDialplan(ctx, tenantID)
	if err != nil {
		if missingDialplanTable(err) {
			return nil
		}
		return err
	}
	for _, route := range routes {
		if !slices.ContainsFunc(route.Steps, func(step dialplan.Step) bool { return step.Kind == "dial" && step.EndpointID == endpointID }) {
			continue
		}
		// A route that does not compile must not block the extension.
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

// applyDevices brings Asterisk in line with an extension's switches. The caller
// holds asteriskMu.
func (s *Server) applyDevices(ctx context.Context, tenant extensions.Tenant, extensionID string) error {
	if s.realtimeProjector == nil {
		return nil
	}
	if s.inAsterisk(tenant) {
		return s.projectExtension(ctx, tenant, extensionID)
	}
	// Turning tenant contexts off leaves provisioned extensions in Asterisk,
	// where a switched-off device must still stop working.
	state, err := s.extensions.ProvisioningState(ctx, tenant.ID, extensionID)
	if err != nil {
		return err
	}
	if state != "pending" {
		data, err := s.extensions.ProvisioningData(ctx, tenant.ID, extensionID)
		if err != nil {
			return err
		}
		if err := s.removeDisabledDevices(ctx, data); err != nil {
			return err
		}
	}
	return errors.Join(s.syncTrunks(ctx, tenant), s.syncPeers(ctx, tenant))
}

// newSealedPassword generates a SIP password and its stored form.
func (s *Server) newSealedPassword() (string, []byte, error) {
	if s.secretBox == nil {
		return "", nil, errors.New("extension credential encryption key is not configured")
	}
	password, err := secrets.GenerateSIPPassword()
	if err != nil {
		return "", nil, err
	}
	ciphertext, err := s.secretBox.Seal([]byte(password))
	return password, ciphertext, err
}

// closeSoftphones closes the connections of everyone assigned to an extension.
func (s *Server) closeSoftphones(ctx context.Context, tenantID, extensionID string) error {
	// A client that goes away must not leave them open.
	users, err := s.extensions.AssignedUsers(context.WithoutCancel(ctx), tenantID, extensionID)
	if err != nil {
		return err
	}
	for _, userID := range users {
		s.sipSockets.closeUser(userID)
	}
	return nil
}

// updateExtension renames an extension and switches its devices and outside
// calls. Repeating the request applies the switches to Asterisk again.
func (s *Server) updateExtension(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "extension service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	extensionID := chi.URLParam(r, "extensionID")
	if !uuidPattern.MatchString(extensionID) {
		http.Error(w, "invalid extension id", http.StatusBadRequest)
		return
	}
	var input struct {
		Name             *string `json:"name"`
		SoftphoneEnabled *bool   `json:"softphoneEnabled"`
		ExternalSIP      *bool   `json:"externalSipEnabled"`
		OutsideCalls     *bool   `json:"outsideCallsEnabled"`
	}
	if err := decodeJSON(w, r, &input); err != nil || (input.Name == nil && input.SoftphoneEnabled == nil && input.ExternalSIP == nil && input.OutsideCalls == nil) {
		http.Error(w, "invalid extension request", http.StatusBadRequest)
		return
	}
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" || len(name) > 100 {
			http.Error(w, "name must be 1–100 characters", http.StatusBadRequest)
			return
		}
		input.Name = &name
	}
	change := extensions.ExtensionChange{Name: input.Name, SoftphoneEnabled: input.SoftphoneEnabled, ExternalSIP: input.ExternalSIP, OutsideCalls: input.OutsideCalls}
	if input.ExternalSIP != nil && *input.ExternalSIP {
		// Nobody is told this one; "new SIP password" replaces it.
		_, ciphertext, err := s.newSealedPassword()
		if err != nil {
			s.log.Warn("create external SIP credential failed", zap.Error(err))
			http.Error(w, "unable to create the SIP account", http.StatusServiceUnavailable)
			return
		}
		change.ExternalCiphertext = ciphertext
	}
	tenant := requestTenant(r).Tenant
	// The devices a queue rings change with these. Runs after the lock is released.
	defer s.reloadQueues(r.Context())
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	extension, err := s.extensions.UpdateExtension(r.Context(), tenant.ID, extensionID, change)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log.Warn("update extension failed", zap.Error(err))
		http.Error(w, "unable to update extension", http.StatusInternalServerError)
		return
	}
	// Applied on its own, so that a failing device change cannot keep a removed
	// permission in Asterisk.
	var outsideErr error
	if input.OutsideCalls != nil {
		outsideErr = s.syncTrunks(r.Context(), tenant)
	}
	if input.SoftphoneEnabled != nil || input.ExternalSIP != nil {
		if err := s.applyDevices(r.Context(), tenant, extensionID); err != nil {
			s.log.Warn("apply extension devices failed", zap.String("extension_id", extensionID), zap.Error(err))
			s.markProvisioningError(r.Context(), tenant.ID, extensionID)
			// The softphone is off in EchoPBX whatever Asterisk holds.
			if input.SoftphoneEnabled != nil && !*input.SoftphoneEnabled {
				if err := s.closeSoftphones(r.Context(), tenant.ID, extensionID); err != nil {
					s.log.Warn("close softphone connections failed", zap.Error(err))
				}
			}
			http.Error(w, "the change was saved but Asterisk could not be updated; try again", http.StatusBadGateway)
			return
		}
		if s.realtimeProjector != nil && s.inAsterisk(tenant) {
			extension.ProvisioningState = "active"
		}
	}
	// Asterisk no longer holds a password that was given out.
	if input.ExternalSIP != nil && !*input.ExternalSIP {
		if err := s.extensions.RecordExternalIssue(r.Context(), tenant.ID, extensionID, ""); err != nil {
			s.log.Warn("forget SIP password holder failed", zap.Error(err))
		}
	}
	// Phones already connected through the gateway do not outlive the softphone.
	if input.SoftphoneEnabled != nil && !*input.SoftphoneEnabled {
		if err := s.closeSoftphones(r.Context(), tenant.ID, extensionID); err != nil {
			s.log.Warn("load extension users failed", zap.Error(err))
			http.Error(w, "the softphone is off but its connections could not be closed; try again", http.StatusInternalServerError)
			return
		}
	}
	if outsideErr != nil {
		s.log.Warn("apply outside calls failed", zap.String("extension_id", extensionID), zap.Error(outsideErr))
		http.Error(w, "the change was saved but Asterisk could not be updated; try again", http.StatusBadGateway)
		return
	}
	writeJSON(w, extension)
}

type sipAccountResponse struct {
	Server    string `json:"server"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Transport string `json:"transport"`
}

// sipTransportProtocol is what a phone has to be set to.
func sipTransportProtocol(name string) string {
	for _, protocol := range []string{"tls", "tcp"} {
		if strings.Contains(strings.ToLower(name), protocol) {
			return protocol
		}
	}
	return "udp"
}

// newSIPAccount replaces the external account's password and returns it, the
// only time it is ever shown. Administrators may ask, and so may users assigned
// to the extension who can register it and place calls: a phone using the
// password does not go through the proxy that enforces calls.make_call.
func (s *Server) newSIPAccount(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "extension service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireConfigOrigin(w, r, true) {
		return
	}
	userID, ok := s.sessionUserID(w, r)
	if !ok {
		return
	}
	extensionID := chi.URLParam(r, "extensionID")
	if !uuidPattern.MatchString(extensionID) {
		http.Error(w, "invalid extension id", http.StatusBadRequest)
		return
	}
	tc := requestTenant(r)
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	// Permissions are asked under the lock, which revocations also hold.
	admin, err := s.stillGranted(r.Context(), userID, tc.Tenant.ID, "extensions.manage")
	allowed := admin
	if err == nil && !admin {
		allowed, err = s.stillGranted(r.Context(), userID, tc.Tenant.ID, "calls.register_extension", "calls.make_call")
	}
	if err != nil {
		s.log.Warn("verify SIP account access failed", zap.Error(err))
		http.Error(w, "unable to verify access", http.StatusInternalServerError)
		return
	}
	if !allowed {
		http.Error(w, "permission denied", http.StatusForbidden)
		return
	}
	extension, endpointID, assigned, err := s.extensions.ExternalAccount(r.Context(), tc.Tenant.ID, userID, extensionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.Warn("load extension SIP account failed", zap.Error(err))
		http.Error(w, "unable to create the SIP account", http.StatusInternalServerError)
		return
	}
	// Someone who is not an administrator learns nothing about other extensions.
	if !admin && !assigned {
		http.Error(w, "permission denied", http.StatusForbidden)
		return
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !extension.ExternalSIP {
		http.Error(w, "the external SIP account is off for this extension", http.StatusConflict)
		return
	}
	if !s.inAsterisk(tc.Tenant) {
		http.Error(w, "this tenant's extensions cannot be provisioned in Asterisk yet", http.StatusConflict)
		return
	}
	server := s.cfg.AsteriskRealtime.SIPAddress
	if s.realtimeProjector == nil || s.secretBox == nil || server == "" {
		http.Error(w, "external SIP accounts are not configured", http.StatusServiceUnavailable)
		return
	}
	password, ciphertext, err := s.newSealedPassword()
	if err == nil {
		err = s.extensions.SetExternalPassword(r.Context(), tc.Tenant.ID, extensionID, ciphertext)
	}
	if err != nil {
		s.log.Warn("store external SIP credential failed", zap.Error(err))
		http.Error(w, "unable to create the SIP account", http.StatusInternalServerError)
		return
	}
	if err := s.projectExtension(r.Context(), tc.Tenant, extensionID); err != nil {
		s.log.Warn("publish external SIP account failed", zap.String("extension_id", extensionID), zap.Error(err))
		s.markProvisioningError(r.Context(), tc.Tenant.ID, extensionID)
		http.Error(w, "Asterisk could not be updated, so there is no new password; try again", http.StatusBadGateway)
		return
	}
	// Recorded only now: until Asterisk took the new password, the earlier one
	// and its holder stood. An unrecorded password is never shown.
	if err := s.extensions.RecordExternalIssue(r.Context(), tc.Tenant.ID, extensionID, userID); err != nil {
		s.log.Warn("record SIP password holder failed", zap.Error(err))
		http.Error(w, "unable to create the SIP account", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, sipAccountResponse{Server: server, Username: dialplan.ExternalEndpoint(endpointID), Password: password, Transport: sipTransportProtocol(s.cfg.AsteriskRealtime.SIPTransport)})
}
