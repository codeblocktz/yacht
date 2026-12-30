// Package guard keeps a panic in background work from ending the process.
//
// A panic nothing recovers ends the whole program, whichever goroutine it was
// in. A request's is recovered by the router; background work has no such
// caller, so one bad row in one job would stop the dashboard, the waker and
// every other job with it — and again on every replica that reads the row.
//
// What it cannot help with: errors the runtime calls fatal, such as two
// goroutines writing one map or running out of memory, still end the process.
//
// Two more things keep one failure to itself. Each runs one record of a
// job's work, so that one bad row does not cost the rows after it their turn.
// And a loop says it is Alive on every pass, so that one that hangs, which is
// no panic and logs nothing, is noticed.
package guard

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"runtime/pprof"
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
	Job string
	// About is the record it was on, where the work goes record by record.
	About string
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
	// OnStuck is told of a loop that has gone quiet (see Alive), after it is
	// logged, and again each time it has for as long once more. On a
	// goroutine of its own, as OnPanic is.
	OnStuck func(Stuck)

	// first and last bound the wait before a restart, for a test that cannot
	// wait; 0 is firstRestart and lastRestart.
	first, last time.Duration
	// grace is how long past its word a loop is stuck; 0 is the const.
	grace time.Duration
}

func (g Guard) log() *slog.Logger {
	if g.Log == nil {
		return slog.Default()
	}
	return g.Log
}

// Loop runs a job that runs until ctx ends, and starts it again when it
// panics: after a second, then twice as long each time, up to five minutes. A
// job that ran longer than that before it panicked starts over at a second.
// A job that returns has finished, and is not run again.
//
// Loop returns when the job does, so it is called with go.
func (g Guard) Loop(ctx context.Context, job string, run func(context.Context)) {
	first, last := g.waits()
	alive := &pulse{g: g, ctx: ctx, job: job, grace: g.grace}
	if alive.grace <= 0 {
		alive.grace = grace
	}
	ctx = context.WithValue(ctx, pulseKey{}, alive)
	wait := first
	for {
		began := time.Now()
		p, panicked := catch(func() { pprof.Do(ctx, pprof.Labels(jobLabel, job), run) })
		alive.rest()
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

// waits is the first and the longest wait after a panic.
func (g Guard) waits() (first, last time.Duration) {
	first, last = g.first, g.last
	if first <= 0 {
		first = firstRestart
	}
	if last <= 0 {
		last = lastRestart
	}
	return first, last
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

// Each runs fn for one record of a job's work, and is its error, or
// ErrPanicked: the caller logs the first and goes on to the next record
// either way. The loop the job runs in is Alive once it is done, so a pass
// over many records is not taken for a stuck one.
//
// In a Loop, a record that panicked is held back before it is run again: a
// second, then twice as long each time, up to five minutes, and forgotten once
// it runs without a panic. Until then Each returns ErrHeldBack and does
// nothing. An error is no panic, and holds nothing back.
//
// about names the record, for a person and as what is held back: two records
// of a job, or two things done to one, must not share it.
func (g Guard) Each(ctx context.Context, job, about string, fn func() error) (err error) {
	defer still(ctx)
	held, r := holdsOf(ctx), record{job, about}
	if held.heldBack(r) {
		return ErrHeldBack
	}
	p, panicked := catch(func() { err = fn() })
	if !panicked {
		held.forget(r)
		return err
	}
	p.Job, p.About = job, about
	first, last := g.waits()
	if wait := held.panicked(r, first, last); wait > 0 {
		g.report(p, slog.Duration("held_back", wait))
	} else {
		g.report(p)
	}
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

func (g Guard) report(p Panic, more ...any) {
	log := g.log()
	attrs := []any{slog.String("job", p.Job), slog.Any("panic", p.Value), slog.String("stack", string(p.Stack))}
	attrs = append(attrs, more...)
	if p.About != "" {
		attrs = append(attrs, slog.String("about", p.About))
	}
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
