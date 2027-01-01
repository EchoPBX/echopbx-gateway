//go:build asterisk

// The queue engine's adapter against the disposable Asterisk.
package asterisk_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
	gatewayari "github.com/EchoPBX/echopbx-gateway/internal/ari"
	"github.com/EchoPBX/echopbx-gateway/internal/config"
	bus "github.com/EchoPBX/echopbx-gateway/internal/events"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
	"github.com/EchoPBX/echopbx-gateway/internal/queueasterisk"
	"go.uber.org/zap"
)

// rig is a running adapter and everything it has posted.
type rig struct {
	*queueasterisk.Adapter
	mu  sync.Mutex
	log []queue.Event
}

func startAdapter(t *testing.T, l *lab) *rig {
	t.Helper()
	cfg := &config.Config{}
	cfg.ARI.URL, cfg.ARI.Username, cfg.ARI.Password, cfg.ARI.App = l.pbx.base, secret, secret, app
	client, err := gatewayari.NewClient(cfg, zap.NewNop(), bus.NewBus())
	if err != nil {
		t.Fatal(err)
	}
	amiClient := ami.New(l.pbxAMI, secret, secret, zap.NewNop())
	r := &rig{Adapter: queueasterisk.New(client, amiClient)}
	r.Listen(func(ev queue.Event) {
		r.mu.Lock()
		r.log = append(r.log, ev)
		r.mu.Unlock()
	})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); client.Run(ctx) }()
	go func() { defer wg.Done(); amiClient.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		client.Close()
		wg.Wait()
	})
	waitFor(t, r, 0, "Connected", func(queue.Connected) bool { return true })
	eventually(t, "the AMI login", amiClient.Connected) // PullBack does not wait for it
	return r
}

func (r *rig) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.log)
}

// waitFor returns the first event of type E from position from that matches.
func waitFor[E queue.Event](t *testing.T, r *rig, from int, what string, match func(E) bool) E {
	t.Helper()
	deadline := time.Now().Add(patience)
	for {
		r.mu.Lock()
		for _, ev := range r.log[from:] {
			if e, ok := ev.(E); ok && match(e) {
				r.mu.Unlock()
				return e
			}
		}
		seen := slices.Clone(r.log[from:])
		r.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; events since the mark: %#v", what, seen)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func gone(id string) func(queue.ChannelGone) bool {
	return func(e queue.ChannelGone) bool { return e.ID == id }
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func timeout(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	t.Cleanup(cancel)
	return ctx
}

func (r *rig) channel(t *testing.T, id string) (queue.Channel, bool) {
	t.Helper()
	list, err := r.Channels(timeout(t))
	must(t, err)
	i := slices.IndexFunc(list, func(c queue.Channel) bool { return c.ID == id })
	if i < 0 {
		return queue.Channel{}, false
	}
	return list[i], true
}

func (r *rig) peer(t *testing.T, id string) string {
	t.Helper()
	p, err := r.Peer(timeout(t), id)
	must(t, err)
	return p
}

// caller places an outside call that arrives at the adapter.
func (r *rig) caller(t *testing.T, l *lab) (channel, queue.Channel) {
	t.Helper()
	from := r.mark()
	phone := l.dial(t, "caller", "100")
	e := waitFor(t, r, from, "CallerEntered", func(e queue.CallerEntered) bool { return slices.Equal(e.Args, []string{"caller"}) })
	return phone, e.Channel
}

func bridgeCount(t *testing.T, l *lab) int {
	t.Helper()
	var out []struct{}
	l.pbx.call(t, "GET", "/bridges", nil, &out)
	return len(out)
}

func TestAdapterRingsAndConnects(t *testing.T) {
	l := newLab(t)
	r := startAdapter(t, l)
	const endpoint = "echopbx_2002"

	eventually(t, "the phone to be registered and idle", func() bool {
		state, err := r.DeviceState(timeout(t), endpoint)
		must(t, err)
		return state == queue.DeviceNotInUse
	})

	phone, caller := r.caller(t, l)
	if !caller.InStasis || caller.Context != "from-phones" || caller.Name == "" {
		t.Fatalf("caller = %+v", caller)
	}
	must(t, r.Watch(timeout(t), caller.ID))
	must(t, r.StartMusic(timeout(t), caller.ID, "default"))
	if got, ok := r.channel(t, caller.ID); !ok || !got.InStasis || got.Context != "from-phones" || got.Vars["attempt"] != "" {
		t.Fatalf("Channels() on the caller = %+v %v", got, ok)
	}

	from := r.mark()
	leg, err := r.Ring(timeout(t), "a-1", endpoint, "600", 30)
	must(t, err)
	answered := waitFor(t, r, from, "MemberAnswered", func(queue.MemberAnswered) bool { return true })
	if answered.AttemptID != "a-1" || answered.ChannelID != leg {
		t.Fatalf("answered = %+v, leg %s", answered, leg)
	}
	waitFor(t, r, from, "the phone busy", func(e queue.DeviceChanged) bool {
		return e.Endpoint == endpoint && e.State == queue.DeviceInUse
	})
	// As after a gateway restart: nothing is remembered.
	restarted := queueasterisk.New(mustClient(t, l), nil)
	list, err := restarted.Channels(timeout(t))
	must(t, err)
	if !slices.ContainsFunc(list, func(c queue.Channel) bool { return c.ID == leg && c.Vars["attempt"] == "a-1" }) {
		t.Fatalf("no attempt on the leg: %+v", list)
	}
	if p := r.peer(t, caller.ID); p != "" {
		t.Fatalf("Peer before Connect = %q", p)
	}

	must(t, r.StopMusic(timeout(t), caller.ID))
	must(t, r.Connect(timeout(t), caller.ID, leg))
	eventually(t, "the two to be bridged", func() bool { return r.peer(t, caller.ID) == leg })
	must(t, r.Connect(timeout(t), caller.ID, leg))
	if p := r.peer(t, leg); p != caller.ID || bridgeCount(t, l) != 1 {
		t.Fatalf("after a second Connect: peer %q, %d bridges", p, bridgeCount(t, l))
	}
	if got, ok := r.channel(t, caller.ID); !ok || !got.InStasis {
		t.Fatalf("bridged caller = %+v %v", got, ok)
	}

	from = r.mark()
	must(t, r.Hangup(timeout(t), leg))
	waitFor(t, r, from, "ChannelGone of the member", gone(leg))
	if got, ok := r.channel(t, caller.ID); !ok || !got.InStasis || r.peer(t, caller.ID) != "" {
		t.Fatalf("caller alone = %+v %v", got, ok)
	}
	must(t, r.Hangup(timeout(t), leg)) // already gone

	from = r.mark()
	l.hangup(t, phone)
	waitFor(t, r, from, "ChannelLeft", func(e queue.ChannelLeft) bool { return e.ID == caller.ID })
	waitFor(t, r, from, "ChannelGone of the caller", gone(caller.ID))
	eventually(t, "the emptied bridge to be removed", func() bool { return bridgeCount(t, l) == 0 })
}

func mustClient(t *testing.T, l *lab) *gatewayari.Client {
	t.Helper()
	cfg := &config.Config{}
	cfg.ARI.URL, cfg.ARI.Username, cfg.ARI.Password, cfg.ARI.App = l.pbx.base, secret, secret, app
	client, err := gatewayari.NewClient(cfg, zap.NewNop(), nil)
	must(t, err)
	return client
}

// A leg nobody answers ends by itself, and the engine hears of it.
func TestAdapterReportsAnUnansweredRing(t *testing.T) {
	l := newLab(t)
	r := startAdapter(t, l)
	l.answers(t, "echopbx_2002", "never")
	from := r.mark()
	leg, err := r.Ring(timeout(t), "a-2", "echopbx_2002", "", 2)
	must(t, err)
	waitFor(t, r, from, "ChannelGone of the unanswered leg", gone(leg))
}

func TestAdapterFollowsACallerThroughABlock(t *testing.T) {
	l := newLab(t)
	r := startAdapter(t, l)
	l.answers(t, "echopbx_2002", "never")
	_, caller := r.caller(t, l)

	// Watched while still in the application, as the engine does.
	must(t, r.Watch(timeout(t), caller.ID))
	from := r.mark()
	must(t, r.Continue(timeout(t), caller.ID, queue.Target{Context: "block", Exten: "echopbx_2002"}, map[string]string{"ECHOPBX_H": "0"}))
	waitFor(t, r, from, "ChannelLeft", func(e queue.ChannelLeft) bool { return e.ID == caller.ID })
	eventually(t, "the called phone to ring", func() bool {
		return len(l.phone.channelsOf(t, "echopbx_2002")) == 1
	})
	if got, ok := r.channel(t, caller.ID); !ok || got.InStasis {
		t.Fatalf("caller in the block = %+v %v", got, ok)
	}

	from = r.mark()
	must(t, r.PullBack(timeout(t), caller.Name, queue.Target{Context: "back", Exten: "s"}))
	back := waitFor(t, r, from, "the caller back", func(e queue.CallerEntered) bool { return slices.Equal(e.Args, []string{"back"}) })
	if back.Channel.ID != caller.ID {
		t.Fatalf("%s came back, want %s", back.Channel.ID, caller.ID)
	}

	// Out again, and this time the phone in the block answers.
	l.answers(t, "echopbx_2002", "")
	from = r.mark()
	must(t, r.Continue(timeout(t), caller.ID, queue.Target{Context: "block", Exten: "echopbx_2002"}, nil))
	waitFor(t, r, from, "ChannelTalking", func(e queue.ChannelTalking) bool { return e.ID == caller.ID })
	eventually(t, "the caller to have a peer", func() bool { return r.peer(t, caller.ID) != "" })

	from = r.mark()
	must(t, r.Hangup(timeout(t), caller.ID))
	waitFor(t, r, from, "ChannelGone after leaving the application", gone(caller.ID))
}

func TestAdapterPlaysToTheEndAndResumesTheDialplan(t *testing.T) {
	l := newLab(t)
	r := startAdapter(t, l)
	_, caller := r.caller(t, l)
	must(t, r.Watch(timeout(t), caller.ID))

	start := time.Now()
	must(t, r.Play(timeout(t), caller.ID, "sound:demo-thanks")) // over 5 s
	if took := time.Since(start); took < 3*time.Second {
		t.Fatalf("Play returned after %s", took)
	}

	// The next priority of extension 100 is Hangup().
	from := r.mark()
	must(t, r.Continue(timeout(t), caller.ID, queue.Target{}, nil))
	waitFor(t, r, from, "ChannelGone", gone(caller.ID))
}
