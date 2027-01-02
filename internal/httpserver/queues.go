package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
	"github.com/lib/pq"
	"go.uber.org/zap"
)

// queueEngineTimeout bounds a request's wait for the queue engine.
const queueEngineTimeout = 5 * time.Second

var musicPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

// queueEngine is the part of the running queues the API needs.
type queueEngine interface {
	Reload(context.Context)
	SetMember(ctx context.Context, queueID, extensionID string, joined, paused bool) error
	Reachable(extensionID string) bool
}

// SetQueueEngine sets the running queues. Without one, membership changes are
// only stored and no phone counts as reachable.
func (s *Server) SetQueueEngine(e interface {
	Reload(context.Context)
	SetMember(context.Context, string, string, bool, bool) error
	Reachable(extensionID string) bool
}) {
	s.queueEngine = e
}

type queueSettings struct {
	Name           string         `json:"name"`
	Number         string         `json:"number"`
	Strategy       queue.Strategy `json:"strategy"`
	RingSeconds    int            `json:"ringSeconds"`
	RetrySeconds   int            `json:"retrySeconds"`
	WrapupSeconds  int            `json:"wrapupSeconds"`
	MaxCallers     int            `json:"maxCallers"`
	AutopauseAfter int            `json:"autopauseAfter"`
	Music          string         `json:"music"`
}

func settingsOf(c queue.Config) queueSettings {
	return queueSettings{Name: c.Name, Number: c.Number, Strategy: c.Strategy, RingSeconds: c.RingSeconds, RetrySeconds: c.RetrySeconds,
		WrapupSeconds: c.WrapupSeconds, MaxCallers: c.MaxCallers, AutopauseAfter: c.AutopauseAfter, Music: c.Music}
}

// apply puts the settings in c, keeping what identifies the queue.
func (q queueSettings) apply(c queue.Config) queue.Config {
	c.Name, c.Number, c.Strategy, c.Music = strings.TrimSpace(q.Name), strings.TrimSpace(q.Number), q.Strategy, q.Music
	c.RingSeconds, c.RetrySeconds, c.WrapupSeconds = q.RingSeconds, q.RetrySeconds, q.WrapupSeconds
	c.MaxCallers, c.AutopauseAfter = q.MaxCallers, q.AutopauseAfter
	return c
}

type queueMemberView struct {
	ExtensionID string `json:"extensionId"`
	Extension   string `json:"extension"`
	// Name is only given to those who may manage queues.
	Name      string `json:"name,omitempty"`
	Joined    bool   `json:"joined"`
	Paused    bool   `json:"paused"`
	Reachable bool   `json:"reachable"`
}

// queueCandidate is an extension that may be allowed in a queue.
type queueCandidate struct {
	ExtensionID string `json:"extensionId"`
	Extension   string `json:"extension"`
	Name        string `json:"name"`
}

type queueView struct {
	ID string `json:"id"`
	queueSettings
	AllowedExtensionIDs []string          `json:"allowedExtensionIds"`
	Members             []queueMemberView `json:"members"`
	// Live reports that saved queues are in Asterisk.
	Live    bool   `json:"live"`
	Problem string `json:"problem,omitempty"`
}

type myQueueView struct {
	QueueID     string `json:"queueId"`
	Name        string `json:"name"`
	ExtensionID string `json:"extensionId"`
	Extension   string `json:"extension"`
	Joined      bool   `json:"joined"`
	Paused      bool   `json:"paused"`
	Reachable   bool   `json:"reachable"`
}

func (s *Server) queueStore(w http.ResponseWriter) bool {
	if s.extensions == nil {
		http.Error(w, "queue service unavailable", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (s *Server) reachable(extensionID string) bool {
	return s.queueEngine != nil && s.queueEngine.Reachable(extensionID)
}

// reloadQueues has the engine read queues and members again. It is not called
// with asteriskMu held: the engine may be waiting for it.
func (s *Server) reloadQueues(ctx context.Context) {
	if s.queueEngine == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), queueEngineTimeout)
	defer cancel()
	s.queueEngine.Reload(ctx)
}

// queueOfTenant finds a queue only among the tenant's own. Members are read and
// changed only for a queue found this way.
func (s *Server) queueOfTenant(ctx context.Context, tenantID, id string) (queue.Config, error) {
	queues, err := s.extensions.ListQueues(ctx, tenantID)
	if err != nil {
		return queue.Config{}, err
	}
	for _, q := range queues {
		if strings.EqualFold(q.ID, id) {
			return q, nil
		}
	}
	return queue.Config{}, sql.ErrNoRows
}

func (s *Server) queueByNumber(ctx context.Context, tenantID, number string) (bool, error) {
	queues, err := s.extensions.ListQueues(ctx, tenantID)
	return slices.ContainsFunc(queues, func(q queue.Config) bool { return q.Number == number }), err
}

func (s *Server) queueViewOf(ctx context.Context, q queue.Config, named bool) (queueView, error) {
	members, err := s.extensions.QueueMembers(ctx, q.ID)
	if err != nil {
		return queueView{}, err
	}
	view := queueView{ID: q.ID, queueSettings: settingsOf(q), AllowedExtensionIDs: []string{}, Members: []queueMemberView{}, Live: s.declaresContexts()}
	for _, m := range members {
		view.AllowedExtensionIDs = append(view.AllowedExtensionIDs, m.ExtensionID)
		member := queueMemberView{ExtensionID: m.ExtensionID, Extension: m.Number, Joined: m.Joined, Paused: m.Paused, Reachable: s.reachable(m.ExtensionID)}
		if named {
			member.Name = m.Name
		}
		view.Members = append(view.Members, member)
	}
	return view, nil
}

func (s *Server) listQueues(w http.ResponseWriter, r *http.Request) {
	// The flow editor chooses among them.
	if !s.requireAnyPermission(w, r, "queues.manage", "dialplans.manage") || !s.queueStore(w) {
		return
	}
	queues, err := s.extensions.ListQueues(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	named := s.permissionGranted(r.Context(), requestTenant(r), "queues.manage")
	out := make([]queueView, len(queues))
	for i, q := range queues {
		if out[i], err = s.queueViewOf(r.Context(), q, named); err != nil {
			s.writeQueueError(w, err)
			return
		}
	}
	writeJSON(w, out)
}

// listQueueCandidates is the member picker: a role that manages queues need not
// be able to list extensions.
func (s *Server) listQueueCandidates(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "queues.manage") || !s.queueStore(w) {
		return
	}
	// Only enabled ones: no other can be allowed.
	list, err := s.extensions.ListEnabled(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	out := make([]queueCandidate, len(list))
	for i, e := range list {
		out[i] = queueCandidate{ExtensionID: e.ID, Extension: e.Number, Name: e.Name}
	}
	writeJSON(w, out)
}

func (s *Server) saveQueue(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "queues.manage") || !s.requireConfigOrigin(w, r, false) || !s.queueStore(w) {
		return
	}
	tenant := requestTenant(r).Tenant
	id := chiURLParam(r, "queueID")
	current := queue.DefaultConfig()
	if id != "" {
		var err error
		if current, err = s.queueOfTenant(r.Context(), tenant.ID, id); err != nil {
			s.writeQueueError(w, err)
			return
		}
	}
	// What the request leaves out stays as it is.
	input := struct {
		queueSettings
		AllowedExtensionIDs *[]string `json:"allowedExtensionIds"`
	}{queueSettings: settingsOf(current)}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid queue", http.StatusBadRequest)
		return
	}
	next := input.apply(current)
	if err := next.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !musicPattern.MatchString(next.Music) {
		http.Error(w, "music is a class name of letters, digits, - or _", http.StatusBadRequest)
		return
	}
	saved, problem, ok := s.storeQueue(w, r, tenant, next, input.AllowedExtensionIDs)
	if !ok {
		return
	}
	s.reloadQueues(r.Context())
	view, err := s.queueViewOf(r.Context(), saved, true)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	if problem != "" {
		view.Live, view.Problem = false, problem
	}
	status := http.StatusOK
	if id == "" {
		status = http.StatusCreated
	}
	writeJSONStatus(w, status, view)
}

// storeQueue saves a valid queue and publishes it. allowed is nil to keep the
// members. It answers the request itself when it reports false.
func (s *Server) storeQueue(w http.ResponseWriter, r *http.Request, tenant extensions.Tenant, q queue.Config, allowed *[]string) (queue.Config, string, bool) {
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	if err := s.checkMusicClass(r.Context(), tenant.ID, q.Music); err != nil {
		s.writeQueueError(w, err)
		return queue.Config{}, "", false
	}
	// Checked first, so that a refused member leaves nothing half saved.
	if allowed != nil {
		for _, extensionID := range *allowed {
			err := sql.ErrNoRows
			if uuidPattern.MatchString(extensionID) {
				_, _, err = s.extensions.ExtensionIdentity(r.Context(), tenant.ID, extensionID)
			}
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, "that extension does not exist", http.StatusBadRequest)
				return queue.Config{}, "", false
			}
			if err != nil {
				s.writeQueueError(w, err)
				return queue.Config{}, "", false
			}
		}
	}
	_, isFlow, err := s.extensions.FlowByNumber(r.Context(), tenant.ID, q.Number)
	taken := "a call flow’s number"
	if err == nil && !isFlow {
		taken, err = s.numberTaken(r.Context(), tenant, q.Number, q.ID)
	}
	if err != nil {
		s.writeQueueError(w, err)
		return queue.Config{}, "", false
	}
	if taken != "" {
		http.Error(w, q.Number+" is "+taken+"; give the queue a number of its own", http.StatusConflict)
		return queue.Config{}, "", false
	}
	saved, err := s.extensions.SaveQueue(r.Context(), tenant.ID, q)
	if err == nil && allowed != nil {
		err = s.extensions.SetAllowed(r.Context(), tenant.ID, saved.ID, *allowed)
	}
	if err != nil {
		s.writeQueueError(w, err)
		return queue.Config{}, "", false
	}
	if s.declaresContexts() {
		if err := errors.Join(s.syncContexts(r.Context()), s.syncTrunks(r.Context(), tenant)); err != nil {
			s.log.Warn("publish queue failed", zap.String("queue_id", saved.ID), zap.Error(err))
			return saved, "Saved, but Asterisk could not be updated. Save again to retry.", true
		}
	}
	return saved, "", true
}

func (s *Server) deleteQueue(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "queues.manage") || !s.requireConfigOrigin(w, r, false) || !s.queueStore(w) {
		return
	}
	published, ok := s.removeQueue(w, r, requestTenant(r).Tenant, chiURLParam(r, "queueID"))
	if !ok {
		return
	}
	s.reloadQueues(r.Context())
	if published != nil {
		s.log.Warn("remove queue failed", zap.Error(published))
		http.Error(w, "the queue was deleted but Asterisk could not be updated; it is retried when the gateway restarts", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// removeQueue deletes a queue no flow uses and unpublishes it, returning what
// went wrong with the latter.
func (s *Server) removeQueue(w http.ResponseWriter, r *http.Request, tenant extensions.Tenant, id string) (error, bool) {
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	q, err := s.queueOfTenant(r.Context(), tenant.ID, id)
	if err != nil {
		s.writeQueueError(w, err)
		return nil, false
	}
	flows, err := s.extensions.ListFlows(r.Context(), tenant.ID)
	if err != nil {
		s.writeQueueError(w, err)
		return nil, false
	}
	for _, flow := range flows {
		if slices.ContainsFunc(flow.Graph.Nodes, func(n dialplan.FlowNode) bool { return n.Type == "queue" && strings.EqualFold(n.Queue, q.ID) }) {
			http.Error(w, "the call flow "+flow.Name+" sends callers to this queue; change it first", http.StatusConflict)
			return nil, false
		}
	}
	if err := s.extensions.DeleteQueue(r.Context(), tenant.ID, q.ID); err != nil {
		s.writeQueueError(w, err)
		return nil, false
	}
	return s.syncTrunks(r.Context(), tenant), true
}

type memberState struct {
	Joined *bool `json:"joined"`
	Paused *bool `json:"paused"`
}

// setQueueMember is an administrator changing any allowed extension.
func (s *Server) setQueueMember(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, "queues.manage") || !s.requireConfigOrigin(w, r, false) || !s.queueStore(w) {
		return
	}
	q, member, err := s.queueMemberOf(r.Context(), requestTenant(r).Tenant.ID, chiURLParam(r, "queueID"), chiURLParam(r, "extensionID"))
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	s.changeMember(w, r, q.ID, member)
}

// queueMemberOf finds an allowed extension of one of the tenant's queues.
// A queue that is not there gives sql.ErrNoRows, and an extension that is not
// allowed in it queue.ErrNotMember.
func (s *Server) queueMemberOf(ctx context.Context, tenantID, queueID, extensionID string) (queue.Config, queue.Member, error) {
	q, err := s.queueOfTenant(ctx, tenantID, queueID)
	if err != nil {
		return q, queue.Member{}, err
	}
	members, err := s.extensions.QueueMembers(ctx, q.ID)
	if err != nil {
		return q, queue.Member{}, err
	}
	for _, m := range members {
		if strings.EqualFold(m.ExtensionID, extensionID) {
			return q, m, nil
		}
	}
	return q, queue.Member{}, queue.ErrNotMember
}

// changeMember joins, leaves or pauses a member of a queue already checked to
// be the tenant's.
func (s *Server) changeMember(w http.ResponseWriter, r *http.Request, queueID string, m queue.Member) {
	var input memberState
	if err := decodeJSON(w, r, &input); err != nil || input.Joined == nil || input.Paused == nil {
		http.Error(w, "say whether the extension is joined and paused", http.StatusBadRequest)
		return
	}
	joined, paused := *input.Joined, *input.Paused
	ctx, cancel := context.WithTimeout(r.Context(), queueEngineTimeout)
	defer cancel()
	var err error
	if s.queueEngine != nil {
		err = s.queueEngine.SetMember(ctx, queueID, m.ExtensionID, joined, paused)
	} else {
		// As the engine does: coming back forgets the missed calls.
		missed := m.Missed
		if (m.Paused && !paused) || (!m.Joined && joined) {
			missed = 0
		}
		err = s.extensions.SetMemberState(ctx, queueID, m.ExtensionID, joined, paused, missed)
	}
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ownExtensions are the ids of the enabled extensions assigned to the caller.
func (s *Server) ownExtensions(w http.ResponseWriter, r *http.Request) (map[string]bool, bool) {
	userID, ok := s.sessionUserID(w, r)
	if !ok {
		return nil, false
	}
	assigned, err := s.extensions.ListForUser(r.Context(), requestTenant(r).Tenant.ID, userID)
	if err != nil {
		s.writeQueueError(w, err)
		return nil, false
	}
	out := map[string]bool{}
	for _, e := range assigned {
		out[strings.ToLower(e.ID)] = true
	}
	return out, true
}

func (s *Server) listMyQueues(w http.ResponseWriter, r *http.Request) {
	if !s.queueStore(w) {
		return
	}
	own, ok := s.ownExtensions(w, r)
	if !ok {
		return
	}
	queues, err := s.extensions.ListQueues(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	out := []myQueueView{}
	for _, q := range queues {
		members, err := s.extensions.QueueMembers(r.Context(), q.ID)
		if err != nil {
			s.writeQueueError(w, err)
			return
		}
		for _, m := range members {
			if own[strings.ToLower(m.ExtensionID)] {
				out = append(out, myQueueView{QueueID: q.ID, Name: q.Name, ExtensionID: m.ExtensionID, Extension: m.Number, Joined: m.Joined, Paused: m.Paused, Reachable: s.reachable(m.ExtensionID)})
			}
		}
	}
	writeJSON(w, out)
}

// setMyQueue needs no permission beyond the assignment of the extension.
func (s *Server) setMyQueue(w http.ResponseWriter, r *http.Request) {
	if !s.requireConfigOrigin(w, r, false) || !s.queueStore(w) {
		return
	}
	own, ok := s.ownExtensions(w, r)
	if !ok {
		return
	}
	extensionID := chiURLParam(r, "extensionID")
	q, member, err := s.queueMemberOf(r.Context(), requestTenant(r).Tenant.ID, chiURLParam(r, "queueID"), extensionID)
	if err != nil && !errors.Is(err, queue.ErrNotMember) {
		s.writeQueueError(w, err)
		return
	}
	if err != nil || !own[strings.ToLower(extensionID)] {
		http.Error(w, "you cannot join this queue with that extension", http.StatusForbidden)
		return
	}
	s.changeMember(w, r, q.ID, member)
}

func (s *Server) writeQueueError(w http.ResponseWriter, err error) {
	var pqErr *pq.Error
	switch {
	case errors.Is(err, dialplan.ErrInvalid):
		http.Error(w, strings.TrimPrefix(err.Error(), dialplan.ErrInvalid.Error()+": "), http.StatusBadRequest)
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, queue.ErrNotMember):
		http.Error(w, "queue or member not found", http.StatusNotFound)
	case errors.As(err, &pqErr) && pqErr.Constraint == "queues_tenant_number_unique":
		http.Error(w, "that number already belongs to another queue", http.StatusConflict)
	case errors.As(err, &pqErr) && pqErr.Constraint == "queues_tenant_name_unique":
		http.Error(w, "a queue with that name already exists", http.StatusConflict)
	case errors.Is(err, queue.ErrStopped), errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "the queues are not answering; try again", http.StatusServiceUnavailable)
	default:
		s.log.Warn("queue request failed", zap.Error(err))
		http.Error(w, "unable to handle the queue", http.StatusInternalServerError)
	}
}
