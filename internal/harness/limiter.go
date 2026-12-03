package harness

import (
	"context"
	"sync"
)

// Limiter caps how many harness processes run at once across every Daftpunk service, and makes
// new runs wait on the Gate first. The cap can change while runs are live; lowering it never
// stops a running process, it only delays new ones.
type Limiter struct {
	gate *Gate

	mu      sync.Mutex
	max     int
	inUse   int
	changed chan struct{}
}

func NewLimiter(max int, gate *Gate) *Limiter {
	if max < 1 {
		max = 1
	}
	return &Limiter{gate: gate, max: max, changed: make(chan struct{})}
}

func (l *Limiter) Resize(max int) {
	if max < 1 {
		max = 1
	}
	l.mu.Lock()
	l.max = max
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
}

func (l *Limiter) Stats() (inUse, max int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inUse, l.max
}

func (l *Limiter) Gate() *Gate { return l.gate }

// Acquire waits for the gate and then for a free slot. onGateHeld runs once if the plan limit
// or overage guard made the run wait. The returned release must be called exactly once.
func (l *Limiter) Acquire(ctx context.Context, onGateHeld func(GateState)) (release func(), err error) {
	if onGateHeld != nil {
		var heldOnce sync.Once
		inner := onGateHeld
		onGateHeld = func(st GateState) { heldOnce.Do(func() { inner(st) }) }
	}
	for {
		if l.gate != nil {
			if err := l.gate.Wait(ctx, onGateHeld); err != nil {
				return nil, err
			}
		}
		l.mu.Lock()
		if l.inUse < l.max {
			l.inUse++
			l.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					l.mu.Lock()
					l.inUse--
					close(l.changed)
					l.changed = make(chan struct{})
					l.mu.Unlock()
				})
			}, nil
		}
		ch := l.changed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		}
	}
}
