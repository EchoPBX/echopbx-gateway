package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"go.uber.org/zap"
)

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
// failure marks those lines as in error.
func (s *Server) syncTrunks(ctx context.Context, tenant extensions.Tenant) error {
	return s.syncTrunksWithout(ctx, tenant, "")
}

// syncTrunksWithout does the same as though the line removedID were gone.
func (s *Server) syncTrunksWithout(ctx context.Context, tenant extensions.Tenant, removedID string) error {
	if s.extensions == nil {
		return nil
	}
	// A client that goes away must not leave a removed permission in Asterisk.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revocationTimeout)
	defer cancel()
	lines, err := s.extensions.Lines(ctx, tenant.ID)
	if err != nil {
		return fmt.Errorf("list lines: %w", err)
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
		return nil
	}
	if err = s.publishLines(ctx, tenant, kept); err != nil {
		for _, line := range published {
			s.markLineError(ctx, tenant.ID, line.ID)
		}
		return fmt.Errorf("update the lines in Asterisk: %w", err)
	}
	return nil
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
