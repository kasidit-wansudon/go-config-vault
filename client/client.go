package client

import (
    "encoding/json"
    "fmt"
    "net/http"
    "time"
)

// Client retrieves config values from a vault server.
type Client struct {
    baseURL   string
    namespace string
    token     string
    cache     map[string]cacheEntry
    httpClient *http.Client
}

type cacheEntry struct {
    value     string
    expiresAt time.Time
}

// NewClient creates a vault client.
func NewClient(baseURL string, opts ...Option) *Client {
    c := &Client{
        baseURL:    baseURL,
        cache:      make(map[string]cacheEntry),
        httpClient: &http.Client{Timeout: 5 * time.Second},
    }
    for _, o := range opts {
        o(c)
    }
    return c
}

// Option configures the client.
type Option func(*Client)

func WithNamespace(ns string) Option  { return func(c *Client) { c.namespace = ns } }
func WithAuthToken(t string) Option   { return func(c *Client) { c.token = t } }

// Get retrieves a config value.
func (c *Client) Get(key string) string {
    url := fmt.Sprintf("%s/v1/config/%s/%s", c.baseURL, c.namespace, key)
    req, _ := http.NewRequest("GET", url, nil)
    req.Header.Set("Authorization", "Bearer "+c.token)
    resp, err := c.httpClient.Do(req)
    if err != nil || resp.StatusCode != 200 {
        return ""
    }
    defer resp.Body.Close()
    var result struct{ Value string `json:"value"` }
    json.NewDecoder(resp.Body).Decode(&result)
    return result.Value
}
