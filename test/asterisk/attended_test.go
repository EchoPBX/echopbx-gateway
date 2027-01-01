//go:build asterisk

package asterisk_test

import (
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// phoneVar reads a channel variable or function on the phone Asterisk.
func (s *switchboard) phoneVar(channelID, name string) string {
	s.t.Helper()
	var out struct {
		Value string `json:"value"`
	}
	s.phone.call(s.t, "GET", "/channels/"+url.PathEscape(channelID)+"/variable", url.Values{"variable": {name}}, &out)
	return out.Value
}

// attendedTransfer joins a phone's two calls, as a transfer key does: a REFER on
// the first call that names the second one in Replaces.
func (s *switchboard) attendedTransfer(first, consultation, number string) {
	s.t.Helper()
	// To the far end of the consultation, its tag is the phone's remote one.
	replaces := s.phoneVar(consultation, "CHANNEL(pjsip,call-id)") +
		";to-tag=" + s.phoneVar(consultation, "CHANNEL(pjsip,remote_tag)") +
		";from-tag=" + s.phoneVar(consultation, "CHANNEL(pjsip,local_tag)")
	target := "sip:" + number + "@pbx:5060?Replaces=" + strings.NewReplacer(";", "%3B", "=", "%3D", "@", "%40").Replace(replaces)
	name := s.phoneName(first)
	if res := amiAction(s.t, s.phoneAMI, "Action", "Setvar", "Channel", name, "Variable", "REFER_TO", "Value", target); res["Response"] != "Success" {
		s.t.Fatalf("set the transfer target: %v", res)
	}
	if res := amiAction(s.t, s.phoneAMI, "Action", "Redirect", "Channel", name, "Context", "attended", "Exten", "s", "Priority", "1"); res["Response"] != "Success" {
		s.t.Fatalf("attended transfer: %v", res)
	}
}

// The member, or the caller, asks 2002 first and then connects the other party.
func TestAttendedTransferOutOfAQueueCall(t *testing.T) {
	for _, by := range []string{"member", "caller"} {
		t.Run("by the "+by, func(t *testing.T) {
			s := newSwitchboard(t)
			q := s.addQueue(nil, "2001")
			s.run()

			phone := s.dial(t, "caller", "600")
			got := s.turn("connected")
			member := s.bridged(got.Channel)
			first, account, stays := s.phoneRings("2001").ID, "echopbx_2001", got.Channel
			if by == "caller" {
				first, account, stays = phone.ID, "caller", member
			}
			consultation := s.dial(t, account, "102")
			s.phoneRings("2002")
			eventually(t, "the consultation to be answered", func() bool {
				calls := s.phone.channelsOf(t, "echopbx_2002")
				return len(calls) == 1 && calls[0].State == "Up" &&
					slices.ContainsFunc(s.phone.channels(t), func(c channel) bool { return c.ID == consultation.ID && c.State == "Up" })
			})
			s.attendedTransfer(first, consultation.ID, "102")

			eventually(t, "the transferrer to be released", func() bool {
				return !slices.ContainsFunc(s.phone.channels(t), func(c channel) bool { return c.ID == first || c.ID == consultation.ID })
			})
			eventually(t, "the one who stayed to reach 2002", func() bool { return s.talksTo2002(stays) })
			time.Sleep(12 * time.Second) // past the sweep
			if s.channelName(stays) == "" || !s.talksTo2002(stays) {
				t.Fatalf("cut off after the transfer; turns %+v", s.turns())
			}
			if by == "member" {
				// The member has left the call: free for the next caller.
				next := s.dial(t, "caller", "600")
				s.phoneRings("2001")
				s.hangup(t, next)
				s.quiet("2001")
			}

			for _, c := range s.phone.channelsOf(t, "echopbx_2002") {
				s.hangup(t, c)
			}
			eventually(t, "the one who stayed to be released", func() bool { return s.channelName(stays) == "" })
			eventually(t, "every turn to end", func() bool {
				return !slices.ContainsFunc(s.turns(), func(r turnRow) bool { return r.State != "ended" })
			})
			if turn := s.turns()[0]; turn.Outcome != "answered" || turn.AnsweredBy != s.ext["2001"] {
				t.Errorf("queue %s: turn %+v", q.Number, turn)
			}
		})
	}
}
