package ari

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ErrNotFound is wrapped by the error of a request whose target does not exist.
var ErrNotFound = errors.New("not found")

// errConflict is wrapped when the target is in the wrong state, or already there.
var errConflict = errors.New("conflict")

var errNotConfigured = errors.New("ARI is not configured")

type Channel struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Caller struct {
		Number string `json:"number"`
	} `json:"caller"`
	Dialplan struct {
		Context string `json:"context"`
		AppName string `json:"app_name"`
	} `json:"dialplan"`
}

type Bridge struct {
	ID       string   `json:"id"`
	Channels []string `json:"channels"`
}

// request does one ARI REST call. path is already escaped and starts after
// /ari; out may be nil. Errors name the operation, never the URL or password.
func (c *Client) request(ctx context.Context, what, method, path string, query url.Values, out any) error {
	cfg := c.currentConfig()
	if cfg.ARI.URL == "" {
		return errNotConfigured
	}
	base, err := url.Parse(cfg.ARI.URL)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return errors.New("ARI URL must be an http(s) URL")
	}
	target := base.Scheme + "://" + base.Host + "/ari" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return fmt.Errorf("ARI %s request could not be built", what)
	}
	req.SetBasicAuth(cfg.ARI.Username, cfg.ARI.Password)
	req.Header.Set("User-Agent", "echopbx-gateway")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return fmt.Errorf("ARI %s failed: %w", what, urlErr.Err)
		}
		return fmt.Errorf("ARI %s failed", what)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("ARI %s failed: %w", what, ErrNotFound)
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("ARI %s failed: %w", what, errConflict)
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("ARI %s failed: HTTP %d", what, resp.StatusCode)
	case out == nil:
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return fmt.Errorf("ARI %s: unreadable answer: %w", what, err)
	}
	return nil
}

// call is request for the operations on calls, which fake mode does not have.
func (c *Client) call(ctx context.Context, what, method, path string, query url.Values, out any) error {
	if c.fakeEnabled() {
		return errors.New("ARI is in fake mode")
	}
	return c.request(ctx, what, method, path, query, out)
}

func channelPath(id string) string { return "/channels/" + url.PathEscape(id) }

// App is the name of the Stasis application.
func (c *Client) App() string { return c.currentConfig().ARI.App }

func (c *Client) Channels(ctx context.Context) ([]Channel, error) {
	var out []Channel
	err := c.call(ctx, "list channels", http.MethodGet, "/channels", nil, &out)
	return out, err
}

// Originate calls endpoint ("PJSIP/x") into the application, as a channel with
// the given ID. It returns once the channel exists.
func (c *Client) Originate(ctx context.Context, channelID, endpoint, appArgs, callerID string, seconds int) (string, error) {
	query := url.Values{"channelId": {channelID}, "endpoint": {endpoint}, "app": {c.App()}, "appArgs": {appArgs}}
	if callerID != "" {
		query.Set("callerId", callerID)
	}
	if seconds > 0 {
		query.Set("timeout", strconv.Itoa(seconds))
	}
	var out Channel
	err := c.call(ctx, "originate", http.MethodPost, "/channels", query, &out)
	return out.ID, err
}

func (c *Client) Hangup(ctx context.Context, channel string) error {
	return c.call(ctx, "hang up", http.MethodDelete, channelPath(channel), nil, nil)
}

func (c *Client) StartMOH(ctx context.Context, channel, class string) error {
	query := url.Values{}
	if class != "" {
		query.Set("mohClass", class)
	}
	return c.call(ctx, "start music", http.MethodPost, channelPath(channel)+"/moh", query, nil)
}

func (c *Client) StopMOH(ctx context.Context, channel string) error {
	return c.call(ctx, "stop music", http.MethodDelete, channelPath(channel)+"/moh", nil, nil)
}

func (c *Client) SetVariable(ctx context.Context, channel, name, value string) error {
	return c.call(ctx, "set variable", http.MethodPost, channelPath(channel)+"/variable",
		url.Values{"variable": {name}, "value": {value}}, nil)
}

// Continue leaves the application for the dialplan. An empty context resumes at
// the priority after Stasis().
func (c *Client) Continue(ctx context.Context, channel, dialplanContext, exten string) error {
	query := url.Values{}
	if dialplanContext != "" {
		query = url.Values{"context": {dialplanContext}, "extension": {exten}, "priority": {"1"}}
	}
	return c.call(ctx, "continue", http.MethodPost, channelPath(channel)+"/continue", query, nil)
}

// Subscribe adds an event source ("channel:<id>", "deviceState:PJSIP/x") to the
// application.
func (c *Client) Subscribe(ctx context.Context, source string) error {
	return c.call(ctx, "subscribe", http.MethodPost, "/applications/"+url.PathEscape(c.App())+"/subscription",
		url.Values{"eventSource": {source}}, nil)
}

// DeviceState returns the state of a device such as "PJSIP/x".
func (c *Client) DeviceState(ctx context.Context, device string) (string, error) {
	var out struct {
		State string `json:"state"`
	}
	err := c.call(ctx, "read device state", http.MethodGet, "/deviceStates/"+url.PathEscape(device), nil, &out)
	return out.State, err
}

// Bridge puts channels into the mixing bridge with this ID, creating it if need
// be. A bridge it created and could not fill is removed again.
func (c *Client) Bridge(ctx context.Context, bridgeID string, channels ...string) error {
	path := "/bridges/" + url.PathEscape(bridgeID)
	err := c.call(ctx, "create bridge", http.MethodPost, path, url.Values{"type": {"mixing"}}, nil)
	existed := errors.Is(err, errConflict)
	if err != nil && !existed {
		return err
	}
	err = c.call(ctx, "add to bridge", http.MethodPost, path+"/addChannel",
		url.Values{"channel": {strings.Join(channels, ",")}}, nil)
	if err != nil && !existed {
		_ = c.DestroyBridge(ctx, bridgeID)
	}
	return err
}

func (c *Client) Bridges(ctx context.Context) ([]Bridge, error) {
	var out []Bridge
	err := c.call(ctx, "list bridges", http.MethodGet, "/bridges", nil, &out)
	return out, err
}

func (c *Client) DestroyBridge(ctx context.Context, bridgeID string) error {
	return c.call(ctx, "destroy bridge", http.MethodDelete, "/bridges/"+url.PathEscape(bridgeID), nil, nil)
}

// Play starts a sound on a channel as the playback with the given ID.
func (c *Client) Play(ctx context.Context, channel, playbackID, media string) error {
	return c.call(ctx, "play", http.MethodPost, channelPath(channel)+"/play/"+url.PathEscape(playbackID),
		url.Values{"media": {media}}, nil)
}

// Playback fails with ErrNotFound once the playback is over.
func (c *Client) Playback(ctx context.Context, playbackID string) error {
	return c.call(ctx, "read playback", http.MethodGet, "/playbacks/"+url.PathEscape(playbackID), nil, nil)
}
