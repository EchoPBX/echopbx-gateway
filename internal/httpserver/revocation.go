package httpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"go.uber.org/zap"
)

type revocationKey struct{}

// revocationTimeout bounds a change that waits on Asterisk Realtime.
const revocationTimeout = 30 * time.Second

// withRevocation runs a change that may take phone access away. It holds
// asteriskMu, so nothing publishes the old passwords meanwhile, and once the
// change is made closes the sockets of everyone whose extension was revoked.
func (s *Server) withRevocation(ctx context.Context, change func(context.Context) error) error {
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	var affected []extensions.Revoked
	// A client that goes away must not leave the change half made.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revocationTimeout)
	defer cancel()
	err := change(context.WithValue(ctx, revocationKey{}, &affected))
	for _, revoked := range affected {
		tenant := extensions.Tenant{ID: revoked.TenantID, Number: revoked.TenantNumber}
		if err != nil {
			// Asterisk may hold passwords EchoPBX rolled back.
			s.markProvisioningError(ctx, tenant.ID, revoked.ExtensionID)
			continue
		}
		for _, userID := range revoked.Users {
			s.sipSockets.closeUser(userID)
		}
		// The retry of a failed revocation also repairs the extension.
		if revoked.State == "error" && s.realtimeProjector != nil && s.inAsterisk(tenant) {
			if perr := s.projectExtension(ctx, tenant, revoked.ExtensionID); perr != nil {
				s.log.Warn("provision extension after revocation failed", zap.String("extension_id", revoked.ExtensionID), zap.Error(perr))
			}
		}
	}
	return err
}

// revokeCredentials replaces both passwords of an extension in Asterisk and
// drops its registrations. The repository stores what it returns.
func (s *Server) revokeCredentials(ctx context.Context, revoked extensions.Revoked) (extensions.Credentials, error) {
	var none extensions.Credentials
	if affected, ok := ctx.Value(revocationKey{}).(*[]extensions.Revoked); ok {
		*affected = append(*affected, revoked)
	}
	softphone, softphoneSealed, err := s.newSealedPassword()
	if err != nil {
		return none, err
	}
	external, externalSealed, err := s.newSealedPassword()
	if err != nil {
		return none, err
	}
	// A tenant that was never in Asterisk has nothing there to revoke.
	if s.inAsterisk(extensions.Tenant{Number: revoked.TenantNumber}) || revoked.State != "pending" {
		switch {
		case s.realtimeProjector != nil:
			if err := s.realtimeProjector.RevokeEndpoint(ctx, revoked.EndpointID, softphone); err != nil {
				return none, err
			}
			if err := s.realtimeProjector.RevokeEndpoint(ctx, dialplan.ExternalEndpoint(revoked.EndpointID), external); err != nil {
				return none, err
			}
		case revoked.State != "pending":
			return none, errors.New("Asterisk Realtime database is not configured")
		}
	}
	return extensions.Credentials{Softphone: softphoneSealed, External: externalSealed}, nil
}

func (s *Server) writeRevocationError(w http.ResponseWriter, err error) {
	s.log.Warn("revoke phone access failed", zap.Error(err))
	http.Error(w, "Asterisk could not be updated, so nothing was changed; try again", http.StatusBadGateway)
}

// sipSockets are the open softphone connections by user. They live in this
// process: one gateway serves them all.
type sipSockets struct {
	mu   sync.Mutex
	open map[string]map[*sipSocket]struct{}
}

type sipSocket struct {
	mu     sync.Mutex
	closed bool
	conns  []io.Closer
}

// attach gives a socket its connections, or closes them if it was revoked while
// they were being set up.
func (c *sipSocket) attach(conns ...io.Closer) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conns = conns
	if c.closed {
		c.closeLocked()
	}
	return !c.closed
}

func (c *sipSocket) closeLocked() {
	c.closed = true
	for _, conn := range c.conns {
		_ = conn.Close()
	}
}

func (s *sipSockets) add(userID string) (*sipSocket, func()) {
	socket := &sipSocket{}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		s.open = map[string]map[*sipSocket]struct{}{}
	}
	if s.open[userID] == nil {
		s.open[userID] = map[*sipSocket]struct{}{}
	}
	s.open[userID][socket] = struct{}{}
	return socket, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.open[userID], socket)
		if len(s.open[userID]) == 0 {
			delete(s.open, userID)
		}
	}
}

func (s *sipSockets) closeUser(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for socket := range s.open[userID] {
		socket.mu.Lock()
		socket.closeLocked()
		socket.mu.Unlock()
	}
}

type sipSocketKey struct{}

// trackSIPSocket registers a softphone connection for as long as it is served.
func (s *Server) trackSIPSocket(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := s.sessionUserID(w, r)
		if !ok {
			return
		}
		socket, done := s.sipSockets.add(userID)
		defer done()
		next(w, r.WithContext(context.WithValue(r.Context(), sipSocketKey{}, socket)))
	}
}
