package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"go.uber.org/zap"
)

// publishCarriers writes a tenant's carriers to Asterisk and records how each
// went. Without tenant contexts nothing could call through them, so they wait.
// The caller holds asteriskMu.
func (s *Server) publishCarriers(ctx context.Context, tenant extensions.Tenant) error {
	if !s.declaresContexts() {
		return nil
	}
	carriers, err := s.extensions.Carriers(ctx, tenant.ID)
	if err != nil {
		return err
	}
	var failed []error
	for _, carrier := range carriers {
		state := "active"
		if err := s.publishCarrier(ctx, carrier); err != nil {
			state, failed = "error", append(failed, fmt.Errorf("carrier %s: %w", carrier.ID, err))
		}
		if state != carrier.State {
			failed = append(failed, s.extensions.SetTrunkState(ctx, tenant.ID, carrier.ID, state))
		}
	}
	return errors.Join(failed...)
}

func (s *Server) publishCarrier(ctx context.Context, carrier extensions.Carrier) error {
	out := asteriskrealtime.Carrier{ID: dialplan.CarrierEndpoint(carrier.ID), Transport: s.cfg.AsteriskRealtime.SIPTransport, Domain: carrier.SIPDomain, Proxy: carrier.OutboundProxy}
	if carrier.AuthType == "credentials" {
		if s.secretBox == nil {
			return errors.New("secret encryption key is not configured")
		}
		password, err := s.secretBox.Open(carrier.Ciphertext)
		if err != nil {
			return fmt.Errorf("decrypt carrier credential: %w", err)
		}
		defer clear(password)
		out.Username, out.Password = carrier.AuthUsername, string(password)
	}
	return s.realtimeProjector.ProvisionCarrier(ctx, out)
}

// tryPublishCarriers publishes after a change that is already saved, so a
// failure shows on the line instead of failing the request.
func (s *Server) tryPublishCarriers(ctx context.Context, tenant extensions.Tenant) {
	if err := s.publishCarriers(ctx, tenant); err != nil {
		s.log.Warn("publish carriers failed", zap.Error(err))
	}
}

// removeCarrier takes a carrier out of Asterisk before it is deleted. It answers
// the request and returns false when the carrier has to stay.
func (s *Server) removeCarrier(w http.ResponseWriter, r *http.Request, trunkID string) bool {
	tenant := requestTenant(r).Tenant
	flows, err := s.extensions.ListFlows(r.Context(), tenant.ID)
	if err != nil {
		s.writeFlowError(w, err)
		return false
	}
	for _, flow := range flows {
		if slices.ContainsFunc(flow.Graph.Nodes, func(n dialplan.FlowNode) bool { return n.Type == "call" && strings.EqualFold(n.Line, trunkID) }) {
			http.Error(w, "call flow "+flow.Name+" calls out on this line; change it first", http.StatusConflict)
			return false
		}
	}
	if s.realtimeProjector == nil {
		return true
	}
	if err := s.realtimeProjector.RemoveDevice(r.Context(), dialplan.CarrierEndpoint(trunkID)); err != nil {
		s.log.Warn("remove carrier from Asterisk failed", zap.Error(err))
		http.Error(w, "Asterisk could not be updated, so the line was not deleted; try again", http.StatusBadGateway)
		return false
	}
	return true
}

// carrierSet is the tenant's carriers by id.
func (s *Server) carrierSet(ctx context.Context, tenantID string) (map[string]bool, error) {
	carriers, err := s.extensions.Carriers(ctx, tenantID)
	set := make(map[string]bool, len(carriers))
	for _, carrier := range carriers {
		set[carrier.ID] = true
	}
	return set, err
}
