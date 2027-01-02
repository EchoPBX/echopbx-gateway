package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
)

const testSyncToken = "0123456789abcdef0123456789abcdef-sync"

type fakeMusic struct {
	calls int
	err   error
}

func (f *fakeMusic) ReloadMusic(context.Context) error {
	f.calls++
	return f.err
}

func syncWorld(t *testing.T) (*contextWorld, *fakeMusic) {
	t.Helper()
	w := queueWorld(t)
	w.srv.cfg.Sync.Token = testSyncToken
	music := &fakeMusic{}
	w.srv.SetMusicReloader(music)
	return w, music
}

// syncDo is a request from the sync program: a bearer token and no session.
func (w *contextWorld) syncDo(method, target, body string, edit ...func(*http.Request)) *httptest.ResponseRecorder {
	w.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+testSyncToken)
	for _, f := range edit {
		f(req)
	}
	resp := httptest.NewRecorder()
	w.srv.Router().ServeHTTP(resp, req)
	return resp
}

func (w *contextWorld) manifest() sounds.Manifest {
	w.t.Helper()
	resp := w.syncDo("GET", "/v1/sync/sounds", "")
	if resp.Code != 200 {
		w.t.Fatalf("manifest: %d %s", resp.Code, resp.Body.String())
	}
	return decodeBody[sounds.Manifest](w, resp.Body.String())
}

// report tells the gateway that everything in m is on disk.
func (w *contextWorld) report(m sounds.Manifest) {
	w.t.Helper()
	held := map[string]string{}
	for _, f := range m.Prompts {
		held[f.Path] = f.SHA256
	}
	for _, c := range m.Classes {
		for _, f := range c.Files {
			held[f.Path] = f.SHA256
		}
	}
	body, err := json.Marshal(sounds.Report{Held: held, MusicRevision: m.MusicRevision()})
	if err != nil {
		w.t.Fatal(err)
	}
	if resp := w.syncDo("POST", "/v1/sync/sounds/report", string(body)); resp.Code != 204 {
		w.t.Fatalf("report: %d %s", resp.Code, resp.Body.String())
	}
}

func (w *contextWorld) readiness() (prompt, collection, connected bool) {
	w.t.Helper()
	list := decodeBody[struct {
		Sounds []soundView `json:"sounds"`
		Sync   soundSync   `json:"sync"`
	}](w, w.want(200, w.alice, "GET", "/v1/sounds", w.a, ""))
	for _, s := range list.Sounds {
		if s.Kind == "prompt" {
			prompt = s.Ready
		}
	}
	music := decodeBody[struct {
		Collections []collectionView `json:"collections"`
	}](w, w.want(200, w.alice, "GET", "/v1/music", w.a, ""))
	for _, c := range music.Collections {
		if c.Name == "Hold" {
			collection = c.Ready
		}
	}
	return prompt, collection, list.Sync.Connected
}

func TestSyncNeedsTheToken(t *testing.T) {
	w, _ := syncWorld(t)
	prompt := w.addSound(w.alice, w.a, "Welcome")
	routes := []struct{ method, target string }{
		{"GET", "/v1/sync/sounds"},
		{"GET", "/v1/sync/sounds/" + prompt.ID},
		{"POST", "/v1/sync/sounds/report"},
	}
	authorization := func(value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", value) }
	}
	remote := func(r *http.Request) { r.RemoteAddr = "192.0.2.7:1234" }
	for _, route := range routes {
		status := func(edit ...func(*http.Request)) int {
			return w.syncDo(route.method, route.target, `{}`, edit...).Code
		}
		for _, value := range []string{"", "Bearer ", "Bearer wrong", testSyncToken, "Basic " + testSyncToken, "Bearer " + testSyncToken + "x"} {
			if got := status(authorization(value)); got != 401 {
				t.Errorf("%s %s with %q: %d", route.method, route.target, value, got)
			}
		}
		if got := status(remote); got != 403 {
			t.Errorf("%s %s over plain HTTP: %d", route.method, route.target, got)
		}
		// A session is not a token.
		if got := w.do(w.alice, route.method, route.target, w.a, `{}`).Code; got != 401 {
			t.Errorf("%s %s with a session: %d", route.method, route.target, got)
		}
		for _, token := range []string{"", "short"} {
			w.srv.cfg.Sync.Token = token
			if got := status(authorization("Bearer " + token)); got != 404 {
				t.Errorf("%s %s with token %q configured: %d", route.method, route.target, token, got)
			}
		}
		w.srv.cfg.Sync.Token = testSyncToken
	}
}

func TestSyncManifestAndFiles(t *testing.T) {
	w, _ := syncWorld(t)
	prompt := w.addSound(w.alice, w.a, "Welcome")
	hold := w.addCollection(w.alice, w.a, "Hold")
	w.addCollection(w.alice, w.a, "Empty")
	track := w.addTrack(w.alice, w.a, hold.ID, "Song")
	other := w.addSound(w.bob, w.b, "Welcome")

	m := w.manifest()
	if len(m.Prompts) != 2 || m.Prompts[0].Path != sounds.PromptFile(1, prompt.ID) || m.Prompts[1].Path != sounds.PromptFile(2, other.ID) {
		t.Fatalf("prompts: %+v", m.Prompts)
	}
	if len(m.Classes) != 1 || m.Classes[0].Name != hold.Class || len(m.Classes[0].Files) != 1 ||
		m.Classes[0].Files[0].Path != hold.Class+"/"+strings.ReplaceAll(track.ID, "-", "")+".wav16" {
		t.Fatalf("classes: %+v", m.Classes)
	}

	f := m.Classes[0].Files[0]
	got := w.syncDo("GET", "/v1/sync/sounds/"+f.ID, "")
	sum := sha256.Sum256(got.Body.Bytes())
	if got.Code != 200 || got.Header().Get("Content-Type") != "audio/wav" || got.Body.Len() != f.Bytes || hex.EncodeToString(sum[:]) != f.SHA256 {
		t.Errorf("file: %d %d bytes", got.Code, got.Body.Len())
	}
	for _, id := range []string{"nope", "00000000-0000-0000-0000-000000000000"} {
		if got := w.syncDo("GET", "/v1/sync/sounds/"+id, ""); got.Code != 404 {
			t.Errorf("file %s: %d", id, got.Code)
		}
	}

	first := w.syncDo("GET", "/v1/sync/sounds", "")
	etag := first.Header().Get("ETag")
	sum = sha256.Sum256(first.Body.Bytes())
	if etag != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Errorf("etag: %q", etag)
	}
	match := func(r *http.Request) { r.Header.Set("If-None-Match", etag) }
	if got := w.syncDo("GET", "/v1/sync/sounds", "", match); got.Code != 304 || got.Body.Len() != 0 {
		t.Errorf("unchanged: %d %s", got.Code, got.Body.String())
	}
	w.addSound(w.alice, w.a, "Bye")
	if got := w.syncDo("GET", "/v1/sync/sounds", "", match); got.Code != 200 || got.Header().Get("ETag") == etag {
		t.Errorf("changed: %d", got.Code)
	}
}

func TestSyncReportRefusals(t *testing.T) {
	w, music := syncWorld(t)
	if got := w.syncDo("POST", "/v1/sync/sounds/report", "nope"); got.Code != 400 {
		t.Errorf("bad body: %d", got.Code)
	}
	if got := w.syncDo("POST", "/v1/sync/sounds/report", `{"musicRevision":"`+strings.Repeat("a", 16<<20)+`"}`); got.Code != 413 {
		t.Errorf("big body: %d", got.Code)
	}
	if _, _, connected := w.readiness(); connected || music.calls != 0 {
		t.Errorf("a refused report counts: %v %d", connected, music.calls)
	}
}

// A report lists every tenant's files, so it grows well past a megabyte.
func TestLargeSyncReportIsAccepted(t *testing.T) {
	w, _ := syncWorld(t)
	held := map[string]string{}
	for i := range 20000 {
		held[fmt.Sprintf("t001/%032x.wav16", i)] = strings.Repeat("a", 64)
	}
	body, err := json.Marshal(sounds.Report{Held: held})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.syncDo("POST", "/v1/sync/sounds/report", string(body)); len(body) < 2<<20 || got.Code != 204 {
		t.Errorf("%d bytes: %d %s", len(body), got.Code, got.Body.String())
	}
}

func TestFailedReloadForgetsTheReloadedMusic(t *testing.T) {
	w, music := syncWorld(t)
	hold := w.addCollection(w.alice, w.a, "Hold")
	w.addTrack(w.alice, w.a, hold.ID, "Song")
	w.report(w.manifest())

	second := w.addTrack(w.alice, w.a, hold.ID, "Second")
	music.err = errors.New("asterisk is down")
	w.report(w.manifest())
	// Back to the revision that did reload: what Asterisk holds is not known.
	w.want(204, w.alice, "DELETE", "/v1/sounds/"+second.ID, w.a, "")
	if _, ready, _ := w.readiness(); ready {
		t.Error("ready after a failed reload")
	}
	music.err = nil
	w.report(w.manifest())
	if _, ready, _ := w.readiness(); !ready || music.calls != 3 {
		t.Errorf("ready=%v reloads=%d", ready, music.calls)
	}
}

func TestManifestIsAnErrorWhenTheDatabaseIsDown(t *testing.T) {
	w, music := syncWorld(t)
	w.addSound(w.alice, w.a, "Welcome")
	revision := w.manifest().MusicRevision()
	if err := w.repo.Close(); err != nil {
		t.Fatal(err)
	}
	got := w.syncDo("GET", "/v1/sync/sounds", "")
	if got.Code != 503 || strings.Contains(got.Body.String(), "prompts") || got.Header().Get("ETag") != "" {
		t.Errorf("manifest: %d %s", got.Code, got.Body.String())
	}
	if got := w.syncDo("POST", "/v1/sync/sounds/report", `{"musicRevision":"`+revision+`"}`); got.Code != 503 || music.calls != 0 {
		t.Errorf("report: %d, %d reloads", got.Code, music.calls)
	}
	w.srv.extensions = nil
	if got := w.syncDo("GET", "/v1/sync/sounds", ""); got.Code != 503 {
		t.Errorf("no database: %d", got.Code)
	}
}

func TestReadyAfterReportAndReload(t *testing.T) {
	w, music := syncWorld(t)
	prompt := w.addSound(w.alice, w.a, "Welcome")
	hold := w.addCollection(w.alice, w.a, "Hold")
	w.addTrack(w.alice, w.a, hold.ID, "Song")

	check := func(step string, wantPrompt, wantCollection, wantConnected bool, wantReloads int) {
		t.Helper()
		p, c, connected := w.readiness()
		if p != wantPrompt || c != wantCollection || connected != wantConnected || music.calls != wantReloads {
			t.Errorf("%s: prompt=%v collection=%v connected=%v reloads=%d", step, p, c, connected, music.calls)
		}
	}
	check("before any report", false, false, false, 0)

	music.err = errors.New("asterisk is down")
	w.report(w.manifest())
	check("failed reload", true, false, true, 1)
	music.err = nil
	w.report(w.manifest())
	check("retried", true, true, true, 2)
	w.report(w.manifest())
	check("unchanged", true, true, true, 2)

	renamed := decodeBody[soundView](w, w.want(200, w.alice, "PATCH", "/v1/sounds/"+prompt.ID, w.a, `{"name":"Greeting"}`))
	collection := decodeBody[collectionView](w, w.want(200, w.alice, "PUT", "/v1/music/"+hold.ID, w.a, `{"name":"Hold"}`))
	if !renamed.Ready || !collection.Ready {
		t.Errorf("after renaming: %+v %+v", renamed, collection)
	}
	replaced := decodeBody[soundView](w, w.want(200, w.alice, "PUT", "/v1/sounds/"+prompt.ID+"/audio", w.a, testWAV(32000)))
	if replaced.Ready {
		t.Error("new audio is not held yet")
	}
	old := w.manifest()
	w.addTrack(w.alice, w.a, hold.ID, "Second")
	check("new track", false, false, true, 2)
	// A report of an older revision reloads nothing.
	w.report(old)
	check("stale report", true, false, true, 2)
	w.report(w.manifest())
	check("synced", true, true, true, 3)

	w.srv.syncReportAt = time.Now().Add(-61 * time.Second)
	check("silent", true, true, false, 3)
}

func TestDeletedTenantLeavesTheManifest(t *testing.T) {
	w, _ := syncWorld(t)
	w.addSound(w.bob, w.b, "Welcome")
	hold := w.addCollection(w.bob, w.b, "Hold")
	w.addTrack(w.bob, w.b, hold.ID, "Song")
	// A tenant with lines cannot be deleted.
	w.exec(`DELETE FROM extensions WHERE tenant_id=$1`, w.b)
	if err := w.repo.DeleteTenant(context.Background(), w.b); err != nil {
		t.Fatal(err)
	}
	got := w.syncDo("GET", "/v1/sync/sounds", "")
	if got.Code != 200 || strings.TrimSpace(got.Body.String()) != `{"prompts":[],"classes":[]}` {
		t.Errorf("manifest: %d %s", got.Code, got.Body.String())
	}
}
