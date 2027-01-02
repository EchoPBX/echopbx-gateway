//go:build asterisk

// The sound library on a real Asterisk: the sync program writes into the
// directories the PBX mounts, and the phone's end of each call is recorded to
// hear which tone arrives. The test PBX has its own default music, so packets
// alone would not tell a tenant's sound from a missing one.
package asterisk_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	gatewayari "github.com/EchoPBX/echopbx-gateway/internal/ari"
	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
	"github.com/EchoPBX/echopbx-gateway/internal/soundsync"
	"go.uber.org/zap"
)

// The tones, far enough apart to be told from each other and heard over ulaw.
const (
	toneA = 700
	toneB = 1300
	toneC = 2100
)

// heldClass is the moh_suggest of echopbx_2011 in pbx/pjsip.conf.
var heldClass = sounds.ClassName(1, 7)

type sound struct {
	id   string
	tone int
}

var (
	soundA = sound{"0a000000000000000000000000000001", toneA}
	soundB = sound{"0b000000000000000000000000000002", toneB}
	soundC = sound{"0c000000000000000000000000000003", toneC}
)

// wav16 is six seconds of a tone, as the gateway stores an upload.
func wav16(t *testing.T, tone int) []byte {
	t.Helper()
	const rate, n = 16000, 6 * 16000
	raw := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	binary.LittleEndian.PutUint32(raw[4:], 36+2*n)
	binary.LittleEndian.PutUint32(raw[40:], 2*n)
	for i := range n {
		v := int16(12000 * math.Sin(2*math.Pi*float64(tone)*float64(i)/rate))
		raw = binary.LittleEndian.AppendUint16(raw, uint16(v))
	}
	out, _, err := sounds.Normalize(raw)
	must(t, err)
	return out
}

// library is the gateway's side of the sync, and the agent and ARI client that
// bring what it lists to the PBX.
type library struct {
	t     *testing.T
	agent *soundsync.Agent
	ari   *gatewayari.Client

	mu       sync.Mutex
	manifest sounds.Manifest
	audio    map[string][]byte
	report   sounds.Report
}

func newLibrary(t *testing.T, l *lab) *library {
	t.Helper()
	lib := &library{t: t, audio: map[string][]byte{}, manifest: emptyManifest()}
	server := httptest.NewServer(http.HandlerFunc(lib.serve))
	t.Cleanup(server.Close)

	soundsDir, err := filepath.Abs("synced/sounds")
	must(t, err)
	stateDir, err := filepath.Abs("synced/state")
	must(t, err)
	lib.agent, err = soundsync.New(soundsync.Config{
		URL: server.URL, Token: secret, SoundsDir: soundsDir, StateDir: stateDir,
		ConfStateDir: "/var/lib/asterisk/echopbx",
	}, nil)
	must(t, err)
	cfg := &config.Config{}
	cfg.ARI.URL, cfg.ARI.Username, cfg.ARI.Password, cfg.ARI.App = l.pbx.base, secret, secret, app
	lib.ari, err = gatewayari.NewClient(cfg, zap.NewNop(), nil)
	must(t, err)

	// Every test starts and leaves with no tenant sounds, and the committed
	// placeholder as it was: empty.
	clean := func() {
		lib.publish(emptyManifest())
		for _, dir := range []string{"synced/sounds/t001", "synced/state/music"} {
			must(t, os.RemoveAll(dir))
		}
	}
	clean()
	t.Cleanup(clean)
	return lib
}

func emptyManifest() sounds.Manifest {
	return sounds.Manifest{Prompts: []sounds.File{}, Classes: []sounds.Class{}}
}

func (lib *library) serve(w http.ResponseWriter, r *http.Request) {
	lib.mu.Lock()
	defer lib.mu.Unlock()
	switch {
	case r.URL.Path == "/v1/sync/sounds":
		_ = json.NewEncoder(w).Encode(lib.manifest)
	case r.URL.Path == "/v1/sync/sounds/report":
		lib.report = sounds.Report{}
		if err := json.NewDecoder(r.Body).Decode(&lib.report); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		data, ok := lib.audio[path.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}
}

func (lib *library) file(s sound, name string) sounds.File {
	data := wav16(lib.t, s.tone)
	sum := sha256.Sum256(data)
	lib.mu.Lock()
	lib.audio[s.id] = data
	lib.mu.Unlock()
	return sounds.File{ID: s.id, Path: name, SHA256: hex.EncodeToString(sum[:]), Bytes: len(data)}
}

func (lib *library) prompt(s sound) sounds.File { return lib.file(s, sounds.PromptFile(1, s.id)) }

func (lib *library) class(key int, tracks ...sound) sounds.Class {
	c := sounds.Class{Name: sounds.ClassName(1, key)}
	for _, s := range tracks {
		c.Files = append(c.Files, lib.file(s, sounds.TrackFile(1, key, s.id)))
	}
	return c
}

// publish syncs the manifest to the PBX and reloads its music, as the gateway
// does once the sync program reports the new revision.
func (lib *library) publish(m sounds.Manifest) {
	lib.t.Helper()
	lib.mu.Lock()
	lib.manifest = m
	lib.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	must(lib.t, lib.agent.Once(ctx))
	lib.mu.Lock()
	revision := lib.report.MusicRevision
	lib.mu.Unlock()
	if revision != m.MusicRevision() {
		lib.t.Fatalf("the sync did not report the music as complete: %q", revision)
	}
	must(lib.t, lib.ari.ReloadMusic(ctx))
}

func (lib *library) classes(c ...sounds.Class) {
	lib.t.Helper()
	m := emptyManifest()
	m.Classes = append(m.Classes, c...)
	lib.publish(m)
}

// ---- hearing ----

// phoneCall places a call that the phone's own application holds, so that what
// it receives can be recorded.
func (l *lab) phoneCall(t *testing.T, ev *events, account, number string) channel {
	t.Helper()
	from := ev.mark()
	var c channel
	l.phone.call(t, "POST", "/channels", url.Values{
		"endpoint": {"PJSIP/" + number + "@" + account}, "app": {"phone"}, "appArgs": {"caller"},
	}, &c)
	ev.wait(t, from, "the call to be answered", about("StasisStart", c.ID))
	return c
}

var recordings int

// record returns a second and a half of what a phone channel receives, as 8 kHz
// samples.
func (l *lab) record(t *testing.T, ev *events, c channel) []float64 {
	t.Helper()
	time.Sleep(500 * time.Millisecond) // let the last change reach the phone
	recordings++
	name := fmt.Sprintf("heard-%d-%d", time.Now().UnixNano(), recordings)
	from := ev.mark()
	l.phone.call(t, "POST", "/channels/"+url.PathEscape(c.ID)+"/record",
		url.Values{"name": {name}, "format": {"wav"}}, nil)
	time.Sleep(1500 * time.Millisecond)
	l.phone.call(t, "POST", "/recordings/live/"+name+"/stop", nil, nil)
	ev.wait(t, from, "the recording to finish", func(e event) bool { return e.Type == "RecordingFinished" })

	req, err := http.NewRequest("GET", l.phone.base+"/ari/recordings/stored/"+name+"/file", nil)
	must(t, err)
	req.SetBasicAuth(secret, secret)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	must(t, err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	must(t, err)
	l.phone.call(t, "DELETE", "/recordings/stored/"+name, nil, nil)
	at := bytes.Index(data, []byte("data"))
	if res.StatusCode != http.StatusOK || at < 0 {
		t.Fatalf("recording: HTTP %d, %d bytes", res.StatusCode, len(data))
	}
	var out []float64
	for i := at + 8; i+1 < len(data); i += 2 {
		out = append(out, float64(int16(binary.LittleEndian.Uint16(data[i:]))))
	}
	return out
}

// share is how much of the recording's energy is at one frequency.
func share(samples []float64, tone int) float64 {
	const block = 800 // a tenth of a second at 8 kHz, so gaps do no harm
	coeff := 2 * math.Cos(2*math.Pi*float64(tone)/8000)
	var at, total float64
	for start := 0; start+block <= len(samples); start += block {
		var s1, s2 float64
		for _, v := range samples[start : start+block] {
			s1, s2 = v+coeff*s1-s2, s1
			total += v * v
		}
		at += (s1*s1 + s2*s2 - coeff*s1*s2) * 2 / block
	}
	if total == 0 {
		return 0
	}
	return at / total
}

// heardTone says which of the test tones a recording is mostly made of: 0 for
// other audio (the default music), -1 for silence or nothing.
func heardTone(samples []float64) int {
	var energy float64
	for _, v := range samples {
		energy += v * v
	}
	if len(samples) < 4000 || math.Sqrt(energy/float64(len(samples))) < 50 {
		return -1
	}
	for _, tone := range []int{toneA, toneB, toneC} {
		if share(samples, tone) > 0.6 {
			return tone
		}
	}
	return 0
}

func (l *lab) hears(t *testing.T, ev *events, c channel, what string, want int) {
	t.Helper()
	got := heardTone(l.record(t, ev, c))
	if got != want {
		t.Fatalf("%s: heard %s, want %s", what, toneName(got), toneName(want))
	}
}

func toneName(tone int) string {
	switch tone {
	case -1:
		return "silence"
	case 0:
		return "other audio (not a test tone)"
	}
	return fmt.Sprintf("the %d Hz tone", tone)
}

// musicCaller is a caller the application holds: the phone's end and the PBX's.
func (l *lab) musicCaller(t *testing.T, pbx, phone *events) (channel, channel) {
	t.Helper()
	from := pbx.mark()
	end := l.phoneCall(t, phone, "caller", "100")
	return end, pbx.wait(t, from, "the caller to reach the application", stasisStart("caller")).Channel
}

func soundLab(t *testing.T) (*lab, *library, *events, *events) {
	t.Helper()
	l := newLab(t)
	lib := newLibrary(t, l)
	return l, lib, listen(t, l.pbx), listenApp(t, l.phone, "phone")
}

// ---- tests ----

func TestUploadedPromptPlays(t *testing.T) {
	l, lib, ev, phones := soundLab(t)
	m := emptyManifest()
	m.Prompts = append(m.Prompts, lib.prompt(soundA))
	lib.publish(m)
	phone, caller := l.musicCaller(t, ev, phones)

	from := ev.mark()
	l.pbx.call(t, "POST", "/channels/"+caller.ID+"/play/uploaded",
		url.Values{"media": {"sound:" + sounds.PromptName(1, soundA.id)}}, nil)
	l.hears(t, phones, phone, "the uploaded prompt", toneA)
	done := ev.wait(t, from, "PlaybackFinished", func(e event) bool {
		return e.Type == "PlaybackFinished" && e.Playback.ID == "uploaded"
	})
	if done.Playback.State != "done" {
		t.Fatalf("the prompt finished as %q, want done", done.Playback.State)
	}
}

func TestQueueMusicFromACollection(t *testing.T) {
	l, lib, ev, phones := soundLab(t)
	// Two classes, so that a wrong one is heard as the wrong tone.
	lib.classes(lib.class(1, soundA), lib.class(2, soundB))
	phone, caller := l.musicCaller(t, ev, phones)
	for _, c := range []struct{ key, tone int }{{2, toneB}, {1, toneA}} {
		must(t, lib.ari.StartMOH(context.Background(), caller.ID, sounds.ClassName(1, c.key)))
		l.hears(t, phones, phone, sounds.ClassName(1, c.key), c.tone)
		must(t, lib.ari.StopMOH(context.Background(), caller.ID))
	}
}

func TestHeldCallHearsTenantMusic(t *testing.T) {
	l, lib, _, phones := soundLab(t)
	lib.classes(lib.class(7, soundC))
	if heldClass != "echopbx-t001-m7" {
		t.Fatalf("pbx/pjsip.conf names another class than %s", heldClass)
	}
	eventually(t, "the phone with hold music to be registered", func() bool {
		return l.deviceState(t, "echopbx_2011") == "NOT_INUSE"
	})
	other := l.phoneCall(t, phones, "caller", "103")
	var held channel
	eventually(t, "the called phone to be answered", func() bool {
		calls := l.phone.channelsOf(t, "echopbx_2011")
		if len(calls) != 1 || calls[0].State != "Up" {
			return false
		}
		held = calls[0]
		return true
	})
	l.hears(t, phones, other, "before the hold", -1)

	from := phones.mark()
	if res := amiAction(t, l.phoneAMI, "Action", "Redirect", "Channel", held.Name, "Context", "hold", "Exten", "s", "Priority", "1"); res["Response"] != "Success" {
		t.Fatalf("redirect: %v", res)
	}
	phones.wait(t, from, "the holding phone in the application", about("StasisStart", held.ID))
	holdPath := "/channels/" + url.PathEscape(held.ID) + "/hold"
	l.phone.call(t, "POST", holdPath, nil, nil)
	l.hears(t, phones, other, "on hold", toneC)
	l.phone.call(t, "DELETE", holdPath, nil, nil)
	l.hears(t, phones, other, "off hold", -1)
}

func TestReloadWhileCallerWaits(t *testing.T) {
	l, lib, ev, phones := soundLab(t)
	first := lib.class(1, soundA)
	lib.classes(first)
	phone, caller := l.musicCaller(t, ev, phones)
	must(t, lib.ari.StartMOH(context.Background(), caller.ID, first.Name))
	l.hears(t, phones, phone, "before the reload", toneA)

	lib.classes(first, lib.class(2, soundB))
	l.hears(t, phones, phone, "after a reload that adds a class", toneA)

	// And the added class is usable without a restart.
	other, second := l.musicCaller(t, ev, phones)
	must(t, lib.ari.StartMOH(context.Background(), second.ID, sounds.ClassName(1, 2)))
	l.hears(t, phones, other, "the class added by the reload", toneB)
}

// A collection whose tracks change keeps its line in the class file, which must
// not stop Asterisk from reading the new tracks.
func TestReloadLoadsChangedTracks(t *testing.T) {
	l, lib, ev, phones := soundLab(t)
	lib.classes(lib.class(1, soundA))
	phone, caller := l.musicCaller(t, ev, phones)
	name := sounds.ClassName(1, 1)
	must(t, lib.ari.StartMOH(context.Background(), caller.ID, name))
	l.hears(t, phones, phone, "the first track", toneA)
	must(t, lib.ari.StopMOH(context.Background(), caller.ID))

	// Same class, another track: the first one's file is deleted.
	lib.classes(lib.class(1, soundB))
	next, second := l.musicCaller(t, ev, phones)
	must(t, lib.ari.StartMOH(context.Background(), second.ID, name))
	l.hears(t, phones, next, "a new caller after the track changed", toneB)
	must(t, lib.ari.StartMOH(context.Background(), caller.ID, name))
	l.hears(t, phones, phone, "the earlier caller after the track changed", toneB)
}

func TestRemovedClassIsDropped(t *testing.T) {
	l, lib, ev, phones := soundLab(t)
	stays, goes := lib.class(1, soundA), lib.class(2, soundB)
	lib.classes(stays, goes)
	phone, caller := l.musicCaller(t, ev, phones)
	must(t, lib.ari.StartMOH(context.Background(), caller.ID, goes.Name))
	l.hears(t, phones, phone, "before the removal", toneB)
	must(t, lib.ari.StopMOH(context.Background(), caller.ID))

	lib.classes(stays)
	if _, err := os.Stat(filepath.Join("synced/state/music", goes.Name, soundB.id+".wav16")); !os.IsNotExist(err) {
		t.Fatalf("the removed class's track is still there: %v", err)
	}
	// An unknown class falls back to the default music; one Asterisk still held,
	// with its files gone, would be silent.
	must(t, lib.ari.StartMOH(context.Background(), caller.ID, goes.Name))
	l.hears(t, phones, phone, "the removed class", 0)
	must(t, lib.ari.StopMOH(context.Background(), caller.ID))
	must(t, lib.ari.StartMOH(context.Background(), caller.ID, stays.Name))
	l.hears(t, phones, phone, "the class that stays", toneA)
}
