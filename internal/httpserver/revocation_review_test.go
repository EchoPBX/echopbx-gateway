package httpserver

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
)

// revokingExtensions runs a change between the permission check of a softphone
// configuration request and the read of its credential.
type assignedRepository interface {
	AssignedForUser(context.Context, string, string, string) (extensions.Extension, error)
	ListProvisionedForUser(context.Context, string, string) ([]extensions.Extension, error)
}

type revokingExtensions struct {
	assignedRepository
	revoke func()
}

func (r revokingExtensions) AssignedForUser(ctx context.Context, tenantID, userID, extensionID string) (extensions.Extension, error) {
	r.revoke()
	return r.assignedRepository.AssignedForUser(ctx, tenantID, userID, extensionID)
}

func TestARoleLosingPhonesMidRequestGetsNoSoftphonePassword(t *testing.T) {
	w := newRevocationWorld(t)
	w.srv.cfg.Softphone.WebSocketURL = "wss://pbx.example.test/v1/softphone/ws"
	w.srv.cfg.Softphone.SIPDomain = "pbx.example.test"
	w.srv.cfg.Asterisk.SIPWebSocketURL = "ws://127.0.0.1:1/ws"
	w.want(204, w.alice, "POST", "/v1/roles", w.a, `{"name":"nophone","permissions":[]}`)
	path := "/v1/me/extensions/" + w.extension + "/softphone"
	w.want(200, w.agent, "GET", path, w.a, "")
	w.srv.assignedExtensions = revokingExtensions{w.srv.assignedExtensions, func() {
		w.want(204, w.alice, "PUT", "/v1/users/"+w.agent.id+"/role", w.a, `{"role":"nophone"}`)
	}}
	w.want(403, w.agent, "GET", path, w.a, "")
}

func TestARoleLosingPhonesWhileWaitingGetsNoSIPPassword(t *testing.T) {
	w := newRevocationWorld(t)
	w.srv.asteriskMu.Lock()
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- w.do(w.agent, "POST", "/v1/extensions/"+w.extension+"/sip-account", w.a, "") }()
	// The request passes its first checks and waits for the lock.
	time.Sleep(300 * time.Millisecond)
	w.exec(`DELETE FROM role_permissions WHERE role_name='agent' AND permission='calls.register_extension'`)
	w.srv.asteriskMu.Unlock()
	if resp := <-done; resp.Code != 403 {
		t.Errorf("%d", resp.Code)
	}
}

// A SIP password places calls without going through the proxy that enforces
// calls.make_call.
func TestASIPPasswordNeedsTheRightToCall(t *testing.T) {
	w := newRevocationWorld(t)
	w.want(204, w.alice, "POST", "/v1/roles", w.a, `{"name":"desk","permissions":["calls.register_extension"]}`)
	before := w.credentials()
	w.want(204, w.alice, "PUT", "/v1/users/"+w.agent.id+"/role", w.a, `{"role":"desk"}`)
	w.assertRevoked(before)
	w.want(403, w.agent, "POST", "/v1/extensions/"+w.extension+"/sip-account", w.a, "")
}

// Without migration 013 the new passwords cannot be stored, so Asterisk must not
// be given any.
func TestRevocationBeforeMigration013LeavesAsteriskAlone(t *testing.T) {
	w := newRevocationWorld(t)
	before := w.password("echopbx_2001")
	w.exec(`ALTER TABLE extensions DROP COLUMN sip_enabled, DROP COLUMN sip_password_external_ciphertext`)
	w.want(500, w.alice, "DELETE", "/v1/users/"+w.agent.id+"/extensions/"+w.extension, w.a, "")
	if w.password("echopbx_2001") != before {
		t.Error("Asterisk was given a password EchoPBX cannot store")
	}
}

func TestAnAssignmentWaitsForARunningRemoval(t *testing.T) {
	w := newRevocationWorld(t)
	assigned := make(chan int, 1)
	w.srv.extensions.OnRevoke(func(ctx context.Context, revoked extensions.Revoked) (extensions.Credentials, error) {
		go func() {
			assigned <- w.do(w.alice, "PUT", "/v1/users/"+w.agent.id+"/extensions/"+w.other, w.a, "").Code
		}()
		select {
		case code := <-assigned:
			t.Errorf("assigned %d while the member was being removed", code)
			assigned <- code
		case <-time.After(500 * time.Millisecond):
		}
		return w.srv.revokeCredentials(ctx, revoked)
	})
	w.want(204, w.alice, "DELETE", "/v1/users/"+w.agent.id, w.a, "")
	if code := <-assigned; code == 204 {
		t.Error("a removed member was assigned an extension")
	}
}
