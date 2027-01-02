package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
	"github.com/lib/pq"
	"go.uber.org/zap"
)

var flowNumber = regexp.MustCompile(`^[0-9]{2,12}$`)

const flowNumberTaken = "that number already belongs to an extension, a route, a queue or another flow"

type flowView struct {
	extensions.CallFlow
	// Live reports that saved flows are in Asterisk.
	Live    bool   `json:"live"`
	Problem string `json:"problem,omitempty"`
}

func (s *Server) listFlows(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "call flow service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	flows, err := s.extensions.ListFlows(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeFlowError(w, err)
		return
	}
	out := make([]flowView, len(flows))
	for i, flow := range flows {
		out[i] = flowView{CallFlow: flow, Live: s.declaresContexts()}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) saveFlow(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "call flow service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	id := chiURLParam(r, "flowID")
	if id != "" && !uuidPattern.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	var flow extensions.CallFlow
	var input struct {
		Name   string             `json:"name"`
		Number string             `json:"number"`
		Graph  dialplan.FlowGraph `json:"graph"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid call flow", http.StatusBadRequest)
		return
	}
	flow = extensions.CallFlow{ID: id, Name: strings.TrimSpace(input.Name), Number: strings.TrimSpace(input.Number), Graph: input.Graph}
	if flow.Name == "" || len(flow.Name) > 80 || !flowNumber.MatchString(flow.Number) {
		http.Error(w, "a flow needs a name and a number of 2–12 digits", http.StatusBadRequest)
		return
	}
	if err := dialplan.ValidateFlow(flow.Graph); err != nil {
		s.writeFlowError(w, err)
		return
	}
	tenant := requestTenant(r).Tenant
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()

	var previous extensions.CallFlow
	if id != "" {
		var err error
		if previous, err = s.extensions.GetFlow(r.Context(), tenant.ID, id); err != nil {
			s.writeFlowError(w, err)
			return
		}
	}
	for _, node := range flow.Graph.Nodes {
		for _, number := range node.Extensions {
			endpoint, _, _, err := s.extensions.ExtensionDevices(r.Context(), tenant.ID, number)
			if err != nil {
				s.writeFlowError(w, err)
				return
			}
			if endpoint == "" {
				http.Error(w, "extension "+number+" does not exist", http.StatusBadRequest)
				return
			}
		}
	}
	carriers, err := s.carrierSet(r.Context(), tenant.ID)
	if err != nil {
		s.writeFlowError(w, err)
		return
	}
	for _, node := range flow.Graph.Nodes {
		if node.Type == "call" && !carriers[node.Line] {
			http.Error(w, "that outside line does not exist", http.StatusBadRequest)
			return
		}
	}
	var named []string
	for _, node := range flow.Graph.Nodes {
		named = append(named, node.Sound, node.InvalidSound)
	}
	if err := s.checkSoundRefs(r.Context(), tenant.ID, named...); err != nil {
		s.writeFlowError(w, err)
		return
	}
	queues, err := s.extensions.ListQueues(r.Context(), tenant.ID)
	if err != nil {
		s.writeFlowError(w, err)
		return
	}
	for i, node := range flow.Graph.Nodes {
		if node.Type != "queue" {
			continue
		}
		flow.Graph.Nodes[i].Queue = strings.ToLower(node.Queue)
		if !slices.ContainsFunc(queues, func(q queue.Config) bool { return strings.EqualFold(q.ID, node.Queue) }) {
			http.Error(w, "that queue does not exist", http.StatusBadRequest)
			return
		}
	}
	// Outside callers must never be able to spend money through a flow.
	if dialplan.DialsOutside(flow.Graph) && (s.refuseRungFlow(w, r, flow.Number) || previous.Number != "" && previous.Number != flow.Number && s.refuseRungFlow(w, r, previous.Number)) {
		return
	}
	taken, err := s.numberTaken(r.Context(), tenant, flow.Number, "")
	if err != nil {
		s.writeFlowError(w, err)
		return
	}
	if taken != "" {
		http.Error(w, flow.Number+" is "+taken+"; give the flow a number of its own", http.StatusConflict)
		return
	}
	saved, err := s.extensions.SaveFlow(r.Context(), tenant.ID, flow)
	if err != nil {
		s.writeFlowError(w, err)
		return
	}
	// Lines that rang the old number follow the flow to its new one.
	if previous.Number != "" && previous.Number != saved.Number {
		if err := s.moveLines(r.Context(), tenant.ID, previous.Number, saved.Number); err != nil {
			s.writeFlowError(w, err)
			return
		}
	}
	view := flowView{CallFlow: saved, Live: s.declaresContexts()}
	if view.Live {
		if err := errors.Join(s.syncContexts(r.Context()), s.syncTrunks(r.Context(), tenant)); err != nil {
			s.log.Warn("publish call flow failed", zap.String("flow_id", saved.ID), zap.Error(err))
			view.Live, view.Problem = false, "Saved, but Asterisk could not be updated. Save again to retry."
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if id == "" {
		w.WriteHeader(http.StatusCreated)
	}
	_ = json.NewEncoder(w).Encode(view)
}

func (s *Server) deleteFlow(w http.ResponseWriter, r *http.Request) {
	if s.extensions == nil {
		http.Error(w, "call flow service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	id := chiURLParam(r, "flowID")
	if !uuidPattern.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	tenant := requestTenant(r).Tenant
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	flow, err := s.extensions.GetFlow(r.Context(), tenant.ID, id)
	if err != nil {
		s.writeFlowError(w, err)
		return
	}
	if s.refuseRungFlow(w, r, flow.Number) {
		return
	}
	if err := s.extensions.DeleteFlow(r.Context(), tenant.ID, id); err != nil {
		s.writeFlowError(w, err)
		return
	}
	if err := s.syncTrunks(r.Context(), tenant); err != nil {
		s.log.Warn("remove call flow failed", zap.Error(err))
		http.Error(w, "the flow was deleted but Asterisk could not be updated; it is retried when the gateway restarts", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// refuseRungFlow answers when an outside line depends on a flow's number.
func (s *Server) refuseRungFlow(w http.ResponseWriter, r *http.Request, number string) bool {
	lines, err := s.extensions.Lines(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeFlowError(w, err)
		return true
	}
	for _, line := range lines {
		if line.InboundNumber == number {
			http.Error(w, "outside line "+line.Name+" rings this flow; point it elsewhere first", http.StatusConflict)
			return true
		}
	}
	return false
}

// moveLines points the lines that ring one number at another.
func (s *Server) moveLines(ctx context.Context, tenantID, from, to string) error {
	lines, err := s.extensions.Lines(ctx, tenantID)
	if err != nil {
		return err
	}
	for _, line := range lines {
		if line.InboundNumber == from {
			if err := s.extensions.UpdateLine(ctx, tenantID, line.ID, line.Name, to, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// numberTaken says what already has a number, or nothing when it is free. Flows
// are checked by their callers, and exceptQueue may keep its own number.
func (s *Server) numberTaken(ctx context.Context, tenant extensions.Tenant, number, exceptQueue string) (string, error) {
	endpoint, _, _, err := s.extensions.ExtensionDevices(ctx, tenant.ID, number)
	if err != nil || endpoint != "" {
		if err != nil {
			return "", err
		}
		return "an extension’s number", nil
	}
	queues, err := s.extensions.ListQueues(ctx, tenant.ID)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(queues, func(q queue.Config) bool { return q.Number == number && q.ID != exceptQueue }) {
		return "a queue’s number", nil
	}
	_, err = s.extensions.GetDialplanRoute(ctx, tenant.ID, s.linePhoneContext(tenant), number)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return "already routed in your dialplan", nil
}

// isFlowJump reports whether an Asterisk row sends a number into a flow.
func isFlowJump(app, data string) bool {
	context, _, _ := strings.Cut(data, ",")
	return app == "Goto" && dialplan.IsFlowContext(context)
}

// phoneCodes are the codes that join, leave and pause a queue from a phone, by
// the start of the extension each leads to.
var phoneCodes = map[string]string{"j": "*0*1*", "l": "*0*2*", "p": "*0*3*"}

// writeFlows brings Asterisk in line with a tenant's flows and queues: the
// blocks and queue extensions in its flow context, and jumps to them from the
// numbers and phone codes in the phone context. The caller holds asteriskMu.
func (s *Server) writeFlows(ctx context.Context, tenant extensions.Tenant) error {
	if !s.declaresContexts() {
		return nil
	}
	// A client that goes away must not leave a flow half written.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revocationTimeout)
	defer cancel()
	flows, err := s.extensions.ListFlows(ctx, tenant.ID)
	if err != nil {
		return err
	}
	queues, err := s.extensions.ListQueues(ctx, tenant.ID)
	if err != nil {
		return err
	}
	refs := dialplan.QueueRefs{App: s.cfg.ARI.App, Keys: map[string]int{}}
	rows := map[string][]dialplan.Application{}
	wanted := map[string]string{}
	var failed []error
	outside := dialplan.Outside{}
	if len(flows) > 0 {
		if outside.Callers, err = s.extensions.OutsideCallers(ctx, tenant.ID); err != nil {
			return err
		}
		if outside.Carriers, err = s.carrierSet(ctx, tenant.ID); err != nil {
			return err
		}
	}
	for _, q := range queues {
		refs.Keys[q.ID] = q.Key
		maps.Copy(rows, dialplan.QueueRows(refs.App, q.Key))
		maps.Copy(rows, dialplan.BackRows(refs.App))
		context, key := dialplan.FlowContext(tenant.Number), strconv.Itoa(q.Key)
		wanted[q.Number] = context + ",q" + key + ",1"
		for prefix, code := range phoneCodes {
			wanted[code+q.Number] = context + "," + prefix + key + ",1"
		}
	}
	for _, flow := range flows {
		compiled, err := dialplan.CompileFlow(tenant.Number, flow.Key, flow.Graph, func(number string) (string, bool, bool, error) {
			return s.extensions.ExtensionDevices(ctx, tenant.ID, number)
		}, outside, refs)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		maps.Copy(rows, compiled)
		wanted[flow.Number] = dialplan.FlowJump(tenant.Number, flow.Key)
	}
	if err := s.realtimeProjector.ReplaceFlows(ctx, dialplan.FlowContext(tenant.Number), rows); err != nil {
		return errors.Join(append(failed, err)...)
	}
	phone := s.linePhoneContext(tenant)
	published, err := s.realtimeProjector.ListDialplan(ctx)
	if err != nil {
		return errors.Join(append(failed, err)...)
	}
	for _, rule := range published {
		if rule.Context == phone && isFlowJump(rule.App, rule.AppData) && wanted[rule.Extension] == "" {
			failed = append(failed, s.realtimeProjector.DeleteDialplan(ctx, phone, rule.Extension))
		}
	}
	for number, jump := range wanted {
		failed = append(failed, s.realtimeProjector.ReplaceDialplan(ctx, phone, number, []asteriskrealtime.DialplanPriority{{Priority: 1, App: "Goto", AppData: jump}}))
	}
	return errors.Join(failed...)
}

func (s *Server) writeFlowError(w http.ResponseWriter, err error) {
	var pqErr *pq.Error
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "call flow not found", http.StatusNotFound)
	case errors.Is(err, dialplan.ErrInvalid):
		http.Error(w, strings.TrimPrefix(err.Error(), dialplan.ErrInvalid.Error()+": "), http.StatusBadRequest)
	case errors.As(err, &pqErr) && pqErr.Constraint == "call_flows_tenant_number_unique":
		http.Error(w, flowNumberTaken, http.StatusConflict)
	case errors.As(err, &pqErr) && pqErr.Code == "23505":
		http.Error(w, "a flow with that name already exists", http.StatusConflict)
	default:
		s.log.Warn("call flow request failed", zap.Error(err))
		http.Error(w, "unable to handle the call flow", http.StatusInternalServerError)
	}
}
