// Package activity is the live update stream. Database triggers notify a coarse topic name
// after each committed change; the hub listens on one dedicated connection, merges topics that
// arrive close together, and fans them out to every subscriber, such as each browser's
// server-sent event stream. Events carry topic names only, never data, and there is no replay:
// a client that reconnects simply refetches what it shows.
package activity

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Channel is the Postgres notification channel the triggers use.
const Channel = "daftpunk_activity"

// Topics are every topic a trigger can send. After the listener reconnects, all of them are
// sent once, because changes made while it was away were missed.
var Topics = []string{"feedback", "planner", "reviews", "runs", "sessions", "settings", "tickets"}

type Hub struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
	// Window is how long topics are gathered before they are sent together. It keeps a burst of
	// changes, such as a collector pass touching many sessions, to one event.
	Window time.Duration

	mu   sync.Mutex
	subs map[chan []string]struct{}
	in   chan string
}

func (h *Hub) log() *slog.Logger {
	if h.Log == nil {
		return slog.Default()
	}
	return h.Log
}

func (h *Hub) init() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = map[chan []string]struct{}{}
		h.in = make(chan string, 256)
	}
}

// Subscribe returns a channel of merged topic lists and a function that ends the subscription.
// A subscriber that falls behind misses events rather than slowing everyone else down.
func (h *Hub) Subscribe() (<-chan []string, func()) {
	h.init()
	ch := make(chan []string, 16)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.subs[ch]; ok {
			delete(h.subs, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

// Publish sends topics from inside the server, for changes that are not database rows.
func (h *Hub) Publish(topics ...string) {
	h.init()
	for _, t := range topics {
		select {
		case h.in <- t:
		default: // the merge loop is far behind; the next event will carry this topic anyway
		}
	}
}

// Subscribers reports how many streams are connected.
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Start runs the listener and the merge loop until ctx ends.
func (h *Hub) Start(ctx context.Context, wg *sync.WaitGroup) {
	h.init()
	window := h.Window
	if window <= 0 {
		window = 250 * time.Millisecond
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		h.listen(ctx)
	}()
	go func() {
		defer wg.Done()
		h.merge(ctx, window)
	}()
}

func (h *Hub) listen(ctx context.Context) {
	first := true
	for ctx.Err() == nil {
		err := h.listenOnce(ctx, !first)
		first = false
		if ctx.Err() != nil {
			return
		}
		h.log().Warn("activity listener stopped; reconnecting", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (h *Hub) listenOnce(ctx context.Context, reconnected bool) error {
	conn, err := h.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+Channel); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.Background(), "UNLISTEN "+Channel) }()
	if reconnected {
		h.Publish(Topics...)
	}
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		h.Publish(n.Payload)
	}
}

func (h *Hub) merge(ctx context.Context, window time.Duration) {
	pending := map[string]bool{}
	var timer <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			h.mu.Lock()
			for ch := range h.subs {
				close(ch)
			}
			h.subs = map[chan []string]struct{}{}
			h.mu.Unlock()
			return
		case t := <-h.in:
			pending[t] = true
			if timer == nil {
				timer = time.After(window)
			}
		case <-timer:
			timer = nil
			topics := make([]string, 0, len(pending))
			for t := range pending {
				topics = append(topics, t)
			}
			sort.Strings(topics)
			pending = map[string]bool{}
			h.mu.Lock()
			for ch := range h.subs {
				select {
				case ch <- topics:
				default:
				}
			}
			h.mu.Unlock()
		}
	}
}
