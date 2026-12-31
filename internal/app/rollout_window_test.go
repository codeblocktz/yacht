package app

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/codeblocktz/yacht/internal/orchestrator"
)

// clockedOrchestrator says how a rollout is by how long ago it began, and
// takes a moment to answer, as a cluster does.
type clockedOrchestrator struct {
	*orchestrator.Noop
	began   time.Time
	release uuid.UUID
	at      func(time.Duration) orchestrator.AppStatus
	slow    func(time.Duration) time.Duration
}

func (o clockedOrchestrator) AppStatus(ctx context.Context, _ orchestrator.Ref) (orchestrator.AppStatus, error) {
	took := 5 * time.Millisecond
	if o.slow != nil {
		took = o.slow(time.Since(o.began))
	}
	select {
	case <-ctx.Done():
		return orchestrator.AppStatus{}, ctx.Err()
	case <-time.After(took):
	}
	status := o.at(time.Since(o.began))
	status.ReleaseID, status.ConfigVersion = o.release.String(), 1
	return status, nil
}

// verifiedAt watches a rollout with a budget of thirty seconds, first looked
// at so long after it began, and returns what was decided, and when.
func verifiedAt(
	from time.Duration, at func(time.Duration) orchestrator.AppStatus, slow func(time.Duration) time.Duration,
) (error, time.Duration) {
	release, active := uuid.New(), uuid.New()
	o := clockedOrchestrator{Noop: orchestrator.NewNoop(), began: time.Now(), release: release, at: at, slow: slow}
	s := &Service{orch: o, log: slog.New(slog.DiscardHandler), opts: Options{
		RolloutTimeout: 10 * time.Minute, RolloutPollInterval: time.Second, RolloutSettle: DefaultRolloutSettle,
	}}
	time.Sleep(from)
	err := s.verifyRecoveredRollout(context.Background(), App{Name: "web", ActiveReleaseID: &active},
		release, 1, o.began, 30*time.Second, readiness{port: 8080})
	return err, time.Since(o.began)
}

func pendingStatus() orchestrator.AppStatus {
	return orchestrator.AppStatus{Phase: orchestrator.PhasePending, Generation: 2, ObservedGeneration: 2, Desired: 1, Updated: 1}
}

// The replica running a deploy dies, and another takes it over when its lease
// runs out: thirty seconds on, which is just when an app with a healthcheck
// timeout of thirty seconds is out of time. The version had been up all along.
// It was said never to have answered, and the one before was put back in its
// place, as there was no look left at the end of the settle window.
func TestAVersionThatIsUpPassesWheneverItIsTakenOver(t *testing.T) {
	for from := 27 * time.Second; from <= 32*time.Second; from += 50 * time.Millisecond {
		t.Run(from.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// A replica's first look opens a connection, and is its slowest.
				slow := func(at time.Duration) time.Duration {
					if at < from+500*time.Millisecond {
						return 20 * time.Millisecond
					}
					return 5 * time.Millisecond
				}
				err, _ := verifiedAt(from, func(time.Duration) orchestrator.AppStatus { return healthyStatus(0) }, slow)
				if err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// A version up in the last moment of its budget is up in time, and is watched
// for the whole settle window like any other.
func TestAVersionUpAtTheLastMomentIsWatchedForItsWholeWindow(t *testing.T) {
	const up = 28500 * time.Millisecond
	upThen := func(then func(time.Duration) orchestrator.AppStatus) func(time.Duration) orchestrator.AppStatus {
		return func(at time.Duration) orchestrator.AppStatus {
			if at < up {
				return pendingStatus()
			}
			return then(at)
		}
	}
	// The look that finds it up is the one at 29 seconds; the cluster is a
	// little slower on some looks than others.
	slow := func(at time.Duration) time.Duration {
		if at > 28900*time.Millisecond && at < 29500*time.Millisecond {
			return 300 * time.Millisecond
		}
		return 5 * time.Millisecond
	}
	t.Run("and stays up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			err, took := verifiedAt(0, upThen(func(time.Duration) orchestrator.AppStatus { return healthyStatus(0) }), slow)
			if err != nil || took < up+DefaultRolloutSettle {
				t.Errorf("decided after %s: %v, want it passed once its window was over", took, err)
			}
		})
	})
	t.Run("and crashes at the end of it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			err, _ := verifiedAt(0, upThen(func(at time.Duration) orchestrator.AppStatus {
				if at > 38500*time.Millisecond {
					return crashedStatus(1, "code 9 (Error)")
				}
				return healthyStatus(0)
			}), slow)
			if err == nil || !strings.Contains(err.Error(), "restarted") {
				t.Errorf("got %v, want it failed, saying it restarted", err)
			}
		})
	})
	t.Run("and stops answering", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			err, took := verifiedAt(0, upThen(func(at time.Duration) orchestrator.AppStatus {
				if at > 35*time.Second {
					return pendingStatus()
				}
				return healthyStatus(0)
			}), slow)
			if err == nil || !strings.Contains(err.Error(), "never answered on port 8080 within the healthcheck timeout of 30s") {
				t.Errorf("got %v, want it out of time", err)
			}
			if took > 45*time.Second {
				t.Errorf("given up on after %s", took)
			}
		})
	})
}

// One that is never up is given up on when its budget and the window are over,
// and one first up after its budget is too late.
func TestAVersionNotUpInTimeStillFails(t *testing.T) {
	for name, at := range map[string]func(time.Duration) orchestrator.AppStatus{
		"never up": func(time.Duration) orchestrator.AppStatus { return pendingStatus() },
		"up late": func(at time.Duration) orchestrator.AppStatus {
			if at < 33*time.Second {
				return pendingStatus()
			}
			return healthyStatus(0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err, took := verifiedAt(0, at, nil)
				if err == nil || !strings.Contains(err.Error(), "never answered on port 8080") {
					t.Errorf("got %v, want it out of time", err)
				}
				if took > 41*time.Second {
					t.Errorf("given up on after %s, want no more than its budget and the window", took)
				}
			})
		})
	}
}
