package queue

import (
	"context"
	"testing"
	"time"
)

func (h *harness) reads() (n int) {
	h.pbx.do(func() { n = h.pbx.deviceReads })
	return n
}

// Only states a working phone can have make a member reachable: Asterisk says
// INVALID for an endpoint it does not know.
func TestOnlyKnownUsableDeviceStatesAreReachable(t *testing.T) {
	m := member("2001")
	for state, want := range map[DeviceState]bool{
		DeviceNotInUse: true, DeviceInUse: true, DeviceBusy: true, DeviceRinging: true,
		DeviceRingInUse: true, DeviceOnHold: true,
		DeviceUnavailable: false, DeviceUnknown: false, "INVALID": false, "": false, "SOMETHING_NEW": false,
	} {
		w := World{Devices: map[string]DeviceState{"ep2001": state}}
		if got := reachable(w, m); got != want {
			t.Errorf("%q: reachable = %v, want %v", state, got, want)
		}
	}
}

func TestAnArrivalReadsOnlyDevicesWithNoKnownState(t *testing.T) {
	h := newHarness(t, nil, member("2001"), member("2002"))
	before := h.reads()
	h.enter("c1")
	h.enter("c2")
	if got := h.reads(); got != before {
		t.Fatalf("%d device reads on arrival, want none", got-before)
	}
}

// A phone that times out does not keep the others from being read.
func TestAnArrivalTriesEveryDeviceAfterATimeout(t *testing.T) {
	h := newHarness(t, func(h *harness) {
		h.pbx.deviceErrFor = map[string]error{"ep2001": context.DeadlineExceeded}
	}, member("2001"), member("2002"))
	h.enter("c1")
	h.want("ring ep2002", 1)
}

// Every device is read on a reload, while a tick stops at the first timeout.
func TestDeviceReadsOnAReloadTryEveryDevice(t *testing.T) {
	h := newHarness(t, nil, member("2001"), member("2002"), member("2003"))
	h.pbx.do(func() { h.pbx.deviceErr = context.DeadlineExceeded })
	before := h.reads()
	h.e.Reload(context.Background())
	if got := h.reads() - before; got != 3 {
		t.Fatalf("%d reads of a hanging Asterisk on reload, want 3", got)
	}
	before = h.reads()
	h.tick(time.Second)
	if got := h.reads() - before; got != 1 {
		t.Fatalf("%d reads of a hanging Asterisk on a tick, want 1", got)
	}
}

// A state that could not be read again may be stale, and no arrival reads it.
func TestAFailedReadIsTriedAgainOnATick(t *testing.T) {
	h := newHarness(t, nil, member("2001"))
	h.pbx.do(func() { h.pbx.deviceErr = context.DeadlineExceeded })
	h.post(Connected{})
	h.pbx.do(func() { h.pbx.deviceErr, h.pbx.devices["ep2001"] = nil, DeviceUnavailable })
	h.tick(time.Second)
	h.enter("c1")
	h.wantTurn("c1", TurnEnded, OutcomeNobody)
}

// Endpoints skipped after a timeout are read later.
func TestSkippedDevicesAreReadLater(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.pbx.deviceErr = context.DeadlineExceeded },
		member("2001"), member("2002"), member("2003"))
	h.pbx.do(func() { h.pbx.deviceErr = nil })
	h.tick(time.Second)
	h.enter("c1")
	h.want("ring ep2001", 1)
	h.want("ring ep2002", 1)
	h.want("ring ep2003", 1)
}

func TestABranchCallerIsNotOfferedWhileNobodyCanPullBack(t *testing.T) {
	h := newHarness(t, after(30), member("2001"))
	h.pbx.do(func() { h.pbx.noPullBack = true })
	h.enter("c1")
	h.want("ring ep2001", 1)
	ringing := h.leg("ep2001")
	h.tick(30 * time.Second)
	h.wantTurn("c1", TurnBranch, "")
	h.want("hangup "+ringing.channel, 1)
	h.tick(10 * time.Second)
	h.want("ring ep2001", 1)
	if h.stateOf("2001").Missed != 0 {
		t.Fatal("stopping the phone counted as a missed call")
	}
	// AMI is back: the caller is offered again.
	h.pbx.do(func() { h.pbx.noPullBack = false })
	h.tick(time.Second)
	h.want("ring ep2001", 2)
}

func TestAWaitingCallerBehindABranchCallerIsStillServed(t *testing.T) {
	h := newHarness(t, after(30), member("2001"))
	h.pbx.do(func() { h.pbx.noPullBack = true })
	h.device("ep2001", DeviceInUse)
	h.enter("c1")
	h.tick(30 * time.Second)
	h.enter("c2")
	h.device("ep2001", DeviceNotInUse)
	if got := h.leg("ep2001").callerID; got != "600-c2" {
		t.Fatalf("rung for %q", got)
	}
}

func TestARetryPauseOfZeroStillWaitsASecond(t *testing.T) {
	h := newHarness(t, func(h *harness) { h.store.queues[0].RetrySeconds = 0 }, member("2001"))
	h.enter("c1")
	h.gone(h.leg("ep2001").channel) // rejected at once
	h.want("ring ep2001", 1)
	h.tick(999 * time.Millisecond)
	h.want("ring ep2001", 1)
	h.tick(time.Millisecond)
	h.want("ring ep2001", 2)
}
