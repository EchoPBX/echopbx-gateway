package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/EchoPBX/echopbx-gateway/internal/asteriskrealtime"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/go-chi/chi/v5"
	"github.com/lib/pq"
	"go.uber.org/zap"
)

type dialplanContextView struct {
	Name   string           `json:"name"`
	Phone  bool             `json:"phone"`
	Routes []dialplan.Route `json:"routes"`
}

type dialplanGraph struct {
	PhoneContext string                `json:"phoneContext"`
	Asterisk     string                `json:"asterisk"`
	Contexts     []dialplanContextView `json:"contexts"`
}

type savedDialplanRoute struct {
	dialplan.Route
	Published bool `json:"published"`
}

func (s *Server) listDialplan(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.extensions == nil {
		http.Error(w, "dialplan storage is unavailable", http.StatusServiceUnavailable)
		return
	}
	graph, err := s.loadDialplanGraph(r.Context(), requestTenant(r).Tenant)
	if err != nil {
		s.writeDialplanError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(graph)
}

func (s *Server) getDialplanRoute(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	contextName, extension, ok := s.dialplanPath(w, r)
	if !ok {
		return
	}
	if s.outsidePatternReserved(requestTenant(r).Tenant, contextName, extension) {
		http.Error(w, outsidePatternMessage, http.StatusConflict)
		return
	}
	if s.extensions == nil {
		http.Error(w, "dialplan storage is unavailable", http.StatusServiceUnavailable)
		return
	}
	tenant := requestTenant(r).Tenant
	if !s.contextAvailable(w, r, tenant, contextName) {
		return
	}
	route, err := s.extensions.GetDialplanRoute(r.Context(), tenant.ID, contextName, extension)
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(route)
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.writeDialplanError(w, err)
		return
	}
	foreign, found, ferr := s.foreignDialplan(r.Context(), tenant, contextName, extension)
	if ferr != nil {
		s.writeDialplanError(w, ferr)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(foreign)
}

func (s *Server) createDialplanContext(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		http.Error(w, "invalid dialplan context", http.StatusBadRequest)
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if !dialplan.ValidContext(body.Name) {
		http.Error(w, "context must start with echopbx- and use lowercase letters, digits, and hyphens", http.StatusBadRequest)
		return
	}
	if s.extensions == nil {
		http.Error(w, "dialplan storage is unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := s.extensions.CreateDialplanContext(r.Context(), requestTenant(r).Tenant.ID, body.Name); err != nil {
		if errors.Is(err, extensions.ErrDialplanContextExists) {
			http.Error(w, "that context already exists", http.StatusConflict)
			return
		}
		s.writeDialplanError(w, err)
		return
	}
	s.asteriskMu.Lock()
	s.trySyncContexts(r.Context(), "create context")
	s.asteriskMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(dialplanContextView{Name: body.Name, Phone: body.Name == s.phoneContext(requestTenant(r).Tenant), Routes: []dialplan.Route{}})
}

func (s *Server) deleteDialplanContext(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	name := chi.URLParam(r, "context")
	if !dialplan.ValidContext(name) {
		http.Error(w, "context must start with echopbx- and use lowercase letters, digits, and hyphens", http.StatusBadRequest)
		return
	}
	if tc := requestTenant(r); tc != nil && name == s.phoneContext(tc.Tenant) {
		http.Error(w, "the phone context stays available for extensions", http.StatusConflict)
		return
	}
	if s.extensions == nil {
		http.Error(w, "dialplan storage is unavailable", http.StatusServiceUnavailable)
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	err := s.extensions.DeleteDialplanContext(r.Context(), requestTenant(r).Tenant.ID, name)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, extensions.ErrDialplanContextInUse) {
		http.Error(w, "remove the routes in this context first", http.StatusConflict)
		return
	}
	if err != nil {
		s.writeDialplanError(w, err)
		return
	}
	s.trySyncContexts(r.Context(), "delete context")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) saveDialplanRoute(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	contextName, extension, ok := s.dialplanPath(w, r)
	if !ok {
		return
	}
	var body struct {
		Name  string          `json:"name"`
		Steps []dialplan.Step `json:"steps"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		http.Error(w, "invalid dialplan route", http.StatusBadRequest)
		return
	}
	if s.outsidePatternReserved(requestTenant(r).Tenant, contextName, extension) {
		http.Error(w, outsidePatternMessage, http.StatusConflict)
		return
	}
	route := dialplan.Route{Context: contextName, Extension: extension, Name: strings.TrimSpace(body.Name), Steps: body.Steps}
	if err := dialplan.Validate(route, nil); err != nil {
		s.writeDialplanError(w, err)
		return
	}
	if s.extensions == nil {
		http.Error(w, "dialplan storage is unavailable", http.StatusServiceUnavailable)
		return
	}
	tenant := requestTenant(r).Tenant
	if !s.contextAvailable(w, r, tenant, contextName) {
		return
	}
	exists, err := s.extensions.DialplanContextExists(r.Context(), tenant.ID, contextName)
	if err != nil {
		s.writeDialplanError(w, err)
		return
	}
	if !exists && !extensions.DialplanContextNameAllowed(tenant.Number, contextName) {
		s.writeDialplanError(w, extensions.ErrDialplanContextName)
		return
	}
	refs := &dialplan.References{
		EndpointExists: func(endpointID string) (bool, error) {
			return s.extensions.DialplanEndpointExists(r.Context(), tenant.ID, endpointID)
		},
		GotoAllowed: func(name string) (bool, error) {
			if name == route.Context {
				return true, nil
			}
			owned, err := s.extensions.DialplanContextExists(r.Context(), tenant.ID, name)
			if err != nil || owned || !ownsUnmanagedContexts(tenant) {
				return owned, err
			}
			// Tenant 1 may also jump into contexts Asterisk defines itself.
			taken, err := s.extensions.DialplanContextTaken(r.Context(), tenant.ID, name)
			return !taken && extensions.DialplanContextNameAllowed(tenant.Number, name), err
		},
		RouteSteps: func(targetContext, targetExtension string) (int, bool, error) {
			if targetContext == route.Context && targetExtension == route.Extension {
				return len(route.Steps), true, nil
			}
			return s.extensions.DialplanRouteLength(r.Context(), tenant.ID, targetContext, targetExtension)
		},
	}
	if err := dialplan.Validate(route, refs); err != nil {
		s.writeDialplanError(w, err)
		return
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	if err := s.checkSoundRefs(r.Context(), tenant.ID, stepSounds(route.Steps)...); err != nil {
		s.writeDialplanError(w, err)
		return
	}
	if contextName == s.linePhoneContext(tenant) {
		if _, found, err := s.extensions.FlowByNumber(r.Context(), tenant.ID, extension); err != nil {
			s.writeDialplanError(w, err)
			return
		} else if found {
			http.Error(w, "a call flow has that number", http.StatusConflict)
			return
		}
		if found, err := s.queueByNumber(r.Context(), tenant.ID, extension); err != nil {
			s.writeDialplanError(w, err)
			return
		} else if found {
			http.Error(w, "a queue has that number", http.StatusConflict)
			return
		}
	}
	line, rung, err := s.lineRinging(r.Context(), tenant, contextName, extension)
	if err != nil {
		s.writeDialplanError(w, err)
		return
	}
	if rung {
		if _, err := s.lineDestination(r.Context(), tenant, line.Username, route); errors.Is(err, dialplan.ErrLineGoto) || errors.Is(err, dialplan.ErrInvalid) {
			http.Error(w, strings.TrimPrefix(err.Error(), dialplan.ErrInvalid.Error()+": "), http.StatusConflict)
			return
		} else if err != nil {
			s.writeDialplanError(w, err)
			return
		}
	}
	previous, err := s.extensions.GetDialplanRoute(r.Context(), tenant.ID, contextName, extension)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		s.writeDialplanError(w, err)
		return
	}
	if missing && s.realtimeProjector != nil && ownsUnmanagedContexts(tenant) {
		groups, state, ferr := s.asteriskGroups(r.Context())
		if ferr != nil {
			s.writeDialplanError(w, ferr)
			return
		}
		if state == "unavailable" {
			http.Error(w, "Asterisk dialplan could not be read, so this route was not saved", http.StatusServiceUnavailable)
			return
		}
		for _, group := range groups {
			if group.context != contextName || group.extension != extension {
				continue
			}
			if _, reason, ok := importAsteriskGroup(group); !ok {
				http.Error(w, reason, http.StatusConflict)
				return
			}
		}
	}
	saved, err := s.extensions.SaveDialplanRoute(r.Context(), tenant.ID, route)
	if err != nil {
		s.writeDialplanError(w, err)
		return
	}
	published := false
	if s.realtimeProjector != nil && s.inAsterisk(tenant) {
		if err := s.publishDialplan(r.Context(), tenant.ID, saved); err != nil {
			s.restoreDialplanRoute(r.Context(), tenant, contextName, extension, previous, missing)
			s.log.Warn("publish dialplan route failed", zap.String("context", contextName), zap.String("extension", extension), zap.Error(err))
			http.Error(w, "unable to publish the route to Asterisk", http.StatusBadGateway)
			return
		}
		published = true
		// Saving a route can create its context, which Asterisk must load.
		if contextName != s.cfg.AsteriskRealtime.PJSIPContext {
			if err := s.syncContexts(r.Context()); err != nil {
				s.log.Warn("update Asterisk contexts failed", zap.String("after", "save route"), zap.Error(err))
				published = false
			}
		}
	}
	if contextName == s.linePhoneContext(tenant) {
		if err := s.syncTrunks(r.Context(), tenant); err != nil {
			s.log.Warn("update lines after saving a route failed", zap.Error(err))
			published = false
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(savedDialplanRoute{Route: saved, Published: published})
}

func (s *Server) deleteDialplanRoute(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) || !s.requireConfigOrigin(w, r, false) {
		return
	}
	contextName, extension, ok := s.dialplanPath(w, r)
	if !ok {
		return
	}
	if s.outsidePatternReserved(requestTenant(r).Tenant, contextName, extension) {
		http.Error(w, outsidePatternMessage, http.StatusConflict)
		return
	}
	if s.extensions == nil {
		http.Error(w, "dialplan storage is unavailable", http.StatusServiceUnavailable)
		return
	}
	tenant := requestTenant(r).Tenant
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	if _, err := s.extensions.GetDialplanRoute(r.Context(), tenant.ID, contextName, extension); errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.writeDialplanError(w, err)
		return
	}
	if s.realtimeProjector != nil && (s.inAsterisk(tenant) || s.hasRealtimeRules(r.Context(), func(rule asteriskrealtime.DialplanRule) bool {
		return rule.Context == contextName && rule.Extension == extension
	})) {
		if err := s.realtimeProjector.DeleteDialplan(r.Context(), contextName, extension); err != nil {
			s.log.Warn("delete Asterisk dialplan route failed", zap.Error(err))
			http.Error(w, "unable to remove the route from Asterisk", http.StatusBadGateway)
			return
		}
	}
	deleted, err := s.extensions.DeleteDialplanRoute(r.Context(), tenant.ID, contextName, extension)
	if err != nil {
		s.writeDialplanError(w, err)
		return
	}
	if !deleted {
		http.NotFound(w, r)
		return
	}
	if contextName == s.linePhoneContext(tenant) {
		if err := s.syncTrunks(r.Context(), tenant); err != nil {
			s.log.Warn("update lines after deleting a route failed", zap.Error(err))
			http.Error(w, "the route was removed but the lines could not be updated; retry the line", http.StatusBadGateway)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// outsidePatternMessage explains a refused change to a generated pattern.
const outsidePatternMessage = "this pattern is reserved: EchoPBX generates outside calls and calls between tenants"

// outsidePatternReserved reports whether a route is one of the patterns that
// EchoPBX generates in the tenant's phone context.
func (s *Server) outsidePatternReserved(tenant extensions.Tenant, contextName, extension string) bool {
	return contextName == s.linePhoneContext(tenant) && dialplan.ReservedExtension(extension)
}

// contextAvailable answers 404 for a context another tenant has.
func (s *Server) contextAvailable(w http.ResponseWriter, r *http.Request, tenant extensions.Tenant, name string) bool {
	taken, err := s.extensions.DialplanContextTaken(r.Context(), tenant.ID, name)
	if err != nil {
		s.writeDialplanError(w, err)
		return false
	}
	if taken {
		http.NotFound(w, r)
		return false
	}
	return true
}

func (s *Server) loadDialplanGraph(ctx context.Context, tenant extensions.Tenant) (dialplanGraph, error) {
	phone := s.phoneContext(tenant)
	if dialplan.ValidContext(phone) {
		if err := s.extensions.EnsureDialplanContext(ctx, tenant.ID, phone); err != nil {
			return dialplanGraph{}, err
		}
	}
	names, routes, err := s.extensions.ListDialplan(ctx, tenant.ID)
	if err != nil {
		return dialplanGraph{}, err
	}
	owned := map[string]bool{}
	for _, route := range routes {
		owned[route.Context+"\x00"+route.Extension] = true
	}
	asteriskState := "not_configured"
	var readonly []dialplan.Route
	if s.realtimeProjector != nil && s.inAsterisk(tenant) {
		groups, state, gerr := s.asteriskGroups(ctx)
		asteriskState = state
		if gerr != nil {
			return dialplanGraph{}, gerr
		}
		// Unmanaged Realtime contexts belong to tenant 1.
		if !ownsUnmanagedContexts(tenant) {
			groups = nil
		}
		for _, group := range groups {
			key := group.context + "\x00" + group.extension
			if owned[key] {
				continue
			}
			taken, err := s.extensions.DialplanContextTaken(ctx, tenant.ID, group.context)
			if err != nil {
				return dialplanGraph{}, err
			}
			if taken {
				continue
			}
			adopted, ok, reason := s.adoptAsteriskGroup(ctx, tenant, group)
			if ok {
				routes = append(routes, adopted)
				owned[key] = true
				continue
			}
			readonly = append(readonly, dialplan.Route{Context: group.context, Extension: group.extension, Name: group.extension, ReadOnly: true, Reason: reason, Steps: []dialplan.Step{}})
		}
	}
	byName := map[string]*dialplanContextView{}
	for _, name := range names {
		byName[name] = &dialplanContextView{Name: name, Phone: name == phone, Routes: []dialplan.Route{}}
	}
	for _, route := range routes {
		view := byName[route.Context]
		if view == nil {
			view = &dialplanContextView{Name: route.Context, Phone: route.Context == phone, Routes: []dialplan.Route{}}
			byName[route.Context] = view
		}
		view.Routes = append(view.Routes, route)
	}
	for _, route := range readonly {
		view := byName[route.Context]
		if view == nil {
			view = &dialplanContextView{Name: route.Context, Phone: route.Context == phone, Routes: []dialplan.Route{}}
			byName[route.Context] = view
		}
		view.Routes = append(view.Routes, route)
	}
	if _, ok := byName[phone]; !ok && dialplan.ValidContext(phone) {
		byName[phone] = &dialplanContextView{Name: phone, Phone: true, Routes: []dialplan.Route{}}
	}
	graph := dialplanGraph{PhoneContext: phone, Asterisk: asteriskState, Contexts: make([]dialplanContextView, 0, len(byName))}
	for _, view := range byName {
		sort.Slice(view.Routes, func(i, j int) bool { return view.Routes[i].Extension < view.Routes[j].Extension })
		graph.Contexts = append(graph.Contexts, *view)
	}
	sort.Slice(graph.Contexts, func(i, j int) bool {
		if graph.Contexts[i].Phone != graph.Contexts[j].Phone {
			return graph.Contexts[i].Phone
		}
		return graph.Contexts[i].Name < graph.Contexts[j].Name
	})
	return graph, nil
}

type asteriskGroup struct {
	context, extension string
	rules              []asteriskrealtime.DialplanRule
}

func (s *Server) asteriskGroups(ctx context.Context) ([]asteriskGroup, string, error) {
	rules, err := s.realtimeProjector.ListDialplan(ctx)
	if err != nil {
		s.log.Warn("list Asterisk dialplan failed", zap.Error(err))
		return nil, "unavailable", nil
	}
	order := make([]asteriskGroup, 0)
	index := map[string]int{}
	for _, rule := range rules {
		// Only tenant 1 reads these groups; other tenants' contexts are not its own.
		if !extensions.DialplanContextNameAllowed(1, rule.Context) {
			continue
		}
		// The outside-call patterns are generated for the lines, not routes of the tenant.
		if rule.Context == s.cfg.AsteriskRealtime.PJSIPContext && dialplan.ReservedExtension(rule.Extension) {
			continue
		}
		// A flow's number jumps into the flow context; it is edited as a flow.
		if isFlowJump(rule.App, rule.AppData) {
			continue
		}
		// Calls between tenants are generated too, in every phone context.
		if dialplan.IsLinkExtension(rule.Extension) {
			continue
		}
		key := rule.Context + "\x00" + rule.Extension
		at, ok := index[key]
		if !ok {
			at = len(order)
			index[key] = at
			order = append(order, asteriskGroup{context: rule.Context, extension: rule.Extension})
		}
		order[at].rules = append(order[at].rules, rule)
	}
	return order, "connected", nil
}

func (s *Server) adoptAsteriskGroup(ctx context.Context, tenant extensions.Tenant, group asteriskGroup) (dialplan.Route, bool, string) {
	steps, reason, ok := importAsteriskGroup(group)
	if !ok {
		return dialplan.Route{}, false, reason
	}
	for _, step := range steps {
		if step.Kind != "dial" {
			continue
		}
		exists, err := s.extensions.DialplanEndpointExists(ctx, tenant.ID, step.EndpointID)
		if err != nil {
			s.log.Warn("check the extension of an Asterisk route failed", zap.String("context", group.context), zap.String("extension", group.extension), zap.Error(err))
		}
		if err != nil || !exists {
			return dialplan.Route{}, false, "this route rings an extension EchoPBX does not have"
		}
	}
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	if err := s.checkSoundRefs(ctx, tenant.ID, stepSounds(steps)...); err != nil {
		// A refused name is what the reason says; anything else is the database.
		if !errors.Is(err, dialplan.ErrInvalid) {
			s.log.Warn("check the sounds of an Asterisk route failed", zap.String("context", group.context), zap.String("extension", group.extension), zap.Error(err))
		}
		return dialplan.Route{}, false, "this route plays a sound EchoPBX cannot let it keep"
	}
	saved, err := s.extensions.SaveDialplanRoute(ctx, tenant.ID, dialplan.Route{Context: group.context, Extension: group.extension, Name: group.extension, Steps: steps})
	if err != nil {
		s.log.Warn("adopt Asterisk dialplan route failed", zap.String("context", group.context), zap.String("extension", group.extension), zap.Error(err))
		return dialplan.Route{}, false, "EchoPBX could not adopt this Asterisk route"
	}
	return saved, true, ""
}

func (s *Server) foreignDialplan(ctx context.Context, tenant extensions.Tenant, contextName, extension string) (dialplan.Route, bool, error) {
	if s.realtimeProjector == nil || !ownsUnmanagedContexts(tenant) {
		return dialplan.Route{}, false, nil
	}
	groups, _, err := s.asteriskGroups(ctx)
	if err != nil {
		return dialplan.Route{}, false, err
	}
	for _, group := range groups {
		if group.context != contextName || group.extension != extension {
			continue
		}
		steps, reason, ok := importAsteriskGroup(group)
		if ok {
			return dialplan.Route{Context: contextName, Extension: extension, Name: extension, Managed: true, Steps: steps}, false, nil
		}
		return dialplan.Route{Context: contextName, Extension: extension, Name: extension, ReadOnly: true, Reason: reason, Steps: []dialplan.Step{}}, true, nil
	}
	return dialplan.Route{}, false, nil
}

func importAsteriskGroup(group asteriskGroup) ([]dialplan.Step, string, bool) {
	if !dialplan.ValidContext(group.context) || !dialplan.ValidExtension(group.extension) {
		return nil, "this Asterisk route uses a name EchoPBX does not edit", false
	}
	apps := make([]dialplan.Application, len(group.rules))
	for i, rule := range group.rules {
		apps[i] = dialplan.Application{Priority: rule.Priority, App: rule.App, AppData: rule.AppData}
	}
	steps, err := dialplan.Import(apps)
	if err != nil {
		var imported dialplan.ImportError
		if errors.As(err, &imported) {
			return nil, imported.Reason, false
		}
		return nil, "this Asterisk route cannot be edited here", false
	}
	return steps, "", true
}

// stepSounds are the sound names a route's steps carry.
func stepSounds(steps []dialplan.Step) []string {
	names := make([]string, len(steps))
	for i, step := range steps {
		names[i] = step.Media
	}
	return names
}

// publishDialplan writes a route, ringing every device of each extension it
// dials.
func (s *Server) publishDialplan(ctx context.Context, tenantID string, route dialplan.Route) error {
	apps, err := dialplan.Compile(route)
	if err != nil {
		return err
	}
	apps, err = dialplan.Expand(apps, func(endpointID string) (bool, bool, error) {
		return s.extensions.EndpointDevices(ctx, tenantID, endpointID)
	})
	if err != nil {
		return err
	}
	priorities := make([]asteriskrealtime.DialplanPriority, len(apps))
	for i, app := range apps {
		priorities[i] = asteriskrealtime.DialplanPriority{Priority: app.Priority, App: app.App, AppData: app.AppData}
	}
	return s.realtimeProjector.ReplaceDialplan(ctx, route.Context, route.Extension, priorities)
}

func (s *Server) restoreDialplanRoute(ctx context.Context, tenant extensions.Tenant, contextName, extension string, previous dialplan.Route, missing bool) {
	var err error
	if missing {
		_, err = s.extensions.DeleteDialplanRoute(ctx, tenant.ID, contextName, extension)
	} else {
		_, err = s.extensions.SaveDialplanRoute(ctx, tenant.ID, previous)
	}
	if err != nil {
		s.log.Warn("restore dialplan route after a failed publish failed", zap.Error(err))
	}
}

func (s *Server) retireExtensionRoute(ctx context.Context, tenant extensions.Tenant, number, endpointID string, published bool) error {
	// Each tenant's phone route is in its own context; a tenant that was never in
	// Asterisk has none.
	phone := s.phoneContext(tenant)
	if phone == "" && published {
		phone = tenantContextPrefix(tenant.Number) + "internal"
	}
	if phone != "" {
		if s.realtimeProjector != nil && dialplan.ValidContext(phone) && dialplan.ValidExtension(number) {
			if err := s.realtimeProjector.DeleteDialplan(ctx, phone, number); err != nil {
				return err
			}
		}
		if _, err := s.extensions.DeleteDialplanRoute(ctx, tenant.ID, phone, number); err != nil {
			return err
		}
	}
	_, routes, err := s.extensions.ListDialplan(ctx, tenant.ID)
	if err != nil {
		return err
	}
	for _, route := range routes {
		changed := false
		for i, step := range route.Steps {
			if step.Kind == "dial" && step.EndpointID == endpointID {
				route.Steps[i] = dialplan.Step{Kind: "hangup"}
				changed = true
			}
		}
		if !changed {
			continue
		}
		saved, err := s.extensions.SaveDialplanRoute(ctx, tenant.ID, route)
		if err != nil {
			return err
		}
		if s.realtimeProjector == nil || !published {
			continue
		}
		if s.inAsterisk(tenant) {
			err = s.publishDialplan(ctx, tenant.ID, saved)
		} else {
			// Nothing is published with tenant contexts off, and removing the
			// endpoint left this route with a gap.
			err = s.realtimeProjector.DeleteDialplan(ctx, saved.Context, saved.Extension)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) dialplanPath(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	contextName, extension := chi.URLParam(r, "context"), chi.URLParam(r, "extension")
	if !dialplan.ValidContext(contextName) {
		http.Error(w, "context must start with echopbx- and use lowercase letters, digits, and hyphens", http.StatusBadRequest)
		return "", "", false
	}
	if !dialplan.ValidExtension(extension) {
		http.Error(w, "extension must be a number or a pattern such as _9X.", http.StatusBadRequest)
		return "", "", false
	}
	return contextName, extension, true
}

func missingDialplanTable(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "42P01"
}

func (s *Server) writeDialplanError(w http.ResponseWriter, err error) {
	if errors.Is(err, dialplan.ErrInvalid) {
		http.Error(w, strings.TrimPrefix(err.Error(), dialplan.ErrInvalid.Error()+": "), http.StatusBadRequest)
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if errors.Is(err, extensions.ErrDialplanContextName) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if missingDialplanTable(err) {
		http.Error(w, "dialplan storage is not ready. Apply the latest database migration.", http.StatusServiceUnavailable)
		return
	}
	s.log.Warn("dialplan request failed", zap.Error(err))
	http.Error(w, "unable to complete the dialplan request", http.StatusInternalServerError)
}
