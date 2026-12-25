package client

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kasidit-wansudon/go-config-vault/backend"
	"github.com/kasidit-wansudon/go-config-vault/server"
)

const ns = "app/production"

// vault is a real server, reached without a network so that everything can run
// on the fake clock of synctest.
type vault struct {
	t        *testing.T
	api      *server.Server
	store    *backend.YAML
	requests atomic.Int32
	down     atomic.Bool

	mu     sync.Mutex
	errors []error
}

func newVault(t *testing.T) *vault {
	store, err := backend.NewYAML(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	api, err := server.New(server.Options{
		Backend: store,
		Tokens:  []server.Token{{Name: "app", Value: "secret-token", ReadSecrets: true, Write: true}, {Name: "ro", Value: "ro"}},
		Logger:  slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &vault{t: t, api: api, store: store}
}

func (v *vault) RoundTrip(r *http.Request) (*http.Response, error) {
	v.requests.Add(1)
	if v.down.Load() {
		return nil, errors.New("connection refused")
	}
	w := httptest.NewRecorder()
	v.api.ServeHTTP(w, r)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return w.Result(), nil
}

func (v *vault) client(opts ...Option) *Client {
	return NewClient("http://vault", append([]Option{
		WithNamespace(ns), WithAuthToken("secret-token"), WithHTTPClient(&http.Client{Transport: v}),
		WithErrorHandler(func(err error) {
			v.mu.Lock()
			defer v.mu.Unlock()
			v.errors = append(v.errors, err)
		}),
	}, opts...)...)
}

// put changes a value through the API, edit behind its back.
func (v *vault) put(key, value string) {
	r := httptest.NewRequest("PUT", "/v1/config/"+ns+"/"+key, strings.NewReader(`{"value": "`+value+`"}`))
	r.Header.Set("Authorization", "Bearer secret-token")
	w := httptest.NewRecorder()
	if v.api.ServeHTTP(w, r); w.Code != 200 {
		v.t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
}

func (v *vault) edit(key, value string) {
	if err := v.store.Set(v.t.Context(), backend.Entry{Namespace: ns, Key: key, Value: value}); err != nil {
		v.t.Fatal(err)
	}
}

func expect(t *testing.T, c *Client, key, want string) {
	t.Helper()
	if got := c.Get(key); got != want {
		t.Errorf("Get(%q) = %q, want %q", key, got, want)
	}
}

func TestCopyIsUsedUntilItExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		c := v.client(WithCacheTTL(10 * time.Second))
		defer c.Close()

		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() { expect(t, c, "db", "one") })
		}
		wg.Wait()
		if n := v.requests.Load(); n != 1 {
			t.Errorf("50 readers caused %d requests, want 1", n)
		}
		v.edit("db", "two")
		time.Sleep(10*time.Second - 1)
		expect(t, c, "db", "one")
		time.Sleep(time.Nanosecond)
		expect(t, c, "db", "two")
	})
}

func TestLookupSaysWhy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.store.Set(t.Context(), backend.Entry{Namespace: ns, Key: "jwt", Value: "x", Secret: true})
		c := v.client()
		if got, err := c.Lookup(t.Context(), "jwt"); got != "x" || err != nil {
			t.Errorf("jwt = %q, %v", got, err)
		}
		if _, err := c.Lookup(t.Context(), "nothing"); !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v", err)
		}
		if got, err := v.client(WithAuthToken("ro")).Lookup(t.Context(), "jwt"); got != "" || !errors.Is(err, ErrMasked) {
			t.Errorf("masked: %q, %v", got, err)
		}
		if _, err := v.client(WithAuthToken("wrong")).Lookup(t.Context(), "jwt"); err == nil || !strings.Contains(err.Error(), "401") {
			t.Errorf("wrong token: %v", err)
		}
		if _, err := v.client(WithNamespace("production")).Lookup(t.Context(), "jwt"); err == nil {
			t.Error("bad namespace accepted")
		}
	})
}

func TestServerAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		c := v.client(WithCacheTTL(10 * time.Second))
		v.down.Store(true)
		if _, err := c.Lookup(t.Context(), "db"); err == nil {
			t.Error("no error although nothing is known")
		}
		v.down.Store(false)
		expect(t, c, "db", "one") // an earlier failure is not remembered

		v.down.Store(true)
		time.Sleep(time.Minute)
		before := v.requests.Load()
		for range 100 {
			expect(t, c, "db", "one")
		}
		if n := v.requests.Load() - before; n != 1 {
			t.Errorf("%d requests to a server that is down, want 1", n)
		}
		if len(v.errors) != 2 {
			t.Errorf("reported errors: %v", v.errors)
		}
		v.down.Store(false)
		v.edit("db", "two")
		time.Sleep(requestTimeout)
		expect(t, c, "db", "two")
	})
}

type calls struct {
	mu   sync.Mutex
	list []string
}

func (c *calls) add(v string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, v)
}

func (c *calls) check(t *testing.T, want ...string) {
	t.Helper()
	synctest.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Equal(c.list, want) {
		t.Errorf("callback got %q, want %q", c.list, want)
	}
}

func TestWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		v.edit("other", "x")
		c := v.client(WithWatch())
		defer c.Close()
		var got calls
		c.Watch("db", func(s string) {
			if now := c.Get("db"); now != s { // must neither block nor lag behind
				t.Errorf("inside the callback Get is %q, not %q", now, s)
			}
			got.add(s)
		})
		time.Sleep(time.Second)
		got.check(t) // the first value is no change

		start := time.Now()
		v.put("db", "two")
		got.check(t, "two")
		expect(t, c, "db", "two")
		if d := time.Since(start); d != 0 {
			t.Errorf("a change through the API took %v", d)
		}

		v.edit("db", "three")
		time.Sleep(2 * time.Second) // the server's poll interval
		got.check(t, "two", "three")

		v.put("other", "y")
		time.Sleep(time.Second)
		got.check(t, "two", "three")

		if err := v.store.Delete(t.Context(), ns, "db"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		got.check(t, "two", "three")
		expect(t, c, "db", "")
		v.put("db", "four")
		got.check(t, "two", "three", "four")

		var empty calls
		c.Watch("banner", empty.add)
		v.put("banner", "") // from missing to empty is a change too
		empty.check(t, "")
	})
}

func TestWatchIsQuietWhenNothingHappens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		c := v.client(WithWatch(), WithCacheTTL(time.Second))
		defer c.Close()
		time.Sleep(time.Second)
		before := v.requests.Load()
		for range 600 {
			time.Sleep(time.Second)
			c.Get("db")
		}
		if n := v.requests.Load() - before; n > 21 {
			t.Errorf("%d requests in ten minutes, want about 20", n)
		}
	})
}

func TestWatchSurvivesAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		v.down.Store(true)
		c := v.client()
		defer c.Close()
		var got calls
		c.Watch("db", got.add)
		time.Sleep(5 * time.Minute)
		got.check(t)
		if n := v.requests.Load(); n > 25 {
			t.Errorf("%d requests in five minutes of outage", n)
		}
		v.down.Store(false)
		time.Sleep(maxBackoff)
		got.check(t, "one") // unknown when Watch was called, so it is news

		v.down.Store(true)
		time.Sleep(pollWait) // the poll that is under way still gets its answer
		v.edit("db", "two")
		time.Sleep(time.Minute)
		expect(t, c, "db", "one")
		v.down.Store(false)
		time.Sleep(maxBackoff)
		got.check(t, "one", "two")
	})
}

func TestSlowCallbackEndsWithTheCurrentValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "0")
		c := v.client(WithWatch())
		defer c.Close()
		var got calls
		c.Watch("db", func(s string) { time.Sleep(10 * time.Second); got.add(s) })
		for _, s := range []string{"1", "2", "3", "4"} {
			v.put("db", s)
			time.Sleep(time.Second)
		}
		time.Sleep(time.Minute)
		got.check(t, "1", "4")
	})
}

// A proxy that throws away the ETag turns every poll into an immediate answer.
func TestMissingETagDoesNotCauseABusyLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		strip := WithHTTPClient(&http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			resp, err := v.RoundTrip(r)
			if err == nil {
				resp.Header.Del("ETag")
			}
			return resp, err
		})})
		c := v.client(strip, WithWatch())
		defer c.Close()
		time.Sleep(10 * time.Second)
		if n := v.requests.Load(); n > 101 {
			t.Errorf("%d requests in ten seconds", n)
		}
	})
}

// The first poll is still on its way back when a newer answer arrives.
func TestOldAnswerDoesNotReplaceANewerOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		slowPolls := WithHTTPClient(&http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			resp, err := v.RoundTrip(r)
			if r.URL.Query().Has("wait") {
				time.Sleep(2 * time.Second)
			}
			return resp, err
		})})
		c := v.client(slowPolls, WithWatch())
		defer c.Close()
		time.Sleep(time.Second)
		v.put("db", "two")
		expect(t, c, "db", "two")
		time.Sleep(1500 * time.Millisecond)
		expect(t, c, "db", "two")
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCloseStopsEverything(t *testing.T) {
	// synctest fails the test if a goroutine is left when it ends.
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		c := v.client(WithWatch())
		c.Watch("db", func(string) {})
		time.Sleep(time.Second)
		c.Close()
		c.Close()
		if len(v.errors) != 0 {
			t.Errorf("closing is no error: %v", v.errors)
		}
	})
}

func TestOverRealHTTP(t *testing.T) {
	v := newVault(t)
	v.edit("db", "one")
	srv := httptest.NewServer(v.api)
	defer srv.Close()
	defer v.api.Close()
	c := NewClient(srv.URL+"/", WithNamespace(ns), WithAuthToken("secret-token"), WithWatch())
	defer c.Close()
	news := make(chan string, 1)
	c.Watch("db", func(s string) { news <- s })
	req, _ := http.NewRequest("PUT", srv.URL+"/v1/config/"+ns+"/db", strings.NewReader(`{"value":"two"}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	select {
	case s := <-news:
		if s != "two" {
			t.Errorf("got %q", s)
		}
	case <-time.After(5 * time.Second):
		t.Error("no news")
	}
}

// A server that swallows requests: whoever starts a hundred readers should wait
// for one of them, not for all in a row.
func TestWaitingReadersShareAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := 0
		c := NewClient("http://vault", WithNamespace(ns), WithHTTPClient(&http.Client{
			Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				requests++
				<-r.Context().Done()
				return nil, r.Context().Err()
			}),
		}))
		start := time.Now()
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				if _, err := c.Lookup(t.Context(), "db"); err == nil {
					t.Error("no error")
				}
			})
		}
		wg.Wait()
		if d := time.Since(start); d != requestTimeout || requests != 1 {
			t.Errorf("%d requests in %v, want one in %v", requests, d, requestTimeout)
		}
		if c.Lookup(t.Context(), "db"); requests != 2 {
			t.Errorf("%d requests: a later reader must try again", requests)
		}
	})
}

func TestCopyAgesAfterClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newVault(t)
		v.edit("db", "one")
		c := v.client(WithWatch())
		time.Sleep(time.Second)
		c.Close()
		v.edit("db", "two")
		time.Sleep(time.Minute)
		expect(t, c, "db", "two")
	})
}
