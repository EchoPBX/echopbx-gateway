package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- fakes ---

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type ringLeg struct{ attempt, endpoint, channel, callerID string }

// fakePBX is Telephony. It keeps the set of channels that exist.
type fakePBX struct {
	mu       sync.Mutex
	log      []string
	channels map[string]Channel
	legs     []ringLeg
	devices  map[string]DeviceState
	peers    map[string]string
	n        int

	ringErr, connectErr, pullErr, channelsErr, peerErr, continueErr, deviceErr, musicErr, hangupErr error
	peerErrFor                                                                                      map[string]error
	deviceErrFor                                                                                    map[string]error // per endpoint
	continueFails                                                                                   int              // this many Continue calls fail first
	deviceReads                                                                                     int              // DeviceState calls
	noPullBack                                                                                      bool
}

func (f *fakePBX) add(format string, args ...any) {
	f.log = append(f.log, fmt.Sprintf(format, args...))
}
func (f *fakePBX) do(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *fakePBX) StartMusic(_ context.Context, ch, class string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.add("music %s %s", ch, class)
	return f.musicErr
}
func (f *fakePBX) StopMusic(_ context.Context, ch string) error {
	f.do(func() { f.add("stopmusic %s", ch) })
	return nil
}
func (f *fakePBX) Ring(_ context.Context, attemptID, endpoint, callerID string, _ int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.add("ring %s", endpoint)
	if f.ringErr != nil {
		return "", f.ringErr
	}
	f.n++
	id := fmt.Sprintf("leg%d", f.n)
	f.legs = append(f.legs, ringLeg{attemptID, endpoint, id, callerID})
	f.channels[id] = Channel{ID: id, Name: fmt.Sprintf("PJSIP/%s-%d", endpoint, f.n), Vars: map[string]string{"attempt": attemptID}, InStasis: true}
	return id, nil
}
func (f *fakePBX) Connect(_ context.Context, caller, member string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.add("connect %s %s", caller, member)
	if f.connectErr != nil {
		return f.connectErr
	}
	f.peers[caller], f.peers[member] = member, caller
	return nil
}
func (f *fakePBX) Continue(_ context.Context, ch string, to Target, vars map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.add("continue %s %s/%s %v", ch, to.Context, to.Exten, vars)
	if f.continueFails > 0 {
		f.continueFails--
		return errors.New("continue failed")
	}
	if c, ok := f.channels[ch]; ok && f.continueErr == nil {
		c.InStasis = false
		f.channels[ch] = c
	}
	return f.continueErr
}
func (f *fakePBX) PullBack(_ context.Context, name string, to Target) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.add("pullback %s %s/%s", name, to.Context, to.Exten)
	return f.pullErr
}
func (f *fakePBX) CanPullBack() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.noPullBack
}
func (f *fakePBX) Watch(_ context.Context, ch string) error {
	f.do(func() { f.add("watch %s", ch) })
	return nil
}
func (f *fakePBX) Play(_ context.Context, ch, sound string) error {
	f.do(func() { f.add("play %s %s", ch, sound) })
	return nil
}
func (f *fakePBX) Hangup(_ context.Context, ch string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.add("hangup %s", ch)
	if f.hangupErr == nil {
		delete(f.channels, ch)
	}
	return f.hangupErr
}
func (f *fakePBX) Channels(context.Context) ([]Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.channelsErr != nil {
		return nil, f.channelsErr
	}
	var out []Channel
	for _, c := range f.channels {
		out = append(out, c)
	}
	return out, nil
}
func (f *fakePBX) Peer(_ context.Context, ch string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peerErr != nil {
		return "", f.peerErr
	}
	if err := f.peerErrFor[ch]; err != nil {
		return "", err
	}
	return f.peers[ch], nil
}
func (f *fakePBX) DeviceState(_ context.Context, ep string) (DeviceState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deviceReads++
	if f.deviceErr != nil {
		return "", f.deviceErr
	}
	if err := f.deviceErrFor[ep]; err != nil {
		return "", err
	}
	if s, ok := f.devices[ep]; ok {
		return s, nil
	}
	return DeviceUnavailable, nil
}

type fakeStore struct {
	mu      sync.Mutex
	queues  []Config
	members map[string][]Member
	turns   map[string]Turn
	open    []Turn // returned by OpenTurns

	saveErr, stateErr, queuesErr error
	openErr                      error
	membersErr                   map[string]error // by queue
	states                       []TurnState      // of every save
}

func (s *fakeStore) do(fn func()) { s.mu.Lock(); defer s.mu.Unlock(); fn() }
func (s *fakeStore) AllQueues(context.Context) ([]Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.queues), s.queuesErr
}
func (s *fakeStore) QueueMembers(_ context.Context, q string) ([]Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.members[q]), s.membersErr[q]
}
func (s *fakeStore) SetMemberState(_ context.Context, q, ext string, joined, paused bool, missed int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stateErr != nil {
		return s.stateErr
	}
	for i := range s.members[q] {
		if s.members[q][i].ExtensionID == ext {
			m := &s.members[q][i]
			m.Joined, m.Paused, m.Missed = joined, paused, missed
			return nil
		}
	}
	return errors.New("no rows")
}
func (s *fakeStore) SaveTurn(_ context.Context, t Turn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states = append(s.states, t.State)
	if s.saveErr != nil {
		return s.saveErr
	}
	s.turns[t.ID] = t
	return nil
}
func (s *fakeStore) OpenTurns(context.Context) ([]Turn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.open), s.openErr
}

type entry struct {
	queueID, flowID, nodeID string
	priority                int
}

type fakeRoutes struct {
	mu      sync.Mutex
	entries map[int]entry // flowKey
	exits   Exits
	err     error
	exitErr error // Exits only
}

func (r *fakeRoutes) Entry(_ context.Context, _, flowKey int, _ string) (string, string, string, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[flowKey]
	if r.err != nil || !ok {
		return "", "", "", 0, errors.New("no route")
	}
	return e.queueID, e.flowID, e.nodeID, e.priority, nil
}
func (r *fakeRoutes) Exits(context.Context, string, string) (Exits, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exits, errors.Join(r.err, r.exitErr)
}

// --- harness ---

type harness struct {
	t      *testing.T
	clock  *fakeClock
	pbx    *fakePBX
	store  *fakeStore
	routes *fakeRoutes
	e      *Engine
	cancel context.CancelFunc
	done   chan struct{}
}

func member(num string, eps ...string) Member {
	if len(eps) == 0 {
		eps = []string{"ep" + num}
	}
	return Member{ExtensionID: num, Number: num, Endpoints: eps, Joined: true}
}

// newHarness has one ringall queue "q1" (tenant 1, key 7, no wrap-up) whose
// members are all idle. setup runs before the engine starts.
func newHarness(t *testing.T, setup func(*harness), members ...Member) *harness {
	t.Helper()
	q := DefaultConfig()
	q.ID, q.TenantID, q.TenantNumber, q.Key, q.WrapupSeconds = "q1", "tn1", 1, 7, 0
	h := &harness{
		t:     t,
		clock: &fakeClock{t: now},
		pbx:   &fakePBX{channels: map[string]Channel{}, devices: map[string]DeviceState{}, peers: map[string]string{}},
		store: &fakeStore{queues: []Config{q}, members: map[string][]Member{"q1": members}, turns: map[string]Turn{}},
		routes: &fakeRoutes{
			entries: map[int]entry{3: {"q1", "f1", "n1", 5}},
			exits: Exits{
				Nobody: Target{"c", "nobody"}, Full: Target{"c", "full"}, Unavailable: Target{"c", "unavail"},
				Back: Target{"c", "qback"}, After: map[int]Target{},
			},
		},
	}
	for _, m := range members {
		for _, ep := range m.Endpoints {
			h.pbx.devices[ep] = DeviceNotInUse
		}
	}
	if setup != nil {
		setup(h)
	}
	h.start()
	t.Cleanup(h.stop)
	return h
}

func (h *harness) start() {
	h.e = NewEngine(h.pbx, h.store, h.routes, h.clock.now)
	h.e.tickEvery = time.Hour // tests send Tick themselves
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan struct{})
	go func(e *Engine, done chan struct{}) { e.Run(ctx); close(done) }(h.e, h.done)
	h.sync()
}

func (h *harness) stop() { h.cancel(); <-h.done }

// restart runs a new engine over the same Asterisk and database.
func (h *harness) restart() {
	h.stop()
	h.store.do(func() {
		h.store.open = nil
		for _, t := range h.store.turns {
			if t.State != TurnEnded {
				h.store.open = append(h.store.open, t)
			}
		}
	})
	h.clearLog()
	h.start()
}

// sync returns once everything posted so far has been handled.
func (h *harness) sync() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.e.do(ctx, func() {}); err != nil {
		h.t.Fatalf("engine did not answer: %v", err)
	}
}

func (h *harness) post(ev Event) { h.e.Post(ev); h.sync() }

func (h *harness) tick(d time.Duration) { h.clock.advance(d); h.post(Tick{}) }

func channelFor(id string) Channel {
	return Channel{ID: id, Name: "PJSIP/caller-" + id, Caller: "600-" + id, Context: "echopbx-t001-flows"}
}

func (h *harness) arg(ch Channel, args ...string) {
	ch.InStasis = true
	h.pbx.do(func() { h.pbx.channels[ch.ID] = ch })
	h.post(CallerEntered{Channel: ch, Args: args})
}

func (h *harness) enter(id string) { h.arg(channelFor(id), "queue", "3", "s") }
func (h *harness) back(id string)  { h.arg(channelFor(id), "back") }

func (h *harness) gone(id string) {
	h.pbx.do(func() { delete(h.pbx.channels, id) })
	h.post(ChannelGone{ID: id})
}

func (h *harness) device(ep string, s DeviceState) {
	h.pbx.do(func() { h.pbx.devices[ep] = s })
	h.post(DeviceChanged{Endpoint: ep, State: s})
}

// leg is the latest ring leg to the endpoint.
func (h *harness) leg(ep string) ringLeg {
	h.t.Helper()
	h.pbx.mu.Lock()
	defer h.pbx.mu.Unlock()
	for i := len(h.pbx.legs) - 1; i >= 0; i-- {
		if h.pbx.legs[i].endpoint == ep {
			return h.pbx.legs[i]
		}
	}
	h.t.Fatalf("no leg to %s; log: %v", ep, h.pbx.log)
	return ringLeg{}
}

func (h *harness) answer(ep string) ringLeg {
	l := h.leg(ep)
	h.post(MemberAnswered{AttemptID: l.attempt, ChannelID: l.channel})
	return l
}

func (h *harness) count(prefix string) int {
	h.pbx.mu.Lock()
	defer h.pbx.mu.Unlock()
	n := 0
	for _, l := range h.pbx.log {
		if l == prefix || strings.HasPrefix(l, prefix+" ") {
			n++
		}
	}
	return n
}

func (h *harness) want(entry string, n int) {
	h.t.Helper()
	if got := h.count(entry); got != n {
		h.pbx.mu.Lock()
		defer h.pbx.mu.Unlock()
		h.t.Fatalf("%q happened %d times, want %d; log:\n%s", entry, got, n, strings.Join(h.pbx.log, "\n"))
	}
}

func (h *harness) clearLog() { h.pbx.do(func() { h.pbx.log = nil }) }

// stored is the saved turn of a channel: the open one, else any ended one.
func (h *harness) stored(channel string) Turn {
	h.t.Helper()
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	var found Turn
	for _, t := range h.store.turns {
		if t.ChannelID == channel && (found.ID == "" || t.State != TurnEnded) {
			found = t
		}
	}
	if found.ID == "" {
		h.t.Fatalf("no turn saved for %s", channel)
	}
	return found
}

func (h *harness) wantTurn(channel string, state TurnState, outcome Outcome) Turn {
	h.t.Helper()
	got := h.stored(channel)
	if got.State != state || got.Outcome != outcome {
		h.t.Fatalf("turn of %s is %s/%q, want %s/%q", channel, got.State, got.Outcome, state, outcome)
	}
	return got
}

func (h *harness) stateOf(ext string) Member {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	for _, m := range h.store.members["q1"] {
		if m.ExtensionID == ext {
			return m
		}
	}
	return Member{}
}

func (h *harness) config(fn func(*Config)) { h.store.do(func() { fn(&h.store.queues[0]) }) }

// eventually waits for work the engine does off its own goroutine.
func (h *harness) eventually(entry string) {
	h.t.Helper()
	for i := 0; i < 500; i++ {
		if h.count(entry) > 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.want(entry, 1)
}

func after(seconds int) func(*harness) {
	return func(h *harness) { h.routes.exits.After[seconds] = Target{"c", fmt.Sprintf("a%d", seconds)} }
}

// --- the brief's tests ---

func TestAnEnteringCallerHearsMusicAndKeepsATurn(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.want("music c1 default", 1)
	h.want("watch c1", 1)
	h.want("ring ep2001", 1)
	got := h.wantTurn("c1", TurnWaiting, "")
	if got.QueueID != "q1" || got.TenantID != "tn1" || got.Priority != 5 || got.Caller != "600-c1" ||
		got.ChannelName != "PJSIP/caller-c1" || got.FlowID != "f1" || got.NodeID != "n1" || !got.ArrivedAt.Equal(now) || len(got.ID) != 36 {
		t.Fatalf("turn = %+v", got)
	}
	if h.leg("ep2001").callerID != "600-c1" {
		t.Fatal("the member does not see the caller's number")
	}
}

func TestNoStaffOnArrivalTakesNobodyThere(t *testing.T) {
	m := member("2001")
	m.Joined = false
	h := newHarness(t, nil, m)
	h.enter("c1")
	h.want("continue c1 c/nobody", 1)
	h.want("music c1", 0)
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

func TestTheLastMemberLeavingSendsWaitingCallersToNobodyThere(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	if err := h.e.SetMember(context.Background(), "q1", "2001", false, false); err != nil {
		t.Fatal(err)
	}
	h.want("hangup "+h.leg("ep2001").channel, 1)
	h.want("stopmusic c1", 1)
	h.want("continue c1 c/nobody", 1)
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

func TestAnUnreachablePhoneMakesTheQueueUnstaffed(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.device("ep2001", DeviceUnavailable)
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

func TestAFullQueueTakesQueueFull(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.store.queues[0].MaxCallers = 1 }, member("2001"))
	h.enter("c1")
	h.enter("c2")
	h.want("continue c2 c/full", 1)
	h.wantTurn("c2", TurnEnded, OutcomeFull)
	h.wantTurn("c1", TurnWaiting, "")
}

func TestAnAnswerConnectsAndCancelsOtherLegs(t *testing.T) {
	h := newHarness(t, nil, member("2001"), member("2002"))
	h.enter("c1")
	other := h.leg("ep2002")
	l := h.answer("ep2001")
	h.want("connect c1 "+l.channel, 1)
	h.want("hangup "+other.channel, 1)
	got := h.wantTurn("c1", TurnConnected, "")
	if got.AnsweredBy != "2001" {
		t.Fatalf("answered by %q", got.AnsweredBy)
	}
	h.gone(other.channel)
	if h.stateOf("2002").Missed != 0 {
		t.Fatal("a cancelled leg counted as missed")
	}
}

func TestAMemberInACallIsNotRungForAnotherCaller(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.answer("ep2001")
	h.enter("c2")
	h.tick(time.Minute)
	h.want("ring ep2001", 1)
}

func TestACallerHangingUpStopsTheRinging(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.leg("ep2001")
	h.gone("c1")
	h.want("hangup "+l.channel, 1)
	h.wantTurn("c1", TurnEnded, OutcomeAbandoned)
}

func TestAnUnansweredLegRetriesAfterRetrySeconds(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.gone(h.leg("ep2001").channel)
	h.tick(4 * time.Second)
	h.want("ring ep2001", 1)
	h.tick(time.Second)
	h.want("ring ep2001", 2)
	if h.stateOf("2001").Missed != 1 {
		t.Fatalf("missed = %d", h.stateOf("2001").Missed)
	}
}

func TestMissedCallsPauseAMember(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.store.queues[0].AutopauseAfter = 2 }, member("2001"), member("2002"))
	h.enter("c1")
	h.gone(h.leg("ep2001").channel)
	h.tick(5 * time.Second)
	if h.stateOf("2001").Paused {
		t.Fatal("paused after one miss")
	}
	h.gone(h.leg("ep2001").channel)
	if m := h.stateOf("2001"); !m.Paused || m.Missed != 2 {
		t.Fatalf("member = %+v", m)
	}
	h.tick(time.Minute)
	h.want("ring ep2001", 2)
	if err := h.e.SetMember(context.Background(), "q1", "2001", true, false); err != nil {
		t.Fatal(err)
	}
	if m := h.stateOf("2001"); m.Paused || m.Missed != 0 {
		t.Fatalf("member after unpause = %+v", m)
	}
}

func TestAfterSecondsRunsOnceAndKeepsTheTurn(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.clock.advance(time.Second)
	h.enter("c2")
	h.tick(58 * time.Second)
	h.want("continue c1", 0)
	h.clearLog()
	h.tick(time.Second)
	h.want("continue c1 c/a60 map[ECHOPBX_H:0]", 1)
	h.want("stopmusic c1", 1)
	h.want("watch c1", 1)
	h.post(ChannelLeft{ID: "c1"}) // StasisEnd caused by Continue
	got := h.wantTurn("c1", TurnBranch, "")
	if !slices.Equal(got.Fired, []int{60}) {
		t.Fatalf("fired = %v", got.Fired)
	}
	var position int
	h.e.do(context.Background(), func() { position = Position(h.e.world(), got.ID) })
	if position != 1 {
		t.Fatalf("position = %d", position)
	}
	h.back("c1")
	h.want("music c1 default", 1)
	h.tick(time.Hour)
	h.want("continue c1", 1)
	h.wantTurn("c1", TurnWaiting, "")
}

func TestAnEventDuringABranchWaitsForItToEnd(t *testing.T) {
	h := newHarness(t, func(h *harness) { after(60)(h); after(90)(h) }, member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	h.tick(60 * time.Second)
	h.want("continue c1 c/a90", 0)
	h.back("c1")
	h.want("continue c1 c/a90", 1)
	h.wantTurn("c1", TurnBranch, "")
}

func branchAndAnswer(t *testing.T, setup func(*harness)) (*harness, ringLeg) {
	t.Helper()
	h := newHarness(t, func(h *harness) {
		after(60)(h)
		if setup != nil {
			setup(h)
		}
	}, member("2001"))
	h.device("ep2001", DeviceInUse) // busy until the caller is in the branch
	h.enter("c1")
	h.tick(60 * time.Second)
	h.device("ep2001", DeviceNotInUse)
	return h, h.answer("ep2001")
}

func TestAnAnswerDuringABranchPullsTheCallerBack(t *testing.T) {
	h, l := branchAndAnswer(t, nil)
	h.want("pullback PJSIP/caller-c1 c/qback", 1)
	h.want("connect c1", 0)
	h.wantTurn("c1", TurnConnecting, "")
	h.back("c1")
	h.want("connect c1 "+l.channel, 1)
	if got := h.wantTurn("c1", TurnConnected, ""); got.AnsweredBy != "2001" {
		t.Fatalf("answered by %q", got.AnsweredBy)
	}
}

func TestNoBackWithinTenSecondsKeepsTheTurn(t *testing.T) {
	h, l := branchAndAnswer(t, nil)
	h.tick(9 * time.Second)
	h.want("hangup "+l.channel, 0)
	h.tick(time.Second)
	h.want("hangup "+l.channel, 1)
	h.wantTurn("c1", TurnBranch, "")
	if h.stateOf("2001").Missed != 0 {
		t.Fatal("counted as missed")
	}
}

func TestTheMemberGivingUpDuringAPullBackKeepsTheTurn(t *testing.T) {
	h, l := branchAndAnswer(t, nil)
	h.gone(l.channel)
	h.wantTurn("c1", TurnBranch, "")
	h.back("c1")
	h.want("connect c1", 0)
	h.wantTurn("c1", TurnWaiting, "")
}

func TestATalkingCallerIsNeverPulledBack(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.post(ChannelTalking{ID: "c1"}) // ignored while waiting
	h.wantTurn("c1", TurnWaiting, "")
	l := h.leg("ep2001")
	h.tick(60 * time.Second)
	h.post(ChannelTalking{ID: "c1"})
	h.want("hangup "+l.channel, 1)
	h.want("hangup c1", 0)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
	h.post(MemberAnswered{AttemptID: l.attempt, ChannelID: l.channel})
	h.want("pullback", 0)
}

func TestLeaveEndsTheTurn(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	l := h.leg("ep2001")
	h.clearLog()
	h.arg(channelFor("c1"), "leave", "3", "s")
	h.want("continue c1 / map[]", 1)
	h.want("hangup "+l.channel, 1)
	h.wantTurn("c1", TurnEnded, OutcomeLeft)
}

func TestADeletedQueueSendsItsCallersToQueueUnavailable(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.leg("ep2001")
	h.store.do(func() { h.store.queues = nil })
	h.e.Reload(context.Background())
	h.want("hangup "+l.channel, 1)
	h.want("continue c1 c/unavail", 1)
	h.wantTurn("c1", TurnEnded, OutcomeUnavailable)
}

func TestACallerInABranchOfADeletedQueueIsJudgedWhenBack(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	h.store.do(func() { h.store.queues = nil })
	h.e.Reload(context.Background())
	h.want("continue c1 c/unavail", 0)
	h.back("c1")
	h.want("continue c1 c/unavail", 1)
}

func TestRestartReloadsTurnsAndMatchesChannels(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.clock.advance(time.Second)
	h.enter("c2")
	h.clock.advance(time.Second)
	h.enter("c3")
	orphan := h.leg("ep2001")
	h.pbx.do(func() { delete(h.pbx.channels, "c2") })
	h.restart()
	h.want("hangup "+orphan.channel, 1)
	h.wantTurn("c2", TurnEnded, OutcomeLost)
	h.want("music c1 default", 1)
	h.want("music c3 default", 1)
	h.want("ring ep2001", 1)
	if h.leg("ep2001").callerID != "600-c1" {
		t.Fatalf("rang for %s, want the first caller", h.leg("ep2001").callerID)
	}
}

func TestRestartHangsUpLegsNobodyRemembers(t *testing.T) {
	h := newHarness(t, func(h *harness) {
		h.pbx.channels["old"] = Channel{ID: "old", Vars: map[string]string{"attempt": "a-old"}}
	}, member("2001"))
	h.want("hangup old", 1)
}

func TestRestartKeepsABranchCallerInTheBranch(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	h.restart()
	h.want("watch c1", 1)
	h.want("music c1", 0)
	h.wantTurn("c1", TurnBranch, "")
	h.back("c1")
	h.want("continue c1", 0) // the timer had already run
	h.wantTurn("c1", TurnWaiting, "")
}

func TestATalkingCallerFoundOnRestartIsNotPulledBack(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	h.pbx.do(func() { h.pbx.peers["c1"] = "someone" })
	h.restart()
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
	h.want("ring ep2001", 0)
	h.want("hangup c1", 0)
}

func TestRestartReattachesAConnectedCall(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.answer("ep2001")
	h.restart()
	h.want("hangup "+l.channel, 0)
	h.want("music c1", 0)
	h.enter("c2")
	h.want("ring ep2001", 0) // still on the call
	h.gone(l.channel)
	h.want("hangup c1", 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

func TestRestartNeverCutsACallConnectedBeforeSaving(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.leg("ep2001")
	h.pbx.do(func() { h.pbx.peers["c1"] = l.channel }) // bridged, but never saved
	h.restart()
	h.want("hangup "+l.channel, 0)
	h.want("music c1", 0)
	h.wantTurn("c1", TurnConnected, "")
}

func TestRestartWaitsForAsteriskBeforeDecidingAnything(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.pbx.do(func() { h.pbx.channelsErr = errors.New("ari down") })
	h.restart()
	h.tick(time.Second)
	h.wantTurn("c1", TurnWaiting, "")
	h.want("hangup", 0)
	h.pbx.do(func() { h.pbx.channelsErr = nil })
	h.post(Connected{})
	h.want("music c1 default", 1)
}

func TestACallerReturningBeforeTheRestoreIsNotHungUp(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	h.pbx.do(func() { h.pbx.channelsErr = errors.New("ari down") })
	h.restart()
	h.store.do(func() { h.store.queuesErr = errors.New("db down") })
	h.restart()
	h.back("c1")
	h.want("hangup c1", 0)
	h.want("music c1 default", 1)
	h.pbx.do(func() { h.pbx.channelsErr = nil })
	h.store.do(func() { h.store.queuesErr = nil })
	h.tick(time.Second)
	h.wantTurn("c1", TurnWaiting, "")
	h.want("hangup c1", 0)
}

func TestReconnectDoesNotForgetAnUnsavedEnding(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.store.do(func() {
		h.store.open = []Turn{h.onlyTurn()}
		h.store.saveErr = errors.New("db down")
	})
	h.post(ChannelGone{ID: "c1"}) // Asterisk may still list it
	h.clearLog()
	h.post(Connected{})
	h.want("music c1", 0)
	h.want("ring ep2001", 0)
}

// onlyTurn must be called with the store locked.
func (h *harness) onlyTurn() Turn {
	for _, t := range h.store.turns {
		return t
	}
	return Turn{}
}

func TestWithoutAMIACallerIsOfferedAfterTheBranch(t *testing.T) {
	h, l := branchAndAnswer(t, func(h *harness) { h.pbx.pullErr = errors.New("no ami") })
	h.want("hangup "+l.channel, 1)
	h.wantTurn("c1", TurnBranch, "")
	h.tick(time.Minute)
	h.want("ring ep2001", 1)
	h.back("c1")
	h.want("ring ep2001", 2)
	h.answer("ep2001")
	h.wantTurn("c1", TurnConnected, "")
	if h.stateOf("2001").Missed != 0 {
		t.Fatal("counted as missed")
	}
}

// --- rulings ---

func TestADirectCallEntersWithPriority5(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.arg(channelFor("c1"), "direct", "7")
	got := h.wantTurn("c1", TurnWaiting, "")
	if got.Priority != 5 || got.FlowID != "" {
		t.Fatalf("turn = %+v", got)
	}
}

func TestZeroExitsHangUp(t *testing.T) {
	m := member("2001")
	m.Joined = false
	h := newHarness(t, nil, m)
	h.arg(channelFor("c1"), "direct", "7")
	h.want("hangup c1", 1)
	h.want("continue c1", 0)
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

func TestAQueueOfAnotherTenantHangsUp(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	ch := channelFor("c1")
	ch.Context = "echopbx-t002-flows"
	h.arg(ch, "queue", "3", "s")
	h.want("hangup c1", 1)
	ch.ID = "c2"
	h.arg(ch, "direct", "7")
	h.want("hangup c2", 1)
	h.want("ring ep2001", 0)
}

func TestADatabaseErrorOnArrivalTakesUnavailable(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.store.do(func() { h.store.saveErr = errors.New("db down") })
	h.enter("c1")
	h.want("continue c1 c/unavail", 1)
	h.want("music c1", 0)
	h.want("ring ep2001", 0)
}

func TestAnUnresolvableRouteResumesTheDialplan(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.routes.mu.Lock()
	h.routes.err = errors.New("db down")
	h.routes.mu.Unlock()
	h.enter("c1")
	h.want("continue c1 / map[]", 1)
	h.want("ring ep2001", 0)
}

func TestLaterSaveErrorsAreRetried(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.store.do(func() { h.store.saveErr = errors.New("db down") })
	h.answer("ep2001")
	h.want("connect c1", 1) // memory is authoritative
	h.wantTurn("c1", TurnWaiting, "")
	h.store.do(func() { h.store.saveErr = nil })
	h.tick(time.Second)
	h.wantTurn("c1", TurnConnected, "")
}

func TestEachEndpointGetsItsOwnLegAndAMemberMissesOnce(t *testing.T) {
	h := newHarness(t, nil, member("2001", "epA", "epB"))
	h.enter("c1")
	a, b := h.leg("epA"), h.leg("epB")
	if a.attempt == b.attempt {
		t.Fatal("legs share an attempt id")
	}
	h.gone(a.channel)
	if h.stateOf("2001").Missed != 0 {
		t.Fatal("missed while a leg still rings")
	}
	h.tick(time.Minute)
	h.want("ring epA", 1)
	h.gone(b.channel)
	if h.stateOf("2001").Missed != 1 {
		t.Fatalf("missed = %d", h.stateOf("2001").Missed)
	}
}

func TestALateFreeMemberIsAddedToARingingCall(t *testing.T) {
	second := member("2002")
	second.Joined = false
	h := newHarness(t, nil, member("2001"), second)
	h.enter("c1")
	h.want("ring ep2002", 0)
	if err := h.e.SetMember(context.Background(), "q1", "2002", true, false); err != nil {
		t.Fatal(err)
	}
	h.want("ring ep2002", 1)
	h.want("ring ep2001", 1)
}

func TestTheFirstAnswerCancelsThatMembersOtherLegs(t *testing.T) {
	h := newHarness(t, func(h *harness) {
		q2 := h.store.queues[0]
		q2.ID, q2.Key = "q2", 8
		h.store.queues = append(h.store.queues, q2)
		h.store.members["q2"] = []Member{member("2002")}
		h.routes.entries[4] = entry{"q2", "f2", "n2", 5}
	}, member("2001", "epA", "epB"), member("2002"))
	h.enter("c1")
	b := h.leg("epB")
	h.answer("epA")
	h.want("hangup "+b.channel, 1)
	h.post(MemberAnswered{AttemptID: b.attempt, ChannelID: b.channel})
	h.want("connect", 1)
}

func TestAnAnswerForACallerAlreadyGoneIsHungUp(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.leg("ep2001")
	h.gone("c1")
	h.clearLog()
	h.post(MemberAnswered{AttemptID: l.attempt, ChannelID: l.channel})
	h.want("hangup "+l.channel, 1)
	h.want("connect", 0)
}

func TestAFailedConnectKeepsTheTurn(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.pbx.connectErr = errors.New("boom") }, member("2001"))
	h.enter("c1")
	l := h.answer("ep2001")
	h.want("hangup "+l.channel, 1)
	h.want("music c1 default", 2)
	h.wantTurn("c1", TurnWaiting, "")
	h.want("ring ep2001", 1)
	h.tick(5 * time.Second)
	h.want("ring ep2001", 2)
}

func TestTheMemberHangingUpEndsTheCall(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.answer("ep2001")
	h.gone(l.channel)
	h.want("hangup c1", 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

func TestATransferredCallerIsNotCut(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.answer("ep2001")
	h.post(ChannelLeft{ID: "c1"})
	h.wantTurn("c1", TurnConnected, "")
	h.gone(l.channel)
	h.want("hangup c1", 0)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

func TestTheMemberIsHungUpWhenTheCallerHangsUp(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.answer("ep2001")
	h.post(ChannelLeft{ID: "c1"})
	h.want("hangup "+l.channel, 0)
	h.gone("c1")
	h.want("hangup "+l.channel, 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

func TestACallerWhoseEndWasMissedIsSwept(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.leg("ep2001")
	h.pbx.do(func() { delete(h.pbx.channels, "c1") })
	h.post(ChannelLeft{ID: "c1"})
	h.want("hangup "+l.channel, 1) // the phones stop at once
	h.want("ring ep2001", 1)
	h.tick(10 * time.Second)
	h.wantTurn("c1", TurnEnded, OutcomeAbandoned)
}

func TestWrapupStartsWhenTheCallEndsAndSurvivesReload(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.store.queues[0].WrapupSeconds = 30 }, member("2001"))
	h.enter("c1")
	h.answer("ep2001")
	h.clock.advance(time.Minute)
	h.gone("c1")
	h.e.Reload(context.Background())
	h.enter("c2")
	h.want("ring ep2001", 1)
	h.tick(29 * time.Second)
	h.want("ring ep2001", 1)
	h.tick(time.Second)
	h.want("ring ep2001", 2)
}

func TestAPausedMembersRingingStops(t *testing.T) {
	h := newHarness(t, nil, member("2001"), member("2002"))
	h.enter("c1")
	l := h.leg("ep2001")
	if err := h.e.SetMember(context.Background(), "q1", "2001", true, true); err != nil {
		t.Fatal(err)
	}
	h.want("hangup "+l.channel, 1)
	h.gone(l.channel)
	if h.stateOf("2001").Missed != 0 {
		t.Fatal("counted as missed")
	}
}

func TestEnteringTheSameQueueAgainKeepsTheTurn(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	id := h.stored("c1").ID
	h.tick(60 * time.Second)
	h.enter("c1")
	got := h.wantTurn("c1", TurnWaiting, "")
	if got.ID != id || !got.ArrivedAt.Equal(now) {
		t.Fatalf("turn replaced: %+v", got)
	}
}

func phone(id, endpoint string) Channel {
	return Channel{ID: id, Name: "PJSIP/" + endpoint + "-0000000a", Context: "echopbx-t001-flows"}
}

func (h *harness) code(id, endpoint, action, sound string) {
	h.t.Helper()
	h.arg(phone(id, endpoint), "member", action, "7")
	h.eventually("play " + id + " sound:" + sound)
	h.eventually("hangup " + id)
}

func TestPhoneCodeJoinsOnlyAnAllowedExtension(t *testing.T) {
	m := member("2001", "echopbx_2001", "echopbx_2001_sip")
	m.Joined = false
	h := newHarness(t, nil, m)
	h.code("p1", "echopbx_2001_sip", "join", "agent-loginok")
	if !h.stateOf("2001").Joined {
		t.Fatal("not joined")
	}
	h.code("p2", "echopbx_2001", "pause", "agent-loggedoff")
	if !h.stateOf("2001").Paused {
		t.Fatal("not paused")
	}
	h.code("p3", "echopbx_2001", "pause", "agent-loginok")
	if h.stateOf("2001").Paused {
		t.Fatal("still paused")
	}
	h.code("p4", "echopbx_2001", "leave", "agent-loggedoff")
	if h.stateOf("2001").Joined {
		t.Fatal("still joined")
	}
	h.code("p5", "echopbx_2009", "join", "beeperr")
	other := phone("p6", "echopbx_2001")
	other.Context = "echopbx-t002-flows"
	h.arg(other, "member", "join", "7")
	h.eventually("play p6 sound:beeperr")
	h.store.do(func() { h.store.stateErr = errors.New("db down") })
	h.code("p7", "echopbx_2001", "join", "beeperr")
	if h.stateOf("2001").Joined {
		t.Fatal("changed despite the error")
	}
}

func TestSetMemberRefusesANonMember(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	for _, c := range [][2]string{{"q1", "9999"}, {"nope", "2001"}} {
		if err := h.e.SetMember(context.Background(), c[0], c[1], true, false); !errors.Is(err, ErrNotMember) {
			t.Fatalf("SetMember(%v) = %v", c, err)
		}
	}
}

func TestSetMemberReportsAStoreError(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.store.do(func() { h.store.stateErr = errors.New("db down") })
	if err := h.e.SetMember(context.Background(), "q1", "2001", false, false); err == nil {
		t.Fatal("no error")
	}
	h.enter("c1")
	h.want("ring ep2001", 1)
}

func TestReachable(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	if !h.e.Reachable("2001") || h.e.Reachable("9999") {
		t.Fatal("wrong reachability")
	}
	h.device("ep2001", DeviceUnavailable)
	if h.e.Reachable("2001") {
		t.Fatal("still reachable")
	}
}

func TestPostNeverBlocksOrDrops(t *testing.T) {
	e := NewEngine(&fakePBX{}, &fakeStore{}, &fakeRoutes{}, time.Now)
	for i := 0; i < 10000; i++ {
		e.Post(Tick{})
	}
	if n := len(e.drain()); n != 10000 {
		t.Fatalf("%d events kept", n)
	}
}

func TestSafeFromOtherGoroutines(t *testing.T) {
	h := newHarness(t, nil, member("2001"), member("2002"))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				h.e.Post(Tick{})
				h.e.Reachable("2001")
				h.e.Reload(context.Background())
				_ = h.e.SetMember(context.Background(), "q1", "2002", j%2 == 0, false)
			}
		}(i)
	}
	wg.Wait()
}

func TestCallsAfterRunReturnsDoNotHang(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.stop()
	if err := h.e.SetMember(context.Background(), "q1", "2001", true, false); !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v", err)
	}
	h.e.Reload(context.Background())
}

// A branch ends as a member answers: the redirect then takes the connected
// caller out of the bridge and through "back" again.
func TestARedirectThatArrivesAfterTheCallerReturnedDoesNotCutThem(t *testing.T) {
	h, l := branchAndAnswer(t, nil)
	h.back("c1") // it was already on its way
	h.post(ChannelLeft{ID: "c1"})
	h.back("c1") // the redirect took effect
	h.want("hangup c1", 0)
	h.want("hangup "+l.channel, 0)
	h.want("connect c1 "+l.channel, 2)
	h.wantTurn("c1", TurnConnected, "")
	h.gone(l.channel)
	h.want("hangup c1", 1) // the caller is in the application again
}

func TestAConnectedCallerWhoReturnsAloneKeepsTheTurn(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	l := h.answer("ep2001")
	h.pbx.do(func() { h.pbx.connectErr = errors.New("member gone") })
	h.back("c1")
	h.want("hangup c1", 0)
	h.want("hangup "+l.channel, 1)
	h.want("music c1 default", 2)
	h.wantTurn("c1", TurnWaiting, "")
}

// --- after the Task 4 review ---

func (h *harness) memberDropped(l ringLeg) {
	h.pbx.do(func() {
		delete(h.pbx.channels, l.channel)
		delete(h.pbx.peers, "c1")
		delete(h.pbx.peers, l.channel)
	})
}

func (h *harness) leftStasis(id string) {
	h.pbx.do(func() {
		ch := h.pbx.channels[id]
		ch.InStasis = false
		h.pbx.channels[id] = ch
	})
}

func (h *harness) routeExits(err error) {
	h.routes.mu.Lock()
	defer h.routes.mu.Unlock()
	h.routes.exitErr = err
}

func connectedCall(t *testing.T) (*harness, ringLeg) {
	t.Helper()
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	return h, h.answer("ep2001")
}

func TestACallerLeftAloneByARestartIsHungUp(t *testing.T) {
	h, l := connectedCall(t)
	h.memberDropped(l)
	h.restart() // the member is known only through Peer
	h.want("hangup c1", 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

func TestACallerLeftAloneByAReconnectIsHungUp(t *testing.T) {
	h, l := connectedCall(t)
	h.memberDropped(l)
	h.post(Connected{})
	h.want("hangup c1", 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

func TestATransferredCallerSurvivesARestartAndAReconnect(t *testing.T) {
	for name, again := range map[string]func(*harness){
		"restart":   (*harness).restart,
		"reconnect": func(h *harness) { h.post(Connected{}) },
	} {
		t.Run(name, func(t *testing.T) {
			h, l := connectedCall(t)
			h.memberDropped(l)
			h.leftStasis("c1")
			again(h)
			h.tick(time.Minute)
			h.want("hangup c1", 0)
			h.want("continue c1", 0)
			h.wantTurn("c1", TurnEnded, OutcomeAnswered)
		})
	}
}

func TestExitsThatCouldNotBeReadAreReadAgain(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.routeExits(errors.New("db down"))
	h.enter("c1")
	h.wantTurn("c1", TurnWaiting, "")
	h.routeExits(nil)
	h.tick(60 * time.Second)
	h.want("continue c1 c/a60", 1)
}

func TestExitsUnreadAtRestartAreReadAgain(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.routeExits(errors.New("db down"))
	h.restart()
	h.device("ep2001", DeviceUnavailable)
	h.wantTurn("c1", TurnWaiting, "")
	h.routeExits(nil)
	h.tick(time.Second)
	h.want("continue c1 c/nobody", 1)
}

func TestAMemberGivingUpAfterTheBranchTalkedDoesNotCutAReturningCaller(t *testing.T) {
	h, l := branchAndAnswer(t, nil)
	h.post(ChannelTalking{ID: "c1"})
	h.gone(l.channel)
	h.wantTurn("c1", TurnBranch, "")
	h.want("ring ep2001", 1) // not while it may be talking
	h.back("c1")             // the redirect landed
	h.want("hangup c1", 0)
	h.wantTurn("c1", TurnWaiting, "")
}

func TestATalkedCallerWhoNeverReturnsWasAnswered(t *testing.T) {
	h, l := branchAndAnswer(t, nil)
	h.post(ChannelTalking{ID: "c1"})
	h.tick(2 * time.Second)
	h.gone(l.channel)
	h.tick(7 * time.Second)
	h.wantTurn("c1", TurnBranch, "")
	h.tick(time.Second)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
	h.want("hangup c1", 0)
}

func TestABridgedCallerIsNotPulledBack(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	h.pbx.do(func() { h.pbx.peers["c1"] = "someone" }) // no Dial event yet
	l := h.answer("ep2001")
	h.want("pullback", 0)
	h.want("hangup "+l.channel, 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

func TestNoPullBackWithoutKnowingWhetherTheCallerTalks(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	h.pbx.do(func() { h.pbx.peerErr = errors.New("ari down") })
	l := h.answer("ep2001")
	h.want("pullback", 0)
	h.want("hangup "+l.channel, 1)
	h.wantTurn("c1", TurnBranch, "")
}

func TestAnAnswerConnectsWithoutASaveInBetween(t *testing.T) {
	h, _ := connectedCall(t)
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	if slices.Contains(h.store.states, TurnConnecting) {
		t.Fatalf("saved %v", h.store.states)
	}
}

func TestARingTimeoutStopsTheRingLoop(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.pbx.ringErr = context.DeadlineExceeded },
		member("2001", "epA", "epB"))
	h.enter("c1")
	h.want("ring", 1) // not once per phone
}

func TestFailedMusicIsStartedAgain(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.pbx.musicErr = errors.New("boom") }, member("2001"))
	h.enter("c1")
	h.pbx.do(func() { h.pbx.musicErr = nil })
	h.tick(time.Second)
	h.tick(time.Second)
	h.want("music c1 default", 2)
}

func TestAFailedEventContinueIsTriedOnceMore(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.pbx.do(func() { h.pbx.continueFails = 1 })
	h.tick(60 * time.Second)
	h.want("continue c1 c/a60", 2)
	h.wantTurn("c1", TurnBranch, "")
}

func TestAnEventThatKeepsFailingLeavesTheCallerOnMusic(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.pbx.do(func() { h.pbx.continueFails = 2 })
	h.tick(60 * time.Second)
	h.tick(time.Second)
	h.want("continue c1 c/a60", 2)
	h.want("music c1 default", 2)
	h.wantTurn("c1", TurnWaiting, "")
}

func TestOneUnmatchableTurnDoesNotStopTheOthers(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.clock.advance(time.Second)
	h.enter("c2")
	h.clock.advance(time.Second)
	h.enter("c3")
	h.pbx.do(func() { h.pbx.peerErrFor = map[string]error{"c1": errors.New("boom")} })
	h.restart()
	h.pbx.do(func() { delete(h.pbx.channels, "c3") })
	h.tick(10 * time.Second)
	h.wantTurn("c3", TurnEnded, OutcomeAbandoned) // the sweep still runs
	if err := h.e.SetMember(context.Background(), "q1", "2001", false, false); err != nil {
		t.Fatal(err)
	}
	h.wantTurn("c2", TurnEnded, OutcomeNobody)
	h.wantTurn("c1", TurnWaiting, "") // not judged until it is matched
	h.pbx.do(func() { h.pbx.peerErrFor = nil })
	h.tick(time.Second)
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

func TestAReplacedCallHangsUpItsMember(t *testing.T) {
	h, l := connectedCall(t)
	h.enter("c1")
	h.want("hangup "+l.channel, 1)
}

func TestACallerWithoutATurnIsSentBackToTheDialplan(t *testing.T) {
	stray := func(id string) Channel {
		ch := channelFor(id)
		ch.InStasis = true
		return ch
	}
	h := newHarness(t, func(h *harness) {
		h.pbx.channels["lost"] = stray("lost")
		h.pbx.channels["late"] = stray("late")
		h.pbx.channels["talking"] = stray("talking")
		h.pbx.peers["talking"] = "someone"
		elsewhere := stray("elsewhere")
		elsewhere.Context = "echopbx-t001-phones"
		h.pbx.channels["elsewhere"] = elsewhere
		h.pbx.channels["dialplan"] = channelFor("dialplan")
	}, member("2001"))
	h.want("continue", 0) // its StasisStart may still be on the way
	h.enter("late")
	h.tick(2 * time.Second)
	h.want("continue lost / map[]", 1)
	h.want("continue", 1)
}

func TestABridgedOrphanLegIsLeftAlone(t *testing.T) {
	h := newHarness(t, func(h *harness) {
		h.pbx.channels["old"] = Channel{ID: "old", Vars: map[string]string{"attempt": "a-old"}}
		h.pbx.peers["old"] = "someone"
	}, member("2001"))
	h.want("hangup old", 0)
}

func TestADeviceThatCannotBeReadCountsAsUnavailable(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.pbx.deviceErr = errors.New("ari hiccup") }, member("2001"))
	h.enter("c1")
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
	h.pbx.do(func() { h.pbx.deviceErr = nil })
	h.tick(time.Second)
	if !h.e.Reachable("2001") {
		t.Fatal("never read again")
	}
}

func TestAWaitingCallerIsNotKeptForAPhoneThatCannotBeRead(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.pbx.do(func() { h.pbx.deviceErr = errors.New("ari hiccup") })
	h.restart()
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

func TestWaitingCallersAreServedAndTimedWhileARestoreIsPending(t *testing.T) {
	for name, fail := range map[string]func(*harness){
		"queues":   func(h *harness) { h.store.do(func() { h.store.queuesErr = errors.New("db down") }) },
		"turns":    func(h *harness) { h.store.do(func() { h.store.openErr = errors.New("db down") }) },
		"channels": func(h *harness) { h.pbx.do(func() { h.pbx.channelsErr = errors.New("ari down") }) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, after(60), member("2001"))
			h.device("ep2001", DeviceInUse)
			h.enter("c1")
			fail(h)
			h.post(Connected{})
			h.device("ep2001", DeviceNotInUse)
			h.want("ring ep2001", 1)
			h.tick(60 * time.Second)
			h.want("continue c1 c/a60", 1)
		})
	}
}

func TestOneQueuesUnreadableMembersDoNotHoldUpTheOthers(t *testing.T) {
	h := newHarness(t, func(h *harness) {
		q2 := h.store.queues[0]
		q2.ID, q2.Key = "q2", 8
		h.store.queues = append(h.store.queues, q2)
		h.store.members["q2"] = []Member{member("2002")}
		h.pbx.devices["ep2002"] = DeviceNotInUse
		h.routes.entries[4] = entry{"q2", "f2", "n2", 5}
	}, member("2001"))
	h.enter("c1")
	h.arg(channelFor("c2"), "queue", "4", "s")
	h.store.do(func() { h.store.membersErr = map[string]error{"q2": errors.New("bad row")} })
	h.restart()
	h.want("ring ep2001", 1)
	h.want("ring ep2002", 0)
	h.wantTurn("c2", TurnWaiting, "")
	h.pbx.do(func() { delete(h.pbx.channels, "c2") })
	h.tick(10 * time.Second)
	h.wantTurn("c2", TurnEnded, OutcomeAbandoned) // the restore has finished
	h.arg(channelFor("c3"), "queue", "3", "s")
	if err := h.e.SetMember(context.Background(), "q1", "2001", false, false); err != nil {
		t.Fatal(err)
	}
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

func TestUnreadMembersAreReadAgain(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.store.do(func() { h.store.membersErr = map[string]error{"q1": errors.New("bad row")} })
	h.restart()
	h.want("ring ep2001", 0)
	h.store.do(func() { h.store.membersErr = nil })
	h.tick(time.Second)
	h.want("ring ep2001", 1)
}

// The connect may have happened although it failed, and the member's leg could
// not be hung up either.
func TestACallerWhoMayBeTalkingIsHeldBackUntilMatched(t *testing.T) {
	h := newHarness(t, after(60), member("2001"), member("2002"))
	h.enter("c1")
	h.pbx.do(func() {
		h.pbx.connectErr = context.DeadlineExceeded
		h.pbx.hangupErr = context.DeadlineExceeded
		h.pbx.channelsErr = errors.New("ari down")
	})
	l := h.answer("ep2001")
	h.pbx.do(func() { h.pbx.peers["c1"] = l.channel })
	h.clearLog()
	h.tick(60 * time.Second)
	h.want("ring", 0)
	h.want("continue", 0)
	h.pbx.do(func() { h.pbx.channelsErr = nil })
	h.tick(time.Second)
	h.wantTurn("c1", TurnConnected, "")
}

// The branch may have connected the caller while nothing was being heard.
func TestABranchCallerIsNotRungForUntilMatchedAfterAReconnect(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.device("ep2001", DeviceInUse)
	h.enter("c1")
	h.tick(60 * time.Second)
	h.pbx.do(func() { h.pbx.channelsErr = errors.New("ari down") })
	h.post(Connected{})
	h.device("ep2001", DeviceNotInUse)
	h.want("ring ep2001", 0)
	h.pbx.do(func() { h.pbx.channelsErr = nil })
	h.tick(time.Second)
	h.want("ring ep2001", 1)
}

func TestAPulledCallerIsNotRungForUntilMatchedAfterAReconnect(t *testing.T) {
	h, _ := branchAndAnswer(t, nil)
	h.pbx.do(func() { h.pbx.channelsErr = errors.New("ari down") })
	h.post(Connected{})
	h.tick(10 * time.Second) // the pull-back runs out
	h.tick(10 * time.Second) // and the member may be rung again
	h.want("ring ep2001", 1)
}

func TestDeviceStatesAreReadAgainEvenWhenTheQueuesCannotBe(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.device("ep2001", DeviceInUse)
	h.enter("c1")
	h.pbx.do(func() { h.pbx.devices["ep2001"] = DeviceNotInUse }) // unheard
	h.store.do(func() { h.store.queuesErr = errors.New("db down") })
	h.post(Connected{})
	h.want("ring ep2001", 1)
}

// unsure reports the unsure flag of the turn on a channel, read on the
// engine's goroutine.
func (h *harness) unsure(channel string) bool {
	h.t.Helper()
	var u bool
	if err := h.e.do(context.Background(), func() {
		c := h.e.turnOf(channel)
		if c == nil {
			h.t.Errorf("no turn on %s", channel)
			return
		}
		u = c.unsure
	}); err != nil {
		h.t.Fatalf("engine did not answer: %v", err)
	}
	return u
}

func TestAHeldTurnIsServedAgainAfterThirtySecondsOfUnreadPeers(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.tick(60 * time.Second)
	h.wantTurn("c1", TurnBranch, "")
	h.pbx.do(func() { h.pbx.peerErr = errors.New("ari down") })
	h.restart()
	if !h.unsure("c1") {
		t.Fatal("a turn in a branch is unsure after a reconnect")
	}
	h.tick(29 * time.Second)
	if !h.unsure("c1") {
		t.Fatal("unsure before thirty seconds")
	}
	h.tick(time.Second)
	if h.unsure("c1") {
		t.Fatal("still unsure thirty seconds after the reconnect")
	}
}

func TestDevicesAreNotReReadOnEveryTickWhileTheDatabaseIsDown(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.store.do(func() { h.store.queuesErr = errors.New("db down") })
	h.post(Connected{})
	var afterReconnect int
	h.pbx.do(func() { afterReconnect = h.pbx.deviceReads })
	for range 10 {
		h.tick(time.Second)
	}
	h.pbx.do(func() {
		if h.pbx.deviceReads != afterReconnect {
			t.Fatalf("devices read %d times on ticks, want 0", h.pbx.deviceReads-afterReconnect)
		}
	})
}
