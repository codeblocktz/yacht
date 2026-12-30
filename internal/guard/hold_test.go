package guard

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// passes runs a job that does one record every second for as long as given, and
// is what each pass got and when.
type pass struct {
	at  time.Duration
	err error
}

func passes(t *testing.T, g Guard, long time.Duration, about string, fn func() error) (all []pass) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), long)
	defer cancel()
	began := time.Now()
	g.Loop(ctx, "job", func(ctx context.Context) {
		for ctx.Err() == nil {
			at := time.Since(began)
			all = append(all, pass{at, g.Each(ctx, "job", about, fn)})
			time.Sleep(time.Second)
		}
	})
	return all
}

func ran(all []pass) (at []time.Duration) {
	for _, p := range all {
		if !errors.Is(p.err, ErrHeldBack) {
			at = append(at, p.at)
		}
	}
	return at
}

func TestARecordThatPanicsIsHeldBackLongerEachTimeUpToALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		// The zero value but for its log: the hold is not in the Guard.
		g := Guard{Log: slog.New(slog.NewTextHandler(&log, nil))}
		all := passes(t, g, time.Hour, "bad", func() error { panic("again") })
		at := ran(all)
		if want := []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second}; !slices.Equal(at[:5], want) {
			t.Errorf("it ran at %v, want %v first", at[:5], want)
		}
		if n := len(at); at[n-1]-at[n-2] != lastRestart {
			t.Errorf("at last it ran %s apart, want %s", at[n-1]-at[n-2], lastRestart)
		}
		for _, p := range all {
			if !errors.Is(p.err, ErrPanicked) && !errors.Is(p.err, ErrHeldBack) {
				t.Fatalf("at %s = %v: a record not done must say so", p.at, p.err)
			}
			if errors.Is(p.err, ErrPanicked) && errors.Is(p.err, ErrHeldBack) {
				t.Fatal("the two cannot be told apart")
			}
		}
		if lines := strings.Count(log.String(), "\n"); lines != len(at) {
			t.Errorf("%d lines logged for %d panics in %d passes: being held back is not to be logged", lines, len(at), len(all))
		}
		if !strings.Contains(log.String(), "held_back=5m0s") {
			t.Error("the log does not say for how long it is held back")
		}
	})
}

func TestAHoldIsForgottenOnceTheRecordRunsWithoutAPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := 0
		broken := errors.New("its own error")
		all := passes(t, Guard{Log: slog.New(slog.DiscardHandler)}, 20*time.Second, "bad", func() error {
			// Panics three times, fails once, and panics from then on.
			if n++; n == 4 {
				return broken
			}
			panic("again")
		})
		at := ran(all)
		// Held 1, 2 and 4 seconds; run at once after its own error; then 1 again.
		want := []time.Duration{0, 1 * time.Second, 3 * time.Second, 7 * time.Second, 8 * time.Second, 9 * time.Second, 11 * time.Second}
		if !slices.Equal(at[:len(want)], want) {
			t.Errorf("it ran at %v, want %v", at, want)
		}
	})
}

func TestAnErrorHoldsNothingBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broken := errors.New("its own error")
		for _, p := range passes(t, Guard{}, time.Minute, "failing", func() error { return broken }) {
			if p.err != broken {
				t.Fatalf("at %s = %v, want its own error on every pass", p.at, p.err)
			}
		}
	})
}

func TestOneRecordHeldBackHoldsNoOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := Guard{Log: slog.New(slog.DiscardHandler)}
		bad := func() error { panic("x") }
		good := func() error { return nil }
		g.Loop(t.Context(), "loop", func(ctx context.Context) {
			_ = g.Each(ctx, "job", "web of team a", bad)
			if err := g.Each(ctx, "job", "web of team a", good); !errors.Is(err, ErrHeldBack) {
				t.Errorf("the record that panicked = %v, want held back", err)
			}
			if err := g.Each(ctx, "job", "web of team b", good); err != nil {
				t.Errorf("another record = %v", err)
			}
			if err := g.Each(ctx, "another job", "web of team a", good); err != nil {
				t.Errorf("the record in another job = %v", err)
			}
		})
	})
}

// What a person asks for runs when they ask, whatever it did last time. So does
// a pass a test or a tool runs by itself.
func TestNothingIsHeldBackOutsideALoop(t *testing.T) {
	g := Guard{Log: slog.New(slog.DiscardHandler)}
	for range 3 {
		if err := g.Each(t.Context(), "job", "bad", func() error { panic("x") }); !errors.Is(err, ErrPanicked) {
			t.Fatalf("Each = %v, want ErrPanicked every time", err)
		}
	}
}

// A loop that panics outside its records is run again, and what it held back
// stays held back: started over, a bad record would run at the loop's pace.
func TestAHoldOutlivesTheLoopStartingAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := Guard{Log: slog.New(slog.DiscardHandler)}
		runs, starts := 0, 0
		g.Loop(t.Context(), "loop", func(ctx context.Context) {
			starts++
			for range 4 {
				_ = g.Each(ctx, "job", "bad", func() error { runs++; panic("x") })
				time.Sleep(time.Second)
			}
			// Now held for 4 seconds, since the third second.
			if starts == 1 {
				panic("the loop itself")
			}
		})
		if starts != 2 || runs != 4 {
			t.Errorf("%d starts and %d runs, want 2 and 4", starts, runs)
		}
	})
}

// A deleted app's hold is not kept for ever.
func TestAHoldNobodyComesBackForIsForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var h holds
		h.panicked(record{"job", "deleted"}, time.Second, time.Minute)
		time.Sleep(holdsKept + time.Minute)
		h.panicked(record{"job", "another"}, time.Second, time.Minute)
		if _, kept := h.of[record{"job", "deleted"}]; kept || len(h.of) != 1 {
			t.Errorf("held = %v", h.of)
		}
	})
}

func waitsWithAStackOfItsOwn(depth int, until <-chan struct{}) {
	if depth > 0 {
		waitsWithAStackOfItsOwn(depth-1, until)
		return
	}
	<-until
}

// The report of a stuck loop is cut at a length. What is cut must be the
// deploys it started, and never where the loop itself hangs.
func TestAStuckLoopsOwnStackComesFirst(t *testing.T) {
	free := make(chan struct{})
	started := make(chan struct{})
	done := make(chan struct{})
	const job = "a loop with many children"
	go func() {
		defer close(done)
		Guard{}.Loop(context.Background(), job, func(context.Context) {
			for i := range 40 {
				go waitsWithAStackOfItsOwn(i+5, free)
			}
			close(started)
			hangsHere(free)
		})
	}()
	<-started
	defer func() { close(free); <-done }()
	for range 100 {
		if s := stacks(job); strings.Contains(s, "waitsWithAStackOfItsOwn") {
			first, _, _ := strings.Cut(s, "\n\n")
			if !strings.Contains(first, "hangsHere") {
				t.Errorf("the first stack is not the loop's own: %s", first)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the goroutines it started are not in the report")
}
