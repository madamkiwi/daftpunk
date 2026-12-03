package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Gate is the plan limit and overage guard. Every rate_limit_event in any run's stream updates
// it. While it is closed, new runs wait before taking a slot; runs already started are never
// interrupted. It reopens when the window that closed it resets, when a newer event reports
// usage below the threshold, or when the operator changes the policy. Daftpunk never starts a run
// just to probe usage, since that would spend tokens itself.
type Gate struct {
	mu        sync.Mutex
	windows   map[string]Window
	status    string
	overage   bool
	overageSt string
	overageAt time.Time
	observed  time.Time

	threshold    int // percent; zero disables the utilization check
	allowOverage bool

	changed chan struct{}

	Now          func() time.Time
	PollInterval time.Duration // how often a waiting run rechecks time-based reopening
}

type Window struct {
	Name        string    `json:"name"`
	Utilization float64   `json:"utilization"` // fraction, 0 to 1
	ResetsAt    time.Time `json:"resetsAt"`
	Status      string    `json:"status"`
}

type GateState struct {
	Open            bool       `json:"open"`
	Reason          string     `json:"reason"`
	ReopensAt       *time.Time `json:"reopensAt"`
	Windows         []Window   `json:"windows"`
	Status          string     `json:"status"`
	UsingOverage    bool       `json:"usingOverage"`
	OverageStatus   string     `json:"overageStatus"`
	OverageResetsAt *time.Time `json:"overageResetsAt"`
	ObservedAt      *time.Time `json:"observedAt"`
	ThresholdPct    int        `json:"thresholdPercent"`
	AllowOverage    bool       `json:"allowOverage"`
}

func NewGate() *Gate {
	return &Gate{windows: map[string]Window{}, changed: make(chan struct{}), Now: time.Now, PollInterval: 15 * time.Second}
}

func (g *Gate) broadcastLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// SetPolicy applies the operator's settings. It takes effect for waiting runs immediately.
func (g *Gate) SetPolicy(thresholdPct int, allowOverage bool) {
	g.mu.Lock()
	g.threshold, g.allowOverage = thresholdPct, allowOverage
	g.broadcastLocked()
	g.mu.Unlock()
}

// rateLimitInfo mirrors the rate_limit_info object Claude Code puts in its stream.
type rateLimitInfo struct {
	Status          string   `json:"status"`
	ResetsAt        int64    `json:"resetsAt"`
	RateLimitType   string   `json:"rateLimitType"`
	Utilization     *float64 `json:"utilization"`
	OverageStatus   string   `json:"overageStatus"`
	OverageResetsAt int64    `json:"overageResetsAt"`
	IsUsingOverage  bool     `json:"isUsingOverage"`
	UnifiedWindows  map[string]struct {
		Utilization float64 `json:"utilization"`
		ResetsAt    int64   `json:"resetsAt"`
		Status      string  `json:"status"`
	} `json:"unifiedWindows"`
}

// ObserveJSON records a rate_limit_info object taken from a stream line.
func (g *Gate) ObserveJSON(raw json.RawMessage) error {
	var info rateLimitInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return fmt.Errorf("decode rate limit info: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for name, w := range info.UnifiedWindows {
		g.windows[name] = Window{Name: name, Utilization: w.Utilization, ResetsAt: unix(w.ResetsAt), Status: w.Status}
	}
	if len(info.UnifiedWindows) == 0 && info.RateLimitType != "" && info.Utilization != nil {
		g.windows[info.RateLimitType] = Window{Name: info.RateLimitType, Utilization: *info.Utilization,
			ResetsAt: unix(info.ResetsAt), Status: info.Status}
	}
	g.status = info.Status
	g.overage = info.IsUsingOverage
	g.overageSt = info.OverageStatus
	g.overageAt = unix(info.OverageResetsAt)
	g.observed = g.Now()
	g.broadcastLocked()
	return nil
}

func unix(s int64) time.Time {
	if s <= 0 {
		return time.Time{}
	}
	return time.Unix(s, 0)
}

// State computes whether new runs may start now.
func (g *Gate) State() GateState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stateLocked()
}

func (g *Gate) stateLocked() GateState {
	now := g.Now()
	st := GateState{Open: true, Status: g.status, UsingOverage: g.overage, OverageStatus: g.overageSt,
		ThresholdPct: g.threshold, AllowOverage: g.allowOverage}
	if !g.observed.IsZero() {
		t := g.observed
		st.ObservedAt = &t
	}
	if !g.overageAt.IsZero() {
		t := g.overageAt
		st.OverageResetsAt = &t
	}
	names := make([]string, 0, len(g.windows))
	for n := range g.windows {
		names = append(names, n)
	}
	sort.Strings(names)

	var reopen time.Time
	closeFor := func(reason string, until time.Time) {
		if st.Open {
			st.Open, st.Reason = false, reason
		}
		if until.After(reopen) {
			reopen = until
		}
	}
	for _, n := range names {
		w := g.windows[n]
		st.Windows = append(st.Windows, w)
		if !w.ResetsAt.IsZero() && !now.Before(w.ResetsAt) {
			continue // this window has reset since it was observed; its numbers are stale
		}
		if w.Status == "rejected" {
			closeFor(fmt.Sprintf("the %s plan window is exhausted", n), w.ResetsAt)
			continue
		}
		if g.threshold > 0 && w.Utilization*100 >= float64(g.threshold) {
			closeFor(fmt.Sprintf("the %s plan window is at %.0f%%, at or above the %d%% stop setting",
				n, w.Utilization*100, g.threshold), w.ResetsAt)
		}
	}
	if g.overage && !g.allowOverage {
		until := g.observed.Add(time.Hour)
		if w, ok := g.windows["five_hour"]; ok && w.ResetsAt.After(now) {
			until = w.ResetsAt
		}
		if now.Before(until) {
			closeFor("the account is drawing on overage and overage is not allowed in settings", until)
		}
	}
	if !st.Open && !reopen.IsZero() {
		st.ReopensAt = &reopen
	}
	return st
}

// Wait blocks until the gate is open or ctx ends. onHeld runs once if the run had to wait.
func (g *Gate) Wait(ctx context.Context, onHeld func(GateState)) error {
	held := false
	for {
		g.mu.Lock()
		st := g.stateLocked()
		ch := g.changed
		g.mu.Unlock()
		if st.Open {
			return nil
		}
		if !held {
			held = true
			if onHeld != nil {
				onHeld(st)
			}
		}
		wait := g.PollInterval
		if st.ReopensAt != nil {
			if d := st.ReopensAt.Sub(g.Now()); d > 0 && d < wait {
				wait = d
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-ch:
		case <-timer.C:
		}
		timer.Stop()
	}
}
