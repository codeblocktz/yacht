package guard

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrHeldBack is what Each returns for a record it did not run: the last run
// panicked, and its wait is not over. Nothing was done for the record, and
// nothing is logged here, since the panic was; a caller that goes round every
// few seconds passes over it in silence too.
var ErrHeldBack = errors.New("held back for a while after an internal error, which has been logged")

// holds is the records of a loop that panicked, and until when each is held
// back. It belongs to the loop, not to the Guard: what comes round again by
// itself is what has to be slowed, and a person pressing a button is not.
type holds struct {
	mu sync.Mutex
	of map[record]hold
}

type record struct{ job, about string }

type hold struct {
	until time.Time
	wait  time.Duration
}

// holdsKept is how long a hold that is over is remembered for a record that
// has not come round again: a deleted app's would otherwise be kept for ever.
const holdsKept = time.Hour

// holdsOf is the holds of the loop ctx came from, nil in work no Loop runs.
func holdsOf(ctx context.Context) *holds {
	if p, ok := ctx.Value(pulseKey{}).(*pulse); ok {
		return &p.holds
	}
	return nil
}

func (h *holds) heldBack(r record) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return time.Now().Before(h.of[r].until)
}

// panicked holds a record back, twice as long as the last time, and says for
// how long; 0 in work no Loop runs, where nothing is held.
func (h *holds) panicked(r record, first, last time.Duration) time.Duration {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for k, old := range h.of {
		if now.Sub(old.until) > holdsKept {
			delete(h.of, k)
		}
	}
	if h.of == nil {
		h.of = map[record]hold{}
	}
	wait := min(max(h.of[r].wait*2, first), last)
	h.of[r] = hold{until: now.Add(wait), wait: wait}
	return wait
}

func (h *holds) forget(r record) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.of, r)
}
