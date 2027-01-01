// Package queueasterisk connects the queue engine to Asterisk: ARI carries the
// calls, AMI only pulls a caller back out of a flow block.
package queueasterisk

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/ami"
	"github.com/EchoPBX/echopbx-gateway/internal/ari"
	"github.com/EchoPBX/echopbx-gateway/internal/queue"
)

const (
	// A ring leg's channel ID holds its attempt ID: GET /channels carries no
	// channel variables, and this also survives a gateway restart.
	attemptPrefix = "echopbx-attempt-"
	// Bridges this adapter made, which it also has to remove.
	bridgePrefix = "echopbx-call-"

	playPoll      = 100 * time.Millisecond
	cleanupWithin = 5 * time.Second
)

// Adapter implements queue.Telephony.
type Adapter struct {
	ari *ari.Client
	ami *ami.Client // nil when AMI is not configured
}

var _ queue.Telephony = (*Adapter)(nil)

func New(ariClient *ari.Client, amiClient *ami.Client) *Adapter {
	return &Adapter{ari: ariClient, ami: amiClient}
}

// Listen sends what happens in Asterisk to post, which must not block, starting
// with Connected each time the event connection comes up. It takes the ARI
// client's handler and OnConnect.
func (a *Adapter) Listen(post func(queue.Event)) {
	a.ari.SetHandler(a.handler(post))
	a.ari.OnConnect(func() {
		post(queue.Connected{})
		a.cleanup(a.removeEmptyBridges)
	})
}

func (a *Adapter) handler(post func(queue.Event)) func(map[string]any) {
	return func(raw map[string]any) {
		// Asterisk keeps an application's bridge after the last channel left.
		if text(raw, "type") == "ChannelLeftBridge" {
			id := text(raw, "bridge", "id")
			channels, _ := object(raw, "bridge")["channels"].([]any)
			if strings.HasPrefix(id, bridgePrefix) && len(channels) == 0 {
				a.cleanup(func(ctx context.Context) { _ = a.ari.DestroyBridge(ctx, id) })
			}
		}
		if ev, ok := Translate(raw); ok {
			post(ev)
		}
	}
}

// cleanup runs aside: the read loop must not wait for Asterisk. What fails is
// tried again after the next reconnect.
func (a *Adapter) cleanup(fn func(context.Context)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupWithin)
		defer cancel()
		fn(ctx)
	}()
}

func (a *Adapter) removeEmptyBridges(ctx context.Context) {
	bridges, err := a.ari.Bridges(ctx)
	if err != nil {
		return
	}
	for _, b := range bridges {
		if strings.HasPrefix(b.ID, bridgePrefix) && len(b.Channels) == 0 {
			_ = a.ari.DestroyBridge(ctx, b.ID)
		}
	}
}

// Translate turns an ARI event into an engine event, if it is one.
func Translate(raw map[string]any) (queue.Event, bool) {
	id := text(raw, "channel", "id")
	switch text(raw, "type") {
	case "StasisStart":
		if id == "" {
			break
		}
		var args []string
		list, _ := raw["args"].([]any)
		for _, v := range list {
			s, _ := v.(string)
			args = append(args, s)
		}
		if len(args) == 2 && args[0] == "attempt" {
			return queue.MemberAnswered{AttemptID: args[1], ChannelID: id}, true
		}
		ch := queue.Channel{
			ID: id, Name: text(raw, "channel", "name"), Caller: text(raw, "channel", "caller", "number"),
			Context: text(raw, "channel", "dialplan", "context"), InStasis: true,
		}
		if old := text(raw, "replace_channel", "id"); old != "" && len(args) == 0 {
			return queue.ChannelReplaced{Old: old, New: ch}, true
		}
		return queue.CallerEntered{Channel: ch, Args: args}, true
	case "StasisEnd":
		if id != "" {
			return queue.ChannelLeft{ID: id}, true
		}
	case "ChannelDestroyed":
		if id != "" {
			return queue.ChannelGone{ID: id}, true
		}
	case "Dial":
		// Talking. The bridge a Dial() makes is not reported to a channel
		// subscriber.
		if caller := text(raw, "caller", "id"); caller != "" && text(raw, "dialstatus") == "ANSWER" {
			return queue.ChannelTalking{ID: caller}, true
		}
	case "DeviceStateChanged":
		endpoint, ok := strings.CutPrefix(text(raw, "device_state", "name"), "PJSIP/")
		if ok {
			return queue.DeviceChanged{Endpoint: endpoint, State: queue.DeviceState(text(raw, "device_state", "state"))}, true
		}
	}
	return nil, false
}

// object walks nested JSON objects; nil if any step is missing.
func object(m map[string]any, path ...string) map[string]any {
	for _, key := range path {
		m, _ = m[key].(map[string]any)
	}
	return m
}

func text(m map[string]any, path ...string) string {
	s, _ := object(m, path[:len(path)-1]...)[path[len(path)-1]].(string)
	return s
}

func (a *Adapter) StartMusic(ctx context.Context, channel, class string) error {
	return a.ari.StartMOH(ctx, channel, class)
}

func (a *Adapter) StopMusic(ctx context.Context, channel string) error {
	return a.ari.StopMOH(ctx, channel)
}

func (a *Adapter) Ring(ctx context.Context, attemptID, endpoint, callerID string, seconds int) (string, error) {
	return a.ari.Originate(ctx, attemptPrefix+attemptID, "PJSIP/"+endpoint, "attempt,"+attemptID, callerID, seconds)
}

// Connect may be called again for two channels already connected.
func (a *Adapter) Connect(ctx context.Context, caller, member string) error {
	// One bridge per pair, so that removing an old one cannot catch a new call.
	return a.ari.Bridge(ctx, bridgePrefix+caller+"-"+member, caller, member)
}

func (a *Adapter) Continue(ctx context.Context, channel string, to queue.Target, vars map[string]string) error {
	for name, value := range vars {
		if err := a.ari.SetVariable(ctx, channel, name, value); err != nil {
			return err
		}
	}
	return a.ari.Continue(ctx, channel, to.Context, to.Exten)
}

func (a *Adapter) PullBack(ctx context.Context, channelName string, to queue.Target) error {
	if a.ami == nil {
		return errors.New("AMI is not configured")
	}
	return a.ami.Redirect(ctx, channelName, to.Context, to.Exten)
}

func (a *Adapter) CanPullBack() bool { return a.ami.Connected() }

func (a *Adapter) Watch(ctx context.Context, channel string) error {
	return a.ari.Subscribe(ctx, "channel:"+channel)
}

// Play polls the playback rather than waiting for PlaybackFinished, so that it
// does not depend on who receives the events.
func (a *Adapter) Play(ctx context.Context, channel, sound string) error {
	id := "echopbx-play-" + channel
	if err := a.ari.Play(ctx, channel, id, sound); err != nil {
		return err
	}
	ticker := time.NewTicker(playPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		if err := a.ari.Playback(ctx, id); errors.Is(err, ari.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// Hangup succeeds for a channel that no longer exists.
func (a *Adapter) Hangup(ctx context.Context, channel string) error {
	err := a.ari.Hangup(ctx, channel)
	if errors.Is(err, ari.ErrNotFound) {
		return nil
	}
	return err
}

func (a *Adapter) Channels(ctx context.Context) ([]queue.Channel, error) {
	list, err := a.ari.Channels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]queue.Channel, len(list))
	for i, ch := range list {
		out[i] = queue.Channel{
			ID: ch.ID, Name: ch.Name, Caller: ch.Caller.Number, Context: ch.Dialplan.Context,
			InStasis: ch.Dialplan.AppName == "Stasis",
		}
		if attempt, ok := strings.CutPrefix(ch.ID, attemptPrefix); ok {
			out[i].Vars = map[string]string{"attempt": attempt}
		}
	}
	return out, nil
}

func (a *Adapter) Peer(ctx context.Context, channel string) (string, error) {
	bridges, err := a.ari.Bridges(ctx)
	if err != nil {
		return "", err
	}
	for _, b := range bridges {
		for i, id := range b.Channels {
			if id != channel {
				continue
			}
			for j, other := range b.Channels {
				if j != i {
					return other, nil
				}
			}
		}
	}
	return "", nil
}

func (a *Adapter) DeviceState(ctx context.Context, endpoint string) (queue.DeviceState, error) {
	device := "PJSIP/" + endpoint
	// First, so that no change falls between the read and the subscription.
	if err := a.ari.Subscribe(ctx, "deviceState:"+device); err != nil {
		return "", err
	}
	state, err := a.ari.DeviceState(ctx, device)
	return queue.DeviceState(state), err
}
