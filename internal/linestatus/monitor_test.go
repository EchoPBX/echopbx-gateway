package linestatus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
)

// fakeAMI answers Getvar from a table; a variable not in it is empty, as in
// Asterisk.
type fakeAMI struct {
	vars  map[string]string
	err   error
	asked []string
}

func (f *fakeAMI) Action(_ context.Context, name string, fields map[string]string) ([]map[string]string, error) {
	if name != "Getvar" {
		return nil, errors.New("unexpected action " + name)
	}
	f.asked = append(f.asked, fields["Variable"])
	if f.err != nil {
		return nil, f.err
	}
	return []map[string]string{{"Response": "Success", "Value": f.vars[fields["Variable"]]}}, nil
}

var at = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

func clock() time.Time { return at }

func attempt(event, account, address string) map[string]string {
	return map[string]string{"Event": event, "Service": "PJSIP", "AccountID": account,
		"RemoteAddress": "IPV4/UDP/" + address + "/5060"}
}

func TestStatusReadsTheRegisteredContact(t *testing.T) {
	const id = "8000000001;@abc"
	f := &fakeAMI{vars: map[string]string{
		"PJSIP_AOR(8000000001,contact)":             id,
		"PJSIP_CONTACT(" + id + ",via_addr)":        "10.0.0.9",
		"PJSIP_CONTACT(" + id + ",via_port)":        "5062",
		"PJSIP_CONTACT(" + id + ",user_agent)":      "Grandstream GXW4108",
		"PJSIP_CONTACT(" + id + ",expiration_time)": "1798804800",
		"PJSIP_CONTACT(" + id + ",status)":          "Reachable",
		"PJSIP_CONTACT(" + id + ",rtt)":             "12600",
		"PJSIP_AOR(8000000002,max_contacts)":        "1",
	}}
	got := New(f, clock).Status(context.Background(), []string{"8000000001", "8000000002", "8000000003"})
	one := got["8000000001"]
	if one.Registration != "registered" || one.Address != "10.0.0.9:5062" || one.Device != "Grandstream GXW4108" {
		t.Fatalf("registered = %+v", one)
	}
	if one.ExpiresAt == nil || one.ExpiresAt.Unix() != 1798804800 || one.RoundTripMillis == nil || *one.RoundTripMillis != 13 {
		t.Fatalf("expiry, round trip = %v, %v", one.ExpiresAt, one.RoundTripMillis)
	}
	if got["8000000002"].Registration != "unregistered" {
		t.Fatalf("no contact = %+v", got["8000000002"])
	}
	// Asterisk has no such account, so there is nothing it can say.
	if got["8000000003"].Registration != "unknown" {
		t.Fatalf("missing account = %+v", got["8000000003"])
	}
}

func TestARoundTripThatWasNotMeasuredIsLeftOut(t *testing.T) {
	f := &fakeAMI{vars: map[string]string{
		"PJSIP_AOR(a,contact)":       "a;@1",
		"PJSIP_CONTACT(a;@1,status)": "NonQualified",
		"PJSIP_CONTACT(a;@1,rtt)":    "0",
	}}
	got := New(f, clock).Status(context.Background(), []string{"a"})["a"]
	if got.Registration != "registered" || got.RoundTripMillis != nil || got.ExpiresAt != nil || got.Address != "" {
		t.Fatalf("got %+v", got)
	}
}

func TestNoAMIMeansUnknownNotUnregistered(t *testing.T) {
	var none *ami.Client // what a gateway without AMI settings holds
	broken := &fakeAMI{err: errors.New("AMI connection lost")}
	for name, a := range map[string]AMI{"nil": nil, "nil client": none, "broken": broken} {
		got := New(a, clock).Status(context.Background(), []string{"8000000001", "8000000002"})
		if got["8000000001"].Registration != "unknown" || got["8000000002"].Registration != "unknown" {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	if len(broken.asked) != 1 {
		t.Fatalf("asked %d times after the connection failed", len(broken.asked))
	}
}

func TestAUsernameThatCouldChangeTheQuestionIsNotAsked(t *testing.T) {
	f := &fakeAMI{vars: map[string]string{}}
	bad := []string{"", "a,contact)", "a)", "${ENV(HOME)}", "a\r\nAction: Originate", strings.Repeat("a", 129)}
	got := New(f, clock).Status(context.Background(), bad)
	for _, u := range bad {
		if got[u].Registration != "unknown" {
			t.Fatalf("%q = %+v", u, got[u])
		}
	}
	if len(f.asked) != 0 {
		t.Fatalf("asked %v", f.asked)
	}
}

func failures(m *Monitor, username string) []Failure {
	return m.Status(context.Background(), []string{username})[username].Failures
}

func TestFailuresAreKeptNewestFirstUpToTen(t *testing.T) {
	now := at
	m := New(nil, func() time.Time { now = now.Add(time.Second); return now })
	for i := 1; i <= 12; i++ {
		m.Observe(attempt("ChallengeResponseFailed", "8000000001", fmt.Sprintf("10.0.0.%d", i)))
	}
	got := failures(m, "8000000001")
	if len(got) != 10 || got[0].Address != "10.0.0.12:5060" || got[9].Address != "10.0.0.3:5060" {
		t.Fatalf("got %+v", got)
	}
	if got[0].Reason != "wrong_password" || !got[0].At.Equal(at.Add(12*time.Second)) {
		t.Fatalf("newest = %+v", got[0])
	}
}

func TestEachKindOfRefusalHasItsReason(t *testing.T) {
	m := New(nil, clock)
	for event, reason := range map[string]string{"InvalidPassword": "wrong_password", "FailedACL": "blocked_address",
		"InvalidTransport": "wrong_transport", "InvalidAccountID": "unknown_account"} {
		m.Observe(attempt(event, event, "10.0.0.1"))
		if got := failures(m, event); len(got) != 1 || got[0].Reason != reason {
			t.Fatalf("%s = %+v", event, got)
		}
	}
	six := attempt("InvalidPassword", "six", "")
	six["RemoteAddress"] = "IPV6/UDP/fd00::1/5060"
	m.Observe(six)
	if got := failures(m, "six"); got[0].Address != "[fd00::1]:5060" {
		t.Fatalf("IPv6 = %+v", got)
	}
}

func TestAttemptsForOtherAccountsAreIgnored(t *testing.T) {
	m := New(nil, clock)
	m.Observe(attempt("ChallengeResponseFailed", "8000000002", "10.0.0.1"))
	// Someone failing to log in to AMI under the line's name is not a SIP attempt.
	other := attempt("InvalidPassword", "8000000001", "10.0.0.1")
	other["Service"] = "AMI"
	m.Observe(other)
	if got := failures(m, "8000000001"); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestStrangersCannotGrowTheMemoryWithoutEnd(t *testing.T) {
	now := at
	m := New(nil, func() time.Time { now = now.Add(time.Second); return now })
	for i := 0; i < maxAccounts+50; i++ {
		m.Observe(attempt("InvalidAccountID", fmt.Sprintf("guess%d", i), "10.0.0.1"))
	}
	if len(m.failed) != maxAccounts {
		t.Fatalf("%d accounts kept", len(m.failed))
	}
	if len(failures(m, "guess0")) != 0 || len(failures(m, fmt.Sprintf("guess%d", maxAccounts+49))) != 1 {
		t.Fatal("the oldest account was not the one dropped")
	}
}

func TestAFirstChallengeIsNotAFailure(t *testing.T) {
	m := New(nil, clock)
	m.Observe(attempt("ChallengeSent", "8000000001", "10.0.0.1"))
	m.Observe(attempt("SuccessfulAuth", "8000000001", "10.0.0.1"))
	if got := failures(m, "8000000001"); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestNoResponseDigestIsKept(t *testing.T) {
	m := New(nil, clock)
	e := attempt("ChallengeResponseFailed", "8000000001", "10.0.0.1")
	e["Challenge"], e["Response"], e["ExpectedResponse"] = "nonce-value", "digest-value", "expected-value"
	m.Observe(e)
	got, err := json.Marshal(m.Status(context.Background(), []string{"8000000001"}))
	if err != nil {
		t.Fatal(err)
	}
	kept := string(got) + fmt.Sprintf("%+v", m.failed)
	for _, secret := range []string{"nonce-value", "digest-value", "expected-value"} {
		if strings.Contains(kept, secret) {
			t.Fatalf("%s was kept: %s", secret, kept)
		}
	}
}

func TestAScannerDoesNotEraseALinesFailures(t *testing.T) {
	now := at
	m := New(nil, func() time.Time { now = now.Add(time.Second); return now })
	m.Observe(attempt("ChallengeResponseFailed", "8000000001", "10.0.0.1"))
	for i := 0; i < maxAccounts+50; i++ {
		m.Observe(attempt("InvalidAccountID", fmt.Sprintf("guess%d", i), "10.0.0.2"))
	}
	if got := failures(m, "8000000001"); len(got) != 1 {
		t.Fatalf("the line's failure is gone: %+v", got)
	}
	if len(m.failed) != maxAccounts {
		t.Fatalf("%d accounts kept", len(m.failed))
	}
}
