package client

import (
	"math/rand/v2"
	"time"
)

const (
	pollWait   = 30 * time.Second // how long the server may hold a request
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
	// Lower bound between two polls, in case something between us and the server
	// answers at once every time.
	minPause = 100 * time.Millisecond
)

type watch struct {
	key  string
	f    func(string)
	last string
	seen bool // last is a value the program has, or could have had
}

// Watch calls f with the new value whenever key changes. Calls come one after
// the other from a single goroutine; of several changes in quick succession f
// may only see the last. The value at the time of the call of Watch is not
// reported, unless the server cannot be reached: then f is called as soon as the
// value is known. Deleting a key does not call f, a new value afterwards does.
func (c *Client) Watch(key string, f func(newVal string)) {
	c.refresh(c.ctx) // an error has been reported, and the watcher keeps trying
	w := &watch{key: key, f: f}
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && !e.Masked {
		w.last, w.seen = e.Value, true
	}
	c.watches = append(c.watches, w)
	c.mu.Unlock()
	c.startWatching()
}

func (c *Client) startWatching() {
	c.start.Do(func() {
		c.done.Add(2)
		go c.poll()
		go c.callBack()
	})
}

// poll keeps one request waiting at the server.
func (c *Client) poll() {
	defer c.done.Done()
	defer func() { // after Close the copy ages again
		c.mu.Lock()
		c.live = false
		c.mu.Unlock()
	}()
	backoff := minBackoff
	for c.ctx.Err() == nil {
		start := time.Now()
		err := c.load(c.ctx, pollWait)
		if c.ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		c.live = err == nil
		c.mu.Unlock()
		pause := minPause - time.Since(start)
		if err != nil {
			c.onError(err)
			pause = backoff/2 + rand.N(backoff/2)
			backoff = min(2*backoff, maxBackoff)
		} else {
			backoff = minBackoff
		}
		select {
		case <-c.ctx.Done():
		case <-time.After(pause):
		}
	}
}

// notify wakes callBack. It never blocks.
func (c *Client) notify() {
	select {
	case c.dispatch <- struct{}{}:
	default:
	}
}

// callBack compares values instead of queueing changes, so a slow callback
// skips intermediate values and still ends up with the current one. The lock is
// not held during a callback, which may therefore use the client.
func (c *Client) callBack() {
	defer c.done.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.dispatch:
		}
		for i := 0; ; i++ {
			c.mu.Lock()
			if i >= len(c.watches) {
				c.mu.Unlock()
				break
			}
			w := c.watches[i]
			e, ok := c.entries[w.key]
			call := ok && !e.Masked && (!w.seen || w.last != e.Value)
			if call {
				w.last, w.seen = e.Value, true
			}
			c.mu.Unlock()
			if call && c.ctx.Err() == nil {
				w.f(e.Value)
			}
		}
	}
}
