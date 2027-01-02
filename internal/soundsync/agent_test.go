package soundsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
)

const testToken = "0123456789abcdef0123456789abcdef"

// gateway answers the three sync routes as the real one does.
type gateway struct {
	mu       sync.Mutex
	manifest sounds.Manifest
	data     map[string][]byte // by sound ID
	status   int               // answer the manifest with this instead
	body     string            // answer 200 with this body instead
	reports  []sounds.Report
	asked    int // manifest requests answered 304
	fetched  []string
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/sync/sounds":
		if g.status != 0 {
			http.Error(w, "unavailable", g.status)
			return
		}
		body, _ := json.Marshal(g.manifest)
		if g.body != "" {
			body = []byte(g.body)
		}
		etag := `"` + hashOf(body) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			g.asked++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(body)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/sync/sounds/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/sync/sounds/")
		g.fetched = append(g.fetched, id)
		data, ok := g.data[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/sync/sounds/report":
		var report sounds.Report
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			http.Error(w, "invalid report", http.StatusBadRequest)
			return
		}
		g.reports = append(g.reports, report)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func soundID(n byte) string {
	return "00000000-0000-4000-8000-0000000000" + hex.EncodeToString([]byte{n})
}

func (g *gateway) prompt(n byte, content string) sounds.File {
	id := soundID(n)
	g.data[id] = []byte(content)
	return sounds.File{ID: id, Path: sounds.PromptFile(1, id), SHA256: hashOf([]byte(content)), Bytes: len(content)}
}

func (g *gateway) track(key int, n byte, content string) sounds.File {
	f := g.prompt(n, content)
	f.Path = sounds.TrackFile(1, key, f.ID)
	return f
}

func (g *gateway) set(prompts []sounds.File, classes ...sounds.Class) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if prompts == nil {
		prompts = []sounds.File{}
	}
	if classes == nil {
		classes = []sounds.Class{}
	}
	g.manifest = sounds.Manifest{Prompts: prompts, Classes: classes}
}

func (g *gateway) report(t *testing.T) sounds.Report {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.reports) == 0 {
		t.Fatal("no report")
	}
	return g.reports[len(g.reports)-1]
}

type rig struct {
	g             *gateway
	a             *Agent
	sounds, state string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	g := &gateway{data: map[string][]byte{}}
	g.set(nil)
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	r := &rig{g: g, sounds: filepath.Join(dir, "sounds"), state: filepath.Join(dir, "state")}
	a, err := New(Config{URL: server.URL, Token: testToken, SoundsDir: r.sounds, StateDir: r.state}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	r.a = a
	return r
}

func (r *rig) once(t *testing.T) {
	t.Helper()
	if err := r.a.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) prompt(f sounds.File) string { return filepath.Join(r.sounds, f.Path) }
func (r *rig) track(f sounds.File) string  { return filepath.Join(r.state, "music", f.Path) }
func (r *rig) conf() string                { return filepath.Join(r.state, "musiconhold.conf") }

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func wantContent(t *testing.T, path, content string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != content {
		t.Errorf("%s = %q, %v; want %q", path, got, err, content)
	}
}

func wantGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s still exists (%v)", path, err)
	}
}

func TestAddReplaceDelete(t *testing.T) {
	r := newRig(t)
	p, m := r.g.prompt(1, "hello"), r.g.track(3, 2, "music")
	class := sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{m}}
	r.g.set([]sounds.File{p}, class)
	r.once(t)
	wantContent(t, r.prompt(p), "hello")
	wantContent(t, r.track(m), "music")
	wantContent(t, r.conf(), "[echopbx-t001-m3]\nmode=files\ndirectory="+filepath.Join(r.state, "music", "echopbx-t001-m3")+"\n")
	report := r.g.report(t)
	if report.Held[p.Path] != p.SHA256 || report.Held[m.Path] != m.SHA256 || len(report.Held) != 2 {
		t.Errorf("held = %v", report.Held)
	}
	if report.MusicRevision != r.g.manifest.MusicRevision() {
		t.Errorf("revision = %q", report.MusicRevision)
	}

	p2 := r.g.prompt(1, "goodbye")
	r.g.set([]sounds.File{p2})
	r.once(t)
	wantContent(t, r.prompt(p2), "goodbye")
	wantGone(t, r.track(m))
	wantContent(t, r.conf(), "")
	report = r.g.report(t)
	if report.Held[p.Path] != p2.SHA256 || len(report.Held) != 1 {
		t.Errorf("held = %v", report.Held)
	}
	if report.MusicRevision != r.g.manifest.MusicRevision() {
		t.Errorf("revision with no classes = %q", report.MusicRevision)
	}

	r.g.set(nil)
	r.once(t)
	wantGone(t, r.prompt(p))
}

func TestConfStateDirIsWhatTheClassFileNames(t *testing.T) {
	r := newRig(t)
	r.a.cfg.ConfStateDir = "/var/lib/asterisk/echopbx"
	r.g.set(nil, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{r.g.track(3, 2, "music")}})
	r.once(t)
	wantContent(t, r.conf(), "[echopbx-t001-m3]\nmode=files\ndirectory=/var/lib/asterisk/echopbx/music/echopbx-t001-m3\n")
}

func TestUnchangedManifestIsAppliedFromCache(t *testing.T) {
	r := newRig(t)
	p := r.g.prompt(1, "hello")
	r.g.set([]sounds.File{p})
	r.once(t)
	r.once(t)
	if r.g.asked != 1 || len(r.g.fetched) != 1 || len(r.g.reports) != 2 {
		t.Fatalf("304s %d, downloads %d, reports %d", r.g.asked, len(r.g.fetched), len(r.g.reports))
	}
	// A file damaged or lost here is fetched again.
	write(t, r.prompt(p), "damaged")
	r.once(t)
	wantContent(t, r.prompt(p), "hello")
}

// The gateway reloads Asterisk once per revision, so the revision is only sent
// when every track is there to be loaded.
func TestRevisionWaitsForEveryTrack(t *testing.T) {
	r := newRig(t)
	first, late := r.g.track(3, 1, "one"), r.g.track(3, 2, "two")
	delete(r.g.data, late.ID)
	r.g.set(nil, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{first, late}})
	if err := r.a.Once(context.Background()); err == nil {
		t.Fatal("a failed download is no error")
	}
	report := r.g.report(t)
	if report.MusicRevision != "" || report.Held[first.Path] != first.SHA256 || report.Held[late.Path] != "" {
		t.Errorf("report = %+v", report)
	}
	if conf, _ := os.ReadFile(r.conf()); !strings.Contains(string(conf), "[echopbx-t001-m3]") {
		t.Errorf("conf = %q", conf)
	}
	r.g.data[late.ID] = []byte("two")
	r.once(t)
	if got := r.g.report(t).MusicRevision; got != r.g.manifest.MusicRevision() {
		t.Errorf("revision = %q", got)
	}
}

func TestClassWithNothingHeldIsLeftOut(t *testing.T) {
	r := newRig(t)
	m := r.g.track(3, 1, "one")
	delete(r.g.data, m.ID)
	r.g.set(nil, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{m}})
	if err := r.a.Once(context.Background()); err == nil {
		t.Fatal("no error")
	}
	wantContent(t, r.conf(), "")
}

func TestNoRevisionWhenTheClassFileCannotBeWritten(t *testing.T) {
	r := newRig(t)
	r.g.set(nil, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{r.g.track(3, 1, "one")}})
	write(t, filepath.Join(r.conf(), "in-the-way"), "x")
	if err := r.a.Once(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if got := r.g.report(t).MusicRevision; got != "" {
		t.Errorf("revision = %q", got)
	}
}

func TestErrorAnswersDeleteNothing(t *testing.T) {
	r := newRig(t)
	p, m := r.g.prompt(1, "hello"), r.g.track(3, 2, "music")
	r.g.set([]sounds.File{p}, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{m}})
	r.once(t)
	conf, _ := os.ReadFile(r.conf())
	reports := len(r.g.reports)
	fails := func(name string) {
		t.Helper()
		if err := r.a.Once(context.Background()); err == nil {
			t.Errorf("%s: no error", name)
		}
		wantContent(t, r.prompt(p), "hello")
		wantContent(t, r.track(m), "music")
		wantContent(t, r.conf(), string(conf))
		if len(r.g.reports) != reports {
			t.Errorf("%s: reported", name)
		}
	}
	r.g.status = http.StatusServiceUnavailable
	fails("503")
	r.g.status = 0
	r.a.cfg.Token = "wrong"
	fails("401")
	r.a.cfg.Token = testToken
	for _, body := range []string{
		`{"prompts":[],"classes":[`, `{}`, `null`, `{"prompts":[]}`, `{"prompts":null,"classes":null}`,
		`{"prompts":[],"classes":[]}<html>`,
	} {
		r.g.body = body
		fails(body)
	}
}

func TestBadHashKeepsTheOldFile(t *testing.T) {
	r := newRig(t)
	p := r.g.prompt(1, "hello")
	r.g.set([]sounds.File{p})
	r.once(t)
	p2 := r.g.prompt(1, "goodbye")
	r.g.data[p2.ID] = []byte("corrupt")
	r.g.set([]sounds.File{p2})
	if err := r.a.Once(context.Background()); err == nil {
		t.Fatal("no error")
	}
	wantContent(t, r.prompt(p), "hello")
	if got := r.g.report(t).Held[p.Path]; got == p2.SHA256 {
		t.Error("reported as held at the new hash")
	}
	entries, _ := os.ReadDir(filepath.Dir(r.prompt(p)))
	if len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
}

func TestTraversalIsRefused(t *testing.T) {
	r := newRig(t)
	good := r.g.prompt(1, "hello")
	r.g.set([]sounds.File{good})
	r.once(t)
	track := r.g.track(3, 2, "music")
	hex32 := strings.Repeat("a", 32)
	bad := func(path string) sounds.File { f := good; f.Path = path; return f }
	class := func(name string, path string) sounds.Manifest {
		return sounds.Manifest{Prompts: []sounds.File{}, Classes: []sounds.Class{{Name: name, Files: []sounds.File{bad(path)}}}}
	}
	prompts := func(files ...sounds.File) sounds.Manifest {
		return sounds.Manifest{Prompts: files, Classes: []sounds.Class{}}
	}
	other := r.g.prompt(9, "other")
	cases := []sounds.Manifest{
		prompts(other, bad("../../x")),
		prompts(bad("t001/../../x")),
		prompts(bad("/etc/passwd")),
		prompts(bad("t001/" + hex32 + ".wav16\n")),
		prompts(bad(track.Path)),
		class("echopbx-t001-m3", good.Path),
		class("echopbx-t001-m3", "echopbx-t001-m4/"+hex32+".wav16"),
		class("echopbx-t001-m3]\n[default", "echopbx-t001-m3/"+hex32+".wav16"),
		{Prompts: []sounds.File{}, Classes: []sounds.Class{{Name: "default"}}},
	}
	for _, manifest := range cases {
		r.g.manifest = manifest
		if err := r.a.Once(context.Background()); err == nil {
			t.Errorf("accepted %+v", manifest)
		}
		wantContent(t, r.prompt(good), "hello")
		wantGone(t, r.prompt(other))
	}
	wantGone(t, filepath.Join(r.sounds, "..", "x"))
	wantGone(t, filepath.Join(r.sounds, "..", "..", "x"))
}

func TestForeignFilesSurvive(t *testing.T) {
	r := newRig(t)
	keep := []string{
		filepath.Join(r.sounds, "notes.txt"),
		filepath.Join(r.sounds, "t001", "notes.txt"),
		filepath.Join(r.sounds, "custom", strings.Repeat("a", 32)+".wav16"),
		filepath.Join(r.sounds, strings.Repeat("b", 32)+".wav16"),
		filepath.Join(r.state, "keep.conf"),
		filepath.Join(r.state, "music", "default", strings.Repeat("c", 32)+".wav16"),
		filepath.Join(r.state, "music", "echopbx-t001-m3", "song.wav"),
	}
	for _, path := range keep {
		write(t, path, "mine")
	}
	stale := []string{
		filepath.Join(r.sounds, ".tmp-1"),
		filepath.Join(r.sounds, "t001", ".tmp-1"),
		filepath.Join(r.sounds, "t002", strings.Repeat("d", 32)+".wav16"),
		filepath.Join(r.state, ".tmp-1"),
		filepath.Join(r.state, "music", ".tmp-1"),
		filepath.Join(r.state, "music", "echopbx-t001-m3", ".tmp-1"),
		filepath.Join(r.state, "music", "echopbx-t001-m3", strings.Repeat("e", 32)+".wav16"),
	}
	for _, path := range stale {
		write(t, path, "stale")
	}
	r.once(t)
	for _, path := range keep {
		wantContent(t, path, "mine")
	}
	for _, path := range stale {
		wantGone(t, path)
	}
}

func TestSymlinksAreNotFollowed(t *testing.T) {
	r := newRig(t)
	outside := t.TempDir()
	victim := filepath.Join(outside, strings.Repeat("a", 32)+".wav16")
	write(t, victim, "outside")
	target := filepath.Join(outside, "target")
	write(t, target, "outside")
	p, m := r.g.prompt(1, "hello"), r.g.track(3, 2, "music")
	link := func(to, at string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}
	link(outside, filepath.Join(r.sounds, "t002"))
	link(outside, filepath.Join(r.state, "music"))
	link(target, r.prompt(p))
	link(target, r.conf())
	r.g.set([]sounds.File{p}, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{m}})
	if err := r.a.Once(context.Background()); err == nil {
		t.Error("writing under a linked directory is no error")
	}
	wantContent(t, victim, "outside")
	wantContent(t, target, "outside")
	wantContent(t, r.prompt(p), "hello")
	wantGone(t, filepath.Join(outside, "echopbx-t001-m3"))
	if info, err := os.Lstat(r.conf()); err != nil || !info.Mode().IsRegular() {
		t.Errorf("class file: %v, %v", info, err)
	}
	if got := r.g.report(t).MusicRevision; got != "" {
		t.Errorf("revision = %q", got)
	}
}

func TestReadableWhateverTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	r := newRig(t)
	p, m := r.g.prompt(1, "hello"), r.g.track(3, 2, "music")
	r.g.set([]sounds.File{p}, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{m}})
	r.once(t)
	check := func() {
		t.Helper()
		for path, mode := range map[string]os.FileMode{
			r.sounds: 0o755, filepath.Dir(r.prompt(p)): 0o755, r.prompt(p): 0o644,
			r.state: 0o755, filepath.Join(r.state, "music"): 0o755, filepath.Dir(r.track(m)): 0o755,
			r.track(m): 0o644, r.conf(): 0o644,
		} {
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != mode {
				t.Errorf("%s: %v %v, want %o", path, info.Mode().Perm(), err, mode)
			}
		}
	}
	check()
	for _, path := range []string{filepath.Dir(r.prompt(p)), r.prompt(p), r.conf()} {
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.once(t)
	check()
}

func TestPlainHTTPRefused(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://pbx.example.com":    true,
		"http://localhost:8080":      true,
		"http://127.0.0.1:8080":      true,
		"http://[::1]:8080":          true,
		"http://pbx.example.com":     false,
		"http://192.168.1.10":        false,
		"http://127.0.0.1.nip.io":    false,
		"http://localhost@evil.test": false,
		"ftp://localhost":            false,
		"pbx.example.com":            false,
		"":                           false,
	} {
		_, err := New(Config{URL: url, Token: testToken}, nil)
		if (err == nil) != ok {
			t.Errorf("%q: %v", url, err)
		}
	}
	if _, err := New(Config{URL: "https://pbx.example.com"}, nil); err == nil {
		t.Error("no token accepted")
	}
}

func TestDefaults(t *testing.T) {
	a, err := New(Config{URL: "https://pbx.example.com", Token: testToken}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := a.cfg
	if c.SoundsDir != "/var/lib/asterisk/sounds/echopbx" || c.StateDir != "/var/lib/asterisk/echopbx" || c.ConfStateDir != c.StateDir || c.Every.Seconds() != 5 {
		t.Errorf("config = %+v", c)
	}
}

// The token is never carried to wherever the gateway redirects.
func TestRedirectsAreNotFollowed(t *testing.T) {
	var followed bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer target.Close()
	server := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer server.Close()
	dir := t.TempDir()
	a, err := New(Config{URL: server.URL, Token: testToken, SoundsDir: dir, StateDir: dir}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Once(context.Background()); err == nil || followed {
		t.Errorf("err %v, followed %v", err, followed)
	}
}

// A new set of tracks that cannot be fetched must not silence the class.
func TestAFailedReplacementKeepsTheOldMusic(t *testing.T) {
	r := newRig(t)
	old := r.g.track(3, 1, "old")
	r.g.set(nil, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{old}})
	r.once(t)
	conf, _ := os.ReadFile(r.conf())
	next := r.g.track(3, 2, "new")
	delete(r.g.data, next.ID)
	r.g.set(nil, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{next}})
	for range 2 {
		if err := r.a.Once(context.Background()); err == nil {
			t.Fatal("no error")
		}
		wantContent(t, r.track(old), "old")
		wantContent(t, r.conf(), string(conf))
		if got := r.g.report(t).MusicRevision; got != "" {
			t.Errorf("revision = %q", got)
		}
	}
	r.g.data[next.ID] = []byte("new")
	r.once(t)
	wantContent(t, r.track(next), "new")
	wantGone(t, r.track(old))
}

func TestClassWithoutTracksIsRefused(t *testing.T) {
	r := newRig(t)
	m := r.g.track(3, 1, "one")
	r.g.set(nil, sounds.Class{Name: "echopbx-t001-m3", Files: []sounds.File{m}})
	r.once(t)
	for _, files := range []string{``, `,"files":null`, `,"files":[]`} {
		r.g.body = `{"prompts":[],"classes":[{"name":"echopbx-t001-m3"` + files + `}]}`
		if err := r.a.Once(context.Background()); err == nil {
			t.Errorf("accepted %q", files)
		}
		wantContent(t, r.track(m), "one")
	}
}

func TestImplausibleSizeIsRefused(t *testing.T) {
	r := newRig(t)
	good := r.g.prompt(1, "hello")
	r.g.set([]sounds.File{good})
	r.once(t)
	for _, size := range []int{0, -1, sounds.MaxUpload + 1} {
		bad := r.g.prompt(2, "other")
		bad.Bytes = size
		r.g.set([]sounds.File{bad})
		if err := r.a.Once(context.Background()); err == nil {
			t.Errorf("accepted %d bytes", size)
		}
		wantContent(t, r.prompt(good), "hello")
		wantGone(t, r.prompt(bad))
	}
}

func TestDownloadIsCappedAtTheListedSize(t *testing.T) {
	r := newRig(t)
	p := r.g.prompt(1, "longer than listed")
	p.Bytes = 6
	r.g.set([]sounds.File{p})
	if err := r.a.Once(context.Background()); err == nil {
		t.Fatal("no error")
	}
	wantGone(t, r.prompt(p))
}
