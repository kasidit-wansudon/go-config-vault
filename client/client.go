// Package client reads configuration from a vault server. It keeps a copy of
// one namespace in memory, so reading a value is cheap and goes on working
// while the server is away.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("no such key")
	// ErrMasked means that the key exists, but is a secret this token may not read.
	ErrMasked = errors.New("secret, and the token has no right to read it")
)

const requestTimeout = 5 * time.Second

// Client is safe for concurrent use.
type Client struct {
	baseURL   string
	namespace string
	token     string
	ttl       time.Duration
	http      *http.Client
	onError   func(error)
	watchNow  bool

	loading chan struct{} // held by the one goroutine that refreshes the copy

	mu         sync.Mutex
	entries    map[string]entry // nil until the first answer
	etag       string
	freshUntil time.Time
	live       bool // the watcher is connected, so the copy is current
	failure    error
	failedAt   time.Time
	watches    []*watch

	ctx      context.Context
	stop     context.CancelFunc
	start    sync.Once
	done     sync.WaitGroup
	dispatch chan struct{}
}

type entry struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Masked bool   `json:"masked"`
}

type Option func(*Client)

// WithNamespace selects the namespace, such as "app/production".
func WithNamespace(ns string) Option { return func(c *Client) { c.namespace = ns } }

func WithAuthToken(t string) Option { return func(c *Client) { c.token = t } }

// WithCacheTTL sets how long the copy is used before the server is asked again
// (default 30s). It does not matter while watching works.
func WithCacheTTL(d time.Duration) Option { return func(c *Client) { c.ttl = d } }

// WithWatch keeps the copy current from the start instead of from the first
// call of Watch.
func WithWatch() Option { return func(c *Client) { c.watchNow = true } }

// WithErrorHandler is told about failed requests, also those that were covered
// up by the copy in memory. It may be called from several goroutines.
func WithErrorHandler(f func(error)) Option { return func(c *Client) { c.onError = f } }

// WithHTTPClient replaces the HTTP client, for example to trust a private CA.
// It must not have a Timeout shorter than 40 seconds if values are watched.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

func NewClient(baseURL string, opts ...Option) *Client {
	c := &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		ttl:      30 * time.Second,
		http:     &http.Client{},
		onError:  func(error) {},
		loading:  make(chan struct{}, 1),
		dispatch: make(chan struct{}, 1),
	}
	for _, o := range opts {
		o(c)
	}
	c.ctx, c.stop = context.WithCancel(context.Background())
	if c.watchNow {
		c.startWatching()
	}
	return c
}

// Close ends watching and waits for a running callback. Do not call it from one.
func (c *Client) Close() {
	c.stop()
	c.done.Wait()
}

// Get returns a value, or "" if there is none. Use Lookup to know why.
func (c *Client) Get(key string) string {
	v, _ := c.Lookup(context.Background(), key)
	return v
}

// Lookup returns a value. If the server cannot be reached it returns the last
// value it knows; an error means that there is none.
func (c *Client) Lookup(ctx context.Context, key string) (string, error) {
	if err := c.refresh(ctx); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	switch {
	case !ok:
		return "", fmt.Errorf("%s/%s: %w", c.namespace, key, ErrNotFound)
	case e.Masked:
		return "", fmt.Errorf("%s/%s: %w", c.namespace, key, ErrMasked)
	}
	return e.Value, nil
}

func (c *Client) fresh() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries != nil && (c.live || time.Now().Before(c.freshUntil))
}

// refresh makes sure there is a copy, and a new one if it is too old. Many
// callers at once cause one request.
func (c *Client) refresh(ctx context.Context) error {
	if c.fresh() {
		return nil
	}
	asked := time.Now()
	select {
	case c.loading <- struct{}{}:
		defer func() { <-c.loading }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if c.fresh() {
		return nil
	}
	c.mu.Lock()
	failure, failedAt := c.failure, c.failedAt
	c.mu.Unlock()
	if failure != nil && failedAt.After(asked) {
		return failure // the one we waited for has just tried in vain, for us too
	}
	err := c.load(ctx, 0)
	if err == nil {
		return nil
	}
	c.onError(err)
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() == nil { // otherwise only this caller has given up
		c.failure, c.failedAt = err, time.Now()
	}
	if c.entries == nil {
		return err
	}
	// Do not make every reader wait for a server that is down.
	c.freshUntil = time.Now().Add(min(c.ttl, requestTimeout))
	return nil
}

// load fetches the namespace. With wait, the server holds the answer back until
// there is something new.
func (c *Client) load(ctx context.Context, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait+requestTimeout)
	defer cancel()
	app, env, ok := strings.Cut(c.namespace, "/")
	if !ok {
		return fmt.Errorf("config vault: namespace %q is not <app>/<environment>", c.namespace)
	}
	u := c.baseURL + "/v1/config/" + url.PathEscape(app) + "/" + url.PathEscape(env)
	if wait > 0 {
		u += "?wait=" + wait.String()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("config vault: %w", err)
	}
	c.mu.Lock()
	known := c.etag
	c.mu.Unlock()
	req.Header.Set("Authorization", "Bearer "+c.token)
	if known != "" {
		req.Header.Set("If-None-Match", known)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("config vault: %w", err)
	}
	defer resp.Body.Close()

	var body struct{ Entries []entry }
	switch resp.StatusCode {
	case http.StatusNotModified:
	case http.StatusOK:
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return fmt.Errorf("config vault: read answer: %w", err)
		}
	default:
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("config vault: %s: %s", resp.Status, strings.TrimSpace(string(text)))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.etag != known {
		return nil // somebody else was faster, and this answer may be the older one
	}
	c.freshUntil = time.Now().Add(c.ttl)
	if resp.StatusCode == http.StatusOK {
		c.etag = resp.Header.Get("ETag")
		c.entries = make(map[string]entry, len(body.Entries))
		for _, e := range body.Entries {
			c.entries[e.Key] = e
		}
		c.notify()
	}
	return nil
}
