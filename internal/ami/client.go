// Package ami is a small client for the Asterisk Manager Interface.
package ami

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	dialTimeout   = 5 * time.Second // also bounds the login
	retryAfter    = time.Second
	rejectedAfter = 30 * time.Second // the longest pause after rejected logins
)

var (
	errDisconnected  = errors.New("AMI connection lost")
	errNotConfigured = errors.New("AMI is not configured")
	errNotConnected  = errors.New("AMI is not connected")
	errRejected      = errors.New("AMI login rejected")
)

// message is one block of "Key: value" lines.
type message map[string]string

// Client keeps one logged-in AMI connection. Errors never carry the secret.
type Client struct {
	log *zap.Logger

	retry         time.Duration // between attempts; set before Run
	retryRejected time.Duration // the most, as rejected logins double it

	write sync.Mutex // one action on the wire at a time

	mu      sync.Mutex
	set     settings
	changed chan struct{}       // closed when set is replaced
	conn    net.Conn            // nil until logged in
	ready   chan struct{}       // closed while conn is set
	pending map[string]*pending // by ActionID
	seq     uint64
	handler func(map[string]string)
	events  chan message // waiting for the handler
}

// pending is an action waiting for its answer.
type pending struct {
	answer  chan []message // one send; closed if the connection drops
	listing bool           // the answer is a list, still arriving
	list    []message
}

// settings are where and as whom to log in. An empty addr means no AMI.
type settings struct{ addr, user, secret string }

// New takes an empty address to mean that there is no AMI: nothing is dialled
// and every action fails, until Reconfigure gives one.
func New(addr, user, secret string, log *zap.Logger) *Client {
	return &Client{set: settings{addr, user, secret}, log: log, retry: retryAfter, retryRejected: rejectedAfter,
		changed: make(chan struct{}), ready: make(chan struct{}), pending: map[string]*pending{},
		events: make(chan message, eventBacklog)}
}

// Reconfigure changes the settings of a running client. A change drops the
// connection, failing the actions waiting on it, and connects anew.
func (c *Client) Reconfigure(addr, user, secret string) {
	next := settings{addr, user, secret}
	c.mu.Lock()
	defer c.mu.Unlock()
	if next == c.set {
		return
	}
	c.set = next
	close(c.changed)
	c.changed = make(chan struct{})
	if c.conn != nil {
		_ = c.conn.Close()
		c.dropLocked()
	}
}

// Run connects, and reconnects, until ctx ends. It must be called once.
func (c *Client) Run(ctx context.Context) {
	var dispatch sync.WaitGroup
	defer dispatch.Wait()
	dispatch.Add(1)
	go func() {
		defer dispatch.Done()
		c.dispatch(ctx)
	}()
	pause := c.retry // after the next rejected login
	for ctx.Err() == nil {
		c.mu.Lock()
		set, changed := c.set, c.changed
		c.mu.Unlock()
		var retry <-chan time.Time // never, without an address
		if set.addr != "" {
			next := c.retry
			if errors.Is(c.connect(ctx, set, changed), errRejected) {
				next, pause = pause, min(2*pause, c.retryRejected)
			} else {
				pause = c.retry
			}
			retry = time.After(next)
		}
		select {
		case <-ctx.Done():
		case <-changed:
			pause = c.retry
		case <-retry:
		}
	}
}

// connect serves one connection, which new settings end.
func (c *Client) connect(ctx context.Context, set settings, changed <-chan struct{}) error {
	own, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-changed:
			cancel()
		case <-own.Done():
		}
	}()
	err := c.serve(own, set)
	if err != nil && own.Err() == nil {
		c.log.Warn("AMI", zap.Error(err))
	}
	return err
}

// serve is one connection: log in, then read until it fails.
func (c *Client) serve(ctx context.Context, set settings) error {
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", set.addr)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	r := bufio.NewReader(conn)
	if err := c.login(conn, r, set); err != nil {
		return err
	}
	c.mu.Lock()
	if c.set != set {
		c.mu.Unlock()
		return nil
	}
	c.conn = conn
	close(c.ready)
	c.mu.Unlock()
	defer c.disconnected()
	c.log.Info("AMI connected")

	for {
		msg, err := readMessage(r)
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		c.deliver(msg)
	}
}

func (c *Client) login(conn net.Conn, r *bufio.Reader, set settings) error {
	if unsafe(set.user) || unsafe(set.secret) {
		return errors.New("AMI credentials must not contain line breaks")
	}
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	if _, err := r.ReadString('\n'); err != nil { // banner
		return fmt.Errorf("read banner: %w", err)
	}
	events := "off"
	c.mu.Lock()
	if c.handler != nil {
		events = "security"
	}
	c.mu.Unlock()
	if _, err := io.WriteString(conn, "Action: Login\r\nActionID: login\r\nUsername: "+set.user+
		"\r\nSecret: "+set.secret+"\r\nEvents: "+events+"\r\n\r\n"); err != nil {
		return fmt.Errorf("send login: %w", err)
	}
	for {
		msg, err := readMessage(r)
		if err != nil {
			return fmt.Errorf("read login answer: %w", err)
		}
		if msg["Event"] != "" {
			continue // an event may arrive first, and have its own "Response"
		}
		switch msg["Response"] {
		case "":
			continue
		case "Success":
			return conn.SetDeadline(time.Time{})
		default:
			return errRejected
		}
	}
}

// deliver hands an answer to whoever sent the action, and events to the
// handler. It never waits.
func (c *Client) deliver(msg message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := msg["ActionID"]
	p := c.pending[id]
	// Event first: a security event's "Response" header is a digest.
	if msg["Event"] == "" {
		if msg["Response"] == "" || p == nil {
			return
		}
		if msg["Response"] == "Success" && strings.EqualFold(msg["EventList"], "start") {
			p.listing = true
			return
		}
		delete(c.pending, id)
		p.answer <- []message{msg} // buffered
		return
	}
	if p != nil && p.listing {
		switch {
		case strings.EqualFold(msg["EventList"], "complete"):
			delete(c.pending, id)
			p.answer <- p.list
		case len(p.list) < maxList:
			p.list = append(p.list, msg)
		}
		return
	}
	if c.handler == nil {
		return
	}
	for _, secret := range digests {
		delete(msg, secret)
	}
	select {
	case c.events <- msg:
	default: // the handler is behind, as in a flood of bad logins: drop it
	}
}

func (c *Client) disconnected() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropLocked()
}

// dropLocked forgets the connection. Those waiting for one keep the ready
// channel they wait on, so it is replaced only once it has been closed.
func (c *Client) dropLocked() {
	if c.conn != nil {
		c.conn = nil
		c.ready = make(chan struct{})
	}
	for id, p := range c.pending {
		delete(c.pending, id)
		close(p.answer)
	}
}

// Connected reports whether there is a logged-in connection. A nil client, a
// gateway with no AMI, never has one.
func (c *Client) Connected() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

// Redirect sends a channel, wherever it is, to priority 1 of context,exten.
func (c *Client) Redirect(ctx context.Context, channel, dialplanContext, exten string) error {
	for _, v := range []string{channel, dialplanContext, exten} {
		if v == "" || unsafe(v) {
			return errors.New("AMI Redirect: empty value or line break")
		}
	}
	// Without waiting for a connection: the queues call this and must not stall.
	answers, err := c.send(ctx, false, "Redirect", "Channel", channel, "Context", dialplanContext, "Exten", exten, "Priority", "1")
	if err != nil {
		return fmt.Errorf("AMI Redirect: %w", err)
	}
	if answer := answers[0]; answer["Response"] != "Success" {
		return fmt.Errorf("AMI Redirect refused: %s", answer["Message"])
	}
	return nil
}

// send sends one action, waiting for a connection if asked to, and returns its
// answer: one block, or the entries of a list. The caller has checked the fields
// for line breaks.
func (c *Client) send(ctx context.Context, wait bool, name string, fields ...string) ([]message, error) {
	conn, id, answers, err := c.register(ctx, wait)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("Action: " + name + "\r\nActionID: " + id + "\r\n")
	for i := 0; i+1 < len(fields); i += 2 {
		b.WriteString(fields[i] + ": " + fields[i+1] + "\r\n")
	}
	b.WriteString("\r\n")

	c.write.Lock()
	deadline, _ := ctx.Deadline() // zero: none
	_ = conn.SetWriteDeadline(deadline)
	_, err = io.WriteString(conn, b.String())
	c.write.Unlock()
	if err != nil {
		_ = conn.Close() // the read loop reconnects
		return nil, errDisconnected
	}
	select {
	case msgs, ok := <-answers:
		if !ok {
			return nil, errDisconnected
		}
		return msgs, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		// No answer in time: the connection may be dead without knowing it.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			_ = conn.Close()
		}
		return nil, ctx.Err()
	}
}

func (c *Client) register(ctx context.Context, wait bool) (net.Conn, string, chan []message, error) {
	for {
		c.mu.Lock()
		if conn := c.conn; conn != nil {
			c.seq++
			id := "echopbx-" + strconv.FormatUint(c.seq, 10)
			answers := make(chan []message, 1)
			c.pending[id] = &pending{answer: answers}
			c.mu.Unlock()
			return conn, id, answers, nil
		}
		ready, none := c.ready, c.set.addr == ""
		c.mu.Unlock()
		if none {
			return nil, "", nil, errNotConfigured
		}
		if !wait {
			return nil, "", nil, errNotConnected
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return nil, "", nil, fmt.Errorf("not connected: %w", ctx.Err())
		}
	}
}

func readMessage(r *bufio.Reader) (message, error) {
	msg := message{}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return msg, nil
		}
		k, v, _ := strings.Cut(line, ": ")
		msg[k] = v
	}
}

func unsafe(s string) bool { return strings.ContainsAny(s, "\r\n\x00") }
