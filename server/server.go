// Package server is the HTTP API of the config vault.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kasidit-wansudon/go-config-vault/backend"
)

// MaxWait is the longest time a request can wait for a change. A WriteTimeout
// of the http.Server has to be longer.
const MaxWait = time.Minute

// Token says who may do what.
type Token struct {
	Name        string   // appears in logs and as updated_by
	Value       string   // what the client sends
	Namespaces  []string // patterns such as "shop/*"; empty means all
	Write       bool
	ReadSecrets bool // otherwise secrets are listed without their value
}

func (t *Token) allows(namespace string) bool {
	if len(t.Namespaces) == 0 {
		return true
	}
	for _, p := range t.Namespaces {
		if ok, _ := path.Match(p, namespace); ok {
			return true
		}
	}
	return false
}

type Options struct {
	Backend backend.Backend
	Tokens  []Token
	Logger  *slog.Logger // default slog.Default()
	// PollInterval is how often the backend is asked for changes that did not
	// come through this server, while somebody waits for them. Default 2s.
	PollInterval time.Duration
}

// Server is an http.Handler.
type Server struct {
	backend backend.Backend
	tokens  []Token
	log     *slog.Logger
	hub     *hub
	mux     *http.ServeMux
	putting sync.Mutex
}

func New(o Options) (*Server, error) {
	if len(o.Tokens) == 0 {
		return nil, errors.New("no tokens: nobody could use the server")
	}
	names, values := map[string]bool{}, map[string]bool{}
	for _, t := range o.Tokens {
		if t.Name == "" || t.Value == "" {
			return nil, fmt.Errorf("token %q needs a name and a value", t.Name)
		}
		if names[t.Name] || values[t.Value] {
			return nil, fmt.Errorf("token %q has the name or the value of another one", t.Name)
		}
		names[t.Name], values[t.Value] = true, true
		for _, p := range t.Namespaces {
			if _, err := path.Match(p, ""); err != nil {
				return nil, fmt.Errorf("token %q: namespace pattern %q: %w", t.Name, p, err)
			}
		}
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.PollInterval <= 0 {
		o.PollInterval = 2 * time.Second
	}
	s := &Server{
		backend: o.Backend, tokens: o.Tokens, log: o.Logger,
		hub: newHub(o.Backend, o.PollInterval), mux: http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /health", s.health)
	s.mux.HandleFunc("GET /v1/namespaces", s.auth(s.namespaces))
	s.mux.HandleFunc("GET /v1/config/{app}/{env}", s.auth(s.list))
	s.mux.HandleFunc("GET /v1/config/{app}/{env}/{key}", s.auth(s.get))
	s.mux.HandleFunc("PUT /v1/config/{app}/{env}/{key}", s.auth(s.put))
	s.mux.HandleFunc("DELETE /v1/config/{app}/{env}/{key}", s.auth(s.delete))
	return s, nil
}

// Close answers all waiting requests, so that http.Server.Shutdown can finish.
func (s *Server) Close() { s.hub.close() }

type loggedWriter struct {
	http.ResponseWriter
	status int
}

func (w *loggedWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *loggedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	lw := &loggedWriter{ResponseWriter: w, status: http.StatusOK}
	lw.Header().Set("Cache-Control", "no-store")
	lw.Header().Set("X-Content-Type-Options", "nosniff")
	s.mux.ServeHTTP(lw, r)

	level := slog.LevelInfo
	if r.URL.Path == "/health" {
		level = slog.LevelDebug
	}
	name := "-"
	if t := s.identify(r); t != nil {
		name = t.Name
	}
	s.log.Log(r.Context(), level, "request", "method", r.Method, "path", r.URL.Path,
		"status", lw.status, "token", name, "duration", time.Since(start).Round(time.Microsecond))
}

// identify compares hashes, so that neither content nor length of a token can
// be measured, and does not stop at the first match.
func (s *Server) identify(r *http.Request) (found *Token) {
	given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	g := sha256.Sum256([]byte(given))
	for i := range s.tokens {
		want := sha256.Sum256([]byte(s.tokens[i].Value))
		if subtle.ConstantTimeCompare(g[:], want[:]) == 1 {
			found = &s.tokens[i]
		}
	}
	return found
}

// request is an authorised request.
type request struct {
	*http.Request
	token     *Token
	namespace string
	key       string
}

func (s *Server) auth(next func(http.ResponseWriter, request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t := s.identify(r)
		if t == nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			reply(w, http.StatusUnauthorized, problem{"missing or unknown token"})
			return
		}
		req := request{Request: r, token: t, key: r.PathValue("key")}
		if app := r.PathValue("app"); app != "" {
			req.namespace = app + "/" + r.PathValue("env")
			if err := backend.CheckNamespace(req.namespace); err != nil {
				s.fail(w, r, err)
				return
			}
			if !t.allows(req.namespace) {
				reply(w, http.StatusForbidden, problem{"this token has no access to " + req.namespace})
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !t.Write {
			reply(w, http.StatusForbidden, problem{"this token is read-only"})
			return
		}
		if err := next(w, req); err != nil {
			s.fail(w, r, err)
		}
	}
}

type problem struct {
	Error string `json:"error"`
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, text := http.StatusInternalServerError, "internal error, see the server log"
	switch {
	case errors.Is(err, backend.ErrNotFound):
		status, text = http.StatusNotFound, "no such key"
	case errors.Is(err, backend.ErrInvalid):
		status, text = http.StatusBadRequest, err.Error()
	case errors.Is(err, backend.ErrShadowed), errors.Is(err, backend.ErrReadOnly):
		status, text = http.StatusConflict, err.Error()
	case r.Context().Err() != nil:
		return // the client is gone
	default:
		s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	reply(w, status, problem{text})
}

func reply(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		panic(err) // only our own types get here
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

// entry is what clients see.
type entry struct {
	Namespace string    `json:"namespace"`
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	Secret    bool      `json:"secret"`
	Masked    bool      `json:"masked"` // secret, and the value was left out
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

func (t *Token) view(e backend.Entry) entry {
	v := entry{e.Namespace, e.Key, e.Value, e.Secret, false, e.UpdatedAt, e.UpdatedBy}
	if e.Secret && !t.ReadSecrets {
		v.Value, v.Masked = "", true
	}
	return v
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if _, err := s.backend.Namespaces(ctx); err != nil {
		s.log.Error("health check failed", "error", err)
		reply(w, http.StatusServiceUnavailable, map[string]string{"status": "backend unavailable"})
		return
	}
	reply(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) namespaces(w http.ResponseWriter, r request) error {
	all, err := s.backend.Namespaces(r.Context())
	if err != nil {
		return err
	}
	visible := []string{}
	for _, ns := range all {
		if r.token.allows(ns) {
			visible = append(visible, ns)
		}
	}
	reply(w, http.StatusOK, map[string][]string{"namespaces": visible})
	return nil
}

func (s *Server) get(w http.ResponseWriter, r request) error {
	e, err := s.backend.Get(r.Context(), r.namespace, r.key)
	if err != nil {
		return err
	}
	reply(w, http.StatusOK, r.token.view(e))
	return nil
}

func (s *Server) put(w http.ResponseWriter, r request) error {
	var in struct {
		Value  *string `json:"value"`
		Secret *bool   `json:"secret"`
	}
	// JSON can need six bytes for one.
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*backend.MaxValueSize+1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || in.Value == nil {
		return fmt.Errorf(`%w body: want {"value": "...", "secret": true|false}`, backend.ErrInvalid)
	}
	e := backend.Entry{Namespace: r.namespace, Key: r.key, Value: *in.Value, UpdatedBy: r.token.Name}
	if err := e.Check(); err != nil {
		return err
	}
	s.putting.Lock() // or a key made secret between our reading and writing would be open again
	defer s.putting.Unlock()
	if in.Secret != nil {
		e.Secret = *in.Secret
	} else {
		// Whoever changes a secret and does not mention that it is one must not publish it.
		old, err := s.backend.Get(r.Context(), r.namespace, r.key)
		if err != nil && !errors.Is(err, backend.ErrNotFound) {
			return err
		}
		e.Secret = old.Secret
	}
	if err := s.backend.Set(r.Context(), e); err != nil {
		return err
	}
	s.hub.changed(r.namespace)
	return s.get(w, r)
}

func (s *Server) delete(w http.ResponseWriter, r request) error {
	if err := s.backend.Delete(r.Context(), r.namespace, r.key); err != nil {
		return err
	}
	s.hub.changed(r.namespace)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// list returns a whole namespace. With ?wait=30s and the ETag of the last answer
// in If-None-Match it waits until something is different, or answers 304.
func (s *Server) list(w http.ResponseWriter, r request) error {
	var wait time.Duration
	if q := r.URL.Query().Get("wait"); q != "" {
		var err error
		if wait, err = time.ParseDuration(q); err != nil || wait < 0 {
			return fmt.Errorf("%w wait %s: want a duration such as 30s", backend.ErrInvalid, strconv.Quote(q))
		}
	}
	// A proxy that compresses the answer marks the tag as weak.
	known := strings.TrimPrefix(r.Header.Get("If-None-Match"), "W/")
	var changes *subscription
	timeout := time.NewTimer(min(wait, MaxWait))
	defer timeout.Stop()
	for last := wait == 0 || known == ""; ; {
		var signal <-chan struct{}
		if !last {
			if changes == nil {
				changes = s.hub.subscribe(r.namespace)
				defer changes.close()
			}
			signal = changes.next() // before reading, or a change in between is lost
		}
		entries, err := s.backend.List(r.Context(), r.namespace)
		if err != nil {
			return err
		}
		out := struct {
			Namespace string  `json:"namespace"`
			Entries   []entry `json:"entries"`
		}{r.namespace, make([]entry, len(entries))}
		for i, e := range entries {
			out.Entries[i] = r.token.view(e)
		}
		// The tag covers only what this token may see. A hash of the secrets
		// themselves would allow guessing them.
		if tag := etag(out); tag != known {
			w.Header().Set("ETag", tag)
			reply(w, http.StatusOK, out)
			return nil
		}
		if last {
			w.Header().Set("ETag", known)
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		select {
		case <-signal:
		case <-timeout.C:
			last = true
		case <-s.hub.closing:
			last = true
		case <-r.Context().Done():
			return r.Context().Err()
		}
	}
}

func etag(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}
