package guard

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestALoopThatPanicsIsRunAgainAndTheOthersNeverStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var log bytes.Buffer
		told := make(chan Panic, 10)
		g := Guard{Log: slog.New(slog.NewTextHandler(&log, nil)), OnPanic: func(p Panic) { told <- p }}

		var starts, passes atomic.Int32
		var wg sync.WaitGroup
		wg.Go(func() {
			g.Loop(ctx, "bad", func(ctx context.Context) {
				if starts.Add(1) <= 2 {
					var row *struct{ N int }
					_ = row.N
				}
				<-ctx.Done()
			})
		})
		wg.Go(func() {
			g.Loop(ctx, "good", func(ctx context.Context) {
				for ctx.Err() == nil {
					passes.Add(1)
					time.Sleep(time.Second)
				}
			})
		})

		time.Sleep(10 * time.Second)
		synctest.Wait()
		if n := starts.Load(); n != 3 {
			t.Errorf("started %d times, want 3: two panics and the run that lasted", n)
		}
		if n := passes.Load(); n < 9 {
			t.Errorf("the other loop made %d passes in ten seconds", n)
		}
		first, second := <-told, <-told
		if first.Job != "bad" || first.Restart != time.Second || second.Restart != 2*time.Second {
			t.Errorf("told %s in %s, then in %s; want bad in 1s, then in 2s", first.Job, first.Restart, second.Restart)
		}
		if !strings.Contains(string(first.Stack), "guard_test.go") {
			t.Error("the stack does not lead to where it panicked")
		}
		if !strings.Contains(log.String(), "job=bad") {
			t.Errorf("not logged: %s", log.String())
		}
		cancel()
		wg.Wait()
	})
}

func TestTheWaitGrowsToALimitAndStartsOverAfterALongRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waits := make(chan time.Duration, 100)
		g := Guard{Log: slog.New(slog.DiscardHandler), OnPanic: func(p Panic) { waits <- p.Restart }}
		runs := 0
		go g.Loop(ctx, "job", func(context.Context) {
			if runs++; runs == 12 {
				time.Sleep(lastRestart + time.Second)
			}
			panic("again")
		})
		var got []time.Duration
		for len(got) < 12 {
			got = append(got, <-waits)
		}
		if got[0] != firstRestart || got[1] != 2*firstRestart || got[10] != lastRestart {
			t.Errorf("waits = %v", got)
		}
		if got[11] != firstRestart {
			t.Errorf("after a run longer than the limit it waits %s, want %s", got[11], firstRestart)
		}
	})
}

func TestALoopEndsWhenItsJobReturnsOrItsContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := Guard{Log: slog.New(slog.DiscardHandler)}
		runs := 0
		g.Loop(t.Context(), "finished", func(context.Context) { runs++ })
		if runs != 1 {
			t.Errorf("a job that returned ran %d times", runs)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		g.Loop(ctx, "stopped", func(context.Context) { runs++; panic("x") })
		if runs != 2 {
			t.Errorf("a job was run again after its context ended")
		}
	})
}

func TestOnceSaysItPanickedAndNotWhat(t *testing.T) {
	g := Guard{Log: slog.New(slog.DiscardHandler), OnPanic: func(Panic) { panic("the teller too") }}
	err := g.Once("job", func() { panic("a customer's secret") })
	if !errors.Is(err, ErrPanicked) || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v", err)
	}
	if err := g.Once("job", func() {}); err != nil {
		t.Errorf("work that did not panic = %v", err)
	}
	// Longer than the teller needs to panic; surviving it is the test.
	time.Sleep(50 * time.Millisecond)
}
