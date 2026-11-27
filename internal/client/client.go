// Package client is the `hangman` CLI that agents run in vm-dev: it builds
// a request from argv, files and stdin, submits it to the broker in vm-ops,
// and waits for the operator's decision and the result.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/jvinet/hangman/internal/manifest"
	"github.com/jvinet/hangman/internal/protocol"
)

// Exit codes for outcomes other than a completed command.
const (
	ExitUsage       = 64 // refused before review, or a usage error
	ExitUnreachable = 69
	ExitFailed      = 70
	ExitPending     = 75 // still pending, expired or canceled
	ExitDenied      = 77
)

// Client talks to the broker.
type Client struct {
	http *http.Client
	base string
	// notify is client.toml's notify command, run when a request starts and
	// stops waiting for the operator (see notifier).
	notify []string
}

// errUnreachable wraps every failure to reach the broker.
var errUnreachable = errors.New("unreachable")

// HTTPError is a response the broker sent with an error status.
type HTTPError struct {
	Message string
	Status  int
}

func (e *HTTPError) Error() string { return e.Message }

// New makes a client for the broker at baseURL.
func New(baseURL string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("broker URL %q must look like http://HOST:PORT", baseURL)
	}
	// No proxy: the broker is a tailnet address, reached directly.
	tr := &http.Transport{Proxy: nil, MaxIdleConns: 2, IdleConnTimeout: 90 * time.Second}
	return &Client{http: &http.Client{Transport: tr}, base: strings.TrimRight(baseURL, "/")}, nil
}

// ConfigPath is the client's config file: client.toml in
// $XDG_CONFIG_HOME/hangman, or in ~/.config/hangman.
func ConfigPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "hangman", "client.toml"), nil
}

// clientConfig is what the client itself reads from client.toml. The
// [route] section is hangman route's.
type clientConfig struct {
	URL    string   `toml:"url"`
	Notify []string `toml:"notify"`
}

// FromEnv finds the broker's URL in HANGMAN_URL, or in the `url` setting of
// ~/.config/hangman/client.toml, and the notify command in that file's
// `notify` setting.
func FromEnv() (*Client, error) {
	var cfg clientConfig
	path, pathErr := ConfigPath()
	readErr := pathErr
	if pathErr == nil {
		_, readErr = toml.DecodeFile(path, &cfg)
	}
	u := os.Getenv("HANGMAN_URL")
	switch {
	case u != "":
	case pathErr != nil:
		return nil, fmt.Errorf("set HANGMAN_URL to the broker's address: %w", pathErr)
	case readErr != nil || cfg.URL == "":
		return nil, fmt.Errorf("set HANGMAN_URL, or url in %s, to the broker's address", path)
	default:
		u = cfg.URL
	}
	c, err := New(u)
	if err != nil {
		return nil, err
	}
	if readErr == nil {
		c.notify = cfg.Notify
	}
	return c, nil
}

// Submit posts a request body.
func (c *Client) Submit(ctx context.Context, body []byte) (protocol.Response, error) {
	var resp protocol.Response
	err := c.do(ctx, http.MethodPost, "/v1/requests", body, 30*time.Second, &resp)
	return resp, err
}

// Get fetches a request, long-polling for up to wait.
func (c *Client) Get(ctx context.Context, id string, wait time.Duration) (protocol.Response, error) {
	var resp protocol.Response
	secs := int((wait + time.Second - 1) / time.Second)
	path := fmt.Sprintf("/v1/requests/%s?wait=%d", url.PathEscape(id), secs)
	err := c.do(ctx, http.MethodGet, path, nil, wait+30*time.Second, &resp)
	return resp, err
}

// Cancel withdraws a pending request.
func (c *Client) Cancel(ctx context.Context, id string) (protocol.Response, error) {
	var resp protocol.Response
	err := c.do(ctx, http.MethodDelete, "/v1/requests/"+url.PathEscape(id), nil, 30*time.Second, &resp)
	return resp, err
}

// Tools fetches the tool manifest, and its raw JSON.
func (c *Client) Tools(ctx context.Context) (manifest.Manifest, []byte, error) {
	var raw json.RawMessage
	if err := c.do(ctx, http.MethodGet, "/v1/tools", nil, 30*time.Second, &raw); err != nil {
		return manifest.Manifest{}, nil, err
	}
	var m manifest.Manifest
	err := json.Unmarshal(raw, &m)
	return m, raw, err
}

// do sends one request. A 4xx or 5xx body that is a request response (a
// refusal, or a 409 on cancel) is decoded into out and also returned as an
// HTTPError.
func (c *Client) do(ctx context.Context, method, path string, body []byte, timeout time.Duration, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errUnreachable, err)
	}
	defer func() { _ = res.Body.Close() }() //nolint:errcheck // a read-only body
	data, err := io.ReadAll(io.LimitReader(res.Body, 256<<20))
	if err != nil {
		return fmt.Errorf("%w: reading the response: %w", errUnreachable, err)
	}
	if res.StatusCode < 300 {
		return json.Unmarshal(data, out)
	}
	var eb protocol.ErrorBody
	if json.Unmarshal(data, &eb) == nil && eb.Error != "" {
		return &HTTPError{Status: res.StatusCode, Message: eb.Error}
	}
	if json.Unmarshal(data, out) == nil {
		return &HTTPError{Status: res.StatusCode, Message: http.StatusText(res.StatusCode)}
	}
	return &HTTPError{Status: res.StatusCode, Message: strings.TrimSpace(string(data))}
}
