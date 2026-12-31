package queue

import (
	"errors"
	"strconv"
	"time"

	"go.uber.org/zap"
)

const sweepEvery = 10 * time.Second

// ---- queues and members ----

// reload reads queues, members and device states. What cannot be read is kept
// as it was.
func (e *Engine) reload() error {
	ctx, cancel := e.callContext()
	queues, err := e.store.AllQueues(ctx)
	cancel()
	if err != nil {
		return err
	}
	e.queues = map[string]Config{}
	for _, q := range queues {
		e.queues[q.ID] = q
	}
	e.loaded = true
	for queueID := range e.members {
		if _, ok := e.queues[queueID]; !ok {
			delete(e.members, queueID)
		}
	}
	var failed []error
	for _, q := range queues {
		if err := e.loadMembers(q.ID); err != nil {
			failed = append(failed, err)
		}
		e.refreshDevices(q.ID)
	}
	return errors.Join(failed...)
}

func (e *Engine) ensureLoaded() {
	if !e.loaded {
		if err := e.reload(); err != nil {
			e.log.Error("load queues", zap.Error(err))
		}
	}
}

func (e *Engine) loadMembers(queueID string) error {
	ctx, cancel := e.callContext()
	defer cancel()
	members, err := e.store.QueueMembers(ctx, queueID)
	if err != nil {
		return err
	}
	for i := range members {
		m := &members[i]
		if !e.dirtyMembers[memberKey{queueID, m.ExtensionID}] {
			continue
		}
		if old := e.member(queueID, m.ExtensionID); old != nil {
			m.Joined, m.Paused, m.Missed = old.Joined, old.Paused, old.Missed
		}
	}
	e.members[queueID] = members
	return nil
}

func (e *Engine) refreshDevices(queueID string) {
	for _, m := range e.members[queueID] {
		for _, endpoint := range m.Endpoints {
			e.readDevice(endpoint)
		}
	}
}

func (e *Engine) readMissingDevices() {
	for _, ms := range e.members {
		for _, m := range ms {
			for _, endpoint := range m.Endpoints {
				if _, ok := e.devices[endpoint]; !ok {
					e.readDevice(endpoint)
				}
			}
		}
	}
}

func (e *Engine) readDevice(endpoint string) {
	ctx, cancel := e.callContext()
	defer cancel()
	state, err := e.tel.DeviceState(ctx, endpoint)
	if err != nil {
		e.log.Warn("read device state", zap.String("endpoint", endpoint), zap.Error(err))
		return
	}
	e.devices[endpoint] = state
}

func (e *Engine) queueByKey(tenant int, key string) (Config, bool) {
	e.ensureLoaded()
	n, err := strconv.Atoi(key)
	if err != nil {
		return Config{}, false
	}
	for _, q := range e.queues {
		if q.TenantNumber == tenant && q.Key == n {
			return q, true
		}
	}
	return Config{}, false
}

// ---- restart and reconnect ----

// reconnected starts matching turns against Asterisk, at startup and whenever
// events may have been missed.
func (e *Engine) reconnected() {
	e.cancelLegs(func(*leg) bool { return true })
	for _, c := range e.turns {
		c.check = true
	}
	e.pending = true
	e.restore()
}

// restore decides nothing until both the database and Asterisk have answered;
// it is retried on every tick until it has finished.
func (e *Engine) restore() {
	if err := e.reload(); err != nil {
		e.log.Error("restore queues", zap.Error(err))
		return
	}
	ctx, cancel := e.callContext()
	open, err := e.store.OpenTurns(ctx)
	cancel()
	if err != nil {
		e.log.Error("restore turns", zap.Error(err))
		return
	}
	channels, err := e.channels()
	if err != nil {
		e.log.Error("list channels", zap.Error(err))
		return
	}
	for _, t := range open {
		if _, known := e.turns[t.ID]; known || e.unsaved[t.ID].State == TurnEnded || t.State == TurnEnded {
			continue
		}
		c := &call{Turn: t, check: true}
		if e.turnOf(t.ChannelID) != nil {
			c.State, c.Outcome = TurnEnded, OutcomeLost
			_ = e.save(c)
			continue
		}
		e.turns[c.ID] = c
		e.refreshExits(c)
	}
	complete := true
	for _, c := range e.ordered() {
		if !c.check {
			continue
		}
		if err := e.reconcile(c, channels); err != nil {
			e.log.Error("match turn", zap.String("turn", c.ID), zap.Error(err))
			complete = false
			continue
		}
		c.check = false
	}
	if !complete {
		return
	}
	e.pending = false
	e.unpark(channels)
	e.hangUpOrphans(channels)
}

func (e *Engine) channels() (map[string]Channel, error) {
	ctx, cancel := e.callContext()
	defer cancel()
	list, err := e.tel.Channels(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Channel, len(list))
	for _, ch := range list {
		out[ch.ID] = ch
	}
	return out, nil
}

func (e *Engine) peer(channel string) (string, error) {
	ctx, cancel := e.callContext()
	defer cancel()
	return e.tel.Peer(ctx, channel)
}

func (e *Engine) reconcile(c *call, channels map[string]Channel) error {
	if _, ok := channels[c.ChannelID]; !ok {
		e.callerGone(c, OutcomeLost)
		return nil
	}
	if c.State == TurnConnected && c.memberChannel != "" {
		if _, ok := channels[c.memberChannel]; !ok {
			// The caller may have been transferred while we were not listening.
			e.memberGone(c, false)
		}
		return nil
	}
	peer, err := e.peer(c.ChannelID)
	if err != nil {
		return err
	}
	if member, ok := channels[peer]; ok && member.Vars["attempt"] != "" {
		e.reattach(c, member)
		return nil
	}
	switch c.State {
	case TurnBranch:
		if peer != "" {
			e.finish(c, OutcomeAnswered) // talking to someone the branch rang
			return nil
		}
		e.watch(c.ChannelID)
	case TurnWaiting, TurnConnecting:
		if c.held != nil {
			// Still on its way out of the branch.
			e.hangup(c.held.channel)
			c.held = nil
			c.State = TurnBranch
			_ = e.save(c)
			e.watch(c.ChannelID)
			return nil
		}
		c.State = TurnWaiting
		_ = e.save(c)
		e.watch(c.ChannelID)
		e.startMusic(c)
	}
	return nil
}

// reattach adopts a member found in the caller's bridge.
func (e *Engine) reattach(c *call, member Channel) {
	c.State, c.memberChannel, c.held = TurnConnected, member.ID, nil
	if c.AnsweredBy == "" {
		if m := e.memberByEndpoint(c.QueueID, endpointOf(member.Name)); m != nil {
			c.AnsweredBy = m.ExtensionID
		}
	}
	_ = e.save(c)
}

// unpark serves callers who arrived while their turns were unread.
func (e *Engine) unpark(channels map[string]Channel) {
	for id, what := range e.parked {
		delete(e.parked, id)
		ch, ok := channels[id]
		c := e.turnOf(id)
		switch {
		case c != nil && what == "leave":
			e.replaced(c)
		case c != nil && c.State == TurnBranch:
			e.returned(c, ch)
		case c == nil && ok && what == "back":
			e.hangup(id)
		}
	}
}

// hangUpOrphans ends ring legs nobody remembers.
func (e *Engine) hangUpOrphans(channels map[string]Channel) {
	keep := map[string]bool{}
	for _, l := range e.legs {
		keep[l.channel] = true
	}
	for _, c := range e.turns {
		keep[c.memberChannel] = true
		if c.held != nil {
			keep[c.held.channel] = true
		}
	}
	for id, ch := range channels {
		if ch.Vars["attempt"] != "" && !keep[id] {
			e.hangup(id)
		}
	}
}

// sweep catches channels that ended without the engine hearing of it.
func (e *Engine) sweep() {
	if e.pending || e.now().Sub(e.sweptAt) < sweepEvery {
		return
	}
	e.sweptAt = e.now()
	if len(e.turns) == 0 && len(e.legs) == 0 {
		return
	}
	channels, err := e.channels()
	if err != nil {
		e.log.Warn("list channels", zap.Error(err))
		return
	}
	exists := func(id string) bool { _, ok := channels[id]; return ok }
	for _, l := range e.legs {
		if !exists(l.channel) {
			e.legEnded(l)
		}
	}
	for _, c := range e.ordered() {
		if c.held != nil && !exists(c.held.channel) {
			e.releaseHeld(c)
			if c.State == TurnEnded {
				continue
			}
		}
		switch {
		case !exists(c.ChannelID):
			e.callerGone(c, OutcomeAbandoned)
		case c.State == TurnConnected && c.memberChannel != "" && !exists(c.memberChannel):
			// Twice, so that a transfer's events have been heard first.
			if c.memberMissing {
				e.memberGone(c, !c.left)
			}
			c.memberMissing = true
		}
	}
}
