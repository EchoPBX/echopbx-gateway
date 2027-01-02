package httpserver

import (
	"encoding/binary"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
)

// testWAV is a valid upload with an extra chunk that normalising drops.
func testWAV(samples int) string {
	le := binary.LittleEndian
	format := le.AppendUint16(nil, 1)
	format = le.AppendUint16(format, 1)
	format = le.AppendUint32(format, 16000)
	format = le.AppendUint32(format, 32000)
	format = le.AppendUint16(format, 2)
	format = le.AppendUint16(format, 16)
	data := make([]byte, samples*2)
	for i := range data {
		data[i] = byte(i % 251)
	}
	body := []byte("WAVE")
	for _, c := range []struct {
		id   string
		body []byte
	}{{"fmt ", format}, {"LIST", []byte("abcd")}, {"data", data}} {
		body = append(body, c.id...)
		body = le.AppendUint32(body, uint32(len(c.body)))
		body = append(body, c.body...)
	}
	out := le.AppendUint32([]byte("RIFF"), uint32(len(body)))
	return string(append(out, body...))
}

func soundsURL(name, kind, collection string) string {
	q := url.Values{"name": {name}, "kind": {kind}}
	if collection != "" {
		q.Set("collection", collection)
	}
	return "/v1/sounds?" + q.Encode()
}

func decodeBody[T any](w *contextWorld, body string) T {
	w.t.Helper()
	var out T
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		w.t.Fatalf("%v: %s", err, body)
	}
	return out
}

func (w *contextWorld) addSound(who person, tenantID, name string) soundView {
	w.t.Helper()
	return decodeBody[soundView](w, w.want(201, who, "POST", soundsURL(name, "prompt", ""), tenantID, testWAV(16000)))
}

func (w *contextWorld) addCollection(who person, tenantID, name string) collectionView {
	w.t.Helper()
	return decodeBody[collectionView](w, w.want(201, who, "POST", "/v1/music", tenantID, `{"name":"`+name+`"}`))
}

// The console says how to set the sync up, which starts with the token when there is none.
func TestSoundListSaysWhetherSyncIsConfigured(t *testing.T) {
	w := queueWorld(t)
	w.srv.cfg.Sync.Token = strings.Repeat("s", config.MinSyncToken)
	if list := w.want(200, w.alice, "GET", "/v1/sounds", w.a, ""); !strings.Contains(list, `"configured":true`) {
		t.Errorf("list: %s", list)
	}
}

func TestUploadAndPlayBack(t *testing.T) {
	w := queueWorld(t)
	raw := testWAV(24000)
	want, _, err := sounds.Normalize([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	s := decodeBody[soundView](w, w.want(201, w.alice, "POST", soundsURL(" Welcome ", "prompt", ""), w.a, raw))
	if s.ID == "" || s.Name != "Welcome" || s.Kind != "prompt" || s.CollectionID != "" || s.Seconds != 1.5 || s.Ref != sounds.PromptName(1, s.ID) || s.Ready {
		t.Errorf("view: %+v", s)
	}
	audio := "/v1/sounds/" + s.ID + "/audio"
	got := w.do(w.alice, "GET", audio, w.a, "")
	if got.Code != 200 || got.Header().Get("Content-Type") != "audio/wav" || got.Body.String() != string(want) {
		t.Errorf("playback: %d %s %d bytes, want %d", got.Code, got.Header().Get("Content-Type"), got.Body.Len(), len(want))
	}

	list := w.want(200, w.alice, "GET", "/v1/sounds", w.a, "")
	if !strings.Contains(list, s.ID) || !strings.Contains(list, `"sync":{"connected":false,"configured":false}`) {
		t.Errorf("list: %s", list)
	}

	next := testWAV(32000)
	replaced := decodeBody[soundView](w, w.want(200, w.alice, "PUT", audio, w.a, next))
	if replaced.ID != s.ID || replaced.Seconds != 2 || replaced.Name != "Welcome" {
		t.Errorf("replaced: %+v", replaced)
	}
	wantNext, _, _ := sounds.Normalize([]byte(next))
	if got := w.want(200, w.alice, "GET", audio, w.a, ""); got != string(wantNext) {
		t.Error("the old audio is still served")
	}
	renamed := decodeBody[soundView](w, w.want(200, w.alice, "PATCH", "/v1/sounds/"+s.ID, w.a, `{"name":"Greeting"}`))
	if renamed.Name != "Greeting" || renamed.ID != s.ID {
		t.Errorf("renamed: %+v", renamed)
	}

	// Another tenant reaches none of it.
	w.want(404, w.bob, "GET", audio, w.b, "")
	w.want(404, w.bob, "PUT", audio, w.b, next)
	w.want(404, w.bob, "PATCH", "/v1/sounds/"+s.ID, w.b, `{"name":"Mine"}`)
	w.want(404, w.bob, "DELETE", "/v1/sounds/"+s.ID, w.b, "")
	w.want(403, w.bob, "GET", audio, w.a, "")
	if got := w.want(200, w.bob, "GET", "/v1/sounds", w.b, ""); !strings.Contains(got, `"sounds":[]`) {
		t.Errorf("tenant b: %s", got)
	}

	w.want(204, w.alice, "DELETE", "/v1/sounds/"+s.ID, w.a, "")
	w.want(404, w.alice, "GET", audio, w.a, "")
}

func TestUploadedMusicAndCollections(t *testing.T) {
	w := queueWorld(t)
	c := w.addCollection(w.alice, w.a, "Hold")
	key := w.value(`SELECT key::text FROM music_collections`)
	if c.Name != "Hold" || c.Tracks != 0 || c.Class != "echopbx-t001-m"+key || c.Ready {
		t.Errorf("collection: %+v", c)
	}
	track := decodeBody[soundView](w, w.want(201, w.alice, "POST", soundsURL("Song", "music", c.ID), w.a, testWAV(16000)))
	if track.Kind != "music" || track.CollectionID != c.ID || track.Ref != "" {
		t.Errorf("track: %+v", track)
	}
	renamed := decodeBody[collectionView](w, w.want(200, w.alice, "PUT", "/v1/music/"+c.ID, w.a, `{"name":"Jazz"}`))
	if renamed.Name != "Jazz" || renamed.Tracks != 1 || renamed.Class != c.Class {
		t.Errorf("renamed: %+v", renamed)
	}
	got := w.want(200, w.alice, "GET", "/v1/music", w.a, "")
	if !strings.Contains(got, c.ID) || !strings.Contains(got, `"holdMusic":""`) {
		t.Errorf("music: %s", got)
	}

	w.want(404, w.bob, "PUT", "/v1/music/"+c.ID, w.b, `{"name":"Mine"}`)
	w.want(404, w.bob, "DELETE", "/v1/music/"+c.ID, w.b, "")
	w.want(404, w.bob, "POST", soundsURL("Song", "music", c.ID), w.b, testWAV(10))
	if got := w.want(200, w.bob, "GET", "/v1/music", w.b, ""); !strings.Contains(got, `"collections":[]`) {
		t.Errorf("tenant b: %s", got)
	}
	w.want(204, w.alice, "DELETE", "/v1/music/"+c.ID, w.a, "")
	w.want(404, w.alice, "GET", "/v1/sounds/"+track.ID+"/audio", w.a, "")
}

func TestUploadRefusals(t *testing.T) {
	w := queueWorld(t)
	c := w.addCollection(w.alice, w.a, "Hold")
	good := testWAV(100)
	post := soundsURL("x", "prompt", "")
	w.want(400, w.alice, "POST", post, w.a, "not audio")
	w.want(413, w.alice, "POST", post, w.a, strings.Repeat("a", sounds.MaxUpload+1))
	for _, target := range []string{
		soundsURL("", "prompt", ""),
		soundsURL("   ", "prompt", ""),
		soundsURL(strings.Repeat("a", 81), "prompt", ""),
		soundsURL("a\x00b", "prompt", ""),
		soundsURL("x", "music", ""),
		soundsURL("x", "prompt", c.ID),
		soundsURL("x", "video", ""),
		soundsURL("x", "", ""),
	} {
		w.want(400, w.alice, "POST", target, w.a, good)
	}
	w.want(404, w.alice, "POST", soundsURL("x", "music", "nope"), w.a, good)
	for _, body := range []string{`{"name":""}`, `{"name":"` + strings.Repeat("a", 81) + `"}`, `{"name":"x","key":1}`, `nope`} {
		w.want(400, w.alice, "POST", "/v1/music", w.a, body)
	}
	if got := w.value(`SELECT count(*)::text FROM sounds`); got != "0" {
		t.Errorf("stored: %s", got)
	}

	s := w.addSound(w.alice, w.a, "Welcome")
	w.want(400, w.alice, "PUT", "/v1/sounds/"+s.ID+"/audio", w.a, "not audio")
	w.want(413, w.alice, "PUT", "/v1/sounds/"+s.ID+"/audio", w.a, strings.Repeat("a", sounds.MaxUpload+1))
	w.want(400, w.alice, "PATCH", "/v1/sounds/"+s.ID, w.a, `{"name":" "}`)

	// A full library refuses another file and says why.
	w.exec(`UPDATE sounds SET bytes=$1`, sounds.TenantQuota)
	if got := w.want(409, w.alice, "POST", post, w.a, good); !strings.Contains(got, "500 MB") {
		t.Errorf("quota: %s", got)
	}
}

func TestDuplicateNameIs409(t *testing.T) {
	w := queueWorld(t)
	w.addSound(w.alice, w.a, "Welcome")
	other := w.addSound(w.alice, w.a, "Other")
	w.want(409, w.alice, "POST", soundsURL("Welcome", "prompt", ""), w.a, testWAV(10))
	w.want(409, w.alice, "PATCH", "/v1/sounds/"+other.ID, w.a, `{"name":"Welcome"}`)
	w.addSound(w.bob, w.b, "Welcome")

	hold := w.addCollection(w.alice, w.a, "Hold")
	jazz := w.addCollection(w.alice, w.a, "Jazz")
	w.want(409, w.alice, "POST", "/v1/music", w.a, `{"name":"Hold"}`)
	w.want(409, w.alice, "PUT", "/v1/music/"+jazz.ID, w.a, `{"name":"Hold"}`)
	w.want(201, w.alice, "POST", soundsURL("Song", "music", hold.ID), w.a, testWAV(10))
	w.want(409, w.alice, "POST", soundsURL("Song", "music", hold.ID), w.a, testWAV(10))
	// A track name is the collection's own, apart from the prompts'.
	w.want(201, w.alice, "POST", soundsURL("Song", "music", jazz.ID), w.a, testWAV(10))
	w.want(201, w.alice, "POST", soundsURL("Welcome", "music", hold.ID), w.a, testWAV(10))
}

func TestSoundPermissions(t *testing.T) {
	w := queueWorld(t)
	s := w.addSound(w.alice, w.a, "Welcome")
	c := w.addCollection(w.alice, w.a, "Hold")
	w.customRole("planner", "dialplans.manage")
	w.customRole("queuer", "queues.manage")
	w.customRole("librarian", "sounds.manage")
	planner := w.person("planner@example.test", w.a, "planner")
	queuer := w.person("queuer@example.test", w.a, "queuer")
	librarian := w.person("librarian@example.test", w.a, "librarian")
	agent := w.person("agent@example.test", w.a, "agent")

	audio := "/v1/sounds/" + s.ID + "/audio"
	reads := []string{"/v1/sounds", audio, "/v1/music"}
	changes := []struct{ method, target, body string }{
		{"POST", soundsURL("New", "prompt", ""), testWAV(10)},
		{"PUT", audio, testWAV(10)},
		{"PATCH", "/v1/sounds/" + s.ID, `{"name":"New"}`},
		{"DELETE", "/v1/sounds/" + s.ID, ""},
		{"POST", "/v1/music", `{"name":"New"}`},
		{"PUT", "/v1/music/" + c.ID, `{"name":"New"}`},
		{"DELETE", "/v1/music/" + c.ID, ""},
	}
	for _, who := range []person{planner, queuer} {
		for _, target := range reads {
			w.want(200, who, "GET", target, w.a, "")
		}
	}
	for _, change := range changes {
		for _, who := range []person{planner, queuer, agent} {
			w.want(403, who, change.method, change.target, w.a, change.body)
		}
		// Another site cannot make a signed-in browser change sounds.
		if got := w.from("https://evil.example", w.alice, change.method, change.target, w.a, change.body); got.Code != 403 {
			t.Errorf("foreign origin %s %s: %d", change.method, change.target, got.Code)
		}
	}
	for _, target := range reads {
		w.want(403, agent, "GET", target, w.a, "")
		w.want(401, person{}, "GET", target, w.a, "")
	}
	w.want(201, librarian, "POST", soundsURL("New", "prompt", ""), w.a, testWAV(10))
	w.want(200, librarian, "GET", "/v1/sounds", w.a, "")
	w.want(204, librarian, "DELETE", "/v1/music/"+c.ID, w.a, "")
}
