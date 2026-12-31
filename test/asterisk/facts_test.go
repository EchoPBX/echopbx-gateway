//go:build asterisk

// Facts about Asterisk that the queue design depends on.
package asterisk_test

import (
	"net/url"
	"testing"
	"time"
)

func (l *lab) deviceState(t *testing.T, endpoint string) string {
	t.Helper()
	var out struct {
		State string `json:"state"`
	}
	l.pbx.call(t, "GET", "/deviceStates/"+url.PathEscape("PJSIP/"+endpoint), nil, &out)
	return out.State
}

// waitingCaller places an outside call that the application takes over, and
// returns the phone's end and the PBX's channel.
func (l *lab) waitingCaller(t *testing.T, ev *events) (channel, channel) {
	t.Helper()
	from := ev.mark()
	phone := l.dial(t, "caller", "100")
	return phone, ev.wait(t, from, "the caller to reach the application", stasisStart("caller")).Channel
}

func (l *lab) continueTo(t *testing.T, c channel, context, exten string) {
	t.Helper()
	l.pbx.call(t, "POST", "/channels/"+c.ID+"/continue",
		url.Values{"context": {context}, "extension": {exten}, "priority": {"1"}}, nil)
}

func TestDeviceStateFollowsAPJSIPPhone(t *testing.T) {
	l := newLab(t)
	ev := listen(t, l.pbx)
	const endpoint = "echopbx_2001"
	changedTo := func(state string) func(event) bool {
		return func(e event) bool {
			return e.Type == "DeviceStateChanged" && e.DeviceState.Name == "PJSIP/"+endpoint && e.DeviceState.State == state
		}
	}
	expect := func(from int, state string) {
		t.Helper()
		ev.wait(t, from, "DeviceStateChanged "+state, changedTo(state))
		eventually(t, "device state "+state, func() bool { return l.deviceState(t, endpoint) == state })
	}

	eventually(t, "the phone to be registered and idle", func() bool { return l.deviceState(t, endpoint) == "NOT_INUSE" })
	l.pbx.call(t, "POST", "/applications/"+app+"/subscription", url.Values{"eventSource": {"deviceState:PJSIP/" + endpoint}}, nil)

	from := ev.mark()
	call := l.dial(t, endpoint, "101") // a call the application never sees
	expect(from, "INUSE")

	from = ev.mark()
	l.hangup(t, call)
	expect(from, "NOT_INUSE")

	t.Cleanup(func() { l.register(t, endpoint, true) })
	from = ev.mark()
	l.register(t, endpoint, false)
	expect(from, "UNAVAILABLE")

	from = ev.mark()
	l.register(t, endpoint, true)
	expect(from, "NOT_INUSE")
}

func TestSubscribedChannelReportsFromDialplan(t *testing.T) {
	l := newLab(t)
	ev := listen(t, l.pbx)
	phone, caller := l.waitingCaller(t, ev)

	from := ev.mark()
	l.continueTo(t, caller, "block", "echopbx_2002")
	l.pbx.call(t, "POST", "/applications/"+app+"/subscription", url.Values{"eventSource": {"channel:" + caller.ID}}, nil)
	_, left := ev.waitAt(t, from, "the caller to leave the application", about("StasisEnd", caller.ID))
	// "Talking" is the Dial event, not ChannelEnteredBridge: the bridge Dial()
	// makes is not reported to a channel subscriber. Bridge events would need
	// eventSource=bridge:, which means every bridge on the PBX.
	ev.wait(t, left, "Dial with dialstatus ANSWER", func(e event) bool {
		return e.Type == "Dial" && e.Caller.ID == caller.ID && e.Dialstatus == "ANSWER"
	})

	from = ev.mark()
	l.hangup(t, phone)
	ev.wait(t, from, "ChannelDestroyed when the caller hangs up", about("ChannelDestroyed", caller.ID))
}

// Subscriptions belong to the application, not to the WebSocket: a gateway that
// reconnects (with Asterisk still running) need not subscribe again. What
// happened while it was away is not sent again, so it has to read the state.
func TestSubscriptionsSurviveAReconnect(t *testing.T) {
	l := newLab(t)
	ev := listen(t, l.pbx)
	const endpoint = "echopbx_2001"
	stateChanged := func(e event) bool {
		return e.Type == "DeviceStateChanged" && e.DeviceState.Name == "PJSIP/"+endpoint
	}
	eventually(t, "the phone to be registered and idle", func() bool { return l.deviceState(t, endpoint) == "NOT_INUSE" })

	l.answers(t, "echopbx_2002", "never")
	phone, caller := l.waitingCaller(t, ev)
	from := ev.mark()
	l.continueTo(t, caller, "block", "echopbx_2002")
	for _, source := range []string{"channel:" + caller.ID, "deviceState:PJSIP/" + endpoint} {
		l.pbx.call(t, "POST", "/applications/"+app+"/subscription", url.Values{"eventSource": {source}}, nil)
	}
	ev.wait(t, from, "the caller to leave the application", about("StasisEnd", caller.ID))

	ev.drop()
	time.Sleep(time.Second)
	missed := l.dial(t, endpoint, "101")
	eventually(t, "the phone to be busy", func() bool { return l.deviceState(t, endpoint) == "INUSE" })
	l.hangup(t, missed)
	eventually(t, "the phone to be idle again", func() bool { return l.deviceState(t, endpoint) == "NOT_INUSE" })

	ev = listen(t, l.pbx)
	time.Sleep(time.Second)
	ev.mu.Lock()
	for _, e := range ev.log {
		if stateChanged(e) {
			t.Errorf("a change from while disconnected was delivered late: %s", e.DeviceState.State)
		}
	}
	ev.mu.Unlock()

	from = ev.mark()
	l.dial(t, endpoint, "101")
	ev.wait(t, from, "DeviceStateChanged without subscribing again", stateChanged)
	from = ev.mark()
	l.hangup(t, phone)
	ev.wait(t, from, "ChannelDestroyed without subscribing again", about("ChannelDestroyed", caller.ID))
}

func TestRedirectPullsAPJSIPCallerOutOfDial(t *testing.T) {
	l := newLab(t)
	ev := listen(t, l.pbx)
	l.answers(t, "echopbx_2002", "never")
	_, caller := l.waitingCaller(t, ev)

	l.continueTo(t, caller, "block", "echopbx_2002")
	eventually(t, "the called phone to ring", func() bool {
		legs := l.pbx.channelsOf(t, "echopbx_2002")
		return len(legs) == 1 && legs[0].State == "Ringing" && len(l.phone.channelsOf(t, "echopbx_2002")) == 1
	})

	from := ev.mark()
	res := amiAction(t, l.pbxAMI, "Action", "Redirect", "Channel", caller.Name, "Context", "back", "Exten", "s", "Priority", "1")
	if res["Response"] != "Success" {
		t.Fatalf("Redirect: %v", res)
	}
	back := ev.wait(t, from, "StasisStart after the Redirect", stasisStart("back"))
	if back.Channel.ID != caller.ID {
		t.Fatalf("channel %s came back, want the caller %s", back.Channel.ID, caller.ID)
	}
	eventually(t, "the ringing leg to be cancelled", func() bool {
		return len(l.pbx.channelsOf(t, "echopbx_2002")) == 0 && len(l.phone.channelsOf(t, "echopbx_2002")) == 0
	})
	if left := l.pbx.channels(t); len(left) != 1 || left[0].ID != caller.ID || left[0].State != "Up" {
		t.Fatalf("want only the caller, still up: %+v", left)
	}
}

func TestHoldingAPlaybackResumesMusic(t *testing.T) {
	l := newLab(t)
	ev := listen(t, l.pbx)
	_, caller := l.waitingCaller(t, ev)
	path := "/channels/" + caller.ID

	// RTP packets sent to the caller in one second, at 50 a second when audio
	// plays and none when the channel is silent.
	sent := func() int {
		t.Helper()
		var before, after struct {
			Tx int `json:"txcount"`
		}
		time.Sleep(300 * time.Millisecond) // let the last change take effect
		l.pbx.call(t, "GET", path+"/rtp_statistics", nil, &before)
		time.Sleep(time.Second)
		l.pbx.call(t, "GET", path+"/rtp_statistics", nil, &after)
		return after.Tx - before.Tx
	}
	audible := func(what string) {
		t.Helper()
		if n := sent(); n < 25 {
			t.Fatalf("%s: the caller was sent %d packets in a second, want audio", what, n)
		}
	}

	if n := sent(); n > 5 {
		t.Fatalf("before the music: %d packets in a second, want silence", n)
	}
	l.pbx.call(t, "POST", path+"/moh", nil, nil)
	audible("music")

	l.pbx.call(t, "DELETE", path+"/moh", nil, nil)
	if n := sent(); n > 5 {
		t.Fatalf("music stopped: %d packets in a second, want silence", n)
	}
	// PlaybackFinished is also sent for a sound that could not be played, so the
	// audio and the final state are both checked. The sound lasts over 5 s.
	from := ev.mark()
	l.pbx.call(t, "POST", path+"/play/announcement", url.Values{"media": {"sound:demo-thanks"}}, nil)
	announcement := func(kind string) func(event) bool {
		return func(e event) bool { return e.Type == kind && e.Playback.ID == "announcement" }
	}
	ev.wait(t, from, "PlaybackStarted", announcement("PlaybackStarted"))
	audible("announcement")
	done := ev.wait(t, from, "PlaybackFinished", announcement("PlaybackFinished"))
	if done.Playback.State != "done" {
		t.Fatalf("the announcement finished as %q, want done", done.Playback.State)
	}

	l.pbx.call(t, "POST", path+"/moh", nil, nil)
	audible("music after the announcement")
}
