package queue

import (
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
