// Package linestatus tells whether an outside line's gateway has registered
// with Asterisk, and why not.
//
// It asks with Getvar, which needs no more than write=call; the PJSIP list
// actions would need write=system. Refused attempts come from security events.
package linestatus

import (
	"context"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	registered   = "registered"
	unregistered = "unregistered"
	unknown      = "unknown"

	unknownAccount = "unknown_account" // a Failure reason

	keptFailures = 10
	// Anyone can try any account name, so the names remembered are limited.
	maxAccounts = 1000
	// askTimeout is how long one Status goes on asking, and also how long each
	// action may take.
	askTimeout = 3 * time.Second
)

// usernames that can be put into a dialplan function without changing it.
var safeUsername = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// reasons maps the PJSIP security events that refuse an attempt. ChallengeSent
// is the ordinary first step of every registration, so it is not one.
var reasons = map[string]string{
	"ChallengeResponseFailed": "wrong_password",
	"InvalidPassword":         "wrong_password",
	"InvalidAccountID":        unknownAccount,
	"FailedACL":               "blocked_address",
	"InvalidTransport":        "wrong_transport",
}

// AMI is the part of ami.Client that a Monitor asks with.
type AMI interface {
	Action(ctx context.Context, name string, fields map[string]string) ([]map[string]string, error)
}

type Status struct {
	Registration    string     `json:"registration"` // "registered", "unregistered" or "unknown"
	Address         string     `json:"address,omitempty"`
	Device          string     `json:"device,omitempty"`
	ExpiresAt       *time.Time `json:"expiresAt,omitempty"`
	RoundTripMillis *int       `json:"roundTripMillis,omitempty"` // only of an AOR that is qualified
	Failures        []Failure  `json:"failures"`
}

type Failure struct {
	At      time.Time `json:"at"`
	Address string    `json:"address"`
	Reason  string    `json:"reason"`
}

type Monitor struct {
	ami    AMI
	now    func() time.Time
	budget time.Duration // of one Status

	mu     sync.Mutex
	failed map[string][]Failure // by account, newest first
}

// New takes a nil AMI, or a nil *ami.Client, to mean that nothing can be asked.
// Failures reach it through Observe.
func New(a AMI, now func() time.Time) *Monitor {
	return &Monitor{ami: a, now: now, budget: askTimeout, failed: map[string][]Failure{}}
}

// Observe takes an AMI event and remembers it if it refused a SIP attempt. Only
// the account, the address and the reason are read.
func (m *Monitor) Observe(event map[string]string) {
	reason, account := reasons[event["Event"]], event["AccountID"]
	if reason == "" || event["Service"] != "PJSIP" || !safeUsername.MatchString(account) {
		return
	}
	failure := Failure{At: m.now(), Address: address(event["RemoteAddress"]), Reason: reason}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.failed[account]; !ok && len(m.failed) >= maxAccounts && !m.forget(reason) {
		return
	}
	list := append([]Failure{failure}, m.failed[account]...)
	m.failed[account] = list[:min(len(list), keptFailures)]
}

// forget makes room for an account refused for reason. Accounts that are only
// unknown go first: a scanner guessing names makes any number of them, and must
// not push out what happened to a real line. It reports false when there is none
// and the newcomer is itself unknown.
func (m *Monitor) forget(reason string) bool {
	var stranger, known string
	var strangerAt, knownAt time.Time
	for account, list := range m.failed {
		at := list[0].At
		if slices.ContainsFunc(list, func(f Failure) bool { return f.Reason != unknownAccount }) {
			if known == "" || at.Before(knownAt) {
				known, knownAt = account, at
			}
		} else if stranger == "" || at.Before(strangerAt) {
			stranger, strangerAt = account, at
		}
	}
	switch {
	case stranger != "":
		delete(m.failed, stranger)
	case reason != unknownAccount:
		delete(m.failed, known)
	default:
		return false
	}
	return true
}

// address turns "IPV4/UDP/10.0.0.9/5060" into "10.0.0.9:5060".
func address(remote string) string {
	parts := strings.Split(remote, "/")
	if len(parts) != 4 {
		return ""
	}
	return net.JoinHostPort(parts[2], parts[3])
}

// Status answers for the usernames given, and for no others. A line Asterisk
// cannot be asked about, or has no account for, is "unknown".
//
// The budget is only looked at between actions, and neither it nor ctx cuts one
// short: ami.Client takes a deadline that passes to mean a dead connection, and
// closes the one the queues are using.
func (m *Monitor) Status(ctx context.Context, usernames []string) map[string]Status {
	ctx, cancel := context.WithTimeout(ctx, m.budget)
	defer cancel()
	out := make(map[string]Status, len(usernames))
	failing := m.ami == nil
	for _, username := range usernames {
		s := Status{Registration: unknown}
		if !failing && ctx.Err() == nil && safeUsername.MatchString(username) {
			read, err := m.read(ctx, username)
			if err != nil {
				failing = true // asking about the other lines would fail too
			} else {
				s = read
			}
		}
		m.mu.Lock()
		s.Failures = append([]Failure{}, m.failed[username]...)
		m.mu.Unlock()
		out[username] = s
	}
	return out
}

// read asks about one line. Its endpoint and AOR are named after its username.
func (m *Monitor) read(ctx context.Context, username string) (Status, error) {
	var failed error
	get := func(variable string) string {
		if failed == nil {
			failed = ctx.Err()
		}
		if failed != nil {
			return ""
		}
		own, cancel := context.WithTimeout(context.WithoutCancel(ctx), askTimeout)
		defer cancel()
		answer, err := m.ami.Action(own, "Getvar", map[string]string{"Variable": variable})
		if err != nil {
			failed = err
			return ""
		}
		if len(answer) == 0 {
			return ""
		}
		return answer[0]["Value"]
	}

	contacts := get("PJSIP_AOR(" + username + ",contact)")
	if contacts == "" {
		// Empty also means that there is no such AOR, or no PJSIP to ask.
		if get("PJSIP_AOR("+username+",max_contacts)") == "" {
			return Status{Registration: unknown}, failed
		}
		return Status{Registration: unregistered}, failed
	}
	// A line has one contact; of several, the first is shown.
	id := strings.Split(contacts, ",")[0]
	field := func(name string) string { return get("PJSIP_CONTACT(" + id + "," + name + ")") }

	s := Status{Registration: registered, Device: field("user_agent")}
	if host, port := field("via_addr"), field("via_port"); host != "" {
		s.Address = host
		if port != "" && port != "0" {
			s.Address = net.JoinHostPort(host, port)
		}
	}
	if seconds, err := strconv.ParseInt(field("expiration_time"), 10, 64); err == nil && seconds > 0 {
		expires := time.Unix(seconds, 0).UTC()
		s.ExpiresAt = &expires
	}
	// Otherwise the last measurement is old, or there never was one.
	if field("status") == "Reachable" {
		if micros, err := strconv.Atoi(field("rtt")); err == nil && micros > 0 {
			millis := (micros + 500) / 1000
			s.RoundTripMillis = &millis
		}
	}
	return s, failed
}
