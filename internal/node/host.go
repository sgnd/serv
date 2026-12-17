package node

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Host serves many apps in one node. It is told which, again and again, and
// starts and stops copies of them until what runs is what it was told.
type Host struct {
	// Open gives a copy of the app that has applied its log, and what frees
	// the copy when it is stopped. An app that cannot be opened is tried
	// again later; the others do not wait for it.
	Open func(ctx context.Context, app string) (n *Node, free func(), err error)
	// Follow is how often a copy asks the chain for what is new.
	Follow time.Duration
	// Retry is the first wait before an app that failed is opened again; it
	// doubles up to a minute. 0 is a second.
	Retry time.Duration

	mu      sync.Mutex
	copies  map[string]*hosted
	slots   chan struct{} // the questions the whole node works on at the same time
	opening chan struct{} // the logs it replays at the same time
}

// hosted is a copy of one app in a Host.
type hosted struct {
	stop context.CancelFunc
	done chan struct{} // closed when the copy is gone

	mu sync.RWMutex // held for reading by every request in work
	n  *Node        // nil while the copy is not there
	h  http.Handler
}

// Set makes apps the ones that run. It does not wait for them to start, but
// for those that are stopped. It must not be called by two at a time.
func (h *Host) Set(ctx context.Context, apps []string) {
	h.mu.Lock()
	if h.copies == nil {
		h.copies = map[string]*hosted{}
		h.slots = make(chan struct{}, max(perApp+1, runtime.NumCPU()))
		h.opening = make(chan struct{}, max(1, runtime.NumCPU()/2))
	}
	var gone []*hosted
	for name, c := range h.copies {
		if !slices.Contains(apps, name) {
			c.stop()
			gone = append(gone, c)
			delete(h.copies, name)
		}
	}
	for _, name := range apps {
		if h.copies[name] != nil {
			continue
		}
		ctx, stop := context.WithCancel(ctx)
		c := &hosted{stop: stop, done: make(chan struct{})}
		h.copies[name] = c
		go func() {
			defer close(c.done)
			defer stop()
			h.run(ctx, name, c)
		}()
	}
	h.mu.Unlock()
	for _, c := range gone {
		<-c.done
	}
}

// Apps tells the apps that were asked for, and whether each serves by now.
func (h *Host) Apps() map[string]bool {
	h.mu.Lock()
	copies := maps.Clone(h.copies)
	h.mu.Unlock()
	apps := make(map[string]bool, len(copies))
	for name, c := range copies {
		c.mu.RLock()
		apps[name] = c.n != nil
		c.mu.RUnlock()
	}
	return apps
}

// run keeps a copy of the app until ctx ends.
func (h *Host) run(ctx context.Context, name string, c *hosted) {
	n, free := h.open(ctx, name)
	if n == nil {
		return // ctx ended
	}
	defer free()
	n.slots = append(n.slots, h.slots)
	c.mu.Lock()
	c.n, c.h = n, n.Handler()
	c.mu.Unlock()
	defer func() { // waits for the requests in work
		c.mu.Lock()
		defer c.mu.Unlock()
		c.n, c.h = nil, nil
	}()
	tick := time.NewTicker(h.Follow)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := n.Sync(ctx); err != nil && ctx.Err() == nil {
				slog.Error("following the chain failed", "app", name, "err", err)
			}
		}
	}
}

// open opens the app, however often that takes; n is nil when ctx ended.
func (h *Host) open(ctx context.Context, name string) (n *Node, free func()) {
	wait := h.Retry
	if wait == 0 {
		wait = time.Second
	}
	for {
		select {
		case h.opening <- struct{}{}:
		case <-ctx.Done():
			return nil, nil
		}
		began := time.Now()
		n, free, err := h.Open(ctx, name)
		<-h.opening
		if err == nil {
			slog.Info("app started", "app", name, "entries", n.now.Load().next, "took", time.Since(began).Round(time.Millisecond))
			return n, free
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		slog.Error("starting an app failed", "app", name, "again in", wait, "err", err)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, nil
		}
		wait = min(2*wait, time.Minute)
	}
}

// ServeHTTP hands a request to the app its address names: that of app
// "shop" is shop.localhost, or shop. before any other name.
func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	address := r.Host
	if host, _, err := net.SplitHostPort(address); err == nil {
		address = host
	}
	name, _, _ := strings.Cut(strings.ToLower(address), ".")
	h.mu.Lock()
	c := h.copies[name]
	h.mu.Unlock()
	if c == nil {
		http.Error(w, "no app of that name is served here", http.StatusNotFound)
		return
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.h == nil {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "the app is starting", http.StatusServiceUnavailable)
		return
	}
	c.h.ServeHTTP(w, r)
}

// ReadApps reads a list of apps: one name on a line; an empty line and one
// that begins with # say nothing.
func ReadApps(text string) ([]string, error) {
	var apps []string
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		if len(line) > 63 || line[0] == '-' || strings.Trim(line, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return nil, fmt.Errorf("line %d: %q cannot be part of an address: lower-case letters, digits and hyphens can", i+1, line)
		}
		if !slices.Contains(apps, line) {
			apps = append(apps, line)
		}
	}
	return apps, nil
}
