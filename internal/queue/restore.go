package queue

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"go.uber.org/zap"
)

const (
	sweepEvery = 10 * time.Second
	// unsureWait bounds how long a turn held after a reconnect stays unsure.
	unsureWait = 30 * time.Second
	// deviceRetry is how soon devices are read again while some cannot be read.
	deviceRetry = 30 * time.Second
)

// ---- queues and members ----

// reload reads queues, members and device states. What cannot be read is kept
// as it was.
func (e *Engine) reload() error {
	if err := e.readQueues(); err != nil {
		return err
	}
	return e.readMembers()
}

func (e *Engine) readQueues() error {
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
	for queueID := range e.unloaded {
		if _, ok := e.queues[queueID]; !ok {
			delete(e.unloaded, queueID)
		}
	}
	return nil
}

func (e *Engine) readMembers() error {
	var failed []error
	hung := false
	for _, q := range e.queues {
		if err := e.loadMembers(q.ID); err != nil {
			failed = append(failed, err)
		}
		if hung {
			e.skipDevices(q.ID)
		} else {
			hung = e.refreshDevices(q.ID)
		}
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
		e.unloaded[queueID] = true // read again on the next tick
		return err
	}
	delete(e.unloaded, queueID)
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

func (e *Engine) loadUnloaded() {
	for queueID := range e.unloaded {
		err := e.loadMembers(queueID)
		if errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if err == nil && e.refreshDevices(queueID) {
			return
		}
	}
}

// The device reads below stop at the first timeout: a hanging Asterisk is not
// waited for once per phone. What is skipped is read again on a later tick.

// refreshDevices reads every member device of a queue, and reports a timeout.
func (e *Engine) refreshDevices(queueID string) (hung bool) {
	return e.readDevices(e.endpoints(queueID))
}

// readNewDevices reads the member devices of a queue with no known state. The
// others are kept up to date by their events.
func (e *Engine) readNewDevices(queueID string) {
	e.readDevices(slices.DeleteFunc(e.endpoints(queueID), func(endpoint string) bool {
		_, known := e.devices[endpoint]
		return known
	}))
}

func (e *Engine) skipDevices(queueID string) {
	for _, endpoint := range e.endpoints(queueID) {
		e.unread(endpoint)
	}
}

func (e *Engine) endpoints(queueID string) (out []string) {
	for _, m := range e.members[queueID] {
		out = append(out, m.Endpoints...)
	}
	return out
}

func (e *Engine) readDevices(endpoints []string) (hung bool) {
	for _, endpoint := range endpoints {
		if hung {
			e.unread(endpoint)
		} else {
			hung = errors.Is(e.readDevice(endpoint), context.DeadlineExceeded)
		}
	}
	return hung
}

func (e *Engine) readUnreadable() {
	for endpoint := range e.unreadable {
		if errors.Is(e.readDevice(endpoint), context.DeadlineExceeded) {
			return
		}
	}
}

func (e *Engine) readDevice(endpoint string) error {
	ctx, cancel := e.callContext()
	defer cancel()
	state, err := e.tel.DeviceState(ctx, endpoint)
	if err != nil {
		e.log.Warn("read device state", zap.String("endpoint", endpoint), zap.Error(err))
		e.unread(endpoint)
		return err
	}
	e.devices[endpoint] = state
	delete(e.unreadable, endpoint)
	return nil
}

// unread has a device read again on a tick. One never read counts as
// unavailable until then, so that "nobody there" still works; a state read
// earlier stands, though it may be stale.
func (e *Engine) unread(endpoint string) {
	if _, ok := e.devices[endpoint]; !ok {
		e.devices[endpoint] = DeviceUnavailable
	}
	e.unreadable[endpoint] = true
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
		// Waiting callers are still served meanwhile. In or out of a branch,
		// one may have been connected while nothing was being heard.
		if c.State == TurnBranch || c.State == TurnConnecting {
			c.unsure, c.unsureUntil = true, e.now().Add(unsureWait)
		}
	}
	e.pending = true
	e.devicesDue = true
	e.restore()
}

// restore matches nothing until both the database and Asterisk have answered;
// it is retried on every tick until they have. A turn that then cannot be
// matched is left alone and retried by itself.
func (e *Engine) restore() {
	if err := e.readQueues(); err != nil {
		e.log.Error("restore queues", zap.Error(err))
		// Changes made while disconnected are never sent.
		e.refreshDevicesWhileDown()
		return
	}
	// One queue's members must not hold up the others.
	if err := e.readMembers(); err != nil {
		e.log.Error("restore queue members", zap.Error(err))
	}
	e.devicesDue = false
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
		c := &call{Turn: t, check: true, unsure: true, unsureUntil: e.now().Add(unsureWait)} // read, not yet seen
		if e.turnOf(t.ChannelID) != nil {
			c.State, c.Outcome = TurnEnded, OutcomeLost
			_ = e.save(c)
			continue
		}
		e.turns[c.ID] = c
		_ = e.refreshExits(c)
	}
	e.pending = false
	e.match(channels)
	e.unpark(channels)
	e.hangUpOrphans(channels)
	e.findStrays(channels)
}

// refreshDevicesWhileDown reads the devices of known members once per
// reconnect, and again every deviceRetry while some could not be read.
func (e *Engine) refreshDevicesWhileDown() {
	if !e.devicesDue && (len(e.unreadable) == 0 || e.now().Sub(e.devicesAt) < deviceRetry) {
		return
	}
	for queueID := range e.members {
		e.refreshDevices(queueID)
	}
	e.devicesDue, e.devicesAt = false, e.now()
}

// giveUpUnsure serves turns held after a reconnect once unsureWait has passed.
func (e *Engine) giveUpUnsure() {
	for _, c := range e.turns {
		if c.unsure && !c.unsureUntil.IsZero() && !e.now().Before(c.unsureUntil) {
			c.unsure, c.unsureUntil = false, time.Time{}
		}
	}
}

func (e *Engine) unmatched() bool {
	for _, c := range e.turns {
		if c.check {
			return true
		}
	}
	return false
}

func (e *Engine) rematch() {
	channels, err := e.channels()
	if err != nil {
		e.log.Error("list channels", zap.Error(err))
		return
	}
	e.match(channels)
}

func (e *Engine) match(channels map[string]Channel) {
	for _, c := range e.ordered() {
		if !c.check {
			continue
		}
		if err := e.reconcile(c, channels); err != nil {
			e.log.Error("match turn", zap.String("turn", c.ID), zap.Error(err))
			continue
		}
		c.check, c.unsure, c.unsureUntil = false, false, time.Time{}
	}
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
	if c.State == TurnConnected {
		return e.reconcileConnected(c, channels)
	}
	if _, ok := channels[c.ChannelID]; !ok {
		e.callerGone(c, OutcomeLost)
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
	c.State, c.MemberChannel, c.held, c.talked = TurnConnected, member.ID, nil, false
	if c.AnsweredBy == "" {
		if m := e.memberByEndpoint(c.QueueID, endpointOf(member.Name)); m != nil {
			c.AnsweredBy = m.ExtensionID
		}
	}
	_ = e.save(c)
}

// reconcileConnected matches a connected call with both ends of its bridge. A
// blind transfer may have gone unheard: the one who stayed is then bridged to a
// channel standing in for the one who left.
func (e *Engine) reconcileConnected(c *call, channels map[string]Channel) error {
	caller, hasCaller := channels[c.ChannelID]
	member, hasMember := channels[c.MemberChannel]
	var callerPeer, memberPeer string
	var err error
	if hasCaller {
		if callerPeer, err = e.peer(c.ChannelID); err != nil {
			return err
		}
	}
	if hasMember {
		if memberPeer, err = e.peer(c.MemberChannel); err != nil {
			return err
		}
	}
	if standIn, ok := channels[memberPeer]; ok && member.InStasis && callerPeer == "" && standIn.ID != c.ChannelID {
		c.ChannelID, c.ChannelName, c.left = standIn.ID, standIn.Name, false
		_ = e.save(c)
		e.watch(standIn.ID)
		e.watch(c.MemberChannel)
		return nil
	}
	if standIn, ok := channels[callerPeer]; ok && caller.InStasis && memberPeer == "" && standIn.ID != c.MemberChannel {
		if standIn.Vars["attempt"] != "" {
			e.reattach(c, standIn)
			return nil
		}
		c.MemberChannel = standIn.ID
		e.handOver(c)
		_ = e.save(c)
		e.watch(standIn.ID)
		e.watch(c.ChannelID)
		return nil
	}
	switch {
	case !hasCaller:
		// A member no longer in the application was transferred: leave them.
		if hasMember && !member.InStasis {
			c.MemberChannel = ""
		}
		e.callerGone(c, OutcomeLost)
		delete(channels, member.ID) // not also hung up as an orphan
	case !hasMember:
		// A caller still in the application with nobody to talk to is hung up;
		// any other was transferred.
		e.memberGone(c, !c.left && caller.InStasis && callerPeer == "")
	case member.Vars["attempt"] == "":
		c.handedOver = true // not a phone we rang: the member left before
	}
	return nil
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
		keep[c.MemberChannel] = true
		if c.held != nil {
			keep[c.held.channel] = true
		}
	}
	for id, ch := range channels {
		if ch.Vars["attempt"] == "" || keep[id] {
			continue
		}
		// A bridged leg is talking to someone.
		if peer, err := e.peer(id); err == nil && peer == "" {
			e.hangup(id)
		}
	}
}

// stray reports whether a channel is a caller waiting in the application with
// no turn: its queue was deleted, or the turn was never saved.
func (e *Engine) stray(ch Channel) bool {
	_, flows := tenantOf(ch.Context)
	return flows && ch.InStasis && ch.Vars["attempt"] == "" && !e.playing[ch.ID] && e.turnOf(ch.ID) == nil
}

// findStrays only notes them: a new caller's StasisStart may not have arrived.
func (e *Engine) findStrays(channels map[string]Channel) {
	e.strays, e.strayAt = map[string]bool{}, e.now()
	for id, ch := range channels {
		if e.stray(ch) {
			e.strays[id] = true
		}
	}
}

// releaseStrays hands those still without a turn back to the dialplan, which
// takes them to "queue unavailable".
func (e *Engine) releaseStrays() {
	if len(e.strays) == 0 || e.pending || e.now().Sub(e.strayAt) < strayWait {
		return
	}
	channels, err := e.channels()
	if err != nil {
		e.log.Warn("list channels", zap.Error(err))
		return
	}
	for id := range e.strays {
		if ch, ok := channels[id]; ok && e.stray(ch) {
			peer, err := e.peer(id)
			if err != nil {
				continue // ask again on the next tick
			}
			if peer == "" {
				e.continueTo(id, Target{}, nil)
			}
		}
		delete(e.strays, id)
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
		if c.State == TurnConnected {
			if exists(c.ChannelID) && (c.MemberChannel == "" || exists(c.MemberChannel)) {
				c.missing = false
				continue
			}
			// Twice, so that a transfer's events have been heard first.
			if c.missing {
				if err := e.reconcileConnected(c, channels); err != nil {
					e.log.Warn("match turn", zap.String("turn", c.ID), zap.Error(err))
				}
			}
			c.missing = true
			continue
		}
		if !exists(c.ChannelID) {
			e.callerGone(c, OutcomeAbandoned)
		}
	}
}
