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
	dialTimeout = 5 * time.Second // also bounds the login
	retryAfter  = time.Second
)

var errDisconnected = errors.New("AMI connection lost")

// message is one block of "Key: value" lines.
type message map[string]string

// Client keeps one logged-in AMI connection. Errors never carry the secret.
type Client struct {
	addr, user, secret string
	log                *zap.Logger

	write sync.Mutex // one action on the wire at a time

	mu      sync.Mutex
	conn    net.Conn                // nil until logged in
	ready   chan struct{}           // closed while conn is set
	pending map[string]chan message // by ActionID; closed if the connection drops
	seq     uint64
}

func New(addr, user, secret string, log *zap.Logger) *Client {
	return &Client{addr: addr, user: user, secret: secret, log: log,
		ready: make(chan struct{}), pending: map[string]chan message{}}
}

// Run connects, and reconnects, until ctx ends. It must be called once.
func (c *Client) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := c.serve(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("AMI", zap.Error(err))
		}
		select {
		case <-ctx.Done():
		case <-time.After(retryAfter):
		}
	}
}

// serve is one connection: log in, then read until it fails.
func (c *Client) serve(ctx context.Context) error {
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	r := bufio.NewReader(conn)
	if err := c.login(conn, r); err != nil {
		return err
	}
	c.mu.Lock()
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

func (c *Client) login(conn net.Conn, r *bufio.Reader) error {
	if unsafe(c.user) || unsafe(c.secret) {
		return errors.New("AMI credentials must not contain line breaks")
	}
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	if _, err := r.ReadString('\n'); err != nil { // banner
		return fmt.Errorf("read banner: %w", err)
	}
	if _, err := io.WriteString(conn, "Action: Login\r\nActionID: login\r\nUsername: "+c.user+
		"\r\nSecret: "+c.secret+"\r\nEvents: off\r\n\r\n"); err != nil {
		return fmt.Errorf("send login: %w", err)
	}
	for {
		msg, err := readMessage(r)
		if err != nil {
			return fmt.Errorf("read login answer: %w", err)
		}
		switch msg["Response"] {
		case "":
			continue
		case "Success":
			return conn.SetDeadline(time.Time{})
		default:
			return errors.New("AMI login rejected")
		}
	}
}

// deliver hands an answer to whoever sent the action. Anything else is dropped.
func (c *Client) deliver(msg message) {
	if msg["Response"] == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.pending[msg["ActionID"]]; ok {
		delete(c.pending, msg["ActionID"])
		ch <- msg // buffered
	}
}

func (c *Client) disconnected() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn = nil
	c.ready = make(chan struct{})
	for id, ch := range c.pending {
		delete(c.pending, id)
		close(ch)
	}
}

// Redirect sends a channel, wherever it is, to priority 1 of context,exten.
func (c *Client) Redirect(ctx context.Context, channel, dialplanContext, exten string) error {
	for _, v := range []string{channel, dialplanContext, exten} {
		if v == "" || unsafe(v) {
			return errors.New("AMI Redirect: empty value or line break")
		}
	}
	answer, err := c.action(ctx, "Redirect", "Channel", channel, "Context", dialplanContext, "Exten", exten, "Priority", "1")
	if err != nil {
		return fmt.Errorf("AMI Redirect: %w", err)
	}
	if answer["Response"] != "Success" {
		return fmt.Errorf("AMI Redirect refused: %s", answer["Message"])
	}
	return nil
}

// action sends one action, waiting for a connection if there is none, and
// returns its answer. The caller has checked the fields for line breaks.
func (c *Client) action(ctx context.Context, name string, fields ...string) (message, error) {
	conn, id, answers, err := c.register(ctx)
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
	case msg, ok := <-answers:
		if !ok {
			return nil, errDisconnected
		}
		return msg, nil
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

func (c *Client) register(ctx context.Context) (net.Conn, string, chan message, error) {
	for {
		c.mu.Lock()
		if conn := c.conn; conn != nil {
			c.seq++
			id := "echopbx-" + strconv.FormatUint(c.seq, 10)
			answers := make(chan message, 1)
			c.pending[id] = answers
			c.mu.Unlock()
			return conn, id, answers, nil
		}
		ready := c.ready
		c.mu.Unlock()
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
