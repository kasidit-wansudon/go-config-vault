package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kasidit-wansudon/go-config-vault/backend"
)

const base = "/v1/config/shop/production"

type fixture struct {
	*Server
	t     *testing.T
	store *backend.YAML
	dir   string
	log   *bytes.Buffer
}

func setup(t *testing.T) *fixture {
	dir := t.TempDir()
	store, err := backend.NewYAML(dir)
	if err != nil {
		t.Fatal(err)
	}
	fixed, _ := backend.NewStatic(backend.Entry{Namespace: "shop/production", Key: "region", Value: "mx"})
	for _, e := range []backend.Entry{
		{Namespace: "shop/production", Key: "db_url", Value: "mysql://db"},
		{Namespace: "shop/production", Key: "jwt", Value: "hunter2", Secret: true},
		{Namespace: "bank/production", Key: "pin", Value: "0000"},
	} {
		if err := store.Set(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	log := new(bytes.Buffer)
	s, err := New(Options{
		Backend: backend.Stack{fixed, store},
		Tokens: []Token{
			{Name: "admin", Value: "admin-token", Write: true},
			{Name: "shop", Value: "shop-token", Namespaces: []string{"shop/*"}, ReadSecrets: true},
		},
		Logger:       slog.New(slog.NewTextHandler(log, nil)),
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return &fixture{s, t, store, dir, log}
}

func (f *fixture) call(token, method, path, body string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(f.t.Context(), method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	return w
}

func TestWhoMayDoWhat(t *testing.T) {
	const put = `{"value": "v"}`
	for _, tt := range []struct {
		token, method, path, body string
		want                      int
	}{
		{"", "GET", "/health", "", 200},
		{"", "GET", "/v1/namespaces", "", 401},
		{"wrong", "GET", base, "", 401},
		{"admin-toke", "GET", base, "", 401},
		{"admin-token", "GET", base + "/db_url", "", 200},
		{"admin-token", "PUT", base + "/new", put, 200},
		{"admin-token", "DELETE", base + "/db_url", "", 204},
		{"admin-token", "DELETE", base + "/nothing", "", 404},
		{"admin-token", "GET", base + "/nothing", "", 404},
		{"admin-token", "PUT", base + "/region", put, 409},
		{"admin-token", "DELETE", base + "/region", "", 409},
		{"admin-token", "PUT", base + "/a%2Fb", put, 400},
		{"admin-token", "PUT", "/v1/config/%2e%2e/etc/passwd", put, 400},
		{"admin-token", "PUT", "/v1/config/Shop/production/x", put, 400},
		{"admin-token", "PUT", base + "/x", `{"valeu": "v"}`, 400},
		{"admin-token", "PUT", base + "/x", `{"secret": true}`, 400},
		{"admin-token", "PUT", base + "/x", `{"value": "` + strings.Repeat("x", backend.MaxValueSize+1) + `"}`, 400},
		{"admin-token", "PUT", base + "/x", `{"value": "` + strings.Repeat("x", 1<<20) + `"}`, 400},
		{"admin-token", "GET", base + "?wait=soon", "", 400},
		{"shop-token", "GET", base, "", 200},
		{"shop-token", "GET", "/v1/config/shop/staging", "", 200},
		{"shop-token", "GET", "/v1/config/bank/production", "", 403},
		{"shop-token", "GET", "/v1/config/bank/production/pin", "", 403},
		{"shop-token", "PUT", base + "/db_url", put, 403},
		{"shop-token", "DELETE", base + "/db_url", "", 403},
	} {
		f := setup(t)
		w := f.call(tt.token, tt.method, tt.path, tt.body)
		if w.Code != tt.want {
			t.Errorf("%s %s with %q: %d, want %d (%.80s)", tt.method, tt.path, tt.token, w.Code, tt.want, w.Body)
		}
		if tt.want == 403 || tt.want == 401 {
			if e, err := f.store.Get(t.Context(), "shop/production", "db_url"); err != nil || e.Value != "mysql://db" {
				t.Errorf("%s %s was refused, but done: %v, %v", tt.method, tt.path, e, err)
			}
		}
	}
}

func TestNamespacesShowsOnlyOwn(t *testing.T) {
	f := setup(t)
	if got := f.call("shop-token", "GET", "/v1/namespaces", "").Body.String(); got != `{"namespaces":["shop/production"]}`+"\n" {
		t.Error(got)
	}
	if got := f.call("admin-token", "GET", "/v1/namespaces", "").Body.String(); !strings.Contains(got, "bank/production") {
		t.Error(got)
	}
}

func TestSecretsAreMasked(t *testing.T) {
	f := setup(t)
	for _, path := range []string{base, base + "/jwt"} {
		if got := f.call("admin-token", "GET", path, "").Body.String(); strings.Contains(got, "hunter2") || !strings.Contains(got, `"masked":true`) {
			t.Errorf("admin sees %s", got)
		}
		if got := f.call("shop-token", "GET", path, "").Body.String(); !strings.Contains(got, "hunter2") {
			t.Errorf("the service does not see its secret: %s", got)
		}
	}

	// Changing a secret without saying that it is one keeps it secret, and the answer hides it too.
	if got := f.call("admin-token", "PUT", base+"/jwt", `{"value": "hunter3"}`).Body.String(); strings.Contains(got, "hunter3") || !strings.Contains(got, `"masked":true`) {
		t.Errorf("answer to PUT: %s", got)
	}
	if e, _ := f.store.Get(t.Context(), "shop/production", "jwt"); !e.Secret || e.Value != "hunter3" {
		t.Errorf("stored: secret=%t", e.Secret)
	}
	f.call("admin-token", "PUT", base+"/jwt", `{"value": "public", "secret": false}`)
	if got := f.call("admin-token", "GET", base+"/jwt", "").Body.String(); !strings.Contains(got, "public") {
		t.Errorf("after an explicit false: %s", got)
	}

	// The tag of a masked answer must not depend on the secret, or it could be used to test guesses.
	tags := map[string]bool{}
	stamp := time.Now()
	for _, v := range []string{"one", "two"} {
		f.store.Set(t.Context(), backend.Entry{Namespace: "shop/production", Key: "jwt", Value: v, Secret: true})
		os.Chtimes(filepath.Join(f.dir, "shop", "production.yaml"), stamp, stamp)
		tags[f.call("admin-token", "GET", base, "").Header().Get("ETag")] = true
	}
	if len(tags) != 1 {
		t.Error("the ETag reveals whether a masked value changed")
	}
	for _, s := range []string{"hunter2", "hunter3", "admin-token", "shop-token"} {
		if strings.Contains(f.log.String(), s) {
			t.Errorf("%s is in the log", s)
		}
	}
}

// slowReads lets another request in between reading and writing.
type slowReads struct{ backend.Backend }

func (s slowReads) Get(ctx context.Context, ns, key string) (backend.Entry, error) {
	e, err := s.Backend.Get(ctx, ns, key)
	time.Sleep(50 * time.Millisecond)
	return e, err
}

func TestKeyMadeSecretStaysSecret(t *testing.T) {
	f := setup(t)
	f.backend = slowReads{f.store}
	var wg sync.WaitGroup
	wg.Go(func() { f.call("admin-token", "PUT", base+"/db_url", `{"value": "a"}`) })
	time.Sleep(20 * time.Millisecond)
	wg.Go(func() { f.call("admin-token", "PUT", base+"/db_url", `{"value": "b", "secret": true}`) })
	wg.Wait()
	if e, _ := f.store.Get(t.Context(), "shop/production", "db_url"); !e.Secret {
		t.Error("a change that began earlier has made the key public again")
	}
}

func TestInternalErrorsStayInTheLog(t *testing.T) {
	f := setup(t)
	file := filepath.Join(f.dir, "shop", "production.yaml")
	os.WriteFile(file, []byte("a: [1]\n"), 0o600)
	w := f.call("admin-token", "GET", base, "")
	if w.Code != 500 || strings.Contains(w.Body.String(), f.dir) || !strings.Contains(f.log.String(), "line 1") {
		t.Errorf("%d %s\nlog: %s", w.Code, w.Body, f.log)
	}
	if w := f.call("", "GET", "/health", ""); w.Code != 503 {
		t.Errorf("health is %d", w.Code)
	}
}

func TestWait(t *testing.T) {
	f := setup(t)
	first := f.call("shop-token", "GET", base+"?wait=1m", "") // no tag: nothing to wait for
	tag := first.Header().Get("ETag")
	if first.Code != 200 || tag == "" {
		t.Fatalf("%d, tag %q", first.Code, tag)
	}
	start := time.Now()
	if w := f.call("shop-token", "GET", base+"?wait=60ms", "", "If-None-Match", tag); w.Code != 304 || time.Since(start) < 60*time.Millisecond {
		t.Errorf("nothing changed: %d after %v", w.Code, time.Since(start))
	}

	if w := f.call("shop-token", "GET", base, "", "If-None-Match", "W/"+tag); w.Code != 304 {
		t.Errorf("tag that a compressing proxy has marked as weak: %d", w.Code)
	}

	file := filepath.Join(f.dir, "shop", "production.yaml")
	for name, change := range map[string]func(){
		"through the API": func() { f.call("admin-token", "PUT", base+"/db_url", `{"value": "api"}`) },
		"in the file":     func() { os.WriteFile(file, []byte("db_url: edited\n"), 0o600) },
	} {
		tag := f.call("shop-token", "GET", base, "").Header().Get("ETag")
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				start := time.Now()
				w := f.call("shop-token", "GET", base+"?wait=20s", "", "If-None-Match", tag)
				if w.Code != 200 || w.Header().Get("ETag") == tag || time.Since(start) > 5*time.Second {
					t.Errorf("change %s: %d after %v", name, w.Code, time.Since(start))
				}
			})
		}
		time.Sleep(50 * time.Millisecond)
		change()
		wg.Wait()
	}

	f.mustBeIdle()
}

func TestWaitIsLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t)
		tag := f.call("shop-token", "GET", base, "").Header().Get("ETag")
		start := time.Now()
		if w := f.call("shop-token", "GET", base+"?wait=24h", "", "If-None-Match", tag); w.Code != 304 || time.Since(start) != MaxWait {
			t.Errorf("%d after %v, want 304 after %v", w.Code, time.Since(start), MaxWait)
		}
	})
}

type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	n := copy(p, bytes.Repeat([]byte(" "), len(p)))
	e.read += n
	return n, nil
}

func TestEndlessBodyIsCutOff(t *testing.T) {
	f := setup(t)
	body := &endless{}
	r := httptest.NewRequest("PUT", base+"/x", io.LimitReader(body, 64<<20))
	r.Header.Set("Authorization", "Bearer admin-token")
	w := httptest.NewRecorder()
	if f.ServeHTTP(w, r); w.Code != 400 || body.read > 1<<20 {
		t.Errorf("%d after reading %d bytes", w.Code, body.read)
	}
}

func (f *fixture) mustBeIdle() {
	f.t.Helper()
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	if len(f.hub.topics) != 0 {
		f.t.Errorf("still polling %d namespaces for nobody", len(f.hub.topics))
	}
}

// Changes from outside that happen while a request is just arriving are the
// easiest to lose. A lost one would keep the request until its timeout.
func TestWaitLosesNoChange(t *testing.T) {
	f := setup(t)
	for i := range 200 {
		tag := f.call("shop-token", "GET", base, "").Header().Get("ETag")
		done := make(chan int)
		go func() { done <- f.call("shop-token", "GET", base+"?wait=30s", "", "If-None-Match", tag).Code }()
		for range i % 20 {
			runtime.Gosched()
		}
		e := backend.Entry{Namespace: "shop/production", Key: "n", Value: strings.Repeat("x", i)}
		if err := f.store.Set(t.Context(), e); err != nil {
			t.Fatal(err)
		}
		select {
		case code := <-done:
			if code != 200 {
				t.Fatalf("round %d: %d", i, code)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: change lost", i)
		}
	}
}

func TestCloseReleasesWaiting(t *testing.T) {
	f := setup(t)
	srv := httptest.NewServer(f)
	srv.Config.RegisterOnShutdown(f.Close)
	tag := f.call("shop-token", "GET", base, "").Header().Get("ETag")
	code := make(chan int)
	go func() {
		r, _ := http.NewRequest("GET", srv.URL+base+"?wait=50s", nil)
		r.Header.Set("Authorization", "Bearer shop-token")
		r.Header.Set("If-None-Match", tag)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Error(err)
			code <- 0
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		code <- resp.StatusCode
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	if err := srv.Config.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
	if got := <-code; got != 304 || time.Since(start) > 5*time.Second {
		t.Errorf("%d after %v", got, time.Since(start))
	}
}

func TestResponseFormat(t *testing.T) {
	f := setup(t)
	var got map[string]any
	if err := json.Unmarshal(f.call("admin-token", "GET", base+"/db_url", "").Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse(time.RFC3339, got["updated_at"].(string)); err != nil {
		t.Error(err)
	}
	delete(got, "updated_at")
	want := map[string]any{"namespace": "shop/production", "key": "db_url", "value": "mysql://db", "secret": false, "masked": false}
	if a, b := toJSON(got), toJSON(want); a != b {
		t.Errorf("got %s, want %s", a, b)
	}
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestNewRefusesUselessTokens(t *testing.T) {
	for name, tokens := range map[string][]Token{
		"none":        nil,
		"empty value": {{Name: "a"}},
		"same value":  {{Name: "a", Value: "x"}, {Name: "b", Value: "x"}},
		"bad pattern": {{Name: "a", Value: "x", Namespaces: []string{"[a"}}},
	} {
		if _, err := New(Options{Tokens: tokens}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
