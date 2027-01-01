package ami

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	eventBacklog = 256
	maxList      = 10000
)

// digests are the headers of security events that hold, or help to guess, a
// password. They are dropped as the event is read.
var digests = []string{"Challenge", "Response", "ExpectedResponse", "ReceivedChallenge", "ReceivedHash", "Secret", "Password"}

// OnEvent has fn called for each security event, one at a time, and must be
// called before Run: only then are events asked for at login. They need
// read=security in manager.conf. Events are lost while disconnected, and when
// fn falls too far behind.
func (c *Client) OnEvent(fn func(map[string]string)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handler = fn
}

func (c *Client) dispatch(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-c.events:
			c.mu.Lock()
			fn := c.handler
			c.mu.Unlock()
			if fn != nil {
				fn(e)
			}
		}
	}
}

// Action sends one action and returns its answer: the entries of a list, or
// else the one response. A refusal is an error. A nil client, a gateway with no
// AMI, fails every action.
func (c *Client) Action(ctx context.Context, name string, fields map[string]string) ([]map[string]string, error) {
	if c == nil {
		return nil, errors.New("AMI is not configured")
	}
	if name == "" || unsafe(name) {
		return nil, errors.New("AMI: empty action name or line break")
	}
	flat := make([]string, 0, 2*len(fields))
	for k, v := range fields {
		if k == "" || unsafe(k) || strings.Contains(k, ":") || unsafe(v) ||
			strings.EqualFold(k, "Action") || strings.EqualFold(k, "ActionID") {
			return nil, fmt.Errorf("AMI %s: bad field", name)
		}
		flat = append(flat, k, v)
	}
	msgs, err := c.send(ctx, true, name, flat...)
	if err != nil {
		return nil, fmt.Errorf("AMI %s: %w", name, err)
	}
	if len(msgs) == 1 && msgs[0]["Response"] != "" && msgs[0]["Response"] != "Success" {
		return nil, fmt.Errorf("AMI %s refused: %s", name, msgs[0]["Message"])
	}
	out := make([]map[string]string, len(msgs))
	for i, m := range msgs {
		out[i] = m
	}
	return out, nil
}
