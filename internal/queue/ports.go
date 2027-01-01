package queue

import "context"

// Channel is an Asterisk channel as the engine sees it. Vars["attempt"] is the
// attempt ID on member ring legs returned by Telephony.Channels, which also
// sets InStasis when the channel is running Stasis().
type Channel struct {
	ID, Name, Caller, Context string
	Vars                      map[string]string
	InStasis                  bool
}

// Target is a place in the dialplan. The zero Target passed to Continue means
// "resume at the next priority".
type Target struct{ Context, Exten string }

// Exits are where a queue block sends its callers. A zero Nobody, Full or
// Unavailable target means hang up.
type Exits struct {
	Nobody, Full, Unavailable, Back Target
	After                           map[int]Target // seconds since arrival
}

// Telephony is what the engine asks of Asterisk. Every call except Play must
// return promptly when its context ends.
type Telephony interface {
	StartMusic(ctx context.Context, channel, class string) error
	StopMusic(ctx context.Context, channel string) error
	// Ring calls one endpoint ("echopbx_2001", without "PJSIP/").
	Ring(ctx context.Context, attemptID, endpoint, callerID string, seconds int) (channelID string, err error)
	Connect(ctx context.Context, caller, member string) error
	Continue(ctx context.Context, channel string, to Target, vars map[string]string) error
	PullBack(ctx context.Context, channelName string, to Target) error
	// CanPullBack reports, without waiting, whether PullBack can work now.
	CanPullBack() bool
	// Watch subscribes to a channel so that its events arrive outside Stasis.
	Watch(ctx context.Context, channel string) error
	// Play returns when playback has finished.
	Play(ctx context.Context, channel, sound string) error
	Hangup(ctx context.Context, channel string) error
	// Channels lists every channel that exists.
	Channels(ctx context.Context) ([]Channel, error)
	// Peer is the other channel in this channel's bridge, "" if none.
	Peer(ctx context.Context, callerChannelID string) (memberChannelID string, err error)
	// DeviceState also subscribes to the endpoint's changes.
	DeviceState(ctx context.Context, endpoint string) (DeviceState, error)
}

// Routes resolves what the dialplan refers to.
type Routes interface {
	Entry(ctx context.Context, tenantNumber, flowKey int, blockExten string) (queueID, flowID, nodeID string, priority int, err error)
	Exits(ctx context.Context, flowID, nodeID string) (Exits, error)
}

// Store is the part of extensions.Repository the engine uses.
type Store interface {
	AllQueues(ctx context.Context) ([]Config, error)
	QueueMembers(ctx context.Context, queueID string) ([]Member, error)
	SetMemberState(ctx context.Context, queueID, extensionID string, joined, paused bool, missed int) error
	SaveTurn(ctx context.Context, t Turn) error
	OpenTurns(ctx context.Context) ([]Turn, error)
}

// Event is something that happened in Asterisk or to the engine.
type Event interface{ isEvent() }

// CallerEntered is a StasisStart that is not a member ring leg.
type CallerEntered struct {
	Channel Channel
	Args    []string
}

// ChannelGone is ARI ChannelDestroyed.
type ChannelGone struct{ ID string }

// ChannelLeft is ARI StasisEnd.
type ChannelLeft struct{ ID string }

// ChannelTalking is an ARI Dial with dialstatus ANSWER; ID is caller.id.
type ChannelTalking struct{ ID string }

// MemberAnswered is the StasisStart of a member ring leg.
type MemberAnswered struct{ AttemptID, ChannelID string }

// DeviceChanged is ARI DeviceStateChanged; Endpoint is without "PJSIP/".
type DeviceChanged struct {
	Endpoint string
	State    DeviceState
}

// ChannelReplaced is the StasisStart of a channel that takes the place of
// another, as a blind transfer out of one of our bridges does.
type ChannelReplaced struct {
	Old string
	New Channel
}

// Connected says the ARI event connection is up, possibly after a gap.
type Connected struct{}

// Tick lets time pass.
type Tick struct{}

func (CallerEntered) isEvent()   {}
func (ChannelReplaced) isEvent() {}
func (ChannelGone) isEvent()     {}
func (ChannelLeft) isEvent()     {}
func (ChannelTalking) isEvent()  {}
func (MemberAnswered) isEvent()  {}
func (DeviceChanged) isEvent()   {}
func (Connected) isEvent()       {}
func (Tick) isEvent()            {}
