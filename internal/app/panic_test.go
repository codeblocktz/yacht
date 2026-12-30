package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/codeblocktz/yacht/internal/guard"
	"github.com/codeblocktz/yacht/internal/orchestrator"
	"github.com/codeblocktz/yacht/internal/store/dbgen"
)

// panickingOrchestrator panics where a test says to.
type panickingOrchestrator struct {
	*recordingOrchestrator
	apply, status bool
	// only confines it to one app's name; empty is every app.
	only string
	// asked is the apps whose status was read.
	asked map[string]bool
}

func (o *panickingOrchestrator) ApplyApp(ctx context.Context, spec orchestrator.AppSpec) error {
	if o.apply {
		panic("a nil the apply did not expect")
	}
	return o.recordingOrchestrator.ApplyApp(ctx, spec)
}

func (o *panickingOrchestrator) AppStatus(ctx context.Context, ref orchestrator.Ref) (orchestrator.AppStatus, error) {
	if o.asked != nil {
		o.asked[string(ref.Owner)+"/"+ref.Name] = true
	}
	if o.status && (o.only == "" || o.only == ref.Name) {
		panic("a nil the status did not expect")
	}
	return o.recordingOrchestrator.AppStatus(ctx, ref)
}

// A deploy that panics fails, once and for good. Left claimed, it would be
// claimed again when its lease ran out, and panic again, for ever; and the app
// would take no other deploy meanwhile.
func TestADeployThatPanicsFailsAndTheNextOneRuns(t *testing.T) {
	for _, stage := range []string{OperationApplying, OperationVerifying} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			told := make(chan guard.Panic, 4)
			s, rec, pool := testService(t, Options{OnPanic: func(p guard.Panic) { told <- p }})
			ownerID := owner(t, s, pool, "panic-"+stage)
			a, err := createAndDeploy(t, s, ctx, ownerID, CreateInput{
				Name: "web", Image: "nginx:1.27", Replicas: 1, Port: 8080,
			})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			live := *a.ActiveReleaseID

			orch := &panickingOrchestrator{recordingOrchestrator: rec}
			s.orch = orch
			if err := s.Redeploy(ctx, ownerID, "web"); err != nil {
				t.Fatalf("redeploy: %v", err)
			}
			op, err := s.liveOperation(ctx, a)
			if err != nil {
				t.Fatal(err)
			}
			if op, err = s.claimOperation(ctx, ownerID, op.ID); err != nil {
				t.Fatal(err)
			}
			orch.apply, orch.status = stage == OperationApplying, stage == OperationVerifying
			if err := s.executeOperation(ctx, op); !errors.Is(err, guard.ErrPanicked) {
				t.Fatalf("execute = %v, want ErrPanicked", err)
			}
			row, err := s.q.GetDeploymentOperation(ctx, dbgen.GetDeploymentOperationParams{OwnerID: ownerID, ID: op.ID})
			if err != nil {
				t.Fatal(err)
			}
			if row.Status != OperationFailed || row.Checkpoint != stage || row.Message != guard.ErrPanicked.Error() {
				t.Errorf("the deploy is %s at %s, %q; want failed at %s", row.Status, row.Checkpoint, row.Message, stage)
			}
			select {
			case p := <-told:
				if p.Job != "deploy" {
					t.Errorf("told of %q", p.Job)
				}
			case <-time.After(5 * time.Second):
				t.Error("nobody was told")
			}

			orch.apply, orch.status = false, false
			got, err := s.Get(ctx, ownerID, "web")
			if err != nil {
				t.Fatal(err)
			}
			if got.ActiveReleaseID == nil || *got.ActiveReleaseID != live {
				t.Error("the release that was live is not any more")
			}
			if err := s.Redeploy(ctx, ownerID, "web"); err != nil {
				t.Fatalf("the next deploy was refused: %v", err)
			}
			if err := executeNamedOperation(s, ctx, ownerID, "web"); err != nil {
				t.Fatalf("the next deploy: %v", err)
			}
		})
	}
}

// Reading a status is done beside the page that asked, where nothing would
// recover it. The page loses the status and not the process.
func TestAStatusThatPanicsIsUnknown(t *testing.T) {
	ctx := context.Background()
	s, rec, pool := testService(t, Options{})
	ownerID := owner(t, s, pool, "panic-status")
	if _, err := createAndDeploy(t, s, ctx, ownerID, CreateInput{
		Name: "web", Image: "nginx:1.27", Replicas: 1, Port: 8080,
	}); err != nil {
		t.Fatal(err)
	}
	s.orch = &panickingOrchestrator{recordingOrchestrator: rec, status: true}
	a, err := s.Get(ctx, ownerID, "web")
	if err != nil || a.StatusKnown {
		t.Errorf("Get = known %v, %v; want the app, its status unknown", a.StatusKnown, err)
	}
	if apps, err := s.List(ctx, ownerID); err != nil || len(apps) != 1 {
		t.Errorf("List = %d apps, %v", len(apps), err)
	}
}

type panickingWaker struct{ *sleepyOrchestrator }

func (panickingWaker) ApplyApp(context.Context, orchestrator.AppSpec) error {
	panic("a nil the wake did not expect")
}

// Every request waiting on a wake shares it, so one that panics has to answer
// them all, and leave the app one that can be woken.
func TestAWakeThatPanicsAnswersWhoeverWaits(t *testing.T) {
	ctx := context.Background()
	s, orch, pool := sleepService(t, Options{Waker: testWaker})
	id := owner(t, s, pool, "panic-wake")
	a := sleepyApp(t, s, id, "panic-wake")
	if err := s.SleepNow(ctx, id, a.Name); err != nil {
		t.Fatal(err)
	}
	asleep := mustGet(t, s, id, a.Name)
	s.orch = panickingWaker{orch}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.WakeForRequest(bounded, asleep); !errors.Is(err, guard.ErrPanicked) {
		t.Fatalf("the wake = %v, want ErrPanicked", err)
	}
	s.wakeWG.Wait()

	s.orch = orch
	if err := s.Wake(ctx, id, a.Name); err != nil {
		t.Fatalf("waking it by hand after: %v", err)
	}
}

// One app nothing can be read of must not leave the apps after it, whoever
// they belong to, unlooked at on every pass.
func TestAnAppThatPanicsTheReconcilerLeavesTheRestTheirTurn(t *testing.T) {
	ctx := context.Background()
	told := make(chan guard.Panic, 64)
	s, rec, pool := testService(t, Options{OnPanic: func(p guard.Panic) {
		select {
		case told <- p:
		default:
		}
	}})
	ownerID := owner(t, s, pool, "panic-reconcile")
	for _, name := range []string{"aaa", "bad", "zzz"} {
		if _, err := createAndDeploy(t, s, ctx, ownerID, CreateInput{
			Name: name, Image: "nginx:1.27", Replicas: 1, Port: 8080,
		}); err != nil {
			t.Fatal(err)
		}
	}
	orch := &panickingOrchestrator{recordingOrchestrator: rec, status: true, only: "bad", asked: map[string]bool{}}
	s.orch = orch
	if err := s.ReconcileApps(ctx); err != nil {
		t.Fatalf("ReconcileApps = %v", err)
	}
	for _, name := range []string{"aaa", "bad", "zzz"} {
		if !orch.asked[ownerID+"/"+name] {
			t.Errorf("%s was not looked at", name)
		}
	}
	select {
	case p := <-told:
		if p.Job != "app reconciler" || p.About != "bad" {
			t.Errorf("told of %q about %q", p.Job, p.About)
		}
	case <-time.After(5 * time.Second):
		t.Error("nobody was told")
	}
}

// A waiting push that cannot be admitted waits by itself: the ones queued
// after it, other teams' among them, are deployed in the same pass.
func TestAWaitingPushThatPanicsDoesNotHoldUpTheOthers(t *testing.T) {
	ctx := context.Background()
	s, first, bad, badSecret := hookFixture(t, "panic-push")
	good, err := s.Create(ctx, first, CreateInput{
		Name: "good", Source: SourceGit, Replicas: 1, Port: 8080,
		Repo: Repo{URL: "https://github.com/example/api", Branch: "main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	goodSecret, err := s.EnableGitHook(ctx, first, good.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Redeploy(ctx, first, bad.Name); err != nil {
		t.Fatal(err)
	}
	// The bad one is first in the queue.
	for _, p := range []struct {
		app    App
		secret string
	}{{bad, badSecret}, {good, goodSecret}} {
		if result, err := s.DeliverPush(ctx, p.app.ID, signedPush(p.secret, "push", "refs/heads/main", sha)); err != nil {
			t.Fatalf("push to %s: %q, %v", p.app.Name, result, err)
		}
		if err := s.CancelLiveDeployment(ctx, first, p.app.Name); err != nil {
			t.Fatal(err)
		}
	}
	asked := 0
	s.opts.Admit = func(_ context.Context, r AdmitRequest) error {
		if r.AppID == bad.ID {
			asked++
			panic("a nil the admission did not expect")
		}
		return nil
	}
	for range 3 {
		if err := s.admitPendingPushes(ctx); err != nil {
			t.Fatalf("admitPendingPushes = %v", err)
		}
	}
	if got := liveTriggerOf(t, s, first, good.Name); got != "push:0123456" {
		t.Errorf("the push behind the bad one: its live deploy is %q", got)
	}
	if hook, _ := s.GitHook(ctx, first, bad.Name); !hook.Pending {
		t.Error("the push that panicked was lost")
	}
	if asked != 1 {
		t.Errorf("it was tried %d times in three passes, want once: it waits longer each time", asked)
	}
}
