package httpserver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// resync starts the startup resync and returns a channel closed when it ends.
func (w *contextWorld) resync(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.srv.ResyncLines(ctx, 10*time.Millisecond)
	}()
	return done
}

func (w *contextWorld) finished(done <-chan struct{}) {
	w.t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		w.t.Fatal("the resync did not end")
	}
}

func (w *contextWorld) eventually(what string, ok func() bool) {
	w.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			w.t.Fatal(what)
		}
	}
}

func (w *contextWorld) extensionID(tenantID string) string {
	w.t.Helper()
	return w.value(`SELECT id::text FROM extensions WHERE tenant_id=$1`, tenantID)
}

// A crash between saving a change and writing Asterisk leaves stale rows.
func TestResyncRewritesEveryTenantsLines(t *testing.T) {
	w := lineWorld(t)
	w.addLine(w.alice, w.a, "Front")
	w.addLine(w.bob, w.b, "Front")
	w.outside(w.alice, w.a, w.extensionID(w.a), true)
	w.outside(w.bob, w.b, w.extensionID(w.b), true)
	want := w.routes()
	w.outside(w.alice, w.a, w.extensionID(w.a), false)
	w.outside(w.bob, w.b, w.extensionID(w.b), false)
	without := w.routes()
	w.outside(w.alice, w.a, w.extensionID(w.a), true)
	w.outside(w.bob, w.b, w.extensionID(w.b), true)

	// The permission is removed in EchoPBX only, and inbound rows are lost.
	w.exec(`UPDATE extensions SET outside_calls_enabled=FALSE`)
	if _, err := w.rt.Migrator.Exec(`DELETE FROM extensions WHERE context LIKE '%-inbound'`); err != nil {
		t.Fatal(err)
	}
	if w.routes() == want {
		t.Fatal("nothing is stale")
	}
	w.finished(w.resync(context.Background()))
	if got := w.routes(); got != without {
		t.Errorf("after the resync:\n%s\nwant:\n%s", got, without)
	}
}

func TestResyncWaitsForOtherAsteriskWrites(t *testing.T) {
	w := lineWorld(t)
	line := w.addLine(w.alice, w.a, "Front")
	if _, err := w.rt.Migrator.Exec(`DELETE FROM extensions WHERE context LIKE '%-inbound'`); err != nil {
		t.Fatal(err)
	}
	w.srv.asteriskMu.Lock()
	done := w.resync(context.Background())
	time.Sleep(300 * time.Millisecond)
	if got := w.rows("echopbx-t001-inbound", line.AuthUsername); got != "" {
		t.Errorf("written without the lock:\n%s", got)
	}
	w.srv.asteriskMu.Unlock()
	w.finished(done)
	if w.rows("echopbx-t001-inbound", line.AuthUsername) == "" {
		t.Error("not written")
	}
}

func TestResyncRetriesUntilRealtimeWorks(t *testing.T) {
	w := lineWorld(t)
	line := w.addLine(w.alice, w.a, "Front")
	w.breakDialplanWrites()
	done := w.resync(context.Background())
	w.eventually("the failure is not recorded", func() bool { return w.lineState(line.ID) == "error" })
	select {
	case <-done:
		t.Fatal("gave up")
	default:
	}
	w.mendDialplanWrites()
	w.finished(done)
	if w.lineState(line.ID) != "active" {
		t.Errorf("state %s", w.lineState(line.ID))
	}
}

func TestResyncStopsWhenCancelled(t *testing.T) {
	w := lineWorld(t)
	w.addLine(w.alice, w.a, "Front")
	w.breakDialplanWrites()
	ctx, cancel := context.WithCancel(context.Background())
	done := w.resync(ctx)
	time.Sleep(100 * time.Millisecond)
	cancel()
	w.finished(done)
}

func TestASuccessfulSyncRestoresTheLines(t *testing.T) {
	w := lineWorld(t)
	line := w.addLine(w.alice, w.a, "Front")
	id := w.extensionID(w.a)
	w.outside(w.alice, w.a, id, true)
	w.breakDialplanWrites()
	w.want(502, w.alice, "PATCH", "/v1/extensions/"+id, w.a, `{"outsideCallsEnabled":false}`)
	if w.lineState(line.ID) != "error" {
		t.Fatalf("state %s", w.lineState(line.ID))
	}
	w.mendDialplanWrites()
	w.outside(w.alice, w.a, id, false)
	if w.lineState(line.ID) != "active" {
		t.Errorf("state %s", w.lineState(line.ID))
	}
}

// Writing the dialplan says nothing about an account that was never written.
func TestASyncDoesNotRestoreALineWithoutItsAccount(t *testing.T) {
	w := lineWorld(t)
	line := w.addLine(w.alice, w.a, "Front")
	if _, err := w.rt.Migrator.Exec(`REVOKE INSERT, UPDATE, DELETE ON ps_auths FROM echopbx_app`); err != nil {
		t.Fatal(err)
	}
	w.want(502, w.alice, "POST", "/v1/sip-trunks/"+line.ID+"/sip-account", w.a, "")
	w.outside(w.alice, w.a, w.extensionID(w.a), true)
	w.finished(w.resync(context.Background()))
	if w.lineState(line.ID) != "error" {
		t.Errorf("state %s", w.lineState(line.ID))
	}
}

// Nor about contexts Asterisk has not loaded.
func TestALineStaysInErrorUntilAsteriskReloads(t *testing.T) {
	w := lineWorld(t)
	w.reload.err = errors.New("HTTP 403")
	line := w.addLine(w.alice, w.a, "Front")
	w.outside(w.alice, w.a, w.extensionID(w.a), true)
	if w.lineState(line.ID) != "error" || !strings.Contains(w.rows("echopbx-internal", "_0X."), line.AuthUsername) {
		t.Fatalf("state %s", w.lineState(line.ID))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := w.resync(ctx)
	time.Sleep(100 * time.Millisecond)
	cancel()
	w.finished(done)
	if w.lineState(line.ID) != "error" {
		t.Errorf("state %s", w.lineState(line.ID))
	}
	w.reload.err = nil
	w.finished(w.resync(context.Background()))
	if w.lineState(line.ID) != "active" {
		t.Errorf("state %s", w.lineState(line.ID))
	}
}
