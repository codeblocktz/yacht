package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/codeblocktz/yacht/internal/bucket"
	"github.com/codeblocktz/yacht/internal/guard"
	"github.com/codeblocktz/yacht/internal/orchestrator"
)

// trap makes one record of a loop's work the bad one. Every stand-in below
// says whose record it is working on, and the first team to reach the stage
// that is set is the bad one: it panics there, that time and every time after.
// The first, so that all the others are behind it, whatever order the loop
// takes them in.
type trap struct {
	mu     sync.Mutex
	stage  string
	teams  []string
	bad    string
	panics int
	// reached is the teams that got to the stage and past it.
	reached map[string]bool
}

func (p *trap) set(stage string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stage, p.bad, p.panics, p.reached = stage, "", 0, map[string]bool{}
}

// at is work at a stage, on a record whose name has its team's in it.
func (p *trap) at(stage, record string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if stage != p.stage {
		return
	}
	for _, team := range p.teams {
		if !strings.Contains(record, team) {
			continue
		}
		if p.bad == "" {
			p.bad = team
		}
		if p.bad == team {
			p.panics++
			panic("a nil this record is the first to have")
		}
		p.reached[team] = true
	}
}

func (p *trap) state() (bad string, panics int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bad, p.panics
}

func (p *trap) got(team string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reached[team]
}

type trappedOrchestrator struct {
	*sleepyOrchestrator
	jobs *jobOrchestrator
	trap *trap
}

func (o *trappedOrchestrator) AppStatus(ctx context.Context, ref orchestrator.Ref) (orchestrator.AppStatus, error) {
	o.trap.at("status", string(ref.Owner))
	return o.sleepyOrchestrator.AppStatus(ctx, ref)
}

func (o *trappedOrchestrator) SyncPrivateNetwork(ctx context.Context, n orchestrator.PrivateNetwork) error {
	o.trap.at("private network", string(n.Owner))
	return o.sleepyOrchestrator.SyncPrivateNetwork(ctx, n)
}

func (o *trappedOrchestrator) RunJob(ctx context.Context, spec orchestrator.JobSpec) error {
	o.trap.at("run a job", string(spec.Ref.Owner))
	return o.jobs.RunJob(ctx, spec)
}

func (o *trappedOrchestrator) JobState(ctx context.Context, namespace, name string) (orchestrator.JobState, error) {
	o.jobs.mu.Lock()
	team := string(o.jobs.jobs[name].Ref.Owner)
	o.jobs.mu.Unlock()
	o.trap.at("job state", team)
	return o.jobs.JobState(ctx, namespace, name)
}

func (o *trappedOrchestrator) DeleteJob(ctx context.Context, namespace, name string) error {
	return o.jobs.DeleteJob(ctx, namespace, name)
}

// trappedBuilder has lost every build, and is asked for each by its job's name.
type trappedBuilder struct {
	stubBuilder
	trap *trap
	// teamOf is whose build each job is.
	teamOf map[string]string
}

func (b *trappedBuilder) BuildState(ctx context.Context, job string) (orchestrator.BuildState, error) {
	b.trap.at("build state", b.teamOf[job])
	return b.stubBuilder.BuildState(ctx, job)
}

type trappedManifests struct {
	staticManifests
	trap *trap
}

func (m trappedManifests) ResolveDigest(ctx context.Context, ref string) (string, error) {
	m.trap.at("digest", ref)
	return m.staticManifests.ResolveDigest(ctx, ref)
}

// trappedStore is a bucket store where every bucket has an upload unfinished
// and holds more than it may.
type trappedStore struct{ trap *trap }

func (s trappedStore) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := http.StatusOK, "{}"
	switch q := r.URL.Query(); {
	case r.URL.Path == "/v2/GetBucketInfo":
		s.trap.at("measure", q.Get("id"))
		body = `{"bytes": 100, "objects": 1, "unfinishedMultipartUploadBytes": 50}`
	case r.URL.Path == "/v2/UpdateBucket":
		s.trap.at("limit", q.Get("id"))
	case q.Has("uploads"):
		s.trap.at("uploads", r.URL.Path)
		body = "<ListMultipartUploadsResult></ListMultipartUploadsResult>"
	default:
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// trappedQueries is for work that asks nothing but the database, or that has
// written there by the time it asks anything else: the query a stage is named
// by, or has in it, inside a transaction the panic then rolls back.
type trappedQueries struct{ trap *trap }

func (q trappedQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	for _, stage := range []string{lockMissingBuild, markAsleep, markAwake} {
		if strings.Contains(d.SQL, stage) {
			q.trap.at(stage, fmt.Sprintf("%v", d.Args))
		}
	}
	return ctx
}

const (
	lockMissingBuild = "SELECT status, checkpoint, deployment_id"
	markAsleep       = "-- name: MarkAppAsleep "
	markAwake        = "-- name: MarkAppAwake "
)

func (trappedQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// lockedLog is a log read while background work may still write to it.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Every loop that goes through records one by one, given three teams' records
// of the same name, one of which panics:
//
//   - the pass goes on, and the other two are done in it. They have the same
//     name, so if a loop told them apart by name alone they would be held back
//     with the bad one;
//   - the bad one is left alone for a while, and nothing says so on each pass.
func TestEveryLoopSurvivesARecordThatPanics(t *testing.T) {
	type env struct {
		*Service
		t     *testing.T
		orch  *trappedOrchestrator
		build *trappedBuilder
		trap  *trap
	}
	deploy := func(e env, team string) App {
		e.t.Helper()
		a, err := createAndDeploy(e.t, e.Service, context.Background(), team, CreateInput{
			Name: "web", Image: "nginx:1.27", Replicas: 1, Port: 8080,
		})
		if err != nil {
			e.t.Fatal(err)
		}
		return a
	}
	exec := func(e env, sql string, args ...any) {
		e.t.Helper()
		if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
			e.t.Fatal(err)
		}
	}
	read := func(e env, sql string, args ...any) (got string) {
		e.t.Helper()
		if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&got); err != nil {
			e.t.Fatal(err)
		}
		return got
	}
	sleepState := func(e env, team string) string {
		return read(e, `SELECT sleep_state FROM apps WHERE owner_id = $1`, team)
	}
	asleep := func(e env, team string) {
		sleepyApp(e.t, e.Service, team, "web")
		if err := e.SleepNow(context.Background(), team, "web"); err != nil {
			e.t.Fatal(err)
		}
	}
	postgres := func(e env, team string) {
		e.t.Helper()
		if _, err := createAndDeploy(e.t, e.Service, context.Background(), team,
			CreateInput{Source: SourcePostgres, Name: "pg"}); err != nil {
			e.t.Fatal(err)
		}
	}
	aBucket := func(e env, team string) {
		e.t.Helper()
		a, err := e.Create(context.Background(), team, CreateInput{Name: "media", Image: "nginx:1.27", Replicas: 1})
		if err != nil {
			e.t.Fatal(err)
		}
		sealed, err := e.keeper.Seal("a key's secret")
		if err != nil {
			e.t.Fatal(err)
		}
		// A bucket's name is the only one on the install, so these differ.
		exec(e, `INSERT INTO buckets (app_id, owner_id, garage_id, name, key_id, sealed_secret, limit_bytes)
			VALUES ($1, $2, $3, $4, 'GK', $5, 1)`, a.ID, team, "id-"+team, "media-"+team, sealed)
	}
	reached := func(e env, team string) bool { return e.trap.got(team) }
	operation := func(e env, team, column string) string {
		return read(e, `SELECT `+column+` FROM deployment_operations WHERE owner_id = $1
			ORDER BY created_at DESC LIMIT 1`, team)
	}

	for _, tc := range []struct {
		name, stage string
		// make gives a team its record, and pass is one round of the loop.
		make func(e env, team string)
		pass func(e env, ctx context.Context)
		done func(e env, team string) bool
	}{
		{
			name: "app reconciler", stage: "status",
			make: func(e env, team string) { deploy(e, team) },
			pass: func(e env, ctx context.Context) { _ = e.ReconcileApps(ctx) },
			done: reached,
		},
		{
			name: "putting idle apps to sleep", stage: markAsleep,
			make: func(e env, team string) {
				a := sleepyApp(e.t, e.Service, team, "web")
				sleepOn(e.t, e.Service, team, "web", MinSleepAfter)
				backdate(e.t, e.pool, a.ID, 48*time.Hour)
			},
			pass: func(e env, ctx context.Context) { _ = e.SleepIdleApps(ctx) },
			done: func(e env, team string) bool { return sleepState(e, team) == string(SleepAsleep) },
		},
		{
			name: "settling abandoned wakes", stage: "status",
			make: func(e env, team string) {
				asleep(e, team)
				exec(e, `UPDATE apps SET sleep_state = 'waking', waking_since = now() - interval '1 hour'
					WHERE owner_id = $1`, team)
			},
			pass: func(e env, ctx context.Context) { _ = e.SleepIdleApps(ctx) },
			done: func(e env, team string) bool { return sleepState(e, team) == string(SleepAsleep) },
		},
		{
			name: "waking apps left with no waker", stage: markAwake,
			make: asleep,
			pass: func(e env, ctx context.Context) {
				e.opts.Waker = nil
				_ = e.SleepIdleApps(ctx)
			},
			done: func(e env, team string) bool { return sleepState(e, team) == string(SleepAwake) },
		},
		{
			name: "settling backups", stage: "job state",
			make: func(e env, team string) {
				postgres(e, team)
				if _, err := e.StartBackup(context.Background(), team, "pg", ""); err != nil {
					e.t.Fatal(err)
				}
				for name := range e.orch.jobs.jobs {
					e.orch.jobs.finish(name, orchestrator.JobState{Message: "1234"})
				}
			},
			pass: func(e env, ctx context.Context) { e.settleBackups(ctx, [16]byte{}) },
			done: func(e env, team string) bool {
				return read(e, `SELECT status FROM database_backups WHERE owner_id = $1`, team) == BackupSucceeded
			},
		},
		{
			name: "starting daily backups", stage: "run a job",
			make: func(e env, team string) {
				postgres(e, team)
				if err := e.SetBackupSchedule(context.Background(), team, "pg", true); err != nil {
					e.t.Fatal(err)
				}
			},
			pass: func(e env, ctx context.Context) { e.startDueBackups(ctx) },
			done: func(e env, team string) bool {
				return reached(e, team) &&
					read(e, `SELECT status FROM database_backups WHERE owner_id = $1`, team) == BackupRunning
			},
		},
		{
			name: "measuring buckets", stage: "measure", make: aBucket,
			pass: func(e env, ctx context.Context) { e.bucketPass(ctx) },
			done: func(e env, team string) bool {
				return read(e, `SELECT size_bytes::text FROM buckets WHERE owner_id = $1`, team) == "150"
			},
		},
		{
			name: "setting buckets' limits", stage: "limit", make: aBucket,
			pass: func(e env, ctx context.Context) { e.bucketPass(ctx) },
			done: reached,
		},
		{
			name: "ending unfinished uploads", stage: "uploads", make: aBucket,
			pass: func(e env, ctx context.Context) { e.bucketPass(ctx) },
			done: reached,
		},
		{
			name: "private networks", stage: "private network",
			make: func(e env, team string) { deploy(e, team) },
			pass: func(e env, ctx context.Context) { _ = e.SyncPrivateNetworks(ctx) },
			done: reached,
		},
		{
			name: "builds that say they run", stage: "build state",
			make: func(e env, team string) {
				_, build := interruptedOperationBuild(e.t, e.Service, team, deploy(e, team))
				e.build.teamOf[read(e, `SELECT job_name FROM builds WHERE id = $1`, build.ID)] = team
				if err := e.reclaimOperations(context.Background()); err != nil {
					e.t.Fatal(err)
				}
			},
			pass: func(e env, ctx context.Context) { _ = e.ReconcileBuilds(ctx) },
			done: func(e env, team string) bool { return operation(e, team, "status") == OperationFailed },
		},
		{
			name: "builds that have ended", stage: "digest",
			make: func(e env, team string) {
				settledBuildOperation(e.t, e.Service, team, deploy(e, team), BuildSucceeded, "", orchestrator.BuildResult{})
			},
			pass: func(e env, ctx context.Context) { _ = e.ReconcileBuilds(ctx) },
			done: func(e env, team string) bool { return operation(e, team, "checkpoint") != OperationBuilding },
		},
		{
			name: "builds that were never recorded", stage: lockMissingBuild,
			make: func(e env, team string) {
				_, op := buildingOperationWithoutRow(e.t, e.Service, team, deploy(e, team))
				exec(e, `UPDATE deployment_operations SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, op.ID)
				if err := e.reclaimOperations(context.Background()); err != nil {
					e.t.Fatal(err)
				}
			},
			pass: func(e env, ctx context.Context) { _ = e.ReconcileBuilds(ctx) },
			done: func(e env, team string) bool { return operation(e, team, "checkpoint") == OperationClaimed },
		},
		{
			name: "release backfill", stage: "digest",
			make: func(e env, team string) {
				id := seedBackfillCandidate(e.t, e.Service, team, "old-"+team, "registry.example/"+team+":v1", "active")
				exec(e, `UPDATE apps SET name = 'old' WHERE id = $1`, id)
			},
			pass: func(e env, ctx context.Context) { _ = e.BackfillReleases(ctx) },
			done: func(e env, team string) bool {
				return read(e, `SELECT state FROM app_release_backfills WHERE owner_id = $1`, team) == BaselineReady
			},
		},
		{
			name: "waiting pushes", stage: "admit",
			make: func(e env, team string) {
				ctx := context.Background()
				a, err := e.Create(ctx, team, CreateInput{
					Name: "api", Source: SourceGit, Replicas: 1, Port: 8080,
					Repo: Repo{URL: "https://github.com/example/api", Branch: "main"},
				})
				if err != nil {
					e.t.Fatal(err)
				}
				secret, err := e.EnableGitHook(ctx, team, a.Name)
				if err != nil {
					e.t.Fatal(err)
				}
				if _, err := e.DeliverPush(ctx, a.ID, signedPush(secret, "push", "refs/heads/main", sha)); err != nil {
					e.t.Fatal(err)
				}
				if err := e.CancelLiveDeployment(ctx, team, a.Name); err != nil {
					e.t.Fatal(err)
				}
			},
			pass: func(e env, ctx context.Context) {
				e.opts.Admit = func(_ context.Context, r AdmitRequest) error {
					e.trap.at("admit", r.OwnerID)
					return nil
				}
				_ = e.admitPendingPushes(ctx)
			},
			done: func(e env, team string) bool {
				hook, err := e.GitHook(context.Background(), team, "api")
				return err == nil && !hook.Pending
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tr := &trap{teams: []string{"records-one", "records-two", "records-three"}}
			build := &trappedBuilder{trap: tr, teamOf: map[string]string{}}
			opts := Options{
				Keeper: testKeeper(t), Waker: testWaker, Images: stubImages{}, Builder: build, MaxConcurrentBuilds: 10,
				Manifests: trappedManifests{trap: tr},
				Buckets: &bucket.Garage{
					AdminURL: "http://garage.test", S3URL: "http://s3.test", Endpoint: "http://s3.test", Region: "r",
					HTTP: &http.Client{Transport: trappedStore{tr}},
				},
			}
			first, sleepy, pool := sleepService(t, opts)
			traced := pool.Config()
			traced.ConnConfig.Tracer = trappedQueries{tr}
			pool, err := pgxpool.NewWithConfig(ctx, traced)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			orch := &trappedOrchestrator{sleepyOrchestrator: sleepy, trap: tr, jobs: &jobOrchestrator{
				jobs: map[string]orchestrator.JobSpec{}, states: map[string]orchestrator.JobState{},
			}}
			log := &lockedLog{}
			s := NewService(pool, orch, slog.New(slog.NewTextHandler(log, nil)), first.opts)
			t.Cleanup(func() { s.wakeWG.Wait(); s.refusals.Wait() })
			e := env{Service: s, t: t, orch: orch, build: build, trap: tr}
			for _, team := range tr.teams {
				owner(t, s, pool, team)
			}
			for _, team := range tr.teams {
				tc.make(e, team)
			}

			tr.set(tc.stage)
			// once is a pass a panic may not leave.
			once := func(ctx context.Context) {
				defer func() {
					if v := recover(); v != nil {
						t.Errorf("the panic ended the pass: %v", v)
					}
				}()
				tc.pass(e, ctx)
			}
			s.guard.Loop(ctx, tc.name, func(ctx context.Context) {
				once(ctx)
				bad, panics := tr.state()
				if bad == "" || panics != 1 {
					t.Errorf("the first pass panicked %d times, want once: the test did not reach the stage", panics)
					return
				}
				for _, team := range tr.teams {
					if team != bad && !tc.done(e, team) {
						t.Errorf("%s was not done in the pass where %s panicked", team, bad)
					}
				}
				// Held for longer each time, so that however slow a pass is
				// here, one soon falls inside the hold.
				for range 6 {
					quiet := len(log.String())
					before := panics
					once(ctx)
					if _, panics = tr.state(); panics != before {
						continue
					}
					if said := log.String()[quiet:]; strings.Contains(said, guard.ErrHeldBack.Error()) {
						t.Errorf("a pass that held it back logged so: %s", said)
					}
					return
				}
				t.Errorf("%s panicked on every one of %d passes", bad, panics)
			})
			s.wakeWG.Wait()
			// A build that was resumed is deployed beside the loop, and the
			// teams are not to be deleted under it.
			for range 500 {
				if read(e, `SELECT count(*)::text FROM deployment_operations WHERE owner_id = ANY ($1)
					AND claim_token IS NOT NULL AND finished_at IS NULL`, tr.teams) == "0" {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Error("a deploy the loop started never ended")
		})
	}
}
