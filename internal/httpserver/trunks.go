package httpserver

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/linestatus"
	"github.com/EchoPBX/echopbx-gateway/internal/secrets"
	"github.com/lib/pq"
	"go.uber.org/zap"
)

const lineProvider = "pstn"

var (
	sipDomainPattern  = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?$`)
	lineNumberPattern = regexp.MustCompile(`^[0-9]{1,20}$`)
)

// findTrunk loads one of the tenant's trunks and says whether it is a line. It
// answers the request and returns false when there is none.
func (s *Server) findTrunk(w http.ResponseWriter, r *http.Request, trunkID string) (line extensions.Line, isLine, found bool) {
	tenantID := requestTenant(r).Tenant.ID
	lines, err := s.extensions.Lines(r.Context(), tenantID)
	if err == nil {
		for _, line := range lines {
			if strings.EqualFold(line.ID, trunkID) {
				return line, true, true
			}
		}
		var trunks []extensions.SIPTrunk
		trunks, err = s.extensions.ListSIPTrunks(r.Context(), tenantID)
		for _, trunk := range trunks {
			if strings.EqualFold(trunk.ID, trunkID) {
				return extensions.Line{}, false, true
			}
		}
	}
	if err != nil {
		s.log.Warn("load SIP trunk failed", zap.Error(err))
		http.Error(w, "unable to load the SIP trunk", http.StatusInternalServerError)
		return extensions.Line{}, false, false
	}
	http.NotFound(w, r)
	return extensions.Line{}, false, false
}

// checkLineInput validates what a client may set on a line: its name and the
// number it rings. The caller holds asteriskMu.
func (s *Server) checkLineInput(w http.ResponseWriter, r *http.Request, input *sipTrunkInput) bool {
	input.Name, input.InboundNumber = strings.TrimSpace(input.Name), strings.TrimSpace(input.InboundNumber)
	if input.SIPDomain != "" || input.OutboundProxy != "" || input.AuthType != "" || input.AuthUsername != "" || input.Password != "" {
		http.Error(w, "a PSTN gateway line takes only a name and an inbound number; EchoPBX creates its SIP account", http.StatusBadRequest)
		return false
	}
	if input.Name == "" || len(input.Name) > 100 {
		http.Error(w, "trunk name must be 1–100 characters", http.StatusBadRequest)
		return false
	}
	// Without a number the line hangs up until one is chosen.
	if input.InboundNumber == "" {
		return true
	}
	if !lineNumberPattern.MatchString(input.InboundNumber) {
		http.Error(w, "choose the number that incoming calls ring", http.StatusBadRequest)
		return false
	}
	tenant := requestTenant(r).Tenant
	if flow, found, err := s.extensions.FlowByNumber(r.Context(), tenant.ID, input.InboundNumber); err != nil || found {
		if err == nil && dialplan.DialsOutside(flow.Graph) {
			http.Error(w, "that flow calls outside, so outside callers cannot reach it", http.StatusBadRequest)
			return false
		}
		if err != nil {
			s.writeFlowError(w, err)
		}
		return err == nil
	}
	route, err := s.extensions.GetDialplanRoute(r.Context(), tenant.ID, s.linePhoneContext(tenant), input.InboundNumber)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "that number has no route in the phone context", http.StatusBadRequest)
		return false
	}
	if err == nil {
		// Any well-formed SIP user will do to try the route.
		_, err = s.lineDestination(r.Context(), tenant, "8000000000", route)
	}
	if errors.Is(err, dialplan.ErrInvalid) || errors.Is(err, dialplan.ErrLineGoto) {
		http.Error(w, strings.TrimPrefix(err.Error(), dialplan.ErrInvalid.Error()+": "), http.StatusBadRequest)
		return false
	}
	if err != nil {
		s.writeDialplanError(w, err)
		return false
	}
	return true
}

// newLineUser is a random 10-digit SIP user starting 8.
func newLineUser() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("8%09d", n), nil
}

// newLinePassword is 32 hex characters, which fits the gateway's password field.
func (s *Server) newLinePassword() (string, []byte, error) {
	password, err := secrets.GenerateSIPPassword()
	if err != nil {
		return "", nil, err
	}
	password = password[:32]
	ciphertext, err := s.secretBox.Seal([]byte(password))
	return password, ciphertext, err
}

func (s *Server) createLine(w http.ResponseWriter, r *http.Request, input sipTrunkInput) {
	if s.secretBox == nil {
		http.Error(w, "secret encryption key is not configured", http.StatusServiceUnavailable)
		return
	}
	tenant := requestTenant(r).Tenant
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	if !s.checkLineInput(w, r, &input) {
		return
	}
	gatewayID, port := input.GatewayID, 0
	if input.Port != nil {
		port = *input.Port
	}
	if gatewayID == "" && input.Port == nil {
		var err error
		if gatewayID, port, err = s.extensions.FreePort(r.Context(), tenant.ID); err != nil {
			s.log.Warn("find a free gateway port failed", zap.Error(err))
			http.Error(w, "unable to create the line", http.StatusInternalServerError)
			return
		}
	} else if !uuidPattern.MatchString(gatewayID) {
		http.Error(w, "choose a gateway and one of its ports", http.StatusBadRequest)
		return
	} else {
		gateway, err := s.extensions.GetGateway(r.Context(), tenant.ID, gatewayID)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "that gateway does not exist", http.StatusBadRequest)
			return
		}
		if err != nil {
			s.log.Warn("load gateway failed", zap.Error(err))
			http.Error(w, "unable to create the line", http.StatusInternalServerError)
			return
		}
		if port < 1 || port > gateway.Ports {
			http.Error(w, fmt.Sprintf("that gateway has ports 1 to %d", gateway.Ports), http.StatusBadRequest)
			return
		}
	}
	user, err := newLineUser()
	var ciphertext []byte
	if err == nil {
		_, ciphertext, err = s.newLinePassword()
	}
	if err != nil {
		s.log.Error("generate line SIP credential failed", zap.Error(err))
		http.Error(w, "unable to create the line", http.StatusInternalServerError)
		return
	}
	created, err := s.extensions.CreateSIPTrunk(r.Context(), tenant.ID, extensions.SIPTrunk{
		Name: input.Name, Provider: lineProvider, AuthType: "credentials", AuthUsername: user, InboundNumber: input.InboundNumber, GatewayID: gatewayID, Port: port,
	}, ciphertext)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && writeLineConflict(w, pqErr) {
			return
		}
		s.log.Warn("create line failed", zap.Error(err))
		http.Error(w, "unable to create the line", http.StatusInternalServerError)
		return
	}
	if s.declaresContexts() {
		line := extensions.Line{ID: created.ID, Name: created.Name, Username: user, InboundNumber: created.InboundNumber, State: created.ProvisioningState, Ciphertext: ciphertext}
		created.ProvisioningState = "active"
		if err := s.projectLine(r.Context(), tenant, line); err != nil {
			s.log.Warn("line Realtime provisioning failed", zap.String("line_id", created.ID), zap.Error(err))
			created.ProvisioningState = "error"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(created)
}

// writeLineConflict answers the constraint failures a client can cause.
func writeLineConflict(w http.ResponseWriter, err *pq.Error) bool {
	switch {
	case err.Constraint == "sip_trunks_gateway_port_unique":
		http.Error(w, "that port already has a line", http.StatusConflict)
	case err.Constraint == "sip_trunks_gateway_fkey":
		http.Error(w, "that gateway does not exist", http.StatusBadRequest)
	case err.Code == "23505":
		http.Error(w, "a line with that name already exists", http.StatusConflict)
	default:
		return false
	}
	return true
}

func (s *Server) updateLine(w http.ResponseWriter, r *http.Request, line extensions.Line, input sipTrunkInput) {
	if !s.checkLineInput(w, r, &input) {
		return
	}
	port := 0
	if input.Port != nil {
		gateway, err := s.extensions.LineGateway(r.Context(), requestTenant(r).Tenant.ID, line.ID)
		if err != nil {
			s.log.Warn("load the line's gateway failed", zap.Error(err))
			http.Error(w, "unable to update the line", http.StatusInternalServerError)
			return
		}
		if port = *input.Port; port < 1 || port > gateway.Ports {
			http.Error(w, fmt.Sprintf("that gateway has ports 1 to %d", gateway.Ports), http.StatusBadRequest)
			return
		}
	}
	tenant := requestTenant(r).Tenant
	err := s.extensions.UpdateLine(r.Context(), tenant.ID, line.ID, input.Name, input.InboundNumber, port)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && writeLineConflict(w, pqErr) {
		return
	}
	if err != nil {
		s.log.Warn("update line failed", zap.Error(err))
		http.Error(w, "unable to update the line", http.StatusInternalServerError)
		return
	}
	if err := s.syncTrunks(r.Context(), tenant); err != nil {
		s.log.Warn("update lines failed", zap.Error(err))
		http.Error(w, "the change was saved but Asterisk could not be updated; try again", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// projectLine registers a line in Asterisk, always in the inbound context of the
// tenant it was loaded for, and publishes the tenant's line dialplans. The
// caller holds asteriskMu.
func (s *Server) projectLine(ctx context.Context, tenant extensions.Tenant, line extensions.Line) error {
	if !s.declaresContexts() || s.secretBox == nil {
		return errors.New("line provisioning is not configured")
	}
	password, err := s.secretBox.Open(line.Ciphertext)
	if err != nil {
		return fmt.Errorf("decrypt line credential: %w", err)
	}
	defer clear(password)
	// Recorded before anything is written: pending means Asterisk holds nothing.
	if err := s.extensions.SetTrunkState(ctx, tenant.ID, line.ID, "error"); err != nil {
		return err
	}
	if err := s.realtimeProjector.ProvisionEndpoint(ctx, asteriskrealtime.Endpoint{
		ID: line.Username, Username: line.Username, Password: string(password), Line: true,
		Context: dialplan.InboundContext(tenant.Number), Transport: s.cfg.AsteriskRealtime.SIPTransport,
	}); err != nil {
		return err
	}
	if _, err := s.writeTrunks(ctx, tenant, ""); err != nil {
		return err
	}
	if err := s.syncContexts(ctx); err != nil {
		return err
	}
	return s.extensions.SetTrunkState(ctx, tenant.ID, line.ID, "active")
}

// removeLine takes a published line out of Asterisk: first out of the outside
// calls, then its account and its inbound rows.
func (s *Server) removeLine(ctx context.Context, tenant extensions.Tenant, line extensions.Line) error {
	if s.realtimeProjector == nil {
		return errors.New("Asterisk Realtime database is not configured")
	}
	if err := s.syncTrunksWithout(ctx, tenant, line.ID); err != nil {
		return err
	}
	if err := s.realtimeProjector.RemoveDevice(ctx, line.Username); err != nil {
		return err
	}
	return s.realtimeProjector.ReplaceGenerated(ctx, dialplan.InboundContext(tenant.Number), line.Username, nil)
}

// lineRequest checks a request on one line and locks asteriskMu; the caller
// unlocks it when ok.
func (s *Server) lineRequest(w http.ResponseWriter, r *http.Request, requireTLS bool) (extensions.Line, bool) {
	var none extensions.Line
	if s.extensions == nil {
		http.Error(w, "SIP trunk service unavailable", http.StatusServiceUnavailable)
		return none, false
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, requireTLS) {
		return none, false
	}
	trunkID := chiURLParam(r, "trunkID")
	if !uuidPattern.MatchString(trunkID) {
		http.Error(w, "invalid SIP trunk id", http.StatusBadRequest)
		return none, false
	}
	s.asteriskMu.Lock()
	line, isLine, found := s.findTrunk(w, r, trunkID)
	switch {
	case !found:
	case !isLine:
		http.NotFound(w, r)
	case !s.cfg.AsteriskRealtime.TenantContexts:
		http.Error(w, "PSTN gateway lines need ASTERISK_TENANT_CONTEXTS", http.StatusConflict)
	case !s.declaresContexts() || s.secretBox == nil:
		http.Error(w, "lines are not configured", http.StatusServiceUnavailable)
	default:
		return line, true
	}
	s.asteriskMu.Unlock()
	return none, false
}

// newLineAccount replaces a line's password and returns it, the only time it is
// ever shown.
func (s *Server) newLineAccount(w http.ResponseWriter, r *http.Request) {
	line, ok := s.lineRequest(w, r, true)
	if !ok {
		return
	}
	defer s.asteriskMu.Unlock()
	tenant := requestTenant(r).Tenant
	server := s.cfg.AsteriskRealtime.SIPAddress
	if server == "" {
		http.Error(w, "ASTERISK_SIP_ADDRESS is not configured", http.StatusServiceUnavailable)
		return
	}
	password, ciphertext, err := s.newLinePassword()
	if err == nil {
		err = s.extensions.SetLineSecret(r.Context(), tenant.ID, line.ID, ciphertext)
	}
	if err != nil {
		s.log.Warn("store line SIP credential failed", zap.Error(err))
		http.Error(w, "unable to create the SIP account", http.StatusInternalServerError)
		return
	}
	line.Ciphertext = ciphertext
	// The old password and its registrations go first; publishing the line then
	// creates an endpoint that was missing.
	err = s.realtimeProjector.RevokeEndpoint(r.Context(), line.Username, password)
	if err == nil {
		err = s.projectLine(r.Context(), tenant, line)
	}
	if err != nil {
		s.log.Warn("publish line SIP account failed", zap.String("line_id", line.ID), zap.Error(err))
		s.markLineError(r.Context(), tenant.ID, line.ID)
		http.Error(w, "Asterisk could not be updated, so there is no new password; try again", http.StatusBadGateway)
		return
	}
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, sipAccountResponse{Server: server, Username: line.Username, Password: password, Transport: sipTransportProtocol(s.cfg.AsteriskRealtime.SIPTransport)})
}

// provisionLine publishes a line again, after a failure or once tenant contexts
// are on.
func (s *Server) provisionLine(w http.ResponseWriter, r *http.Request) {
	line, ok := s.lineRequest(w, r, false)
	if !ok {
		return
	}
	defer s.asteriskMu.Unlock()
	if err := s.projectLine(r.Context(), requestTenant(r).Tenant, line); err != nil {
		s.log.Warn("line Realtime provisioning failed", zap.String("line_id", line.ID), zap.Error(err))
		s.markLineError(r.Context(), requestTenant(r).Tenant.ID, line.ID)
		http.Error(w, "unable to provision the line in Asterisk", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type sipTrunkInput struct {
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	SIPDomain     string `json:"sipDomain"`
	OutboundProxy string `json:"outboundProxy"`
	AuthType      string `json:"authType"`
	AuthUsername  string `json:"authUsername"`
	Password      string `json:"password"`
	// InboundNumber is where a PSTN gateway line's incoming calls ring.
	InboundNumber string `json:"inboundNumber"`
	// GatewayID and Port place a line. Without them it takes the first free port.
	GatewayID string `json:"gatewayId"`
	Port      *int   `json:"port"`
}

// isLine reports whether the request asks for a PSTN gateway line.
func (in sipTrunkInput) isLine() bool {
	return strings.EqualFold(strings.TrimSpace(in.Provider), lineProvider)
}

func (s *Server) listSIPTrunks(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "SIP trunk service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	items, err := s.extensions.ListSIPTrunks(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.log.Warn("list SIP trunks failed", zap.Error(err))
		http.Error(w, "unable to load SIP trunks", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(items)
}

// lineStatus says whether each of the tenant's lines is registered, by line ID.
// Only their usernames are given to the monitor, which is what keeps one
// tenant's registrations and refused attempts from another. It can take a few
// seconds, so it holds no lock.
func (s *Server) lineStatus(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "SIP trunk service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	lines, err := s.extensions.Lines(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.log.Warn("load lines failed", zap.Error(err))
		http.Error(w, "unable to load the lines", http.StatusInternalServerError)
		return
	}
	usernames := make([]string, len(lines))
	for i, line := range lines {
		usernames[i] = line.Username
	}
	statuses := s.lineMonitor.Status(r.Context(), usernames)
	out := make(map[string]linestatus.Status, len(lines))
	for _, line := range lines {
		out[line.ID] = statuses[line.Username]
	}
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) createSIPTrunk(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "SIP trunk service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, true) {
		return
	}
	var input sipTrunkInput
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid SIP trunk request", http.StatusBadRequest)
		return
	}
	if input.isLine() {
		s.createLine(w, r, input)
		return
	}
	trunk, err := s.prepareSIPTrunk(input, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var secretCiphertext []byte
	if input.AuthType == "credentials" {
		if s.secretBox == nil {
			http.Error(w, "secret encryption key is not configured", http.StatusServiceUnavailable)
			return
		}
		secretCiphertext, err = s.secretBox.Seal([]byte(input.Password))
		input.Password = ""
		if err != nil {
			s.log.Error("encrypt SIP trunk credential failed", zap.Error(err))
			http.Error(w, "unable to secure SIP trunk credentials", http.StatusInternalServerError)
			return
		}
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	created, err := s.extensions.CreateSIPTrunk(r.Context(), requestTenant(r).Tenant.ID, trunk, secretCiphertext)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			http.Error(w, "a SIP trunk with that name already exists", http.StatusConflict)
			return
		}
		s.log.Warn("create SIP trunk failed", zap.Error(err))
		http.Error(w, "unable to create SIP trunk", http.StatusInternalServerError)
		return
	}
	tenant := requestTenant(r).Tenant
	s.tryPublishCarriers(r.Context(), tenant)
	if carriers, err := s.extensions.Carriers(r.Context(), tenant.ID); err == nil {
		for _, carrier := range carriers {
			if carrier.ID == created.ID {
				created.ProvisioningState = carrier.State
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(created)
}

func (s *Server) updateSIPTrunk(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "SIP trunk service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, true) {
		return
	}
	trunkID := chiURLParam(r, "trunkID")
	if !uuidPattern.MatchString(trunkID) {
		http.Error(w, "invalid SIP trunk id", http.StatusBadRequest)
		return
	}
	var input sipTrunkInput
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid SIP trunk request", http.StatusBadRequest)
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	line, isLine, found := s.findTrunk(w, r, trunkID)
	if !found {
		return
	}
	// A line has generated credentials and a destination; other trunks have
	// neither, so one cannot turn into the other.
	if provider := strings.TrimSpace(input.Provider); (isLine && provider != "" && !input.isLine()) || (!isLine && input.isLine()) {
		http.Error(w, "a trunk cannot be changed to or from a PSTN gateway line; delete it and add the other", http.StatusConflict)
		return
	}
	if isLine {
		s.updateLine(w, r, line, input)
		return
	}
	trunk, err := s.prepareSIPTrunk(input, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	trunk.ID = trunkID
	var secretCiphertext []byte
	replaceSecret := input.AuthType == "credentials" && input.Password != ""
	if input.AuthType == "credentials" && input.Password == "" && input.AuthUsername == "" {
		http.Error(w, "authentication username is required", http.StatusBadRequest)
		return
	}
	if replaceSecret {
		if s.secretBox == nil {
			http.Error(w, "secret encryption key is not configured", http.StatusServiceUnavailable)
			return
		}
		secretCiphertext, err = s.secretBox.Seal([]byte(input.Password))
		input.Password = ""
		if err != nil {
			s.log.Error("encrypt SIP trunk credential failed", zap.Error(err))
			http.Error(w, "unable to secure SIP trunk credentials", http.StatusInternalServerError)
			return
		}
	}
	updated, err := s.extensions.UpdateSIPTrunk(r.Context(), requestTenant(r).Tenant.ID, trunk, secretCiphertext, replaceSecret)
	if err != nil {
		s.log.Warn("update SIP trunk failed", zap.Error(err))
		http.Error(w, "unable to update SIP trunk", http.StatusInternalServerError)
		return
	}
	if !updated {
		http.NotFound(w, r)
		return
	}
	s.tryPublishCarriers(r.Context(), requestTenant(r).Tenant)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteSIPTrunk(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "SIP trunk service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	trunkID := chiURLParam(r, "trunkID")
	if !uuidPattern.MatchString(trunkID) {
		http.Error(w, "invalid SIP trunk id", http.StatusBadRequest)
		return
	}
	tenant := requestTenant(r).Tenant
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	line, isLine, found := s.findTrunk(w, r, trunkID)
	if !found {
		return
	}
	// A published line leaves Asterisk first, whether or not tenant contexts are
	// still on. The row stays until it has, so that deleting can be repeated.
	if isLine && line.State != "pending" {
		if err := s.removeLine(r.Context(), tenant, line); err != nil {
			s.log.Warn("remove line from Asterisk failed", zap.String("line_id", line.ID), zap.Error(err))
			s.markLineError(r.Context(), tenant.ID, line.ID)
			http.Error(w, "Asterisk could not be updated, so the line was not deleted; try again", http.StatusBadGateway)
			return
		}
	}
	if !isLine && !s.removeCarrier(w, r, trunkID) {
		return
	}
	deleted, err := s.extensions.DeleteSIPTrunk(r.Context(), tenant.ID, trunkID)
	if err != nil {
		s.log.Warn("delete SIP trunk failed", zap.Error(err))
		http.Error(w, "unable to delete SIP trunk", http.StatusInternalServerError)
		return
	}
	if !deleted {
		http.NotFound(w, r)
		return
	}
	if isLine {
		// The tenant's inbound context goes with its last line.
		s.trySyncContexts(r.Context(), "delete line")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) prepareSIPTrunk(input sipTrunkInput, requirePassword bool) (extensions.SIPTrunk, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.Provider = strings.ToLower(strings.TrimSpace(input.Provider))
	input.SIPDomain = strings.TrimSpace(input.SIPDomain)
	input.OutboundProxy = strings.TrimSpace(input.OutboundProxy)
	input.AuthType = strings.ToLower(strings.TrimSpace(input.AuthType))
	input.AuthUsername = strings.TrimSpace(input.AuthUsername)
	if input.InboundNumber != "" {
		return extensions.SIPTrunk{}, errors.New("only a PSTN gateway line has an inbound number")
	}
	if input.Name == "" || len(input.Name) > 100 {
		return extensions.SIPTrunk{}, errors.New("trunk name must be 1–100 characters")
	}
	if input.Provider == "" {
		input.Provider = "generic"
	}
	if input.Provider != "generic" && input.Provider != "twilio" {
		return extensions.SIPTrunk{}, errors.New("provider must be generic or twilio")
	}
	if !sipDomainPattern.MatchString(input.SIPDomain) || strings.Contains(input.SIPDomain, "..") {
		return extensions.SIPTrunk{}, errors.New("enter a SIP domain without a scheme, port, or path")
	}
	if input.AuthType == "" {
		input.AuthType = "ip_acl"
	}
	if input.AuthType != "ip_acl" && input.AuthType != "credentials" {
		return extensions.SIPTrunk{}, errors.New("authentication must be IP allowlist or username/password")
	}
	if input.AuthType == "ip_acl" {
		input.AuthUsername, input.Password = "", ""
	}
	if input.AuthType == "credentials" {
		if input.AuthUsername == "" || len(input.AuthUsername) > 128 {
			return extensions.SIPTrunk{}, errors.New("authentication username is required and must be at most 128 characters")
		}
		if requirePassword && len(input.Password) < 12 {
			return extensions.SIPTrunk{}, errors.New("authentication password must be at least 12 characters")
		}
		if input.Password != "" && len(input.Password) < 12 {
			return extensions.SIPTrunk{}, errors.New("authentication password must be at least 12 characters")
		}
	}
	return extensions.SIPTrunk{Name: input.Name, Provider: input.Provider, SIPDomain: input.SIPDomain, OutboundProxy: input.OutboundProxy, AuthType: input.AuthType, AuthUsername: input.AuthUsername, Enabled: true, ProvisioningState: "pending"}, nil
}

// linePhoneContext is where a tenant's line destinations are routed and its
// outside calls dialled. It is known with tenant contexts off too, because what
// was published then still has to be updated.
func (s *Server) linePhoneContext(tenant extensions.Tenant) string {
	if name := s.phoneContext(tenant); name != "" {
		return name
	}
	return tenantContextPrefix(tenant.Number) + "internal"
}

// syncTrunks brings the dialplan of a tenant's published lines in line with its
// routes, extensions and outside-call switches. The caller holds asteriskMu. A
// failure marks those lines as in error; success restores those it can.
func (s *Server) syncTrunks(ctx context.Context, tenant extensions.Tenant) error {
	return s.syncTrunksWithout(ctx, tenant, "")
}

// syncTrunksWithout does the same as though the line removedID were gone.
func (s *Server) syncTrunksWithout(ctx context.Context, tenant extensions.Tenant, removedID string) error {
	// Flows ring the same extensions, so they change with them.
	flowErr := s.writeFlows(ctx, tenant)
	written, err := s.writeTrunks(ctx, tenant, removedID)
	if err != nil {
		return errors.Join(flowErr, err)
	}
	// The rows are written, so a line that cannot be restored is no failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revocationTimeout)
	defer cancel()
	if err := s.restoreLines(ctx, tenant, written); err != nil {
		s.log.Warn("restore lines failed", zap.Error(err))
	}
	return flowErr
}

// writeTrunks writes the dialplan of the published lines, without the line
// removedID, and returns the lines it wrote.
func (s *Server) writeTrunks(ctx context.Context, tenant extensions.Tenant, removedID string) ([]extensions.Line, error) {
	if s.extensions == nil {
		return nil, nil
	}
	// A client that goes away must not leave a removed permission in Asterisk.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revocationTimeout)
	defer cancel()
	lines, err := s.extensions.Lines(ctx, tenant.ID)
	if err != nil {
		return nil, fmt.Errorf("list lines: %w", err)
	}
	var published, kept []extensions.Line
	for _, line := range lines {
		// A pending line was never written to Asterisk.
		if line.State == "pending" {
			continue
		}
		published = append(published, line)
		if line.ID != removedID {
			kept = append(kept, line)
		}
	}
	if len(published) == 0 {
		return nil, nil
	}
	if err = s.publishLines(ctx, tenant, kept); err != nil {
		for _, line := range published {
			s.markLineError(ctx, tenant.ID, line.ID)
		}
		return nil, fmt.Errorf("update the lines in Asterisk: %w", err)
	}
	return kept, nil
}

func (s *Server) publishLines(ctx context.Context, tenant extensions.Tenant, lines []extensions.Line) error {
	if s.realtimeProjector == nil {
		return errors.New("Asterisk Realtime database is not configured")
	}
	users := make([]string, len(lines))
	for i, line := range lines {
		users[i] = line.Username
	}
	callers, err := s.extensions.OutsideCallers(ctx, tenant.ID)
	if err != nil {
		return err
	}
	outbound, err := dialplan.OutboundApps(users, callers)
	if err != nil {
		return err
	}
	// Outside calls go first, so that a removed permission does not wait for the
	// inbound rows. Everything is attempted even when something fails.
	var failed []error
	phone := s.linePhoneContext(tenant)
	if dialplan.GeneratedTarget(phone, dialplan.OutboundExtension) == nil {
		failed = append(failed, s.realtimeProjector.ReplaceGenerated(ctx, phone, dialplan.OutboundExtension, outbound))
	} else if outbound != nil {
		failed = append(failed, fmt.Errorf("outside calls need a phone context starting echopbx-, not %q", phone))
	}
	for _, line := range lines {
		apps, err := s.inboundApps(ctx, tenant, line)
		if err == nil {
			err = s.realtimeProjector.ReplaceGenerated(ctx, dialplan.InboundContext(tenant.Number), line.Username, apps)
		}
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

// inboundApps copies the destination number's route for a line. Without a usable
// route the line hangs up.
func (s *Server) inboundApps(ctx context.Context, tenant extensions.Tenant, line extensions.Line) ([]dialplan.Application, error) {
	flow, found, err := s.extensions.FlowByNumber(ctx, tenant.ID, line.InboundNumber)
	if err != nil {
		return nil, err
	}
	if found {
		return dialplan.FlowInboundApps(line.Username, tenant.Number, flow.Key)
	}
	route, err := s.extensions.GetDialplanRoute(ctx, tenant.ID, s.linePhoneContext(tenant), line.InboundNumber)
	if errors.Is(err, sql.ErrNoRows) {
		return dialplan.InboundApps(line.Username, nil)
	}
	if err != nil {
		return nil, err
	}
	apps, err := s.lineDestination(ctx, tenant, line.Username, route)
	if errors.Is(err, dialplan.ErrInvalid) || errors.Is(err, dialplan.ErrLineGoto) {
		s.log.Warn("a line's destination cannot be rung", zap.String("line_id", line.ID), zap.Error(err))
		return dialplan.InboundApps(line.Username, nil)
	}
	return apps, err
}

// lineDestination builds a line's inbound rows from a route, ringing only
// extensions of the line's own tenant.
func (s *Server) lineDestination(ctx context.Context, tenant extensions.Tenant, user string, route dialplan.Route) ([]dialplan.Application, error) {
	apps, err := dialplan.Compile(route)
	if err != nil {
		return nil, err
	}
	apps, err = dialplan.Expand(apps, func(endpointID string) (bool, bool, error) {
		own, err := s.extensions.DialplanEndpointExists(ctx, tenant.ID, endpointID)
		if err != nil {
			return false, false, err
		}
		if !own {
			return false, false, fmt.Errorf("%w: the route rings an extension this tenant does not have", dialplan.ErrInvalid)
		}
		return s.extensions.EndpointDevices(ctx, tenant.ID, endpointID)
	})
	if err != nil {
		return nil, err
	}
	return dialplan.InboundApps(user, apps)
}

// lineRinging returns a line of the tenant whose destination is this route.
func (s *Server) lineRinging(ctx context.Context, tenant extensions.Tenant, contextName, extension string) (extensions.Line, bool, error) {
	if contextName != s.linePhoneContext(tenant) {
		return extensions.Line{}, false, nil
	}
	lines, err := s.extensions.Lines(ctx, tenant.ID)
	if err != nil {
		return extensions.Line{}, false, err
	}
	for _, line := range lines {
		if line.InboundNumber == extension {
			return line, true, nil
		}
	}
	return extensions.Line{}, false, nil
}

// markLineError records a failure even when the client has gone.
func (s *Server) markLineError(ctx context.Context, tenantID, lineID string) {
	if err := s.extensions.SetTrunkState(context.WithoutCancel(ctx), tenantID, lineID, "error"); err != nil {
		s.log.Warn("record line error failed", zap.String("line_id", lineID), zap.Error(err))
	}
}
