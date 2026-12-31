// Package guard keeps a panic in background work from ending the process.
//
// A panic nothing recovers ends the whole program, whichever goroutine it was
// in. A request's is recovered by the router; background work has no such
// caller, so one bad row in one job would stop the dashboard, the waker and
// every other job with it — and again on every replica that reads the row.
//
// What it cannot help with: errors the runtime calls fatal, such as two
// goroutines writing one map or running out of memory, still end the process,
// and a job that hangs is not a job that panics.
package guard

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"time"
)

// ErrPanicked is what guarded work failed with. The panic's own words are in
// the log and not here: this may be shown to whoever asked for the work.
var ErrPanicked = errors.New("stopped by an internal error, which has been logged")

const (
	firstRestart = time.Second
	lastRestart  = 5 * time.Minute
)

// Panic is one recovered panic.
type Panic struct {
	// Job is the work it happened in, in a few words.
	Job   string
	Value any
	Stack []byte
	// Restart is how long until the job runs again, 0 for work that is not
	// run again.
	Restart time.Duration
}

// Guard runs background work. Its zero value works, logging to slog's default.
type Guard struct {
	Log *slog.Logger
	// OnPanic is told of each panic after it is logged, on a goroutine of its
	// own: it may be slow, and its own panic is logged and goes no further.
	OnPanic func(Panic)

	// first and last bound the wait before a restart, for a test that cannot
	// wait; 0 is firstRestart and lastRestart.
	first, last time.Duration
}

// Loop runs a job that runs until ctx ends, and starts it again when it
// panics: after a second, then twice as long each time, up to five minutes. A
// job that ran longer than that before it panicked starts over at a second.
// A job that returns has finished, and is not run again.
//
// Loop returns when the job does, so it is called with go.
func (g Guard) Loop(ctx context.Context, job string, run func(context.Context)) {
	first, last := g.first, g.last
	if first <= 0 {
		first = firstRestart
	}
	if last <= 0 {
		last = lastRestart
	}
	wait := first
	for {
		began := time.Now()
		p, panicked := catch(func() { run(ctx) })
		if !panicked {
			return
		}
		if time.Since(began) > last {
			wait = first
		}
		p.Job, p.Restart = job, wait
		g.report(p)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		wait = min(wait*2, last)
	}
}

// catch runs fn and is the panic it ended in, if it did.
func catch(fn func()) (p Panic, panicked bool) {
	defer func() {
		if v := recover(); v != nil {
			p, panicked = Panic{Value: v, Stack: debug.Stack()}, true
		}
	}()
	fn()
	return p, false
}

// Once runs fn, and returns ErrPanicked if it panicked.
func (g Guard) Once(job string, fn func()) error {
	p, panicked := catch(fn)
	if !panicked {
		return nil
	}
	p.Job = job
	g.report(p)
	return ErrPanicked
}

// Go runs fn once on a goroutine of its own. Whatever must happen when fn
// ends, however it ends, is fn's to defer.
func (g Guard) Go(job string, fn func()) {
	go func() { _ = g.Once(job, fn) }()
}

// Recovered reports a panic the caller recovered itself, because it has
// something to put right, and returns ErrPanicked. Called from the deferred
// function, so the stack still leads to the panic.
func (g Guard) Recovered(job string, value any) error {
	g.report(Panic{Job: job, Value: value, Stack: debug.Stack()})
	return ErrPanicked
}

func (g Guard) report(p Panic) {
	log := g.Log
	if log == nil {
		log = slog.Default()
	}
	attrs := []any{slog.String("job", p.Job), slog.Any("panic", p.Value), slog.String("stack", string(p.Stack))}
	if p.Restart > 0 {
		attrs = append(attrs, slog.Duration("restarts_in", p.Restart))
	}
	log.Error("background work panicked", attrs...)
	if g.OnPanic == nil {
		return
	}
	go func() {
		defer func() {
			if v := recover(); v != nil {
				log.Error("telling of a panic panicked", slog.String("job", p.Job), slog.Any("panic", v))
			}
		}()
		g.OnPanic(p)
	}()
}
