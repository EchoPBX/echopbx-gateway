package ami

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

// scriptedAMI serves one connection: before goes out ahead of the login answer,
// and answer maps an action to raw blocks, with ID standing for its ActionID.
func scriptedAMI(t *testing.T, before string, answer func(map[string]string) string) (string, chan map[string]string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	actions := make(chan map[string]string, 100)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("Asterisk Call Manager/11.0.0\r\n"))
		r := bufio.NewReader(conn)
		for {
			action, err := readMessage(r)
			if err != nil {
				return
			}
			actions <- action
			out := "Response: Success\r\nActionID: ID\r\n\r\n"
			if action["Action"] == "Login" {
				out = before + out
			} else {
				out = answer(action)
			}
			_, _ = conn.Write([]byte(strings.ReplaceAll(out, "ID: ID", "ID: "+action["ActionID"])))
		}
	}()
	return ln.Addr().String(), actions
}

// A security event's "Response" header is a digest, not an answer.
const failedEvent = "Event: ChallengeResponseFailed\r\nAccountID: 8000000001\r\nChallenge: nonce-value\r\n" +
	"Response: digest-value\r\nExpectedResponse: expected-value\r\n\r\n"

func TestSecurityEventsArriveWithoutDigests(t *testing.T) {
	addr, actions := scriptedAMI(t, failedEvent, func(map[string]string) string {
		return failedEvent + "Response: Success\r\nActionID: ID\r\nValue: 1\r\n\r\n"
	})
	c := New(addr, "echopbx", "ami-secret", zap.NewNop())
	seen := make(chan map[string]string, 10)
	c.OnEvent(func(e map[string]string) { seen <- e })
	run(t, c)
	got, err := c.Action(within(t, 5*time.Second), "Getvar", map[string]string{"Variable": "X"})
	if err != nil || len(got) != 1 || got[0]["Value"] != "1" {
		t.Fatalf("answer = %v, %v", got, err)
	}
	if login := <-actions; login["Events"] != "security" {
		t.Fatalf("login asked for events %q", login["Events"])
	}
	select {
	case e := <-seen:
		if e["Event"] != "ChallengeResponseFailed" || e["AccountID"] != "8000000001" {
			t.Fatalf("event = %v", e)
		}
		for _, v := range e {
			if strings.HasSuffix(v, "-value") {
				t.Fatalf("a digest was passed on: %v", e)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
}

func TestASlowHandlerDoesNotHoldUpAnswers(t *testing.T) {
	addr, _ := scriptedAMI(t, "", func(map[string]string) string {
		return strings.Repeat(failedEvent, eventBacklog*3) + "Response: Success\r\nActionID: ID\r\n\r\n"
	})
	c := New(addr, "echopbx", "ami-secret", zap.NewNop())
	stuck := make(chan struct{})
	c.OnEvent(func(map[string]string) { <-stuck })
	run(t, c)
	t.Cleanup(func() { close(stuck) }) // before run's cleanup waits for Run
	if _, err := c.Action(within(t, 5*time.Second), "Ping", nil); err != nil {
		t.Fatal(err)
	}
}

func TestActionCollectsAList(t *testing.T) {
	addr, _ := scriptedAMI(t, "", func(map[string]string) string {
		return "Response: Success\r\nActionID: ID\r\nEventList: start\r\n\r\n" +
			"Event: ContactList\r\nActionID: ID\r\nAOR: a\r\n\r\n" + failedEvent +
			"Event: ContactList\r\nActionID: ID\r\nAOR: b\r\n\r\n" +
			"Event: ContactListComplete\r\nActionID: ID\r\nEventList: Complete\r\n\r\n"
	})
	c := New(addr, "echopbx", "ami-secret", zap.NewNop())
	run(t, c)
	got, err := c.Action(within(t, 5*time.Second), "PJSIPShowContacts", nil)
	if err != nil || len(got) != 2 || got[0]["AOR"] != "a" || got[1]["AOR"] != "b" {
		t.Fatalf("list = %v, %v", got, err)
	}
}

func TestActionReportsARefusalAndRefusesInjection(t *testing.T) {
	addr, actions := scriptedAMI(t, "", func(map[string]string) string {
		return "Response: Error\r\nActionID: ID\r\nMessage: Permission denied\r\n\r\n"
	})
	c := New(addr, "echopbx", "ami-secret", zap.NewNop())
	run(t, c)
	const inject = "x\r\n\r\nAction: Originate"
	for _, bad := range []struct {
		name   string
		fields map[string]string
	}{
		{inject, nil}, {"", nil},
		{"Getvar", map[string]string{inject: "v"}}, {"Getvar", map[string]string{"Variable": inject}},
		{"Getvar", map[string]string{"Variable: a\x00": "v"}}, {"Getvar", map[string]string{"actionid": "1"}},
		{"Getvar", map[string]string{"Action": "Originate"}}, {"Getvar", map[string]string{"": "v"}},
	} {
		if _, err := c.Action(within(t, time.Second), bad.name, bad.fields); err == nil {
			t.Fatalf("%q %q was accepted", bad.name, bad.fields)
		}
	}
	_, err := c.Action(within(t, 5*time.Second), "Getvar", map[string]string{"Variable": "X"})
	if err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("err = %v", err)
	}
	<-actions // login
	if a := <-actions; a["Variable"] != "X" {
		t.Fatalf("something else was sent first: %v", a)
	}
}

func TestActionOnNoClientFails(t *testing.T) {
	var c *Client
	if _, err := c.Action(within(t, time.Second), "Ping", nil); err == nil {
		t.Fatal("no error")
	}
}
