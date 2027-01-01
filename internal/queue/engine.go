package queue

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	callTimeout    = 5 * time.Second
	pullbackWait   = 10 * time.Second
	directPriority = 5
	strayWait      = 2 * time.Second // for a StasisStart still on its way
)

var (
	// ErrNotMember is returned by SetMember for an extension not allowed in the queue.
	ErrNotMember = errors.New("extension is not a member of the queue")
	// ErrStopped is returned by SetMember once Run has returned.
	ErrStopped = errors.New("queue engine stopped")
	// ErrRouteGone is wrapped by Routes.Exits when the queue block, or its flow,
	// is no longer there.
	ErrRouteGone = errors.New("the queue block is gone")
)

// call is an open turn with what the engine keeps in memory about it.
type call struct {
	Turn
	exits     Exits
	haveExits bool

	held   *leg // answered while the caller was in a branch
	heldAt time.Time
	talked bool // the branch connected the caller while being pulled back
	silent bool // music could not be started

	missing     bool      // an end of the connected call was not listed by the last sweep
	gone        bool      // the queue block or its flow is no longer there
	left        bool      // the caller left the application unasked, or was transferred
	handedOver  bool      // the member's place was taken by a transfer
	noOffer     bool      // could not be pulled back; wait for it to return
	check       bool      // still to be matched against Asterisk
	unsure      bool      // may be talking unnoticed: not rung, timed or judged
	unsureUntil time.Time // when a reconnect's unsure is given up; zero if none
}

// leg is one ringing (or held) call to a member's endpoint.
type leg struct {
	id, turnID, queueID, extensionID, channel string
}

type memberKey struct{ queueID, extensionID string }

// command runs a function on the engine's goroutine.
type command struct {
	fn   func()
	done chan struct{}
}

func (command) isEvent() {}

// Engine owns callers' turns. Run's goroutine owns every field below the
// mailbox; other goroutines go through Post, do or Reachable.
type Engine struct {
	tel    Telephony
	store  Store
	routes Routes
	now    func() time.Time
	log    *zap.Logger

	tickEvery time.Duration

	mu        sync.Mutex // guards inbox and reachable
	inbox     []Event
	reachable map[string]bool
	wake      chan struct{}
	stopped   chan struct{}

	ctx          context.Context
	plays        sync.WaitGroup
	queues       map[string]Config
	members      map[string][]Member
	devices      map[string]DeviceState
	turns        map[string]*call // open turns by ID
	legs         map[string]*leg  // ringing, by attempt ID
	retryAfter   map[string]time.Time
	lastRung     map[string]string
	lastCall     map[string]time.Time // extensionID
	unsaved      map[string]Turn
	dirtyMembers map[memberKey]bool
	parked       map[string]string // channel → "back" or "leave", awaiting restore
	loaded       bool              // queues have been read
	pending      bool              // a restore has not finished
	sweptAt      time.Time

	unreadable map[string]bool // endpoints counted unavailable until read
	unloaded   map[string]bool // queues whose members could not be read
	playing    map[string]bool // channels hearing the answer to a phone code
	strays     map[string]bool // callers without a turn, found by a restore
	strayAt    time.Time

	devicesDue bool      // devices are to be read again after a reconnect
	devicesAt  time.Time // when devices were last read while the database was down
}

// NewEngine makes an engine; nothing happens until Run.
func NewEngine(t Telephony, s Store, r Routes, now func() time.Time) *Engine {
	return &Engine{
		tel: t, store: s, routes: r, now: now, log: zap.NewNop(),
		tickEvery: time.Second,
		wake:      make(chan struct{}, 1),
		stopped:   make(chan struct{}),
		reachable: map[string]bool{},
		queues:    map[string]Config{}, members: map[string][]Member{},
		devices: map[string]DeviceState{}, turns: map[string]*call{}, legs: map[string]*leg{},
		retryAfter: map[string]time.Time{}, lastRung: map[string]string{}, lastCall: map[string]time.Time{},
		unsaved: map[string]Turn{}, dirtyMembers: map[memberKey]bool{}, parked: map[string]string{},
		unreadable: map[string]bool{}, unloaded: map[string]bool{}, playing: map[string]bool{}, strays: map[string]bool{},
	}
}

// SetLogger must be called before Run.
func (e *Engine) SetLogger(l *zap.Logger) { e.log = l }

// Post queues an event. It never drops and never blocks.
func (e *Engine) Post(ev Event) {
	e.mu.Lock()
	e.inbox = append(e.inbox, ev)
	e.mu.Unlock()
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) drain() []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	evs := e.inbox
	e.inbox = nil
	return evs
}

// Run processes events until ctx ends. It must be called once.
func (e *Engine) Run(ctx context.Context) {
	defer close(e.stopped)
	defer e.plays.Wait()
	// Work already started is finished; each call has its own timeout.
	e.ctx = context.WithoutCancel(ctx)
	e.sweptAt = e.now()
	e.reconnected()
	e.settle()
	ticker := time.NewTicker(e.tickEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.Post(Tick{}) // behind whatever has already arrived
		case <-e.wake:
			for _, ev := range e.drain() {
				if ctx.Err() != nil {
					return
				}
				e.handle(ev)
			}
		}
	}
}

func (e *Engine) do(ctx context.Context, fn func()) error {
	done := make(chan struct{})
	e.Post(command{fn, done})
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-e.stopped:
		return ErrStopped
	}
}

// Reload re-reads queues and members after a change.
func (e *Engine) Reload(ctx context.Context) {
	_ = e.do(ctx, func() {
		if err := e.reload(); err != nil {
			e.log.Error("reload queues", zap.Error(err))
		}
	})
}

// SetMember joins, leaves, pauses or unpauses an allowed extension.
func (e *Engine) SetMember(ctx context.Context, queueID, extensionID string, joined, paused bool) error {
	var result error
	if err := e.do(ctx, func() { result = e.setMember(queueID, extensionID, joined, paused) }); err != nil {
		return err
	}
	return result
}

// Reachable reports whether a queue member's extension has a phone to ring.
func (e *Engine) Reachable(extensionID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reachable[extensionID]
}

func (e *Engine) handle(ev Event) {
	var done chan struct{}
	switch ev := ev.(type) {
	case CallerEntered:
		e.entered(ev)
	case ChannelGone:
		e.channelGone(ev.ID)
	case ChannelLeft:
		e.channelLeft(ev.ID)
	case ChannelTalking:
		e.talking(ev.ID)
	case ChannelReplaced:
		e.replacedChannel(ev.Old, ev.New)
	case MemberAnswered:
		e.answered(ev)
	case DeviceChanged:
		e.devices[ev.Endpoint] = ev.State
		delete(e.unreadable, ev.Endpoint)
	case Connected:
		e.reconnected()
	case Tick:
		e.tick()
	case command:
		ev.fn()
		done = ev.done
	}
	e.settle()
	if done != nil {
		close(done)
	}
}

// ---- callers ----

var flowContext = regexp.MustCompile(`^echopbx-t([0-9]+)-flows$`)

func tenantOf(context string) (int, bool) {
	m := flowContext.FindStringSubmatch(context)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

func (e *Engine) entered(ev CallerEntered) {
	ch, args := ev.Channel, ev.Args
	delete(e.strays, ch.ID)
	switch {
	case len(args) == 3 && args[0] == "queue":
		e.enterFlow(ch, args[1], args[2])
	case len(args) == 2 && args[0] == "direct":
		e.enterDirect(ch, args[1])
	case len(args) == 1 && args[0] == "back":
		e.back(ch)
	case len(args) == 3 && args[0] == "leave":
		e.leave(ch)
	case len(args) == 3 && args[0] == "member":
		e.phoneCode(ch, args[1], args[2])
	default:
		e.log.Warn("unknown Stasis arguments", zap.Strings("args", args))
		e.hangup(ch.ID)
	}
}

func (e *Engine) enterFlow(ch Channel, flowKey, blockExten string) {
	tenant, ok := tenantOf(ch.Context)
	key, err := strconv.Atoi(flowKey)
	if !ok || err != nil {
		e.hangup(ch.ID)
		return
	}
	ctx, cancel := e.callContext()
	queueID, flowID, nodeID, priority, err := e.routes.Entry(ctx, tenant, key, blockExten)
	cancel()
	if err != nil {
		// The block's exits are unknown: leave it to the dialplan.
		e.log.Error("resolve queue block", zap.Error(err))
		if old := e.turnOf(ch.ID); old != nil {
			e.replaced(old)
		}
		e.continueTo(ch.ID, Target{}, nil)
		return
	}
	e.enter(ch, tenant, queueID, flowID, nodeID, priority)
}

func (e *Engine) enterDirect(ch Channel, queueKey string) {
	tenant, ok := tenantOf(ch.Context)
	if !ok {
		e.hangup(ch.ID)
		return
	}
	q, ok := e.queueByKey(tenant, queueKey)
	if !ok {
		e.hangup(ch.ID)
		return
	}
	e.enter(ch, tenant, q.ID, "", "", directPriority)
}

func (e *Engine) enter(ch Channel, tenant int, queueID, flowID, nodeID string, priority int) {
	e.ensureLoaded()
	q, known := e.queues[queueID]
	if known && q.TenantNumber != tenant {
		e.log.Warn("queue belongs to another tenant", zap.Int("tenant", tenant), zap.String("queue", queueID))
		e.hangup(ch.ID)
		return
	}
	if old := e.turnOf(ch.ID); old != nil {
		if old.QueueID == queueID && old.State != TurnConnected {
			// The flow looped back to the block: the turn is kept.
			old.FlowID, old.NodeID = flowID, nodeID
			e.returned(old, ch)
			return
		}
		e.replaced(old)
	}
	c := &call{Turn: Turn{
		ID: newID(), TenantID: q.TenantID, QueueID: queueID, ChannelID: ch.ID, ChannelName: ch.Name,
		Caller: ch.Caller, Priority: priority, ArrivedAt: e.now(), State: TurnWaiting, FlowID: flowID, NodeID: nodeID,
	}}
	_ = e.refreshExits(c)
	if !known {
		e.sendExit(c, c.exits.Unavailable)
		return
	}
	if _, ok := e.members[queueID]; !ok {
		if err := e.loadMembers(queueID); err != nil {
			e.log.Error("load queue members", zap.Error(err))
			e.reject(c, OutcomeUnavailable, c.exits.Unavailable)
			return
		}
	}
	e.readNewDevices(queueID)
	if !Staffed(e.world(), queueID) {
		e.reject(c, OutcomeNobody, c.exits.Nobody)
		return
	}
	if q.MaxCallers > 0 && e.waitingIn(queueID) >= q.MaxCallers {
		e.reject(c, OutcomeFull, c.exits.Full)
		return
	}
	if err := e.save(c); err != nil {
		// The later retry closes the row in case the failed insert did commit.
		e.reject(c, OutcomeUnavailable, c.exits.Unavailable)
		return
	}
	e.turns[c.ID] = c
	e.startMusic(c)
	e.watch(c.ChannelID)
}

// reject records a caller who never got a turn and sends it on its way.
func (e *Engine) reject(c *call, outcome Outcome, to Target) {
	c.State, c.Outcome = TurnEnded, outcome
	_ = e.save(c)
	e.sendExit(c, to)
}

// replaced ends the turn of a channel that has entered somewhere else.
func (e *Engine) replaced(c *call) {
	if c.State == TurnConnected {
		member := c.MemberChannel
		e.finish(c, OutcomeAnswered)
		if member != "" {
			e.hangup(member)
		}
		return
	}
	e.finish(c, OutcomeLeft)
}

func (e *Engine) back(ch Channel) {
	if c := e.turnOf(ch.ID); c != nil {
		e.returned(c, ch)
		return
	}
	if e.pending {
		// The turn may not have been read yet: hold the caller.
		e.parked[ch.ID] = "back"
		ctx, cancel := e.callContext()
		defer cancel()
		e.warn("start music", e.tel.StartMusic(ctx, ch.ID, "default"))
		return
	}
	e.hangup(ch.ID)
}

// returned handles a caller coming out of a branch.
func (e *Engine) returned(c *call, ch Channel) {
	c.left, c.noOffer, c.talked = false, false, false
	c.check, c.unsure, c.unsureUntil = false, false, time.Time{}
	c.ChannelName = ch.Name
	if c.State == TurnConnected {
		// Taken out of the bridge, by a redirect of ours that came late: put
		// the two back together.
		member := &leg{turnID: c.ID, queueID: c.QueueID, extensionID: c.AnsweredBy, channel: c.MemberChannel}
		c.MemberChannel = ""
		if member.channel != "" {
			e.connect(c, member)
			return
		}
	}
	if h := c.held; h != nil {
		c.held = nil
		e.connect(c, h)
		return
	}
	c.State = TurnWaiting
	if _, ok := e.queues[c.QueueID]; !ok && e.loaded {
		e.eject(c, OutcomeUnavailable)
		return
	}
	_ = e.refreshExits(c)
	_ = e.save(c)
	e.startMusic(c)
}

func (e *Engine) leave(ch Channel) {
	if c := e.turnOf(ch.ID); c != nil {
		e.replaced(c)
	} else if e.pending {
		e.parked[ch.ID] = "leave"
	}
	e.continueTo(ch.ID, Target{}, nil)
}

func (e *Engine) talking(id string) {
	c := e.turnOf(id)
	switch {
	case c == nil || c.talked:
	case c.State == TurnBranch:
		e.finish(c, OutcomeAnswered)
	case c.held != nil:
		c.talked = true // the redirect is already on its way
	}
}

func (e *Engine) channelLeft(id string) {
	delete(e.strays, id)
	delete(e.playing, id)
	if c := e.turnOf(id); c != nil {
		switch c.State {
		case TurnWaiting:
			// Hung up, or taken by someone else: stop the phones now. The turn
			// ends when the channel is gone.
			c.left = true
			e.cancelLegs(func(l *leg) bool { return l.turnID == c.ID })
		case TurnConnected:
			c.left = true
		}
	}
}

func (e *Engine) channelGone(id string) {
	delete(e.parked, id)
	delete(e.strays, id)
	delete(e.playing, id)
	for _, l := range e.legs {
		if l.channel == id {
			e.legEnded(l)
			return
		}
	}
	for _, c := range e.turns {
		if c.held != nil && c.held.channel == id {
			e.releaseHeld(c)
			return
		}
	}
	if c := e.turnOf(id); c != nil {
		e.callerGone(c, OutcomeAbandoned)
		return
	}
	for _, c := range e.turns {
		if c.State == TurnConnected && c.MemberChannel == id {
			e.memberGone(c, !c.left)
			return
		}
	}
}

func (e *Engine) callerGone(c *call, outcome Outcome) {
	if c.State == TurnConnected {
		member := c.MemberChannel
		e.finish(c, OutcomeAnswered)
		if member != "" {
			e.hangup(member)
		}
		return
	}
	if c.talked {
		outcome = OutcomeAnswered
	}
	e.finish(c, outcome)
}

func (e *Engine) memberGone(c *call, hangUpCaller bool) {
	e.finish(c, OutcomeAnswered)
	if hangUpCaller {
		e.hangup(c.ChannelID)
	}
}

// ---- transfers ----

// replacedChannel moves a connected call to the channel a transfer put in the
// place of one of its ends. The newcomer is never hung up as a stranger: who it
// stands in for may be unknown, and it may be talking.
func (e *Engine) replacedChannel(old string, ch Channel) {
	for _, c := range e.turns {
		if c.State != TurnConnected {
			continue
		}
		switch old {
		case c.MemberChannel:
			c.MemberChannel, c.missing = ch.ID, false
			e.handOver(c)
			_ = e.save(c)
		case c.ChannelID:
			c.ChannelID, c.ChannelName, c.left = ch.ID, ch.Name, false
			_ = e.save(c)
		default:
			continue
		}
		e.watch(ch.ID)
		return
	}
}

// handOver frees a member whose place another channel took. The turn lasts as
// long as the call, which the engine still has to end.
func (e *Engine) handOver(c *call) {
	if !c.handedOver {
		c.handedOver = true
		e.lastCall[c.AnsweredBy] = e.now()
	}
}

// ---- answering ----

func (e *Engine) answered(ev MemberAnswered) {
	l, ok := e.legs[ev.AttemptID]
	if !ok {
		for _, c := range e.turns {
			if c.MemberChannel == ev.ChannelID || (c.held != nil && c.held.channel == ev.ChannelID) {
				return // delivered twice
			}
		}
		e.hangup(ev.ChannelID)
		return
	}
	delete(e.legs, l.id)
	l.channel = ev.ChannelID
	c := e.turns[l.turnID]
	if c == nil || (c.State != TurnWaiting && c.State != TurnBranch) || (c.State == TurnWaiting && c.left) {
		e.hangup(l.channel)
		return
	}
	e.cancelLegs(func(o *leg) bool { return o.turnID == c.ID || o.extensionID == l.extensionID })
	delete(e.retryAfter, l.extensionID)
	if m := e.member(l.queueID, l.extensionID); m != nil && m.Missed > 0 {
		m.Missed = 0
		e.saveMember(l.queueID, *m)
	}
	if c.State == TurnWaiting {
		e.stopMusic(c.ChannelID)
		e.connect(c, l)
		return
	}
	e.pullBack(c, l)
}

// connect saves nothing first: the caller must not sit in silence waiting for
// the database, and a restore finds the pair by their bridge.
func (e *Engine) connect(c *call, l *leg) {
	ctx, cancel := e.callContext()
	err := e.tel.Connect(ctx, c.ChannelID, l.channel)
	cancel()
	if err != nil {
		e.log.Warn("connect caller and member", zap.Error(err))
		hungUp := e.hangup(l.channel)
		e.delay(l.extensionID, c.QueueID)
		c.State = TurnWaiting
		_ = e.save(c)
		if hungUp != nil {
			// The two may be bridged after all: find out before doing more.
			c.check, c.unsure = true, true
			return
		}
		e.startMusic(c)
		return
	}
	c.State, c.AnsweredBy, c.MemberChannel = TurnConnected, l.extensionID, l.channel
	_ = e.save(c)
}

func (e *Engine) pullBack(c *call, l *leg) {
	peer, err := e.peer(c.ChannelID)
	if err == nil && peer != "" {
		// Talking already, though no Dial event has said so yet.
		e.hangup(l.channel)
		e.finish(c, OutcomeAnswered)
		return
	}
	_ = e.refreshExits(c)
	switch {
	case err != nil: // cannot tell whether the caller is talking
	case c.exits.Back == (Target{}):
		err = errors.New("the block has no way back")
	default:
		err = e.redirect(c.ChannelName, c.exits.Back)
	}
	if err != nil {
		e.log.Warn("pull the caller back", zap.Error(err))
		e.hangup(l.channel)
		c.noOffer = true
		return
	}
	c.held, c.heldAt, c.State = l, e.now(), TurnConnecting
	_ = e.save(c)
}

func (e *Engine) redirect(channelName string, to Target) error {
	ctx, cancel := e.callContext()
	defer cancel()
	return e.tel.PullBack(ctx, channelName, to)
}

// releaseHeld gives up on a member who was waiting for a pulled-back caller. A
// caller who was reported talking keeps the turn too, until the time to come
// back is over: the redirect may still have caught it.
func (e *Engine) releaseHeld(c *call) {
	c.held = nil
	c.State = TurnBranch
	_ = e.save(c)
	e.expireTalked(c)
}

func (e *Engine) expireTalked(c *call) {
	if c.talked && c.held == nil && e.now().Sub(c.heldAt) >= pullbackWait {
		e.finish(c, OutcomeAnswered)
	}
}

// ---- members ----

func (e *Engine) member(queueID, extensionID string) *Member {
	for i := range e.members[queueID] {
		if e.members[queueID][i].ExtensionID == extensionID {
			return &e.members[queueID][i]
		}
	}
	return nil
}

// saveMember records engine-made changes; memory stays authoritative.
func (e *Engine) saveMember(queueID string, m Member) {
	key := memberKey{queueID, m.ExtensionID}
	ctx, cancel := e.callContext()
	defer cancel()
	if err := e.store.SetMemberState(ctx, queueID, m.ExtensionID, m.Joined, m.Paused, m.Missed); err != nil {
		e.log.Error("save queue member", zap.Error(err))
		e.dirtyMembers[key] = true
		return
	}
	delete(e.dirtyMembers, key)
}

// applyMember stores a requested change first and only then adopts it.
func (e *Engine) applyMember(queueID string, m *Member, joined, paused bool) error {
	missed := m.Missed
	resumed := (m.Paused && !paused) || (!m.Joined && joined)
	if resumed {
		missed = 0
	}
	ctx, cancel := e.callContext()
	defer cancel()
	if err := e.store.SetMemberState(ctx, queueID, m.ExtensionID, joined, paused, missed); err != nil {
		return err
	}
	m.Joined, m.Paused, m.Missed = joined, paused, missed
	delete(e.dirtyMembers, memberKey{queueID, m.ExtensionID})
	if resumed {
		delete(e.retryAfter, m.ExtensionID)
	}
	return nil
}

func (e *Engine) setMember(queueID, extensionID string, joined, paused bool) error {
	m := e.member(queueID, extensionID)
	if m == nil {
		// Allowed a moment ago, perhaps.
		if err := e.reload(); err != nil {
			return err
		}
		if m = e.member(queueID, extensionID); m == nil {
			return ErrNotMember
		}
	}
	if err := e.applyMember(queueID, m, joined, paused); err != nil {
		return err
	}
	e.refreshDevices(queueID)
	return nil
}

// endpointOf is the PJSIP endpoint in a channel name, "" for other channels.
func endpointOf(channelName string) string {
	rest, ok := strings.CutPrefix(channelName, "PJSIP/")
	if i := strings.LastIndex(rest, "-"); ok && i > 0 {
		return rest[:i]
	}
	return ""
}

func (e *Engine) memberByEndpoint(queueID, endpoint string) *Member {
	for i := range e.members[queueID] {
		if endpoint != "" && slices.Contains(e.members[queueID][i].Endpoints, endpoint) {
			return &e.members[queueID][i]
		}
	}
	return nil
}

// phoneCode joins, leaves or pauses the extension that dialled, identified by
// its channel and never by caller ID.
func (e *Engine) phoneCode(ch Channel, action, queueKey string) {
	sound := "beeperr"
	defer func() { e.playAndHangup(ch.ID, "sound:"+sound) }()
	tenant, ok := tenantOf(ch.Context)
	if !ok {
		return
	}
	q, ok := e.queueByKey(tenant, queueKey)
	if !ok {
		return
	}
	m := e.memberByEndpoint(q.ID, endpointOf(ch.Name))
	if m == nil {
		return
	}
	var joined, paused bool
	var done string
	switch action {
	case "join":
		joined, paused, done = true, false, "agent-loginok"
	case "leave":
		joined, paused, done = false, false, "agent-loggedoff"
	case "pause":
		joined, paused, done = m.Joined, !m.Paused, "agent-loginok"
		if paused {
			done = "agent-loggedoff"
		}
	default:
		return
	}
	if err := e.applyMember(q.ID, m, joined, paused); err != nil {
		e.log.Error("save queue member", zap.Error(err))
		return
	}
	e.refreshDevices(q.ID)
	sound = done
}

// playAndHangup runs off the engine's goroutine: Play lasts as long as the sound.
func (e *Engine) playAndHangup(channel, sound string) {
	e.playing[channel] = true
	e.plays.Add(1)
	go func(base context.Context) {
		defer e.plays.Done()
		ctx, cancel := context.WithTimeout(base, callTimeout)
		e.warn("play", e.tel.Play(ctx, channel, sound))
		cancel()
		ctx, cancel = context.WithTimeout(base, callTimeout)
		defer cancel()
		e.warn("hang up", e.tel.Hangup(ctx, channel))
	}(e.ctx)
}

// ---- ringing ----

func (e *Engine) legEnded(l *leg) {
	delete(e.legs, l.id)
	for _, o := range e.legs {
		if o.turnID == l.turnID && o.extensionID == l.extensionID {
			return
		}
	}
	m := e.member(l.queueID, l.extensionID)
	if m == nil {
		return
	}
	q := e.queues[l.queueID]
	m.Missed++
	e.delay(l.extensionID, l.queueID)
	if q.AutopauseAfter > 0 && m.Missed >= q.AutopauseAfter {
		m.Paused = true
	}
	e.saveMember(l.queueID, *m)
}

func (e *Engine) delay(extensionID, queueID string) {
	// At least a second: a phone that rejects at once would be rung without end.
	e.retryAfter[extensionID] = e.now().Add(time.Duration(max(e.queues[queueID].RetrySeconds, 1)) * time.Second)
}

// cancelLegs hangs up ringing legs; a cancelled leg is not a missed call.
func (e *Engine) cancelLegs(match func(*leg) bool) {
	for id, l := range e.legs {
		if match(l) {
			delete(e.legs, id)
			e.hangup(l.channel)
		}
	}
}

// world is the state Dispatch, Staffed and Position work on.
func (e *Engine) world() World {
	w := World{
		Now: e.now(), Queues: e.queues, Members: map[string][]Member{}, Devices: e.devices,
		Ringing: map[string]bool{}, RetryAfter: e.retryAfter, LastRung: e.lastRung, Offered: map[string]bool{},
	}
	for queueID, ms := range e.members {
		out := slices.Clone(ms)
		for i := range out {
			if at := e.lastCall[out[i].ExtensionID]; at.After(out[i].LastCallAt) {
				out[i].LastCallAt = at
			}
		}
		w.Members[queueID] = out
	}
	for _, c := range e.turns {
		w.Turns = append(w.Turns, c.Turn)
		// A member with a call of ours is busy before its device says so.
		if c.held != nil {
			w.Ringing[c.held.extensionID] = true
		}
		if c.State == TurnConnected && c.MemberChannel != "" && !c.handedOver {
			w.Ringing[c.AnsweredBy] = true
		}
	}
	for _, l := range e.legs {
		w.Ringing[l.extensionID] = true
		w.Offered[l.turnID] = true
	}
	return w
}

func (e *Engine) dispatch() {
	// A caller in a branch is only offered if it can be fetched back: otherwise
	// whoever answers is hung up.
	stranded := map[string]bool{}
	if !e.tel.CanPullBack() {
		for id, c := range e.turns {
			stranded[id] = c.State == TurnBranch
		}
		e.cancelLegs(func(l *leg) bool { return stranded[l.turnID] })
	}
	w := e.world()
	w.Turns = slices.DeleteFunc(w.Turns, func(t Turn) bool {
		c := e.turns[t.ID]
		return c.left || c.noOffer || c.talked || c.unsure || stranded[t.ID]
	})
	for _, o := range Dispatch(w) {
		c := e.turns[o.TurnID]
		q := e.queues[c.QueueID]
		hung := false
		for _, extensionID := range o.ExtensionIDs {
			m := e.member(q.ID, extensionID)
			e.lastRung[q.ID] = extensionID
			rang := false
			for _, endpoint := range m.Endpoints {
				id := newID()
				ctx, cancel := e.callContext()
				channel, err := e.tel.Ring(ctx, id, endpoint, c.Caller, q.RingSeconds)
				cancel()
				if err != nil {
					e.log.Warn("ring", zap.String("endpoint", endpoint), zap.Error(err))
					if hung = errors.Is(err, context.DeadlineExceeded); hung {
						break
					}
					continue
				}
				e.legs[id] = &leg{id: id, turnID: c.ID, queueID: q.ID, extensionID: extensionID, channel: channel}
				rang = true
			}
			if !rang {
				e.retryAfter[extensionID] = e.now().Add(time.Duration(max(q.RetrySeconds, 1)) * time.Second)
			}
			if hung {
				return // a hanging Asterisk: do not wait once per phone
			}
		}
	}
}

// ---- turns ----

func (e *Engine) turnOf(channelID string) *call {
	for _, c := range e.turns {
		if c.ChannelID == channelID {
			return c
		}
	}
	return nil
}

// ordered returns the open turns, oldest first.
func (e *Engine) ordered() []*call {
	out := make([]*call, 0, len(e.turns))
	for _, c := range e.turns {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *call) int {
		if d := a.ArrivedAt.Compare(b.ArrivedAt); d != 0 {
			return d
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (e *Engine) waitingIn(queueID string) int {
	n := 0
	for _, c := range e.turns {
		if c.QueueID == queueID && c.State != TurnConnected {
			n++
		}
	}
	return n
}

// finish ends a turn and cancels what rings for it. Hanging up the other side
// of a connected call is the caller's job.
func (e *Engine) finish(c *call, outcome Outcome) {
	e.cancelLegs(func(l *leg) bool { return l.turnID == c.ID })
	if c.held != nil {
		e.hangup(c.held.channel)
		c.held = nil
	}
	if c.State == TurnConnected && c.AnsweredBy != "" && !c.handedOver {
		e.lastCall[c.AnsweredBy] = e.now()
	}
	c.State, c.Outcome = TurnEnded, outcome
	delete(e.turns, c.ID)
	_ = e.save(c)
}

// eject ends a turn and sends the caller to the exit for the outcome.
func (e *Engine) eject(c *call, outcome Outcome) {
	_ = e.refreshExits(c)
	to := c.exits.Unavailable
	if outcome == OutcomeNobody {
		to = c.exits.Nobody
	}
	waiting := c.State == TurnWaiting
	e.finish(c, outcome)
	if waiting {
		e.stopMusic(c.ChannelID)
	}
	e.sendExit(c, to)
}

func (e *Engine) sendExit(c *call, to Target) {
	switch {
	case !c.haveExits || c.gone:
		e.continueTo(c.ChannelID, Target{}, nil)
	case to == (Target{}):
		e.hangup(c.ChannelID)
	default:
		e.continueTo(c.ChannelID, to, nil)
	}
}

func (e *Engine) refreshExits(c *call) error {
	if c.FlowID == "" {
		c.haveExits = true
		return nil
	}
	ctx, cancel := e.callContext()
	defer cancel()
	exits, err := e.routes.Exits(ctx, c.FlowID, c.NodeID)
	if errors.Is(err, ErrRouteGone) {
		// For good: what was read before may name other blocks by now. Every
		// exit is the dialplan's own; only the way back stays the same.
		c.exits, c.haveExits, c.gone = Exits{Back: c.exits.Back}, true, true
		return nil
	}
	if err != nil {
		e.log.Warn("read queue exits", zap.Error(err)) // keep what we have
		return err
	}
	c.exits, c.haveExits, c.gone = exits, true, false
	return nil
}

func (e *Engine) save(c *call) error {
	t := c.Turn
	t.Fired = slices.Clone(t.Fired)
	ctx, cancel := e.callContext()
	defer cancel()
	if err := e.store.SaveTurn(ctx, t); err != nil {
		e.log.Error("save queue turn", zap.String("turn", t.ID), zap.Error(err))
		// A rejected arrival is stored as it ends up, not as it was tried.
		e.unsaved[t.ID] = t
		return err
	}
	delete(e.unsaved, t.ID)
	return nil
}

// ---- time and rules ----

func (e *Engine) tick() {
	e.giveUpUnsure()
	switch {
	case e.pending:
		e.restore()
	case e.unmatched():
		e.rematch()
	}
	e.retrySaves()
	e.readUnreadable()
	e.loadUnloaded()
	e.readMissingExits()
	for _, c := range e.ordered() {
		if c.held != nil && e.now().Sub(c.heldAt) >= pullbackWait {
			e.hangup(c.held.channel)
			e.delay(c.held.extensionID, c.QueueID)
			e.releaseHeld(c)
			continue
		}
		e.expireTalked(c)
		if c.silent && c.State == TurnWaiting && !c.left {
			e.startMusic(c)
		}
	}
	e.sweep()
	e.releaseStrays()
}

func (e *Engine) readMissingExits() {
	for _, c := range e.ordered() {
		if !c.haveExits && errors.Is(e.refreshExits(c), context.DeadlineExceeded) {
			return
		}
	}
}

func (e *Engine) retrySaves() {
	for id, t := range e.unsaved {
		if _, ok := e.queues[t.QueueID]; !ok && e.loaded {
			delete(e.unsaved, id) // its rows went with the queue
			continue
		}
		ctx, cancel := e.callContext()
		err := e.store.SaveTurn(ctx, t)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return // a hanging database: do not wait once per row
		}
		if err == nil {
			delete(e.unsaved, id)
		}
	}
	for key := range e.dirtyMembers {
		m := e.member(key.queueID, key.extensionID)
		if m == nil {
			delete(e.dirtyMembers, key)
			continue
		}
		e.saveMember(key.queueID, *m)
	}
}

// settle applies the queue rules after every event.
func (e *Engine) settle() {
	if e.loaded {
		e.cancelLegs(func(l *leg) bool {
			m := e.member(l.queueID, l.extensionID)
			return m == nil || !m.Joined || m.Paused
		})
		e.judge()
	}
	e.runTimers()
	e.dispatch()

	reachableNow := map[string]bool{}
	w := World{Devices: e.devices}
	for _, ms := range e.members {
		for _, m := range ms {
			if reachable(w, m) {
				reachableNow[m.ExtensionID] = true
			}
		}
	}
	e.mu.Lock()
	e.reachable = reachableNow
	e.mu.Unlock()
}

// judge sends away waiting callers whose queue is gone or has nobody on it. A
// caller in a branch is judged when it is back.
func (e *Engine) judge() {
	for _, c := range e.ordered() {
		if c.unsure {
			continue
		}
		if _, ok := e.queues[c.QueueID]; !ok {
			e.cancelLegs(func(l *leg) bool { return l.turnID == c.ID })
			if c.State == TurnWaiting && !c.left {
				e.eject(c, OutcomeUnavailable)
			}
			continue
		}
		// Device states may be stale until a restore has finished.
		_, known := e.members[c.QueueID]
		if c.State != TurnWaiting || c.left || e.pending || !known || !c.haveExits {
			continue
		}
		if !Staffed(e.world(), c.QueueID) {
			e.eject(c, OutcomeNobody)
		}
	}
}

// runTimers sends each waiting caller to the earliest event that is due.
func (e *Engine) runTimers() {
	for _, c := range e.ordered() {
		if c.State != TurnWaiting || c.left || c.unsure {
			continue
		}
		if _, ok := e.queues[c.QueueID]; !ok {
			continue
		}
		due := 0
		for seconds := range c.exits.After {
			if (due == 0 || seconds < due) && !slices.Contains(c.Fired, seconds) &&
				e.now().Sub(c.ArrivedAt) >= time.Duration(seconds)*time.Second {
				due = seconds
			}
		}
		if due != 0 {
			e.fire(c, due)
		}
	}
}

func (e *Engine) fire(c *call, seconds int) {
	_ = e.refreshExits(c)
	to := c.exits.After[seconds]
	c.Fired = append(c.Fired, seconds)
	if to == (Target{}) {
		_ = e.save(c)
		return
	}
	e.stopMusic(c.ChannelID)
	e.watch(c.ChannelID)
	c.State = TurnBranch
	_ = e.save(c)
	vars := map[string]string{"ECHOPBX_H": "0"}
	err := e.continueCall(c.ChannelID, to, vars)
	if err != nil {
		err = e.continueCall(c.ChannelID, to, vars)
	}
	if err != nil {
		e.log.Warn("run queue event", zap.Error(err))
		c.State = TurnWaiting
		_ = e.save(c)
		e.startMusic(c)
	}
}

// ---- telephony helpers ----

func (e *Engine) callContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(e.ctx, callTimeout)
}

func (e *Engine) warn(what string, err error) {
	if err != nil {
		e.log.Warn(what, zap.Error(err))
	}
}

func (e *Engine) startMusic(c *call) {
	ctx, cancel := e.callContext()
	defer cancel()
	err := e.tel.StartMusic(ctx, c.ChannelID, e.queues[c.QueueID].Music)
	e.warn("start music", err)
	c.silent = err != nil
}

func (e *Engine) stopMusic(channel string) {
	ctx, cancel := e.callContext()
	defer cancel()
	e.warn("stop music", e.tel.StopMusic(ctx, channel))
}

func (e *Engine) watch(channel string) {
	ctx, cancel := e.callContext()
	defer cancel()
	e.warn("watch channel", e.tel.Watch(ctx, channel))
}

func (e *Engine) hangup(channel string) error {
	ctx, cancel := e.callContext()
	defer cancel()
	err := e.tel.Hangup(ctx, channel)
	e.warn("hang up", err)
	return err
}

func (e *Engine) continueCall(channel string, to Target, vars map[string]string) error {
	ctx, cancel := e.callContext()
	defer cancel()
	return e.tel.Continue(ctx, channel, to, vars)
}

// continueTo hands a caller without a turn back to the dialplan. One that
// cannot be handed back is hung up rather than left in silence.
func (e *Engine) continueTo(channel string, to Target, vars map[string]string) {
	err := e.continueCall(channel, to, vars)
	if err != nil {
		err = e.continueCall(channel, to, vars)
	}
	if err != nil {
		e.log.Error("continue in the dialplan", zap.Error(err))
		e.hangup(channel)
	}
}

// newID is a random UUID.
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
