package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"time"

	"github.com/kasidit-wansudon/go-config-vault/backend"
)

// hub tells waiting requests that a namespace may have changed. Changes made
// through this server are announced at once. For all others, an edited file or
// another server on the same database, it polls: once per namespace, however
// many clients wait, and only while one does.
type hub struct {
	backend  backend.Backend
	interval time.Duration

	closing   chan struct{}
	closeOnce sync.Once

	mu     sync.Mutex
	topics map[string]*topic
}

type topic struct {
	waiting int
	signal  chan struct{} // closed on change, then replaced
	stop    context.CancelFunc
}

type subscription struct {
	hub       *hub
	namespace string
}

func newHub(b backend.Backend, interval time.Duration) *hub {
	return &hub{backend: b, interval: interval, closing: make(chan struct{}), topics: make(map[string]*topic)}
}

func (h *hub) close() { h.closeOnce.Do(func() { close(h.closing) }) }

func (h *hub) subscribe(namespace string) *subscription {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.topics[namespace]
	if t == nil {
		ctx, cancel := context.WithCancel(context.Background())
		t = &topic{signal: make(chan struct{}), stop: cancel}
		h.topics[namespace] = t
		go h.poll(ctx, namespace)
	}
	t.waiting++
	return &subscription{h, namespace}
}

func (s *subscription) close() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	t := s.hub.topics[s.namespace]
	if t.waiting--; t.waiting == 0 {
		t.stop()
		delete(s.hub.topics, s.namespace)
	}
}

// next returns a channel that is closed at the next change after this call.
func (s *subscription) next() <-chan struct{} {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	return s.hub.topics[s.namespace].signal
}

func (h *hub) changed(namespace string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.topics[namespace]; t != nil {
		close(t.signal)
		t.signal = make(chan struct{})
	}
}

func (h *hub) poll(ctx context.Context, namespace string) {
	tick := time.NewTicker(h.interval)
	defer tick.Stop()
	// The first look always counts as a change: the namespace may have been
	// edited after the first subscriber read it and before this goroutine ran.
	var last string
	for {
		if entries, err := h.backend.List(ctx, namespace); err == nil {
			sum := sha256.New()
			for _, e := range entries {
				fmt.Fprintf(sum, "%q %q %t %d\n", e.Key, e.Value, e.Secret, e.UpdatedAt.Unix())
			}
			if now := string(sum.Sum(nil)); now != last {
				last = now
				h.changed(namespace)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
