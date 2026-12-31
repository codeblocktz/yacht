package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
		if p.Job != "app reconciler" || p.About != "bad of team "+ownerID {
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

type panickingImages struct {
	stubImages
	broken *bool
}

func (p panickingImages) ImageFor(ctx context.Context, owner, app, revision string) (string, error) {
	if *p.broken {
		panic("a nil the image's name did not expect")
	}
	return p.stubImages.ImageFor(ctx, owner, app, revision)
}

// A build that panics before it is recorded has no Job and no row, so nothing
// but this ends its deploy: queued again when its lease ran out, it would be
// claimed and panic again for ever, in one of the install's few build slots.
func TestABuildThatPanicsBeforeItIsRecordedFailsAndTheNextOneRuns(t *testing.T) {
	ctx := context.Background()
	s, ownerID, a, _ := hookFixture(t, "panic-build")
	broken := true
	s.images = panickingImages{broken: &broken}
	if err := s.Redeploy(ctx, ownerID, a.Name); err != nil {
		t.Fatal(err)
	}
	op, err := s.liveOperation(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := executeLiveOperation(s, ctx, a); !errors.Is(err, guard.ErrPanicked) {
		t.Fatalf("the build = %v, want ErrPanicked", err)
	}
	row, err := s.q.GetDeploymentOperation(ctx, dbgen.GetDeploymentOperationParams{OwnerID: ownerID, ID: op.ID})
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != OperationFailed || row.Checkpoint != OperationBuilding || row.Message != guard.ErrPanicked.Error() {
		t.Errorf("the deploy is %s at %s, %q; want failed at building", row.Status, row.Checkpoint, row.Message)
	}
	broken = false
	if err := s.Redeploy(ctx, ownerID, a.Name); err != nil {
		t.Errorf("the next deploy was refused: %v", err)
	}
}

type panickingBuilder struct{ stubBuilder }

func (*panickingBuilder) Build(context.Context, orchestrator.BuildRequest) (orchestrator.BuildResult, error) {
	panic("a nil after the job was made")
}

// One that panics once it is recorded may have a Job in the cluster, which
// goes on without this process. The reconciler asks after it, and it is not
// for this process to say it failed.
func TestABuildThatPanicsOnceItIsRecordedIsLeftToTheReconciler(t *testing.T) {
	ctx := context.Background()
	s, ownerID, a, _ := hookFixture(t, "panic-build-recorded")
	s.builder = &panickingBuilder{}
	if err := s.Redeploy(ctx, ownerID, a.Name); err != nil {
		t.Fatal(err)
	}
	if err := executeLiveOperation(s, ctx, a); !errors.Is(err, guard.ErrPanicked) {
		t.Fatalf("the build = %v, want ErrPanicked", err)
	}
	op, err := s.liveOperation(ctx, a)
	if err != nil || op.Checkpoint != OperationBuilding {
		t.Errorf("the deploy is %+v, %v; want it live, at building", op, err)
	}
}

type panickingManifests struct{ asked int }

func (m *panickingManifests) ResolveDigest(context.Context, string) (string, error) {
	m.asked++
	panic("a nil the registry's answer did not expect")
}

// A build that is over and cannot be settled without a panic fails, once. Its
// deploy would otherwise panic on every pass, and the app take no other.
func TestABuildThatPanicsWhenSettledFailsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		// recorded is a worker having written that the build succeeded;
		// otherwise its row says it runs, and its Job has finished.
		recorded bool
	}{{"its result recorded", true}, {"its result not recorded", false}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			builder := &stubBuilder{state: orchestrator.BuildState{Found: true, Done: true}}
			s, _, pool := testService(t, Options{Builder: builder, Images: stubImages{}})
			ownerID := owner(t, s, pool, "panic-settle")
			a, err := createAndDeploy(t, s, ctx, ownerID, CreateInput{
				Name: "web", Image: "nginx:alpine", Replicas: 1, Port: 80,
			})
			if err != nil {
				t.Fatal(err)
			}
			var op Operation
			if tc.recorded {
				op, _ = settledBuildOperation(t, s, ownerID, a, BuildSucceeded, "", orchestrator.BuildResult{})
			} else {
				op, _ = interruptedOperationBuild(t, s, ownerID, a)
				if err := s.reclaimOperations(ctx); err != nil {
					t.Fatal(err)
				}
			}
			manifests := &panickingManifests{}
			s.manifests = manifests
			for range 3 {
				if err := s.ReconcileBuilds(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if manifests.asked != 1 {
				t.Errorf("it panicked %d times in three passes, want once", manifests.asked)
			}
			row, err := s.q.GetDeploymentOperation(ctx, dbgen.GetDeploymentOperationParams{OwnerID: ownerID, ID: op.ID})
			if err != nil {
				t.Fatal(err)
			}
			if row.Status != OperationFailed || row.Message != guard.ErrPanicked.Error() {
				t.Errorf("the deploy is %s, %q; want failed", row.Status, row.Message)
			}
			if err := s.Redeploy(ctx, ownerID, "web"); err != nil {
				t.Errorf("the next deploy was refused: %v", err)
			}
		})
	}
}

type panickingBuildState struct{ stubBuilder }

func (*panickingBuildState) BuildState(context.Context, string) (orchestrator.BuildState, error) {
	panic("a nil the job's state did not expect")
}

// A panic while asking after a build's Job says nothing about the Job, which
// may be building still. Only one older than any deploy may be is given up on.
func TestABuildWhoseStateCannotBeReadIsFailedOnlyOnceItIsOver(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{Builder: &panickingBuildState{}, Images: stubImages{}})
	ownerID := owner(t, s, pool, "panic-build-state")
	a, err := createAndDeploy(t, s, ctx, ownerID, CreateInput{Name: "web", Image: "nginx:alpine", Replicas: 1, Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	op, build := interruptedOperationBuild(t, s, ownerID, a)
	if err := s.reclaimOperations(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		age  time.Duration
		want string
	}{{deployTimeout - 5*time.Minute, OperationQueued}, {deployTimeout + time.Minute, OperationFailed}} {
		if _, err := pool.Exec(ctx, `UPDATE builds SET started_at = now() - make_interval(secs => $2) WHERE id = $1`,
			build.ID, tc.age.Seconds()); err != nil {
			t.Fatal(err)
		}
		if err := s.ReconcileBuilds(ctx); err != nil {
			t.Fatal(err)
		}
		row, err := s.q.GetDeploymentOperation(ctx, dbgen.GetDeploymentOperationParams{OwnerID: ownerID, ID: op.ID})
		if err != nil {
			t.Fatal(err)
		}
		if row.Status != tc.want {
			t.Errorf("started %s ago, its deploy is %s, want %s", tc.age, row.Status, tc.want)
		}
	}
}

// waitingPush is an app with a push waiting and nothing live in front of it.
func waitingPush(t *testing.T, s *Service, ownerID, name string) App {
	t.Helper()
	ctx := context.Background()
	a, err := s.Create(ctx, ownerID, CreateInput{
		Name: name, Source: SourceGit, Replicas: 1, Port: 8080,
		Repo: Repo{URL: "https://github.com/example/api", Branch: "main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := s.EnableGitHook(ctx, ownerID, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeliverPush(ctx, a.ID, signedPush(secret, "push", "refs/heads/main", sha)); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelLiveDeployment(ctx, ownerID, name); err != nil {
		t.Fatal(err)
	}
	return a
}

// A pass takes so many waiting pushes. That many that keep failing, all older,
// must not be the only ones ever taken.
func TestAPassFullOfPushesThatFailDoesNotStarveTheNext(t *testing.T) {
	ctx := context.Background()
	s, ownerID, _, _ := hookFixture(t, "starved-pushes")
	bad := map[uuid.UUID]bool{}
	for i := range pendingPushBatch {
		bad[waitingPush(t, s, ownerID, fmt.Sprintf("bad-%02d", i)).ID] = true
	}
	good := waitingPush(t, s, ownerID, "good")
	s.opts.Admit = func(_ context.Context, r AdmitRequest) error {
		if bad[r.AppID] {
			return errors.New("cannot tell")
		}
		return nil
	}
	for range 2 {
		if err := s.admitPendingPushes(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if hook, err := s.GitHook(ctx, ownerID, good.Name); err != nil || hook.Pending {
		t.Errorf("the push behind %d bad ones is still waiting after two passes (%v)", pendingPushBatch, err)
	}
}

// pushWait is how long an app's push is being held back for, 0 for not at all.
func pushWait(s *Service, id uuid.UUID) time.Duration {
	s.pushBackoff.mu.Lock()
	defer s.pushBackoff.mu.Unlock()
	return s.pushBackoff.next[id].wait
}

// The wait is over when a push is admitted, not when the hook says it may be:
// one the hook allows and the database refuses waits longer each time too.
func TestAPushWaitsLongerEachTimeItCannotBeAdmitted(t *testing.T) {
	ctx := context.Background()
	s, ownerID, a, secret := hookFixture(t, "push-wait")
	if err := s.Redeploy(ctx, ownerID, a.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeliverPush(ctx, a.ID, signedPush(secret, "push", "refs/heads/main", sha)); err != nil {
		t.Fatal(err)
	}
	// A deploy in front of it, started after the pass listed the push, is no
	// failure: the push waits for that, and not for a clock.
	if err := s.admitPendingPush(ctx, a, sha); err != nil {
		t.Fatal(err)
	}
	if wait := pushWait(s, a.ID); wait != 0 {
		t.Errorf("a push behind a deploy is held back for %s", wait)
	}
	if err := s.CancelLiveDeployment(ctx, ownerID, a.Name); err != nil {
		t.Fatal(err)
	}

	drop := `DROP TRIGGER IF EXISTS refuse_push_wait ON deployment_operations; DROP FUNCTION IF EXISTS refuse_push_wait`
	if _, err := s.pool.Exec(ctx, drop+`; CREATE FUNCTION refuse_push_wait() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN IF NEW.owner_id = 'push-wait' THEN RAISE 'a row it does not take'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER refuse_push_wait BEFORE INSERT ON deployment_operations
		FOR EACH ROW EXECUTE FUNCTION refuse_push_wait()`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(ctx, drop) })
	over := func() {
		s.pushBackoff.mu.Lock()
		defer s.pushBackoff.mu.Unlock()
		st := s.pushBackoff.next[a.ID]
		st.until = time.Now().Add(-time.Second)
		s.pushBackoff.next[a.ID] = st
	}
	var waits []time.Duration
	for range 3 {
		if err := s.admitPendingPushes(ctx); err != nil {
			t.Fatal(err)
		}
		waits = append(waits, pushWait(s, a.ID))
		over()
	}
	if want := []time.Duration{backoffFirst, 2 * backoffFirst, 4 * backoffFirst}; !slices.Equal(waits, want) {
		t.Errorf("it waited %v, want %v", waits, want)
	}

	if _, err := s.pool.Exec(ctx, drop); err != nil {
		t.Fatal(err)
	}
	if err := s.admitPendingPushes(ctx); err != nil {
		t.Fatal(err)
	}
	if hook, _ := s.GitHook(ctx, ownerID, a.Name); hook.Pending || pushWait(s, a.ID) != 0 {
		t.Errorf("admitted, it is still pending %v and waits %s", hook.Pending, pushWait(s, a.ID))
	}
}

// failPanics panics when one team's build is written off.
type failPanics struct{ team *string }

func (f failPanics) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(d.SQL, "-- name: FailQueuedBuildOperation ") {
		return ctx
	}
	about := fmt.Sprintf("%v", d.Args)
	for _, team := range []string{"panic-fail-one", "panic-fail-two"} {
		if strings.Contains(about, team) && (*f.team == "" || *f.team == team) {
			*f.team = team
			panic("a nil the failure did not expect")
		}
	}
	return ctx
}
func (failPanics) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Writing off a build that panicked can panic as well, and that too is one
// record's trouble: the build behind it is still settled.
func TestABuildThatCannotEvenBeFailedLeavesTheRestTheirTurn(t *testing.T) {
	ctx := context.Background()
	first, orch, pool := testService(t, Options{Builder: &stubBuilder{}, Images: stubImages{}, MaxConcurrentBuilds: 10})
	var bad string
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = failPanics{&bad}
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	s := NewService(traced, orch, first.log, first.opts)
	teams := []string{"panic-fail-one", "panic-fail-two"}
	for _, team := range teams {
		owner(t, s, pool, team)
		a, err := createAndDeploy(t, s, ctx, team, CreateInput{Name: "web", Image: "nginx:alpine", Replicas: 1, Port: 80})
		if err != nil {
			t.Fatal(err)
		}
		settledBuildOperation(t, s, team, a, BuildSucceeded, "", orchestrator.BuildResult{})
	}
	s.manifests = &panickingManifests{}
	if err := s.ReconcileBuilds(ctx); err != nil {
		t.Fatal(err)
	}
	if bad == "" {
		t.Fatal("no build was written off")
	}
	for _, team := range teams {
		var status string
		if err := pool.QueryRow(ctx, `SELECT status FROM deployment_operations WHERE owner_id = $1
			ORDER BY created_at DESC LIMIT 1`, team).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if team != bad && status != OperationFailed {
			t.Errorf("the build of %s is %s after %s panicked, want failed", team, status, bad)
		}
	}
}
