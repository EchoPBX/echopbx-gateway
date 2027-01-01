package queueasterisk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ari"
	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
	"go.uber.org/zap"
)

func parse(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTranslate(t *testing.T) {
	const ch = `"channel":{"id":"c1","name":"PJSIP/caller-0001","caller":{"name":"Ann","number":"600"},"dialplan":{"context":"echopbx-t001-flows","app_name":"Stasis"}}`
	for _, tc := range []struct {
		name, in string
		want     queue.Event // nil: nothing
	}{
		{"StasisStart", `{"type":"StasisStart","args":["queue","3","q1"],` + ch + `}`,
			queue.CallerEntered{Channel: queue.Channel{ID: "c1", Name: "PJSIP/caller-0001", Caller: "600", Context: "echopbx-t001-flows", InStasis: true}, Args: []string{"queue", "3", "q1"}}},
		{"StasisStart of a ring leg", `{"type":"StasisStart","args":["attempt","a-1"],` + ch + `}`,
			queue.MemberAnswered{AttemptID: "a-1", ChannelID: "c1"}},
		// A blind transfer out of our bridge: no arguments, and in place of another.
		{"StasisStart in place of another", `{"type":"StasisStart","args":[],"replace_channel":{"id":"c0"},` + ch + `}`,
			queue.ChannelReplaced{Old: "c0", New: queue.Channel{ID: "c1", Name: "PJSIP/caller-0001", Caller: "600", Context: "echopbx-t001-flows", InStasis: true}}},
		{"StasisEnd", `{"type":"StasisEnd",` + ch + `}`, queue.ChannelLeft{ID: "c1"}},
		{"ChannelDestroyed", `{"type":"ChannelDestroyed","cause":16,` + ch + `}`, queue.ChannelGone{ID: "c1"}},
		{"Dial answered", `{"type":"Dial","dialstatus":"ANSWER","caller":{"id":"c1"},"peer":{"id":"c2"}}`, queue.ChannelTalking{ID: "c1"}},
		{"Dial ringing", `{"type":"Dial","dialstatus":"RINGING","caller":{"id":"c1"},"peer":{"id":"c2"}}`, nil},
		{"Dial of an originated channel", `{"type":"Dial","dialstatus":"ANSWER","peer":{"id":"c2"}}`, nil},
		{"ChannelEnteredBridge", `{"type":"ChannelEnteredBridge","bridge":{"id":"b"},` + ch + `}`, nil},
		{"DeviceStateChanged", `{"type":"DeviceStateChanged","device_state":{"name":"PJSIP/echopbx_2001","state":"NOT_INUSE"}}`,
			queue.DeviceChanged{Endpoint: "echopbx_2001", State: queue.DeviceNotInUse}},
		{"DeviceStateChanged of another technology", `{"type":"DeviceStateChanged","device_state":{"name":"Custom:x","state":"INUSE"}}`, nil},
		{"fake event", `{"type":"StasisStart","ts":1}`, nil},
		{"not an event", `{"type":7}`, nil},
	} {
		got, ok := Translate(parse(t, tc.in))
		if ok != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %#v %v, want %#v", tc.name, got, ok, tc.want)
		}
	}
}

// fakeARI records requests and answers them from replies ("METHOD /path").
type fakeARI struct {
	mu       sync.Mutex
	requests []string
	replies  map[string][]reply // used in order; the last one stays
}

type reply struct {
	status int
	body   string
}

func newFakeARI(t *testing.T) (*Adapter, *fakeARI) {
	t.Helper()
	f := &fakeARI{replies: map[string][]reply{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		line := r.Method + " " + r.URL.EscapedPath()
		full := line
		if r.URL.RawQuery != "" {
			full += "?" + r.URL.Query().Encode()
		}
		f.requests = append(f.requests, full)
		q := f.replies[line]
		if len(q) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if len(q) > 1 {
			f.replies[line] = q[1:]
		}
		w.WriteHeader(q[0].status)
		_, _ = w.Write([]byte(q[0].body))
	}))
	t.Cleanup(srv.Close)
	cfg := &config.Config{}
	cfg.ARI.URL, cfg.ARI.Username, cfg.ARI.Password, cfg.ARI.App = srv.URL, "user", "ari-secret", "app"
	client, err := ari.NewClient(cfg, zap.NewNop(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return New(client, nil), f
}

func (f *fakeARI) on(line string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[line] = append(f.replies[line], reply{status, body})
}

func (f *fakeARI) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fakeARI) expect(t *testing.T, want ...string) {
	t.Helper()
	if got := f.seen(); !slices.Equal(got, want) {
		t.Fatalf("requests:\n %s\nwant:\n %s", strings.Join(got, "\n "), strings.Join(want, "\n "))
	}
	f.mu.Lock()
	f.requests = nil
	f.mu.Unlock()
}

func TestRingNamesTheChannelAfterTheAttempt(t *testing.T) {
	a, f := newFakeARI(t)
	f.on("POST /ari/channels", 200, `{"id":"echopbx-attempt-a-1"}`)
	id, err := a.Ring(context.Background(), "a-1", "echopbx_2001", "600", 15)
	if err != nil || id != "echopbx-attempt-a-1" {
		t.Fatalf("%q %v", id, err)
	}
	f.expect(t, "POST /ari/channels?app=app&appArgs=attempt%2Ca-1&callerId=600&channelId=echopbx-attempt-a-1&endpoint=PJSIP%2Fechopbx_2001&timeout=15")
}

// The attempt comes from the channel ID, so a restarted gateway still knows it.
func TestChannelsReportAttemptsAndStasis(t *testing.T) {
	a, f := newFakeARI(t)
	f.on("GET /ari/channels", 200, `[
		{"id":"c1","name":"PJSIP/caller-1","caller":{"number":"600"},"dialplan":{"context":"echopbx-t001-flows","app_name":"Stasis"}},
		{"id":"c2","name":"PJSIP/x-2","caller":{"number":""},"dialplan":{"context":"block","app_name":"Dial"}},
		{"id":"echopbx-attempt-a-1","name":"PJSIP/echopbx_2001-3","dialplan":{"context":"default","app_name":"Stasis"}}]`)
	got, err := a.Channels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []queue.Channel{
		{ID: "c1", Name: "PJSIP/caller-1", Caller: "600", Context: "echopbx-t001-flows", InStasis: true},
		{ID: "c2", Name: "PJSIP/x-2", Context: "block"},
		{ID: "echopbx-attempt-a-1", Name: "PJSIP/echopbx_2001-3", Context: "default", InStasis: true, Vars: map[string]string{"attempt": "a-1"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}

func TestContinueSetsVariablesFirstAndZeroTargetResumes(t *testing.T) {
	a, f := newFakeARI(t)
	if err := a.Continue(context.Background(), "c1", queue.Target{Context: "ctx", Exten: "q1"}, map[string]string{"ECHOPBX_H": "0"}); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "POST /ari/channels/c1/variable?value=0&variable=ECHOPBX_H",
		"POST /ari/channels/c1/continue?context=ctx&extension=q1&priority=1")
	if err := a.Continue(context.Background(), "c1", queue.Target{}, nil); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "POST /ari/channels/c1/continue")
}

func TestHangingUpAChannelThatIsGoneIsNotAnError(t *testing.T) {
	a, f := newFakeARI(t)
	f.on("DELETE /ari/channels/c1", 404, `{"message":"Channel not found"}`)
	f.on("DELETE /ari/channels/c2", 500, `{}`)
	if err := a.Hangup(context.Background(), "c1"); err != nil {
		t.Fatal(err)
	}
	err := a.Hangup(context.Background(), "c2")
	if err == nil || strings.Contains(err.Error(), "ari-secret") {
		t.Fatalf("err = %v", err)
	}
}

func TestPeer(t *testing.T) {
	a, f := newFakeARI(t)
	f.on("GET /ari/bridges", 200, `[{"id":"b1","channels":["x"]},{"id":"b2","channels":["c2","c1"]}]`)
	for channel, want := range map[string]string{"c1": "c2", "c2": "c1", "x": "", "none": ""} {
		if got, err := a.Peer(context.Background(), channel); err != nil || got != want {
			t.Errorf("Peer(%s) = %q %v, want %q", channel, got, err, want)
		}
	}
}

func TestPlayReturnsWhenThePlaybackHasFinished(t *testing.T) {
	// The playback's ID is chosen by the adapter, so answer any.
	var mu sync.Mutex
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			if polls++; polls > 2 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	cfg := &config.Config{}
	cfg.ARI.URL = srv.URL
	client, _ := ari.NewClient(cfg, zap.NewNop(), nil)
	a := New(client, nil)
	if err := a.Play(context.Background(), "c1", "sound:beeperr"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if polls != 3 {
		t.Fatalf("returned after %d polls, want 3", polls)
	}
}

func TestPullBackWithoutAMIIsAnError(t *testing.T) {
	a, _ := newFakeARI(t)
	if err := a.PullBack(context.Background(), "PJSIP/a-1", queue.Target{Context: "c", Exten: "s"}); err == nil {
		t.Fatal("want an error")
	}
}

func TestOnlyEmptiedCallBridgesAreRemoved(t *testing.T) {
	a, f := newFakeARI(t)
	var posted []queue.Event
	handle := a.handler(func(e queue.Event) { posted = append(posted, e) })
	for _, in := range []string{
		`{"type":"ChannelLeftBridge","bridge":{"id":"echopbx-call-c1-c2","channels":["c2"]}}`,
		`{"type":"ChannelLeftBridge","bridge":{"id":"somebody-else","channels":[]}}`,
		`{"type":"ChannelLeftBridge","bridge":{"id":"echopbx-call-c1-c2","channels":[]}}`,
		`{"type":"ChannelDestroyed","channel":{"id":"c1"}}`,
	} {
		handle(parse(t, in))
	}
	if !reflect.DeepEqual(posted, []queue.Event{queue.ChannelGone{ID: "c1"}}) {
		t.Fatalf("posted %#v", posted)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(f.seen()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	f.expect(t, "DELETE /ari/bridges/echopbx-call-c1-c2")
}

func TestReconnectRemovesBridgesEmptiedWhileAway(t *testing.T) {
	a, f := newFakeARI(t)
	f.on("GET /ari/bridges", 200, `[{"id":"echopbx-call-a-b","channels":[]},{"id":"echopbx-call-c-d","channels":["c"]},{"id":"other","channels":[]}]`)
	a.removeEmptyBridges(context.Background())
	f.expect(t, "GET /ari/bridges", "DELETE /ari/bridges/echopbx-call-a-b")
}

// Asterisk answers 409 to creating a bridge that exists.
func TestConnectingAgainUsesTheExistingBridge(t *testing.T) {
	a, f := newFakeARI(t)
	const bridge = "/ari/bridges/echopbx-call-c1-c2"
	f.on("POST "+bridge, 409, `{"message":"already exists"}`)
	if err := a.Connect(context.Background(), "c1", "c2"); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "POST "+bridge+"?type=mixing", "POST "+bridge+"/addChannel?channel=c1%2Cc2")
}

func TestAFailedConnectLeavesNoNewBridge(t *testing.T) {
	a, f := newFakeARI(t)
	const bridge = "/ari/bridges/echopbx-call-c1-c2"
	f.on("POST "+bridge+"/addChannel", 400, `{"message":"Channel not found"}`)
	if err := a.Connect(context.Background(), "c1", "c2"); err == nil {
		t.Fatal("want an error")
	}
	f.expect(t, "POST "+bridge+"?type=mixing", "POST "+bridge+"/addChannel?channel=c1%2Cc2", "DELETE "+bridge)
}
