// Package progress keeps an in-memory record of each live harness run.
//
// It tracks four separate facts: whether the process is attached, when it last produced output,
// how much real work it has done, and the token usage it reported. A run with no output for two
// minutes is "quiet". Quiet is normal for long tool calls and is never treated as stuck.
// Activity rows hold only a kind and a tool name: never thinking text or tool payloads.
package progress

import (
	"sync"
	"time"
)

const (
	QuietAfter  = 2 * time.Minute
	maxActivity = 20
)

type Work struct {
	ToolCalls int `json:"toolCalls"`
	Messages  int `json:"messages"`
	Turns     int `json:"turns"`
}

type Usage struct {
	InputTokens      int64   `json:"inputTokens"`
	OutputTokens     int64   `json:"outputTokens"`
	CacheReadTokens  int64   `json:"cacheReadTokens"`
	CacheWriteTokens int64   `json:"cacheWriteTokens"`
	CostUSD          float64 `json:"costUsd"`
}

type Activity struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"` // session, message, tool, turn, result, exit
	Tool string    `json:"tool,omitempty"`
}

type Snapshot struct {
	RunID        string     `json:"runId"`
	Attached     bool       `json:"attached"`
	StartedAt    time.Time  `json:"startedAt"`
	LastOutputAt *time.Time `json:"lastOutputAt"`
	Quiet        bool       `json:"quiet"`
	Work         Work       `json:"work"`
	Usage        Usage      `json:"usage"`
	SessionID    string     `json:"sessionId"`
	Activity     []Activity `json:"activity"`
}

// Record is one run's live state. It implements harness.Sink.
type Record struct {
	mu           sync.Mutex
	runID        string
	attached     bool
	startedAt    time.Time
	lastOutputAt time.Time
	work         Work
	usage        Usage
	sessionID    string
	activity     []Activity
	onSession    func(string)
	now          func() time.Time
}

func (r *Record) addActivity(kind, tool string) {
	r.activity = append(r.activity, Activity{At: r.now(), Kind: kind, Tool: tool})
	if len(r.activity) > maxActivity {
		r.activity = r.activity[len(r.activity)-maxActivity:]
	}
}

func (r *Record) Attached() {
	r.mu.Lock()
	r.attached = true
	r.mu.Unlock()
}

func (r *Record) Detached() {
	r.mu.Lock()
	r.attached = false
	r.addActivity("exit", "")
	r.mu.Unlock()
}

func (r *Record) Output() {
	r.mu.Lock()
	r.lastOutputAt = r.now()
	r.mu.Unlock()
}

// Session publishes Claude Code's own session identifier as soon as it appears.
func (r *Record) Session(id string) {
	r.mu.Lock()
	first := r.sessionID == "" && id != ""
	if first {
		r.sessionID = id
		r.addActivity("session", "")
	}
	cb := r.onSession
	r.mu.Unlock()
	if first && cb != nil {
		cb(id)
	}
}

func (r *Record) Message() {
	r.mu.Lock()
	r.work.Messages++
	r.addActivity("message", "")
	r.mu.Unlock()
}

func (r *Record) ToolCall(name string) {
	r.mu.Lock()
	r.work.ToolCalls++
	r.addActivity("tool", name)
	r.mu.Unlock()
}

func (r *Record) Turn() {
	r.mu.Lock()
	r.work.Turns++
	r.addActivity("turn", "")
	r.mu.Unlock()
}

// SetTurns records the final turn count Claude Code reports, which wins over the running count.
func (r *Record) SetTurns(n int) {
	r.mu.Lock()
	if n > r.work.Turns {
		r.work.Turns = n
	}
	r.addActivity("result", "")
	r.mu.Unlock()
}

func (r *Record) Usage(u Usage) {
	r.mu.Lock()
	r.usage = u
	r.mu.Unlock()
}

func (r *Record) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Snapshot{
		RunID:     r.runID,
		Attached:  r.attached,
		StartedAt: r.startedAt,
		Work:      r.work,
		Usage:     r.usage,
		SessionID: r.sessionID,
		Activity:  append([]Activity{}, r.activity...),
	}
	if !r.lastOutputAt.IsZero() {
		t := r.lastOutputAt
		s.LastOutputAt = &t
		s.Quiet = r.attached && r.now().Sub(t) >= QuietAfter
	} else {
		s.Quiet = r.attached && r.now().Sub(r.startedAt) >= QuietAfter
	}
	return s
}

// Tracker holds the records of runs that are live in this process.
type Tracker struct {
	mu   sync.RWMutex
	runs map[string]*Record
	Now  func() time.Time
}

func NewTracker() *Tracker { return &Tracker{runs: map[string]*Record{}, Now: time.Now} }

// Start creates the record for a run. onSession, if given, is called once with the session id.
func (t *Tracker) Start(runID string, onSession func(string)) *Record {
	r := &Record{runID: runID, startedAt: t.Now(), onSession: onSession, now: t.Now}
	t.mu.Lock()
	t.runs[runID] = r
	t.mu.Unlock()
	return r
}

// Finish drops the record. The durable outcome lives in the runs table.
func (t *Tracker) Finish(runID string) {
	t.mu.Lock()
	delete(t.runs, runID)
	t.mu.Unlock()
}

func (t *Tracker) Get(runID string) (Snapshot, bool) {
	t.mu.RLock()
	r, ok := t.runs[runID]
	t.mu.RUnlock()
	if !ok {
		return Snapshot{}, false
	}
	return r.Snapshot(), true
}

func (t *Tracker) List() []Snapshot {
	t.mu.RLock()
	recs := make([]*Record, 0, len(t.runs))
	for _, r := range t.runs {
		recs = append(recs, r)
	}
	t.mu.RUnlock()
	out := make([]Snapshot, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Snapshot())
	}
	return out
}
