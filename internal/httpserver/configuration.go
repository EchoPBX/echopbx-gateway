package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/secrets"
	"github.com/go-chi/chi/v5"
	"github.com/lib/pq"
	"go.uber.org/zap"
)

var extensionNumberPattern = regexp.MustCompile(`^[0-9]{2,12}$`)

func (s *Server) createExtension(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "extension service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	var input struct {
		Number string `json:"number"`
		Name   string `json:"name"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid extension request", http.StatusBadRequest)
		return
	}
	input.Number, input.Name = strings.TrimSpace(input.Number), strings.TrimSpace(input.Name)
	if !extensionNumberPattern.MatchString(input.Number) || input.Name == "" || len(input.Name) > 100 {
		http.Error(w, "extension number must be 2–12 digits and name must be 1–100 characters", http.StatusBadRequest)
		return
	}
	if s.secretBox == nil {
		http.Error(w, "extension credential encryption key is not configured", http.StatusServiceUnavailable)
		return
	}
	password, err := secrets.GenerateSIPPassword()
	if err != nil {
		s.log.Error("generate extension SIP credential failed", zap.Error(err))
		http.Error(w, "unable to create extension credential", http.StatusInternalServerError)
		return
	}
	secret := []byte(password)
	ciphertext, err := s.secretBox.Seal(secret)
	for i := range secret {
		secret[i] = 0
	}
	password = ""
	if err != nil {
		s.log.Error("encrypt extension SIP credential failed", zap.Error(err))
		http.Error(w, "unable to secure extension credential", http.StatusInternalServerError)
		return
	}
	tenant := requestTenant(r).Tenant
	if _, found, err := s.extensions.FlowByNumber(r.Context(), tenant.ID, input.Number); err != nil {
		s.writeFlowError(w, err)
		return
	} else if found {
		http.Error(w, "a call flow has that number", http.StatusConflict)
		return
	}
	if found, err := s.queueByNumber(r.Context(), tenant.ID, input.Number); err != nil {
		s.writeQueueError(w, err)
		return
	} else if found {
		http.Error(w, "a queue has that number", http.StatusConflict)
		return
	}
	extension, err := s.extensions.CreateExtension(r.Context(), tenant.ID, input.Number, input.Name, ciphertext)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			http.Error(w, "extension number already exists", http.StatusConflict)
			return
		}
		s.log.Warn("create extension failed", zap.Error(err))
		http.Error(w, "unable to create extension", http.StatusInternalServerError)
		return
	}
	if s.realtimeProjector != nil && s.inAsterisk(tenant) {
		s.asteriskMu.Lock()
		defer s.asteriskMu.Unlock()
		if err := s.projectExtension(r.Context(), tenant, extension.ID); err != nil {
			s.log.Warn("extension Realtime provisioning failed", zap.String("extension_id", extension.ID), zap.Error(err))
			s.markProvisioningError(r.Context(), tenant.ID, extension.ID)
			extension.ProvisioningState = "error"
		} else {
			extension.ProvisioningState = "active"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(extension)
}

func (s *Server) renameExtension(w http.ResponseWriter, r *http.Request) {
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
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid extension request", http.StatusBadRequest)
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" || len(input.Name) > 100 {
		http.Error(w, "name must be 1–100 characters", http.StatusBadRequest)
		return
	}
	extension, err := s.extensions.UpdateExtension(r.Context(), requestTenant(r).Tenant.ID, extensionID, extensions.ExtensionChange{Name: &input.Name})
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log.Warn("rename extension failed", zap.Error(err))
		http.Error(w, "unable to rename extension", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(extension)
}

func (s *Server) provisionExtension(w http.ResponseWriter, r *http.Request) {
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
	tenant := requestTenant(r).Tenant
	if _, _, err := s.extensions.ExtensionIdentity(r.Context(), tenant.ID, extensionID); errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.log.Warn("load extension before provisioning failed", zap.Error(err))
		http.Error(w, "unable to provision extension", http.StatusInternalServerError)
		return
	}
	if !s.inAsterisk(tenant) {
		http.Error(w, "this tenant's extensions cannot be provisioned in Asterisk yet", http.StatusConflict)
		return
	}
	if s.realtimeProjector == nil {
		http.Error(w, "Asterisk Realtime database is not configured", http.StatusServiceUnavailable)
		return
	}
	if s.secretBox == nil {
		http.Error(w, "extension credential encryption key is not configured", http.StatusServiceUnavailable)
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	if err := s.projectExtension(r.Context(), tenant, extensionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		s.log.Warn("extension Realtime provisioning failed", zap.String("extension_id", extensionID), zap.Error(err))
		s.markProvisioningError(r.Context(), tenant.ID, extensionID)
		http.Error(w, "unable to provision extension in Asterisk Realtime", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteExtension(w http.ResponseWriter, r *http.Request) {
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
	tenant := requestTenant(r).Tenant
	number, endpointID, err := s.extensions.ExtensionIdentity(r.Context(), tenant.ID, extensionID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log.Warn("load extension before delete failed", zap.Error(err))
		http.Error(w, "unable to delete extension", http.StatusInternalServerError)
		return
	}
	// Runs after the lock is released.
	defer s.reloadQueues(r.Context())
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	state, err := s.extensions.ProvisioningState(r.Context(), tenant.ID, extensionID)
	if err != nil {
		s.log.Warn("load extension before delete failed", zap.Error(err))
		http.Error(w, "unable to delete extension", http.StatusInternalServerError)
		return
	}
	// Outside calls end before anything else: a later extension with this number
	// gets the same endpoint id, so it must never find this one still listed.
	off := false
	if _, err := s.extensions.UpdateExtension(r.Context(), tenant.ID, extensionID, extensions.ExtensionChange{OutsideCalls: &off}); err != nil {
		s.log.Warn("switch off outside calls before delete failed", zap.Error(err))
		http.Error(w, "unable to delete extension", http.StatusInternalServerError)
		return
	}
	if !s.syncTrunksForDelete(w, r, tenant) {
		return
	}
	// Linked tenants stop naming it for the same reason, before it can be removed.
	err = s.extensions.RemoveFromLinks(r.Context(), tenant.ID, extensionID)
	if err == nil {
		err = s.syncPeers(r.Context(), tenant)
	}
	if err != nil {
		s.log.Warn("update links before delete failed", zap.Error(err))
		http.Error(w, "Asterisk could not be updated, so the extension was not deleted; try again", http.StatusBadGateway)
		return
	}
	// Turning tenant contexts off leaves provisioned extensions in Asterisk, where
	// their credentials would keep working after deletion.
	published := s.inAsterisk(tenant) || state != "pending"
	if s.realtimeProjector != nil && published {
		for _, id := range []string{endpointID, dialplan.ExternalEndpoint(endpointID)} {
			if err := s.realtimeProjector.RemoveEndpoint(r.Context(), id); err != nil {
				s.log.Warn("remove Asterisk endpoint failed", zap.String("endpoint_id", id), zap.Error(err))
				http.Error(w, "unable to remove the extension from Asterisk", http.StatusInternalServerError)
				return
			}
		}
	}
	if err := s.retireExtensionRoute(r.Context(), tenant, number, endpointID, published); err != nil && !missingDialplanTable(err) {
		s.log.Warn("remove extension dialplan failed", zap.String("extension", number), zap.Error(err))
		http.Error(w, "unable to remove the extension route", http.StatusInternalServerError)
		return
	}
	// Lines that rang this extension follow its route, now retired.
	if !s.syncTrunksForDelete(w, r, tenant) {
		return
	}
	deleted, err := s.extensions.DeleteExtension(r.Context(), tenant.ID, extensionID)
	if err != nil {
		s.log.Warn("delete extension failed", zap.Error(err))
		http.Error(w, "unable to delete extension", http.StatusInternalServerError)
		return
	}
	if !deleted {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// syncTrunksForDelete updates the lines and reports whether deletion may go on.
func (s *Server) syncTrunksForDelete(w http.ResponseWriter, r *http.Request, tenant extensions.Tenant) bool {
	if err := s.syncTrunks(r.Context(), tenant); err != nil {
		s.log.Warn("update lines before delete failed", zap.Error(err))
		http.Error(w, "Asterisk could not be updated, so the extension was not deleted; try again", http.StatusBadGateway)
		return false
	}
	return true
}

// markProvisioningError records a failure even when the client has gone, so an
// extension is not left looking active.
func (s *Server) markProvisioningError(ctx context.Context, tenantID, extensionID string) {
	if err := s.extensions.SetProvisioningState(context.WithoutCancel(ctx), tenantID, extensionID, "error"); err != nil {
		s.log.Warn("record extension provisioning error failed", zap.String("extension_id", extensionID), zap.Error(err))
	}
}

func (s *Server) projectExtension(ctx context.Context, tenant extensions.Tenant, extensionID string) error {
	if s.realtimeProjector == nil || s.secretBox == nil {
		return errors.New("extension provisioning is not configured")
	}
	if !s.inAsterisk(tenant) {
		return errors.New("this tenant is not provisioned in Asterisk")
	}
	data, err := s.extensions.ProvisioningData(ctx, tenant.ID, extensionID)
	if err != nil {
		return err
	}
	// Switched-off devices go first, so that their credentials stop working even
	// if what follows fails.
	if err := s.removeDisabledDevices(ctx, data); err != nil {
		return err
	}
	phoneContext := s.phoneContext(tenant)
	holdClass, err := s.extensions.HoldClass(ctx, tenant.ID)
	if err != nil {
		return err
	}
	existing, err := s.extensions.GetDialplanRoute(ctx, tenant.ID, phoneContext, data.Extension)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !missingDialplanTable(err) {
		return err
	}
	hasRoute := err == nil
	devices := []struct {
		on         bool
		ciphertext []byte
		endpoint   asteriskrealtime.Endpoint
	}{
		{data.Softphone, data.Ciphertext, asteriskrealtime.Endpoint{ID: data.EndpointID, Username: data.Username, Transport: s.cfg.AsteriskRealtime.PJSIPTransport}},
		{data.External, data.ExternalCiphertext, asteriskrealtime.Endpoint{ID: dialplan.ExternalEndpoint(data.EndpointID), Username: dialplan.ExternalEndpoint(data.EndpointID), Transport: s.cfg.AsteriskRealtime.SIPTransport, External: true}},
	}
	// The first device also claims the number in the phone context.
	claim := !hasRoute
	for _, device := range devices {
		if !device.on {
			continue
		}
		password, err := s.secretBox.Open(device.ciphertext)
		if err != nil {
			return fmt.Errorf("decrypt extension credential: %w", err)
		}
		endpoint := device.endpoint
		endpoint.Extension, endpoint.Context, endpoint.Password = data.Extension, phoneContext, string(password)
		endpoint.MohSuggest = holdClass
		endpoint.SkipDialplan, endpoint.RouteTarget = !claim, data.EndpointID
		clear(password)
		if err := s.realtimeProjector.ProvisionEndpoint(ctx, endpoint); err != nil {
			return err
		}
		claim = false
	}
	if hasRoute {
		if err := s.publishDialplan(ctx, tenant.ID, existing); err != nil {
			return err
		}
	} else if data.Softphone || data.External {
		if err := s.extensions.SaveDefaultDialplan(ctx, tenant.ID, phoneContext, data.Extension, data.EndpointID); err != nil && !missingDialplanTable(err) {
			return err
		}
	}
	if err := s.publishRoutesRinging(ctx, tenant.ID, data.EndpointID); err != nil {
		return err
	}
	// Another tenant's phone only works once Asterisk has loaded its contexts.
	if tenant.Number != 1 {
		if err := s.publishTenantRoutes(ctx, tenant.ID); err != nil {
			return err
		}
		if err := s.syncContexts(ctx); err != nil {
			return err
		}
	}
	// A device switch changes both what lines ring and what linked tenants dial.
	if err := errors.Join(s.syncTrunks(ctx, tenant), s.syncPeers(ctx, tenant)); err != nil {
		return err
	}
	return s.extensions.SetProvisioningState(ctx, tenant.ID, extensionID, "active")
}

func (s *Server) requireConfigOrigin(w http.ResponseWriter, r *http.Request, requireTLS bool) bool {
	if requireTLS && !s.secureTransportAllowed(r) {
		http.Error(w, "secure transport required", http.StatusForbidden)
		return false
	}
	if !s.allowedBrowserOrigin(r) {
		http.Error(w, "origin denied", http.StatusForbidden)
		return false
	}
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("request must contain one JSON value")
	}
	return nil
}

func chiURLParam(r *http.Request, key string) string {
	return chi.URLParam(r, key)
}
