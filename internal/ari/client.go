package ari

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/events"
	"github.com/EchoPBX/echopbx-sdk"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
)

type Client struct {
	mu         sync.RWMutex
	cfg        *config.Config
	log        *zap.Logger
	bus        *events.Bus
	conn       *websocket.Conn
	fake       bool
	state      string
	lastError  string
	lastEvent  time.Time
	eventCount uint64
}

type Status struct {
	State      string     `json:"state"`
	LastError  string     `json:"last_error,omitempty"`
	LastEvent  *time.Time `json:"last_event,omitempty"`
	EventCount uint64     `json:"event_count"`
}

func NewClient(cfg *config.Config, log *zap.Logger, bus *events.Bus) (*Client, error) {
	state := "not_configured"
	if cfg.ARI.Fake {
		state = "connected"
	} else if cfg.ARI.URL != "" {
		state = "disconnected"
	}
	return &Client{cfg: cfg, log: log, bus: bus, fake: cfg.ARI.Fake, state: state}, nil
}

func (c *Client) Run(ctx context.Context) {
	if c.fakeEnabled() {
		c.runFake(ctx)
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		cfg := c.currentConfig()
		if cfg.ARI.URL == "" {
			c.setState("not_configured", "")
			if !wait(ctx, 3*time.Second) {
				return
			}
			continue
		}
		u, err := websocketURL(cfg.ARI.URL, cfg.ARI.App)
		if err != nil {
			c.setState("error", "invalid ARI URL")
			c.log.Error("invalid ARI URL", zap.Error(err))
			if !wait(ctx, 3*time.Second) {
				return
			}
			continue
		}
		d := websocket.Dialer{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
		auth := base64.StdEncoding.EncodeToString([]byte(cfg.ARI.Username + ":" + cfg.ARI.Password))
		header := http.Header{"User-Agent": {"echopbx-gateway"}, "Authorization": {"Basic " + auth}}
		conn, response, err := d.DialContext(ctx, u.String(), header)
		if err != nil {
			c.setState("disconnected", "Unable to connect to Asterisk ARI")
			fields := []zap.Field{zap.Error(err)}
			// Asterisk often rejects a WebSocket upgrade without logging it at
			// the interactive CLI's current verbosity. The HTTP status narrows
			// down auth, endpoint, and upgrade failures without exposing secrets.
			if response != nil {
				fields = append(fields, zap.Int("http_status", response.StatusCode))
			}
			c.log.Warn("ari dial failed", fields...)
			if !wait(ctx, 2*time.Second) {
				return
			}
			continue
		}
		c.mu.Lock()
		c.conn = conn
		c.state = "connected"
		c.lastError = ""
		c.mu.Unlock()
		c.log.Info("ARI connected")
		for {
			var msg map[string]any
			if err := conn.ReadJSON(&msg); err != nil {
				if ctx.Err() == nil {
					c.setState("disconnected", "ARI event connection closed")
					c.log.Warn("ARI read", zap.Error(err))
				}
				break
			}
			c.mu.Lock()
			c.lastEvent = time.Now().UTC()
			c.eventCount++
			c.mu.Unlock()
			c.bus.Publish(sdk.Event{Type: "ari.event", Data: msg})
		}
		_ = conn.Close()
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.mu.Unlock()
		if !wait(ctx, time.Second) {
			return
		}
	}
}

func (c *Client) runFake(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	for {
		select {
		case <-ctx.Done():
			return
		case t := <-t.C:
			c.mu.Lock()
			c.state = "connected"
			c.lastEvent = t.UTC()
			c.eventCount++
			c.mu.Unlock()
			c.bus.Publish(sdk.Event{Type: "ari.event", Data: map[string]any{"type": "StasisStart", "ts": t.Unix()}})
		}
	}
}

func (c *Client) Reload(cfg *config.Config) {
	c.mu.Lock()
	c.cfg = cfg
	c.fake = cfg.ARI.Fake
	c.mu.Unlock()
}

// ReloadDialplan asks Asterisk to reload pbx_config.so so that the contexts in
// the realtime-backed dialplan file are re-read. Fake mode succeeds without a
// request. Errors never include the ARI URL's credentials or the password.
func (c *Client) ReloadDialplan(ctx context.Context) error {
	if c.fakeEnabled() {
		return nil
	}
	cfg := c.currentConfig()
	if cfg.ARI.URL == "" {
		return errors.New("ARI is not configured")
	}
	base, err := url.Parse(cfg.ARI.URL)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return errors.New("ARI URL must be an http(s) URL")
	}
	target := url.URL{Scheme: base.Scheme, Host: base.Host, Path: "/ari/asterisk/modules/pbx_config.so"}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), nil)
	if err != nil {
		return errors.New("ARI dialplan reload request could not be built")
	}
	req.SetBasicAuth(cfg.ARI.Username, cfg.ARI.Password)
	req.Header.Set("User-Agent", "echopbx-gateway")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return fmt.Errorf("ARI dialplan reload failed: %w", urlErr.Err)
		}
		return errors.New("ARI dialplan reload failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ARI dialplan reload failed: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var lastEvent *time.Time
	if !c.lastEvent.IsZero() {
		value := c.lastEvent
		lastEvent = &value
	}
	return Status{State: c.state, LastError: c.lastError, LastEvent: lastEvent, EventCount: c.eventCount}
}

func (c *Client) setState(state, message string) {
	c.mu.Lock()
	c.state = state
	c.lastError = message
	c.mu.Unlock()
}

func (c *Client) currentConfig() *config.Config { c.mu.RLock(); defer c.mu.RUnlock(); return c.cfg }

func websocketURL(base, app string) (*url.URL, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, errors.New("ARI URL must use http(s) or ws(s)")
	}
	u.Path = "/ari/events"
	q := u.Query()
	q.Set("app", app)
	u.RawQuery = q.Encode()
	return u, nil
}

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (c *Client) Close() {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (c *Client) fakeEnabled() bool { c.mu.RLock(); defer c.mu.RUnlock(); return c.fake }
