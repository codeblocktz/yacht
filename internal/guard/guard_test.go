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

func TestOneRecordThatPanicsLeavesTheRestTheirTurn(t *testing.T) {
	var log bytes.Buffer
	told := make(chan Panic, 1)
	g := Guard{Log: slog.New(slog.NewTextHandler(&log, nil)), OnPanic: func(p Panic) { told <- p }}
	broken := errors.New("its own error")
	var did []string
	got := map[string]error{}
	for _, team := range []string{"a", "bad", "failing", "z"} {
		got[team] = g.Each(t.Context(), "metering", team, func() error {
			if team == "bad" {
				panic("a row nobody expected")
			}
			did = append(did, team)
			if team == "failing" {
				return broken
			}
			return nil
		})
	}
	if strings.Join(did, " ") != "a failing z" {
		t.Errorf("did %v, want every record but the bad one", did)
	}
	if got["a"] != nil || got["z"] != nil || got["failing"] != broken || !errors.Is(got["bad"], ErrPanicked) {
		t.Errorf("errors = %v", got)
	}
	if p := <-told; p.Job != "metering" || p.About != "bad" {
		t.Errorf("told of %q about %q, want metering about bad", p.Job, p.About)
	}
	if !strings.Contains(log.String(), "about=bad") {
		t.Errorf("the log does not name the record: %s", log.String())
	}
}

// hangsHere is a name to look for in the log.
func hangsHere(until <-chan struct{}) { <-until }

// lockedWriter is a log a test may read while a loop writes it.
type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestALoopThatHangsIsReportedAndSoIsItsMovingAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var mu sync.Mutex
		var log bytes.Buffer
		var told []Stuck
		g := Guard{Log: slog.New(slog.NewTextHandler(lockedWriter{&mu, &log}, nil)), OnStuck: func(s Stuck) {
			mu.Lock()
			defer mu.Unlock()
			told = append(told, s)
		}}
		after := func(d time.Duration) (stuck []Stuck, logged string) {
			time.Sleep(d)
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			return append(stuck, told...), log.String()
		}
		free := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			g.Loop(ctx, "DNS", func(ctx context.Context) {
				for pass := 0; ctx.Err() == nil; pass++ {
					Alive(ctx, time.Minute)
					if pass == 100 {
						hangsHere(free)
					}
					select {
					case <-ctx.Done():
					case <-time.After(time.Minute):
					}
				}
			})
		}()
		// Working, for far longer than a stuck loop is given.
		stuck, logged := after(99 * time.Minute)
		if len(stuck) != 0 {
			t.Fatalf("a loop that makes its passes was reported: %v", stuck)
		}
		stuck, logged = after(20 * time.Minute)
		if len(stuck) != 1 || stuck[0].Job != "DNS" || stuck[0].Silent < grace {
			t.Fatalf("stuck = %v, want DNS once", stuck)
		}
		if !strings.Contains(logged, "hangsHere") {
			t.Errorf("the log does not say where it hangs: %s", logged)
		}
		stuck, logged = after(20 * time.Minute)
		if len(stuck) != 2 {
			t.Errorf("still stuck, it was told of %d times, want 2", len(stuck))
		}
		close(free)
		stuck, logged = after(time.Hour)
		if len(stuck) != 2 || !strings.Contains(logged, "moving again") {
			t.Errorf("moving again, stuck = %v, log %s", stuck, logged)
		}
		cancel()
		<-done
	})
}

func TestALongPassOverManyRecordsIsNotStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := Guard{Log: slog.New(slog.DiscardHandler), OnStuck: func(s Stuck) { t.Errorf("reported %v", s) }}
		g.Loop(t.Context(), "app reconciler", func(ctx context.Context) {
			Alive(ctx, time.Second)
			for range 100 {
				_ = g.Each(ctx, "app reconciler", "app", func() error { time.Sleep(10 * time.Minute); return nil })
			}
		})
		// Finished, and quiet from here on because it is done.
		time.Sleep(24 * time.Hour)
		synctest.Wait()
	})
}

func TestAJobWaitingToStartAgainIsNotStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		// A grace shorter than the wait before a restart.
		g := Guard{Log: slog.New(slog.DiscardHandler), grace: time.Second, first: time.Hour, last: time.Hour,
			OnStuck: func(s Stuck) { t.Errorf("reported %v", s) }}
		done := make(chan struct{})
		go func() {
			defer close(done)
			g.Loop(ctx, "job", func(ctx context.Context) { Alive(ctx, time.Second); panic("x") })
		}()
		time.Sleep(5 * time.Hour)
		cancel()
		<-done
	})
}
