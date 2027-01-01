// Package queue holds the call queue types shared by storage, dialplan and the
// queue runtime. It must not import internal/extensions, which stores them.
package queue

import "time"

// Strategy decides which members a waiting caller rings first.
type Strategy string

const (
	StrategyRingAll     Strategy = "ringall"
	StrategyLongestIdle Strategy = "longestidle"
	StrategyRoundRobin  Strategy = "roundrobin"
	StrategyInOrder     Strategy = "inorder"
)

// Config is one tenant's queue. Key names the queue's extensions in Asterisk.
type Config struct {
	ID             string
	TenantID       string
	TenantNumber   int
	Key            int
	Name           string
	Number         string
	Strategy       Strategy
	RingSeconds    int
	RetrySeconds   int
	WrapupSeconds  int
	MaxCallers     int // 0 means no limit
	AutopauseAfter int // 0 means off
	Music          string
}

// Member is an extension allowed in a queue, with its state in that queue.
// Number and Name are the extension's; Endpoints are the PJSIP ids of its enabled
// devices.
type Member struct {
	ExtensionID string
	Number      string
	Name        string
	Endpoints   []string
	Joined      bool
	Paused      bool
	Missed      int
	LastCallAt  time.Time
}

// TurnState is where a waiting caller is in the queue.
type TurnState string

const (
	TurnWaiting    TurnState = "waiting"
	TurnBranch     TurnState = "branch"
	TurnConnecting TurnState = "connecting"
	TurnConnected  TurnState = "connected"
	TurnEnded      TurnState = "ended"
)

// Outcome is how a turn ended. It is empty while the turn is open.
type Outcome string

const (
	OutcomeAnswered    Outcome = "answered"
	OutcomeAbandoned   Outcome = "abandoned"
	OutcomeFull        Outcome = "full"
	OutcomeNobody      Outcome = "nobody"
	OutcomeLeft        Outcome = "left"
	OutcomeUnavailable Outcome = "unavailable"
	OutcomeLost        Outcome = "lost"
)

// Turn is one caller's place in one queue, from arrival to ending.
type Turn struct {
	ID          string
	TenantID    string
	QueueID     string
	ChannelID   string
	ChannelName string
	Caller      string
	Priority    int
	ArrivedAt   time.Time
	State       TurnState
	FlowID      string
	NodeID      string
	Fired       []int
	AnsweredBy  string
	// MemberChannel is the member's end of a connected call.
	MemberChannel string
	Outcome       Outcome
}
