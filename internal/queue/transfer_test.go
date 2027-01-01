package queue

import (
	"fmt"
	"testing"
	"time"
)

// A blind transfer out of our bridge: Asterisk puts a channel of its own in the
// place of the one that leaves, and that one enters the application.

// standIn puts a channel in the place of one end of the call with c1.
func (h *harness) standIn(old string) Channel {
	ch := Channel{ID: "local1", Name: "Local/101@from-phones-1;1", InStasis: true}
	h.pbx.do(func() {
		h.pbx.channels[ch.ID] = ch
		if old == "c1" {
			delete(h.pbx.channels, old)
			h.pbx.peers[ch.ID], h.pbx.peers[h.pbx.peers[old]] = h.pbx.peers[old], ch.ID
			return
		}
		h.pbx.peers["c1"] = ch.ID
	})
	return ch
}

func TestACallerHandedOnByTheMemberKeepsTheirCall(t *testing.T) {
	h, l := connectedCall(t)
	h.post(ChannelReplaced{Old: l.channel, New: h.standIn(l.channel)})
	h.gone(l.channel)
	h.tick(time.Minute)
	h.want("hangup local1", 0)
	h.want("hangup c1", 0)
	h.want("watch local1", 1)
	h.wantTurn("c1", TurnConnected, "")

	// The member who transferred is free again.
	h.enter("c2")
	h.want("ring ep2001", 2)

	// Whoever took the transfer hangs up.
	h.gone("local1")
	h.want("hangup c1", 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

func TestACallerHandedOnSurvivesARestartAndAReconnect(t *testing.T) {
	for name, again := range map[string]func(*harness){
		"restart":   (*harness).restart,
		"reconnect": func(h *harness) { h.post(Connected{}) },
	} {
		t.Run(name, func(t *testing.T) {
			h, l := connectedCall(t)
			h.post(ChannelReplaced{Old: l.channel, New: h.standIn(l.channel)})
			h.gone(l.channel)
			again(h)
			h.tick(time.Minute)
			h.want("hangup c1", 0)
			h.want("hangup local1", 0)
			h.wantTurn("c1", TurnConnected, "")
			h.clearLog() // a restart starts a new log
			h.enter("c2")
			h.want("ring ep2001", 1)
			h.gone("local1")
			h.want("hangup c1", 1)
		})
	}
}

func TestACallerWhoHangsUpEndsTheTransferredCall(t *testing.T) {
	h, l := connectedCall(t)
	h.post(ChannelReplaced{Old: l.channel, New: h.standIn(l.channel)})
	h.gone("c1")
	h.want("hangup local1", 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

// The caller transfers the member to someone else: the member's call goes on.
func TestAMemberHandedOnByTheCallerKeepsTheirCall(t *testing.T) {
	h, l := connectedCall(t)
	h.post(ChannelReplaced{Old: "c1", New: h.standIn("c1")})
	h.gone("c1")
	h.tick(time.Minute)
	h.want("hangup "+l.channel, 0)
	h.want("hangup local1", 0)
	h.wantTurn("local1", TurnConnected, "")
	h.gone("local1")
	h.want("hangup "+l.channel, 1)
	h.wantTurn("local1", TurnEnded, OutcomeAnswered)
}

func TestAStandInForAStrangerIsLeftAlone(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.post(ChannelReplaced{Old: "unheard-of", New: h.standIn("unheard-of")})
	h.tick(time.Minute)
	h.want("hangup local1", 0)
}

// The transfer may go unheard: events are lost while ARI is away.
func TestAMissedCallerTransferIsFoundThroughTheMember(t *testing.T) {
	for name, again := range map[string]func(*harness){
		"restart":   (*harness).restart,
		"reconnect": func(h *harness) { h.post(Connected{}) },
		"sweep":     func(h *harness) { h.tick(sweepEvery); h.tick(sweepEvery) },
	} {
		t.Run(name, func(t *testing.T) {
			h, l := connectedCall(t)
			h.standIn("c1")
			again(h)
			h.want("hangup "+l.channel, 0)
			if got := h.wantTurn("local1", TurnConnected, ""); got.MemberChannel != l.channel {
				t.Errorf("turn %+v", got)
			}
			h.gone("local1")
			h.want("hangup "+l.channel, 1)
			h.wantTurn("local1", TurnEnded, OutcomeAnswered)
		})
	}
}

// The phone that transferred may not have hung up yet.
func TestAMissedTransferIsFoundWhileTheOldChannelLives(t *testing.T) {
	for _, old := range []string{"c1", "leg1"} {
		t.Run(old, func(t *testing.T) {
			h, l := connectedCall(t)
			local := Channel{ID: "local1", InStasis: true}
			stayed := map[string]string{"c1": l.channel, l.channel: "c1"}[old]
			h.pbx.do(func() {
				h.pbx.channels[local.ID] = local
				h.pbx.peers = map[string]string{local.ID: stayed, stayed: local.ID}
			})
			h.post(Connected{})
			h.gone(old)
			h.want("hangup "+stayed, 0)
			h.want("hangup local1", 0)
			h.gone("local1")
			h.want("hangup "+stayed, 1)
		})
	}
}

func TestAMissedMemberTransferFreesTheMember(t *testing.T) {
	for name, again := range map[string]func(*harness){
		"restart":   (*harness).restart,
		"reconnect": func(h *harness) { h.post(Connected{}) },
		"sweep":     func(h *harness) { h.tick(sweepEvery); h.tick(sweepEvery) },
	} {
		t.Run(name, func(t *testing.T) {
			h, l := connectedCall(t)
			h.standIn(l.channel)
			h.pbx.do(func() { delete(h.pbx.channels, l.channel) })
			again(h)
			h.want("hangup c1", 0)
			h.wantTurn("c1", TurnConnected, "")
			h.clearLog()
			h.tick(time.Minute)
			h.enter("c2")
			h.want("ring ep2001", 1)
			h.gone("local1")
			h.want("hangup c1", 1)
		})
	}
}

func TestAMemberLeftAloneByARestartIsHungUp(t *testing.T) {
	h, l := connectedCall(t)
	h.pbx.do(func() {
		delete(h.pbx.channels, "c1")
		h.pbx.peers = map[string]string{}
	})
	h.restart()
	h.want("hangup "+l.channel, 1)
	h.wantTurn("c1", TurnEnded, OutcomeAnswered)
}

// A member's wrap-up is counted from when they left the call, once.
func TestALaterTransferDoesNotStartTheWrapUpAgain(t *testing.T) {
	h, l := connectedCall(t)
	h.config(func(c *Config) { c.WrapupSeconds = 60 })
	h.e.Reload(t.Context())
	h.post(ChannelReplaced{Old: l.channel, New: h.standIn(l.channel)})
	h.gone(l.channel)
	h.tick(2 * time.Minute)
	local2 := Channel{ID: "local2", InStasis: true}
	h.pbx.do(func() { h.pbx.channels[local2.ID] = local2 })
	h.post(ChannelReplaced{Old: "local1", New: local2})
	h.clearLog()
	h.enter("c2")
	h.want("ring ep2001", 1)
	h.gone("local2") // and the end of the call does not start it either
	h.want("hangup c1", 1)
}

// --- a queue block or flow that is no longer there ---

func TestAGoneBlockSendsTheCallerToTheDialplanAfterARestart(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.routeExits(fmt.Errorf("deleted: %w", ErrRouteGone))
	h.restart()
	h.wantTurn("c1", TurnWaiting, "") // still staffed: the turn is kept
	h.device("ep2001", DeviceUnavailable)
	h.want("continue c1 / map[]", 1)
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

func TestAGoneBlockDropsItsCachedExits(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.enter("c1")
	h.routeExits(fmt.Errorf("deleted: %w", ErrRouteGone))
	h.device("ep2001", DeviceUnavailable)
	h.want("continue c1 / map[]", 1)
	h.want("continue c1 c/nobody", 0)
}

func TestAGoneBlockRunsNoMoreEvents(t *testing.T) {
	h := newHarness(t, after(60), member("2001"))
	h.enter("c1")
	h.routeExits(fmt.Errorf("deleted: %w", ErrRouteGone))
	h.tick(time.Minute)
	h.want("continue c1", 0)
	h.wantTurn("c1", TurnWaiting, "")
}
