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
}

func (o *panickingOrchestrator) ApplyApp(ctx context.Context, spec orchestrator.AppSpec) error {
	if o.apply {
		panic("a nil the apply did not expect")
	}
	return o.recordingOrchestrator.ApplyApp(ctx, spec)
}

func (o *panickingOrchestrator) AppStatus(ctx context.Context, ref orchestrator.Ref) (orchestrator.AppStatus, error) {
	if o.status {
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
