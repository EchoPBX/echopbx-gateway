package httpserver

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/lib/pq"
	"go.uber.org/zap"
)

func (s *Server) listGateways(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "gateway service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	items, err := s.extensions.ListGateways(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeGatewayError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(items)
}

func (s *Server) createGateway(w http.ResponseWriter, r *http.Request) {
	input, ok := s.gatewayInput(w, r)
	if !ok {
		return
	}
	gateway := extensions.Gateway{Name: input.Name, Model: "other", Ports: 8}
	if !input.apply(w, &gateway) {
		return
	}
	created, err := s.extensions.CreateGateway(r.Context(), requestTenant(r).Tenant.ID, gateway)
	if err != nil {
		s.writeGatewayError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(created)
}

func (s *Server) updateGateway(w http.ResponseWriter, r *http.Request) {
	input, ok := s.gatewayInput(w, r)
	if !ok {
		return
	}
	id := chiURLParam(r, "gatewayID")
	if !uuidPattern.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	tenant := requestTenant(r).Tenant
	// Held so that no line takes a port while the count is being lowered.
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	gateway, err := s.extensions.GetGateway(r.Context(), tenant.ID, id)
	if err != nil {
		s.writeGatewayError(w, err)
		return
	}
	if !input.apply(w, &gateway) {
		return
	}
	highest, err := s.extensions.HighestPort(r.Context(), tenant.ID, id)
	if err != nil {
		s.writeGatewayError(w, err)
		return
	}
	if highest > gateway.Ports {
		http.Error(w, fmt.Sprintf("port %d has a line; move or delete it first", highest), http.StatusConflict)
		return
	}
	if err := s.extensions.UpdateGateway(r.Context(), tenant.ID, gateway); err != nil {
		s.writeGatewayError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteGateway(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "gateway service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	id := chiURLParam(r, "gatewayID")
	if !uuidPattern.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	if err := s.extensions.DeleteGateway(r.Context(), requestTenant(r).Tenant.ID, id); err != nil {
		s.writeGatewayError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type gatewayInput struct {
	Name  string `json:"name"`
	Model string `json:"model"`
	Ports *int   `json:"ports"`
}

// apply puts what the request sets onto gateway and checks the result.
func (in gatewayInput) apply(w http.ResponseWriter, gateway *extensions.Gateway) bool {
	gateway.Name = in.Name
	if in.Model != "" {
		gateway.Model = in.Model
	}
	if in.Ports != nil {
		gateway.Ports = *in.Ports
	}
	switch {
	case gateway.Model != "gxw4108" && gateway.Model != "other":
		http.Error(w, "unknown gateway model", http.StatusBadRequest)
	case gateway.Model == "gxw4108" && gateway.Ports != 8:
		http.Error(w, "a GXW4108 has 8 ports", http.StatusBadRequest)
	case gateway.Ports < 1 || gateway.Ports > extensions.MaxGatewayPorts:
		http.Error(w, "a gateway has 1 to 32 ports", http.StatusBadRequest)
	default:
		return true
	}
	return false
}

// gatewayInput checks that the request may write gateways and reads it.
func (s *Server) gatewayInput(w http.ResponseWriter, r *http.Request) (gatewayInput, bool) {
	var input gatewayInput
	if s.extensions == nil {
		http.Error(w, "gateway service unavailable", http.StatusServiceUnavailable)
		return input, false
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, true) {
		return input, false
	}
	err := decodeJSON(w, r, &input)
	input.Name = strings.TrimSpace(input.Name)
	if err != nil || input.Name == "" || len(input.Name) > 60 {
		http.Error(w, "gateway name must be 1–60 characters", http.StatusBadRequest)
		return input, false
	}
	return input, true
}

func (s *Server) writeGatewayError(w http.ResponseWriter, err error) {
	var pqErr *pq.Error
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "gateway not found", http.StatusNotFound)
	case errors.As(err, &pqErr) && pqErr.Code == "23505":
		http.Error(w, "a gateway with that name already exists", http.StatusConflict)
	case errors.As(err, &pqErr) && pqErr.Code == "23503":
		http.Error(w, "delete the gateway's lines first", http.StatusConflict)
	default:
		s.log.Warn("gateway request failed", zap.Error(err))
		http.Error(w, "unable to change gateways", http.StatusInternalServerError)
	}
}
