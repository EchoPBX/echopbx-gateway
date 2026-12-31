package queue

import (
	"sort"
	"strconv"
	"time"
)

// DeviceState is an ARI device state value.
type DeviceState string

const (
	DeviceNotInUse    DeviceState = "NOT_INUSE"
	DeviceInUse       DeviceState = "INUSE"
	DeviceBusy        DeviceState = "BUSY"
	DeviceUnavailable DeviceState = "UNAVAILABLE"
	DeviceRinging     DeviceState = "RINGING"
	DeviceRingInUse   DeviceState = "RINGINUSE"
	DeviceOnHold      DeviceState = "ONHOLD"
	DeviceUnknown     DeviceState = "UNKNOWN"
)

// World is a snapshot of everything Dispatch needs.
type World struct {
	Now        time.Time
	Queues     map[string]Config   // queueID
	Members    map[string][]Member // queueID
	Turns      []Turn
	Devices    map[string]DeviceState // endpoint id; missing = UNKNOWN
	Ringing    map[string]bool        // extensionID
	RetryAfter map[string]time.Time   // extensionID
	LastRung   map[string]string      // queueID → extensionID
	Offered    map[string]bool        // turnID: a member is already ringing for it
}

// Offer says which members should be rung for one caller.
type Offer struct {
	TurnID       string
	ExtensionIDs []string
}

// Dispatch decides who is rung next. Callers are visited in one global order
// (priority, arrival, ID), so a member on several queues goes to the best
// caller among them. Each member is offered at most once per call.
func Dispatch(w World) []Offer {
	cs := callers(w)
	queueRinging := map[string]bool{} // a caller of this queue already has a member ringing
	for _, t := range cs {
		if w.Offered[t.ID] {
			queueRinging[t.QueueID] = true
		}
	}
	claimed := map[string]bool{}
	seenQueue := map[string]bool{}
	cursor := map[string]string{} // roundrobin: last member picked per queue
	var offers []Offer

	for _, t := range cs {
		q := w.Queues[t.QueueID]
		if q.Strategy == StrategyRingAll {
			if seenQueue[t.QueueID] {
				continue
			}
			seenQueue[t.QueueID] = true
			if queueRinging[t.QueueID] {
				continue
			}
			var ids []string
			for _, m := range sortedMembers(w, t.QueueID) {
				if free(w, q, m) && !claimed[m.ExtensionID] {
					claimed[m.ExtensionID] = true
					ids = append(ids, m.ExtensionID)
				}
			}
			if len(ids) > 0 {
				offers = append(offers, Offer{TurnID: t.ID, ExtensionIDs: ids})
			}
			continue
		}
		if w.Offered[t.ID] {
			continue
		}
		last, ok := cursor[t.QueueID]
		if !ok {
			last = w.LastRung[t.QueueID]
		}
		m, ok := pick(w, q, claimed, last)
		if !ok {
			continue
		}
		claimed[m.ExtensionID] = true
		cursor[t.QueueID] = m.ExtensionID
		offers = append(offers, Offer{TurnID: t.ID, ExtensionIDs: []string{m.ExtensionID}})
	}
	return offers
}

// Staffed reports whether someone could answer: a joined, unpaused, reachable
// member. Busy and wrapping-up members still count.
func Staffed(w World, queueID string) bool {
	for _, m := range w.Members[queueID] {
		if m.Joined && !m.Paused && reachable(w, m) {
			return true
		}
	}
	return false
}

// Position is the 1-based place of a waiting or branch turn in its queue, or 0.
func Position(w World, turnID string) int {
	var target *Turn
	for i := range w.Turns {
		if w.Turns[i].ID == turnID {
			target = &w.Turns[i]
			break
		}
	}
	if target == nil || !isCaller(*target) {
		return 0
	}
	pos := 0
	for _, t := range callers(w) {
		if t.QueueID != target.QueueID {
			continue
		}
		pos++
		if t.ID == turnID {
			return pos
		}
	}
	return 0
}

func isCaller(t Turn) bool {
	return t.State == TurnWaiting || t.State == TurnBranch
}

// callers returns the open callers of known queues in dispatch order.
func callers(w World) []Turn {
	var out []Turn
	for _, t := range w.Turns {
		if _, known := w.Queues[t.QueueID]; known && isCaller(t) {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if !a.ArrivedAt.Equal(b.ArrivedAt) {
			return a.ArrivedAt.Before(b.ArrivedAt)
		}
		return a.ID < b.ID
	})
	return out
}

// sortedMembers returns a copy of the queue's members ordered by number, then ID.
func sortedMembers(w World, queueID string) []Member {
	ms := append([]Member(nil), w.Members[queueID]...)
	sort.SliceStable(ms, func(i, j int) bool {
		if ms[i].Number != ms[j].Number {
			return numberLess(ms[i].Number, ms[j].Number)
		}
		return ms[i].ExtensionID < ms[j].ExtensionID
	})
	return ms
}

// numberLess compares extension numbers numerically; non-numeric ones sort last.
func numberLess(a, b string) bool {
	ai, aerr := strconv.ParseInt(a, 10, 64)
	bi, berr := strconv.ParseInt(b, 10, 64)
	if aerr == nil && berr == nil && ai != bi {
		return ai < bi
	}
	if (aerr == nil) != (berr == nil) {
		return aerr == nil
	}
	return a < b
}

// pick chooses one free, unclaimed member for a non-ringall caller.
// last is the member rung most recently in this queue (roundrobin only).
func pick(w World, q Config, claimed map[string]bool, last string) (Member, bool) {
	var candidates []Member
	for _, m := range sortedMembers(w, q.ID) {
		if free(w, q, m) && !claimed[m.ExtensionID] {
			candidates = append(candidates, m)
		}
	}
	if len(candidates) == 0 {
		return Member{}, false
	}
	switch q.Strategy {
	case StrategyLongestIdle:
		sort.SliceStable(candidates, func(i, j int) bool {
			return candidates[i].LastCallAt.Before(candidates[j].LastCallAt)
		})
		return candidates[0], true
	case StrategyRoundRobin:
		ordered := sortedMembers(w, q.ID)
		start := 0
		for i, m := range ordered {
			if m.ExtensionID == last {
				start = i + 1
				break
			}
		}
		for k := 0; k < len(ordered); k++ {
			m := ordered[(start+k)%len(ordered)]
			if free(w, q, m) && !claimed[m.ExtensionID] {
				return m, true
			}
		}
		return Member{}, false
	default: // inorder
		return candidates[0], true
	}
}

// free is the full test for a member being offered a call right now.
func free(w World, q Config, m Member) bool {
	if !m.Joined || m.Paused || !reachable(w, m) || busy(w, m) {
		return false
	}
	if w.Ringing[m.ExtensionID] || w.RetryAfter[m.ExtensionID].After(w.Now) {
		return false
	}
	return !w.Now.Before(m.LastCallAt.Add(time.Duration(q.WrapupSeconds) * time.Second))
}

// reachable: at least one endpoint is neither UNAVAILABLE nor UNKNOWN.
func reachable(w World, m Member) bool {
	for _, ep := range m.Endpoints {
		s, ok := w.Devices[ep]
		if !ok {
			s = DeviceUnknown
		}
		if s != DeviceUnavailable && s != DeviceUnknown {
			return true
		}
	}
	return false
}

// busy: any endpoint is in use, ringing or on hold.
func busy(w World, m Member) bool {
	for _, ep := range m.Endpoints {
		switch w.Devices[ep] {
		case DeviceInUse, DeviceBusy, DeviceRinging, DeviceRingInUse, DeviceOnHold:
			return true
		}
	}
	return false
}
