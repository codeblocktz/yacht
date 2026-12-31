package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeblocktz/yacht/internal/backup"
	"github.com/codeblocktz/yacht/internal/orchestrator"
	"github.com/codeblocktz/yacht/internal/store/dbgen"
)

// jobOrchestrator runs jobs by remembering them, and finishes them when a
// test says so.
type jobOrchestrator struct {
	*addressedOrchestrator
	mu      sync.Mutex
	jobs    map[string]orchestrator.JobSpec
	states  map[string]orchestrator.JobState
	deleted []string
}

func (o *jobOrchestrator) RunJob(_ context.Context, spec orchestrator.JobSpec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.jobs[spec.Name] = spec
	o.states[spec.Name] = orchestrator.JobState{Found: true}
	return nil
}

func (o *jobOrchestrator) JobState(_ context.Context, _, name string) (orchestrator.JobState, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.states[name], nil
}

func (o *jobOrchestrator) DeleteJob(_ context.Context, _, name string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.deleted = append(o.deleted, name)
	delete(o.states, name)
	return nil
}

func (o *jobOrchestrator) finish(name string, st orchestrator.JobState) {
	o.mu.Lock()
	defer o.mu.Unlock()
	st.Found, st.Done = true, true
	o.states[name] = st
}

func (o *jobOrchestrator) only(t *testing.T, prefix string) orchestrator.JobSpec {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	var found []orchestrator.JobSpec
	for name, spec := range o.jobs {
		if strings.Contains(name, prefix) {
			found = append(found, spec)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d jobs named like %q, want one", len(found), prefix)
	}
	return found[0]
}

func backupService(t *testing.T, opts func(*Options)) (*Service, *jobOrchestrator, string) {
	t.Helper()
	s, addressed, id := databaseService(t, "")
	orch := &jobOrchestrator{
		addressedOrchestrator: addressed,
		jobs:                  map[string]orchestrator.JobSpec{},
		states:                map[string]orchestrator.JobState{},
	}
	o := s.opts
	if opts != nil {
		opts(&o)
	}
	return NewService(s.pool, orch, s.log, o), orch, id
}

func TestABackupWithoutABucketGoesToAVolumeBesideTheDatabase(t *testing.T) {
	s, orch, id := backupService(t, nil)
	ctx := context.Background()
	if _, err := createAndDeploy(t, s, ctx, id, CreateInput{Source: SourcePostgres, Name: "pg"}); err != nil {
		t.Fatal(err)
	}

	b, err := s.StartBackup(ctx, id, "pg", "ana@example.com")
	if err != nil {
		t.Fatal(err)
	}
	job := orch.only(t, "-backup-")
	if job.Ref.Name != "pg" || job.RunAsUser != 70 || len(job.Steps) != 1 {
		t.Fatalf("job = %+v", job)
	}
	if !strings.Contains(job.Steps[0].Image, "@sha256:") {
		t.Errorf("image %q is not the database's pinned image", job.Steps[0].Image)
	}
	script := strings.Join(job.Steps[0].Command, " ")
	if !strings.Contains(script, "pg_isready") || !strings.Contains(script, "pg_dump --format=custom") || !strings.Contains(script, "mv ") {
		t.Errorf("dump script = %q", script)
	}
	if job.Volume == nil || job.Volume.Name != "backups" || job.Volume.SizeBytes != 1<<30 {
		t.Errorf("volume = %+v", job.Volume)
	}
	if job.AppSecretEnv["PGPASSWORD"] != "POSTGRES_PASSWORD" || job.Env["PGHOST"] != "pg" ||
		job.Env["PGUSER"] != "yacht" || job.Env["PGDATABASE"] != "yacht" {
		t.Errorf("connection: env=%v secrets=%v", job.Env, job.AppSecretEnv)
	}
	if len(job.SecretEnv) != 0 {
		t.Errorf("a volume backup carries secrets of its own: %v", job.SecretEnv)
	}

	// One at a time, whichever kind.
	if _, err := s.StartBackup(ctx, id, "pg", ""); !errors.Is(err, ErrBackupRunning) {
		t.Errorf("a second backup while one runs: %v", err)
	}

	orch.finish(job.Name, orchestrator.JobState{Message: "4096"})
	over, err := s.Backups(ctx, id, "pg")
	if err != nil {
		t.Fatal(err)
	}
	if !over.Supported || over.Location != BackupOnVolume || over.Running || len(over.Items) != 1 {
		t.Fatalf("overview = %+v", over)
	}
	got := over.Items[0]
	if got.ID != b.ID || got.Status != BackupSucceeded || got.SizeBytes != 4096 ||
		got.CreatedBy != "ana@example.com" || got.FinishedAt == nil ||
		!strings.HasPrefix(got.ObjectKey, "/backups/") {
		t.Errorf("backup = %+v", got)
	}
	if len(orch.deleted) != 1 {
		t.Errorf("the finished job was not cleaned up: %v", orch.deleted)
	}

	// Restoring reads the same file, with the same password.
	if err := s.RestoreBackup(ctx, id, "pg", got.ID, "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	restore := orch.only(t, "-restore-")
	restoreScript := strings.Join(restore.Steps[0].Command, " ")
	if restore.Env["IN"] != got.ObjectKey || !strings.Contains(restoreScript, "pg_isready") ||
		!strings.Contains(restoreScript, "pg_restore --clean --if-exists") {
		t.Errorf("restore = %+v", restore)
	}
	if err := s.DeleteBackup(ctx, id, "pg", got.ID); !errors.Is(err, ErrBackupRunning) {
		t.Errorf("deleting the dump a restore is reading: %v", err)
	}
	orch.finish(restore.Name, orchestrator.JobState{Failed: true, Reason: "the restore step exited 1: boom"})
	over, _ = s.Backups(ctx, id, "pg")
	if over.Items[0].Kind != BackupKindRestore || over.Items[0].Status != BackupFailed ||
		!strings.Contains(over.Items[0].Error, "boom") || over.Items[0].BackupID == nil {
		t.Errorf("restore record = %+v", over.Items[0])
	}

	// Deleting a volume backup removes the file with a job of its own.
	if err := s.DeleteBackup(ctx, id, "pg", got.ID); err != nil {
		t.Fatal(err)
	}
	rm := orch.only(t, "-rmbackup-")
	if rm.Env["IN"] != got.ObjectKey || len(rm.AppSecretEnv) != 0 {
		t.Errorf("removal = %+v", rm)
	}
	over, _ = s.Backups(ctx, id, "pg")
	if len(over.Items) != 1 || over.Items[0].BackupID != nil {
		t.Errorf("after delete: %+v — the restore's record stays, without its source", over.Items)
	}
}

func TestABackupToABucketUploadsThroughASignedURL(t *testing.T) {
	var deletes []string
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes = append(deletes, r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer store.Close()
	bucket, err := backup.NewS3(store.URL, "auto", "backups", "databases", "AKIDEXAMPLE", "SECRETEXAMPLE")
	if err != nil {
		t.Fatal(err)
	}
	s, orch, id := backupService(t, func(o *Options) { o.BackupS3 = bucket; o.BackupToolImage = "curl:test" })
	ctx := context.Background()
	if _, err := createAndDeploy(t, s, ctx, id, CreateInput{Source: SourcePostgres, Name: "pg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartBackup(ctx, id, "pg", ""); err != nil {
		t.Fatal(err)
	}
	job := orch.only(t, "-backup-")
	if len(job.Steps) != 2 || job.Steps[0].Name != "dump" || job.Steps[1].Name != "upload" ||
		job.Steps[1].Image != "curl:test" || job.ScratchPath == "" || job.Volume != nil {
		t.Fatalf("job = %+v", job)
	}
	if s := strings.Join(job.Steps[0].Command, " "); !strings.Contains(s, "pg_isready") || !strings.Contains(s, "pg_dump --format=custom") {
		t.Errorf("s3 dump script = %q", s)
	}
	if s := strings.Join(job.Steps[1].Command, " "); !strings.Contains(s, "--retry-all-errors") {
		t.Errorf("s3 upload script = %q", s)
	}
	put := job.SecretEnv["UPLOAD_URL"]
	if !strings.Contains(put, "/backups/databases/") || !strings.Contains(put, "X-Amz-Signature=") {
		t.Errorf("upload URL = %q", put)
	}
	// What reaches the customer's namespace is one signed URL; the keys do not.
	for _, v := range []string{put, strings.Join(job.Steps[1].Command, " ")} {
		if strings.Contains(v, "SECRETEXAMPLE") {
			t.Fatal("the bucket's secret key is in the job")
		}
	}
	for k, v := range job.Env {
		if strings.Contains(v, "SECRETEXAMPLE") || strings.Contains(v, "X-Amz-Signature") {
			t.Errorf("%s carries a credential in the job's plain environment", k)
		}
	}

	orch.finish(job.Name, orchestrator.JobState{Message: "1234\n"})
	over, err := s.Backups(ctx, id, "pg")
	if err != nil {
		t.Fatal(err)
	}
	if over.Location != BackupInS3 || !strings.HasSuffix(over.Where, "/backups/databases") {
		t.Errorf("overview says %s at %q", over.Location, over.Where)
	}
	b := over.Items[0]
	if b.Status != BackupSucceeded || b.SizeBytes != 1234 ||
		!strings.HasPrefix(b.ObjectKey, "databases/yacht-") {
		t.Fatalf("backup = %+v", b)
	}

	if err := s.RestoreBackup(ctx, id, "pg", b.ID, ""); err != nil {
		t.Fatal(err)
	}
	restore := orch.only(t, "-restore-")
	if restore.Steps[0].Name != "download" || !strings.Contains(restore.SecretEnv["DOWNLOAD_URL"], b.ObjectKey[len("databases/"):]) {
		t.Errorf("restore = %+v", restore)
	}
	if s := strings.Join(restore.Steps[0].Command, " "); !strings.Contains(s, "--retry-all-errors") {
		t.Errorf("s3 download script = %q", s)
	}
	if s := strings.Join(restore.Steps[1].Command, " "); !strings.Contains(s, "pg_isready") || !strings.Contains(s, "pg_restore --clean --if-exists") {
		t.Errorf("s3 restore script = %q", s)
	}
	orch.finish(restore.Name, orchestrator.JobState{})
	_, _ = s.Backups(ctx, id, "pg")

	if err := s.DeleteBackup(ctx, id, "pg", b.ID); err != nil {
		t.Fatal(err)
	}
	if len(deletes) != 1 || !strings.HasSuffix(deletes[0], b.ObjectKey[len("databases/"):]) {
		t.Errorf("deletes = %v", deletes)
	}
}

func TestTheDailyScheduleStartsOneAndKeepsTheLastFew(t *testing.T) {
	s, orch, id := backupService(t, nil)
	ctx := context.Background()
	if _, err := createAndDeploy(t, s, ctx, id, CreateInput{Source: SourcePostgres, Name: "pg"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBackupSchedule(ctx, id, "pg", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE database_backup_schedules SET keep = 2`); err != nil {
		t.Fatal(err)
	}

	// Three nights: each night's backup is started by the loop and finished.
	for night := 0; night < 3; night++ {
		s.startDueBackups(ctx)
		s.startDueBackups(ctx) // a second engine process, the same minute
		over, _ := s.Backups(ctx, id, "pg")
		running := 0
		for _, b := range over.Items {
			if b.Status == BackupRunning {
				running++
				if b.Trigger != BackupScheduled {
					t.Errorf("trigger = %q", b.Trigger)
				}
			}
		}
		if running != 1 {
			t.Fatalf("night %d: %d running, want exactly one", night, running)
		}
		for name := range orch.jobs {
			if st := orch.states[name]; st.Found && !st.Done {
				orch.finish(name, orchestrator.JobState{Message: "10"})
			}
		}
		s.settleBackups(ctx, [16]byte{})
		// Not due again until tomorrow.
		s.startDueBackups(ctx)
		if over, _ := s.Backups(ctx, id, "pg"); over.Running {
			t.Fatalf("night %d: started again the same day", night)
		}
		// Tomorrow.
		if _, err := s.pool.Exec(ctx,
			`UPDATE database_backups SET started_at = started_at - interval '1 day'`); err != nil {
			t.Fatal(err)
		}
	}
	over, _ := s.Backups(ctx, id, "pg")
	if len(over.Items) != 2 || !over.Daily {
		t.Errorf("kept %d scheduled backups, daily=%v; want the last two", len(over.Items), over.Daily)
	}

	if err := s.SetBackupSchedule(ctx, id, "pg", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE database_backups SET started_at = started_at - interval '1 day'`); err != nil {
		t.Fatal(err)
	}
	s.startDueBackups(ctx)
	if over, _ := s.Backups(ctx, id, "pg"); over.Running {
		t.Error("a backup started with the schedule off")
	}
}

func TestEnginesWithoutARecipeSayBackupsAreNotBuilt(t *testing.T) {
	s, _, id := backupService(t, nil)
	ctx := context.Background()
	if _, err := createAndDeploy(t, s, ctx, id, CreateInput{Source: SourceRedis, Name: "cache"}); err != nil {
		t.Fatal(err)
	}
	over, err := s.Backups(ctx, id, "cache")
	if err != nil {
		t.Fatal(err)
	}
	if over.Supported || !strings.Contains(over.Because, "Redis") {
		t.Errorf("overview = %+v", over)
	}
	if _, err := s.StartBackup(ctx, id, "cache", ""); !errors.Is(err, ErrBackupsUnsupported) {
		t.Errorf("StartBackup = %v", err)
	}
	if err := s.SetBackupSchedule(ctx, id, "cache", true); !errors.Is(err, ErrBackupsUnsupported) {
		t.Errorf("a schedule for what cannot be backed up: %v", err)
	}
}

func TestPostgresBackupWaitScriptRetriesThenFallsThrough(t *testing.T) {
	recipe := backupRecipes[SourcePostgres]
	cmdArgs := shell(withWait(recipe.wait, recipe.dump))

	run := func(t *testing.T, succeedOn int, dumpScript string) (string, error, int) {
		t.Helper()
		dir := t.TempDir()
		state := filepath.Join(dir, "attempts")
		writeBin := func(name, body string) {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		writeBin("sleep", "exit 0")
		writeBin("pg_isready", `n=$(cat "$STATE" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$STATE"; [ "$SUCC_ON" -gt 0 ] && [ "$n" -ge "$SUCC_ON" ]`)
		writeBin("pg_dump", dumpScript)

		cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
		cmd.Env = append(os.Environ(),
			"PATH="+dir+":"+os.Getenv("PATH"),
			"STATE="+state,
			"OUT="+filepath.Join(dir, "dump"),
			"SUCC_ON="+strconv.Itoa(succeedOn),
		)
		out, err := cmd.CombinedOutput()
		raw, _ := os.ReadFile(state)
		attempts, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		return string(out), err, attempts
	}

	t.Run("recovers after transient refusals", func(t *testing.T) {
		out, err, attempts := run(t, 3, `echo "dumped:$OUT"`)
		if err != nil {
			t.Fatalf("unexpected error: %v\nout=%s", err, out)
		}
		if attempts != 3 || !strings.Contains(out, "dumped:") {
			t.Errorf("attempts=%d out=%q, want 3 attempts and dump output", attempts, out)
		}
	})

	t.Run("surfaces pg_dump error when database never becomes ready", func(t *testing.T) {
		out, err, attempts := run(t, 0, `echo "pg_dump: error: connection refused" >&2; exit 1`)
		if err == nil {
			t.Fatalf("expected failure, got nil (out=%q)", out)
		}
		if attempts != 20 || !strings.Contains(out, "pg_dump: error: connection refused") {
			t.Errorf("attempts=%d out=%q, want 20 attempts and pg_dump stderr", attempts, out)
		}
	})
}

func TestAFailedScheduledBackupRetriesAfterCooldownAndAlerts(t *testing.T) {
	var alerts []BackupFailure
	s, orch, id := backupService(t, func(o *Options) {
		o.OnBackupFailed = func(_ context.Context, f BackupFailure) {
			alerts = append(alerts, f)
		}
	})
	ctx := context.Background()
	if _, err := createAndDeploy(t, s, ctx, id, CreateInput{Source: SourcePostgres, Name: "pg"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBackupSchedule(ctx, id, "pg", true); err != nil {
		t.Fatal(err)
	}

	failRunning := func(reason string) {
		t.Helper()
		for name := range orch.jobs {
			if st := orch.states[name]; st.Found && !st.Done {
				orch.finish(name, orchestrator.JobState{Failed: true, Reason: reason})
			}
		}
		s.settleBackups(ctx, [16]byte{})
	}

	// Three failed attempts separated by the 1-hour cooldown, each alerting once.
	for attempt := 1; attempt <= 3; attempt++ {
		s.startDueBackups(ctx)
		over, _ := s.Backups(ctx, id, "pg")
		if !over.Running {
			t.Fatalf("attempt %d: expected scheduled backup to start", attempt)
		}
		failRunning("the dump step exited 1: transient failure")
		if len(alerts) != attempt {
			t.Fatalf("attempt %d: got %d alerts, want %d", attempt, len(alerts), attempt)
		}
		if alerts[attempt-1].AppName != "pg" || alerts[attempt-1].OwnerID != id ||
			!strings.Contains(alerts[attempt-1].Reason, "transient failure") {
			t.Errorf("alert[%d] = %+v", attempt-1, alerts[attempt-1])
		}

		// Immediately after failing, the 1-hour cooldown holds back the retry.
		s.startDueBackups(ctx)
		if over, _ := s.Backups(ctx, id, "pg"); over.Running {
			t.Fatalf("attempt %d: retried before cooldown elapsed", attempt)
		}

		// Advance past the 1-hour cooldown.
		if _, err := s.pool.Exec(ctx,
			`UPDATE database_backups SET started_at = started_at - interval '61 minutes'`); err != nil {
			t.Fatal(err)
		}
	}

	// After 3 failures in the last day, no 4th attempt starts even past the cooldown.
	s.startDueBackups(ctx)
	if over, _ := s.Backups(ctx, id, "pg"); over.Running {
		t.Fatal("started a 4th scheduled backup after hitting the 3-failure daily cap")
	}

	// The next day, the schedule tries again and succeeds.
	if _, err := s.pool.Exec(ctx,
		`UPDATE database_backups SET started_at = started_at - interval '1 day'`); err != nil {
		t.Fatal(err)
	}
	s.startDueBackups(ctx)
	over, _ := s.Backups(ctx, id, "pg")
	if !over.Running {
		t.Fatal("next day: expected scheduled backup to start")
	}
	for name := range orch.jobs {
		if st := orch.states[name]; st.Found && !st.Done {
			orch.finish(name, orchestrator.JobState{Message: "4096"})
		}
	}
	s.settleBackups(ctx, [16]byte{})
	if len(alerts) != 3 {
		t.Errorf("a succeeded backup sent an alert: got %d alerts, want 3", len(alerts))
	}
}

// A process that stopped between recording a backup and naming its Job leaves
// a row that says it runs. It is settled, or the database would never be backed
// up again; but not while whoever recorded it may still be about to name it.
func TestABackupWhoseJobWasNeverNamedIsSettledAfterAWhile(t *testing.T) {
	ctx := context.Background()
	var alerts []BackupFailure
	s, orch, id := backupService(t, func(o *Options) {
		o.OnBackupFailed = func(_ context.Context, f BackupFailure) { alerts = append(alerts, f) }
	})
	a, err := createAndDeploy(t, s, ctx, id, CreateInput{Source: SourcePostgres, Name: "pg"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetBackupSchedule(ctx, id, "pg", true); err != nil {
		t.Fatal(err)
	}
	row, err := s.q.CreateDatabaseBackup(ctx, dbgen.CreateDatabaseBackupParams{
		OwnerID: id, AppID: a.ID, Kind: BackupKindBackup, Trigger: BackupScheduled, Location: BackupOnVolume,
	})
	if err != nil {
		t.Fatal(err)
	}
	settleAt := func(age time.Duration) Backup {
		t.Helper()
		if _, err := s.pool.Exec(ctx, `UPDATE database_backups SET started_at = now() - make_interval(secs => $2)
			WHERE id = $1`, row.ID, age.Seconds()); err != nil {
			t.Fatal(err)
		}
		// Twice, as two replicas do.
		s.settleBackups(ctx, [16]byte{})
		s.settleBackups(ctx, [16]byte{})
		got, err := s.q.GetDatabaseBackup(ctx, dbgen.GetDatabaseBackupParams{OwnerID: id, AppID: a.ID, ID: row.ID})
		if err != nil {
			t.Fatal(err)
		}
		return toBackup(got)
	}
	// Longer than a named Job that is not there is given.
	if b := settleAt(2 * time.Minute); b.Status != BackupRunning {
		t.Fatalf("a backup about to be named was settled as %s: %s", b.Status, b.Error)
	}
	if b := settleAt(unnamedBackupGrace + time.Second); b.Status != BackupFailed || b.Error == "" {
		t.Fatalf("a backup never named is %s, %q; want failed", b.Status, b.Error)
	}
	if len(alerts) != 1 {
		t.Errorf("the operators were told %d times, want once", len(alerts))
	}

	// Whoever recorded it, only slow, names it now: it is told that it is
	// too late, makes no Job for a backup nobody will settle, and does not
	// tell the operators a second time.
	err = s.nameBackupJob(ctx, row.ID, "pg-backup-late", "somewhere")
	if err == nil {
		t.Fatal("a backup already settled was given a job")
	}
	if _, got := s.failBackup(ctx, a, toBackup(row), err); !errors.Is(got, err) || len(alerts) != 1 {
		t.Errorf("failing it again = %v, with the operators told %d times", got, len(alerts))
	}

	// And the day's backup is taken, once the wait after a failure is over.
	if _, err := s.pool.Exec(ctx, `UPDATE database_backups SET started_at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	s.startDueBackups(ctx)
	if over, err := s.Backups(ctx, id, "pg"); err != nil || !over.Running || len(orch.jobs) != 1 {
		t.Errorf("the next backup is running %v (%v), with %d jobs", over.Running, err, len(orch.jobs))
	}
}

// The same through a whole start: settled by another replica before its Job is
// named, a backup makes no Job.
func TestABackupGivenUpOnWhileItStartsMakesNoJob(t *testing.T) {
	ctx := context.Background()
	s, orch, id := backupService(t, nil)
	if _, err := createAndDeploy(t, s, ctx, id, CreateInput{Source: SourcePostgres, Name: "pg"}); err != nil {
		t.Fatal(err)
	}
	drop := `DROP TRIGGER IF EXISTS settle_at_once ON database_backups; DROP FUNCTION IF EXISTS settle_at_once`
	if _, err := s.pool.Exec(ctx, drop+`; CREATE FUNCTION settle_at_once() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN UPDATE database_backups SET status = 'failed', finished_at = now() WHERE id = NEW.id; RETURN NULL; END $$;
		CREATE TRIGGER settle_at_once AFTER INSERT ON database_backups
		FOR EACH ROW EXECUTE FUNCTION settle_at_once()`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(ctx, drop) })
	if _, err := s.StartBackup(ctx, id, "pg", ""); err == nil {
		t.Error("StartBackup said it started")
	}
	if len(orch.jobs) != 0 {
		t.Errorf("%d jobs were made for a backup already settled", len(orch.jobs))
	}
}
