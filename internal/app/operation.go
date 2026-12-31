package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/codeblocktz/yacht/internal/guard"
	"github.com/codeblocktz/yacht/internal/orchestrator"
	"github.com/codeblocktz/yacht/internal/store/dbgen"
)

const (
	OperationQueued    = "queued"
	OperationClaimed   = "claimed"
	OperationBuilding  = "building"
	OperationApplying  = "applying"
	OperationVerifying = "verifying"
	OperationSucceeded = "succeeded"
	OperationFailed    = "failed"
	OperationCancelled = "cancelled"
)

const operationLease = 30 * time.Second

// recoveredRolloutObservationTimeout bounds the one fresh Kubernetes read
// granted after the original rollout deadline has elapsed. Recovery does not
// restart the rollout budget: a current healthy snapshot succeeds, a current
// terminal or still-progressing snapshot fails against the original budget,
// and an unavailable API leaves the checkpoint retryable.
const recoveredRolloutObservationTimeout = 30 * time.Second

// ErrOperationInFlight is the durable per-app admission decision. Callers may
// report it, but must not work around it with an application-level pre-check.
var ErrOperationInFlight = errors.New("app: a deployment operation is already in flight")
var ErrOperationClaimLost = errors.New("app: deployment operation claim was lost")
var ErrClusterObservation = errors.New("app: cluster observation unavailable")

// ErrOperationRecoveryPending is deliberately non-terminal. Build and app
// reconcilers observe cluster truth after a process stops inside a stage; the
// durable checkpoint lets them do that without guessing or rebuilding.
var ErrOperationRecoveryPending = errors.New("app: operation stage awaits reconciliation")

// Operation is the durable, fenced stage record behind one deployment attempt.
// Checkpoint remains at the last entered stage when a lease is reclaimed, so a
// later reconciler can observe cluster truth rather than repeat earlier work.
type Operation struct {
	ID             uuid.UUID
	OwnerID        string
	AppID          uuid.UUID
	DeploymentID   uuid.UUID
	ReleaseID      *uuid.UUID
	RequiresBuild  bool
	Status         string
	Message        string
	CreatedAt      time.Time
	ClaimedAt      *time.Time
	FinishedAt     *time.Time
	ClaimToken     *uuid.UUID
	LeaseExpiresAt *time.Time
	CancelledAt    *time.Time
	Checkpoint     string
	StageStartedAt time.Time
}

func (s *Service) enqueueOperation(
	ctx context.Context, q *dbgen.Queries, ownerID string, appID, deploymentID uuid.UUID,
	releaseID *uuid.UUID, requiresBuild bool,
) (Operation, error) {
	row, err := q.CreateDeploymentOperation(ctx, dbgen.CreateDeploymentOperationParams{
		OwnerID: ownerID, AppID: appID, DeploymentID: deploymentID,
		ReleaseID: pgOptionalUUID(releaseID), RequiresBuild: requiresBuild,
	})
	if err != nil {
		if isUniqueViolation(err) {
			return Operation{}, ErrOperationInFlight
		}
		return Operation{}, fmt.Errorf("app: enqueue deployment operation: %w", err)
	}
	return toOperation(row), nil
}

// admitDeployment commits the attempt and its queue record together. A
// request can therefore return only after both exist, and a uniqueness failure
// cannot leave a running-looking deployment with no operation behind it.
func (s *Service) admitDeployment(
	ctx context.Context, ownerID string, a App, trigger string,
	releaseID uuid.UUID, requiresBuild bool,
) (Operation, error) {
	// A build of a bucket — a hook, an upload, a connected repository — has
	// nothing to build.
	if !a.Source.Workload() {
		return Operation{}, ErrNoWorkload
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Operation{}, fmt.Errorf("app: begin deployment admission: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	op, err := s.admitDeploymentTx(ctx, s.q.WithTx(tx), ownerID, a, trigger, releaseID, requiresBuild, "user")
	if err != nil {
		return Operation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Operation{}, fmt.Errorf("app: commit deployment admission: %w", err)
	}
	return op, nil
}

// admitDeploymentTx writes the attempt and its queue record on the caller's
// transaction, for an admission that has to commit alongside other writes.
// actorKind says who asked: "user" for a person, "webhook" for a Git host.
func (s *Service) admitDeploymentTx(
	ctx context.Context, q *dbgen.Queries, ownerID string, a App, trigger string,
	releaseID uuid.UUID, requiresBuild bool, actorKind string,
) (Operation, error) {
	// Refused here rather than several stages in, at a clone of nothing:
	// every build is admitted through this, and only an upload brings its
	// own source.
	if requiresBuild && a.Source == SourceGit && !a.Repo.Set() && !strings.HasPrefix(trigger, UploadTriggerPrefix) {
		return Operation{}, ErrNothingToBuild
	}
	// A fallback, not a check: every path that admits a deploy asks before
	// it takes a lock or writes anything, and marks the context, so this
	// never asks for those. It is here for a path written later that
	// forgets to — and then it asks inside the caller's transaction, before
	// the wake and the deployment row, so a refusal writes nothing.
	req := admitRequest(a, admitTriggerFor(trigger, actorKind))
	req.ActorKind, req.ActorID = deployActor(ctx, actorKind)
	req.Revision = strings.TrimPrefix(trigger, PushTriggerPrefix)
	if req.Revision == trigger {
		req.Revision = ""
	}
	if _, err := s.askAdmission(ctx, req); err != nil {
		return Operation{}, err
	}
	if err := s.wakeForDeploy(ctx, q, ownerID, a.ID); err != nil {
		return Operation{}, err
	}
	// A deploy that builds has no image until the build makes one; the app's
	// current image is the last build's, which this deploy may never run.
	image := a.Image
	if requiresBuild {
		image = PendingImage
	}
	actorKind, actorID := deployActor(ctx, actorKind)
	deployment, err := q.CreateDeployment(ctx, dbgen.CreateDeploymentParams{
		OwnerID: ownerID, AppID: a.ID, Image: image,
		Revision: trigger, Status: DeployRunning,
		ReleaseID: pgUUID(releaseID), Trigger: trigger,
		ActorKind: actorKind, ActorID: actorID,
	})
	if err != nil {
		return Operation{}, fmt.Errorf("app: record admitted deployment: %w", err)
	}
	var release *uuid.UUID
	if releaseID != uuid.Nil {
		release = &releaseID
	}
	return s.enqueueOperation(ctx, q, ownerID, a.ID, deployment.ID, release, requiresBuild)
}

// ClaimOperation selects one globally admissible operation. The advisory lock
// and count live in the same short transaction, which is what makes the build
// ceiling hold across independent Yacht processes rather than only goroutines.
func (s *Service) ClaimOperation(ctx context.Context) (Operation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Operation{}, fmt.Errorf("app: begin operation claim: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	if err := q.LockDeploymentAdmission(ctx); err != nil {
		return Operation{}, fmt.Errorf("app: lock operation admission: %w", err)
	}
	row, err := q.ClaimNextDeploymentOperation(ctx, dbgen.ClaimNextDeploymentOperationParams{
		LeaseDuration:       leaseInterval(),
		MaxConcurrentBuilds: int64(s.opts.MaxConcurrentBuilds),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Operation{}, ErrNotFound
		}
		return Operation{}, fmt.Errorf("app: claim deployment operation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Operation{}, fmt.Errorf("app: commit operation claim: %w", err)
	}
	return toOperation(row), nil
}

func (s *Service) claimOperation(
	ctx context.Context, ownerID string, id uuid.UUID,
) (Operation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Operation{}, fmt.Errorf("app: begin operation claim: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	if err := q.LockDeploymentAdmission(ctx); err != nil {
		return Operation{}, fmt.Errorf("app: lock operation admission: %w", err)
	}
	row, err := q.ClaimDeploymentOperation(ctx, dbgen.ClaimDeploymentOperationParams{
		LeaseDuration: leaseInterval(), ID: id, OwnerID: ownerID,
		MaxConcurrentBuilds: int64(s.opts.MaxConcurrentBuilds),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Operation{}, ErrNotFound
		}
		return Operation{}, fmt.Errorf("app: claim deployment operation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Operation{}, fmt.Errorf("app: commit operation claim: %w", err)
	}
	return toOperation(row), nil
}

func (s *Service) transitionOperation(
	ctx context.Context, op *Operation, next string,
) error {
	if op.ClaimToken == nil {
		return ErrOperationClaimLost
	}
	row, err := s.q.TransitionDeploymentOperation(ctx,
		dbgen.TransitionDeploymentOperationParams{
			NextStatus: next, OwnerID: op.OwnerID, ID: op.ID,
			ExpectedStatus: op.Status, ClaimToken: pgUUID(*op.ClaimToken),
		})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOperationClaimLost
		}
		return fmt.Errorf("app: transition operation %s to %s: %w", op.ID, next, err)
	}
	*op = toOperation(row)
	return nil
}

func (s *Service) renewOperation(ctx context.Context, op Operation) error {
	if op.ClaimToken == nil {
		return ErrOperationClaimLost
	}
	n, err := s.q.RenewDeploymentOperationLease(ctx,
		dbgen.RenewDeploymentOperationLeaseParams{
			LeaseDuration: leaseInterval(), OwnerID: op.OwnerID, ID: op.ID,
			ClaimToken: pgUUID(*op.ClaimToken),
		})
	if err != nil {
		return fmt.Errorf("app: renew operation lease: %w", err)
	}
	if n != 1 {
		return ErrOperationClaimLost
	}
	return nil
}

func (s *Service) maintainOperationLease(
	ctx context.Context, op Operation,
) (context.Context, func()) {
	work, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(done)
			cancel()
		})
	}
	s.guard.Go("deploy lease", func() {
		// A lease nobody renews is somebody else's to take, so the work ends
		// with this however this ends.
		defer cancel()
		tick := time.NewTicker(operationLease / 3)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-work.Done():
				return
			case <-tick.C:
				if err := s.renewOperation(work, op); err != nil {
					s.log.Warn("operation lease lost", "operation_id", op.ID, "error", err)
					return
				}
			}
		}
	})
	return work, stop
}

func (s *Service) reclaimOperations(ctx context.Context) error {
	rows, err := s.q.ReclaimExpiredDeploymentOperations(ctx)
	if err != nil {
		return fmt.Errorf("app: reclaim expired operations: %w", err)
	}
	for _, row := range rows {
		s.log.Info("expired operation returned to queue", "operation_id", row.ID)
	}
	return nil
}

// CancelLiveDeployment cancels whatever operation is currently holding an app.
//
// Named rather than identified, because the caller wanting to stop a deploy has
// the app in hand and not an operation id — and handing the web layer a way to
// read operation ids only so it can pass one straight back is a wider surface
// than the thing it wants to do.
//
// ErrNotFound means nothing was in flight, which is also what the second click
// on a page that has gone stale produces.
func (s *Service) CancelLiveDeployment(ctx context.Context, ownerID, name string) error {
	row, err := s.q.GetApp(ctx, dbgen.GetAppParams{OwnerID: ownerID, Name: name})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("app: read cancellation target: %w", err)
	}
	op, err := s.liveOperation(ctx, toApp(row))
	if err != nil {
		return err
	}
	return s.CancelOperation(ctx, ownerID, op.ID)
}

// CancelOperation makes cancellation terminal before any best-effort cluster
// cleanup. Clearing the claim token in the same transaction is what prevents a
// worker already past its last checkpoint from publishing success afterward.
func (s *Service) CancelOperation(ctx context.Context, ownerID string, id uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("app: begin operation cancellation: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	row, err := q.CancelDeploymentOperation(ctx, dbgen.CancelDeploymentOperationParams{
		OwnerID: ownerID, ID: id,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("app: cancel deployment operation: %w", err)
	}
	if _, err := q.FinishDeployment(ctx, dbgen.FinishDeploymentParams{
		OwnerID: ownerID, ID: row.DeploymentID,
		Status: OperationCancelled, Message: row.Message,
	}); err != nil {
		return fmt.Errorf("app: record cancelled deployment: %w", err)
	}
	var cancelledBuild *dbgen.GetBuildMetaForDeploymentRow
	if row.RequiresBuild {
		build, readErr := q.GetBuildMetaForDeployment(ctx, dbgen.GetBuildMetaForDeploymentParams{
			OwnerID: ownerID, DeploymentID: row.DeploymentID,
		})
		if readErr != nil && !errors.Is(readErr, pgx.ErrNoRows) {
			return fmt.Errorf("app: read cancelled build: %w", readErr)
		}
		if readErr == nil {
			cancelledBuild = &build
			if build.Status == BuildRunning {
				finished, finishErr := q.FinishBuild(ctx, dbgen.FinishBuildParams{
					ID: build.ID, Status: BuildFailed, Message: row.Message,
				})
				if finishErr != nil {
					return fmt.Errorf("app: record cancelled build: %w", finishErr)
				}
				meta := dbgen.GetBuildMetaForDeploymentRow(finished)
				cancelledBuild = &meta
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("app: commit operation cancellation: %w", err)
	}
	if cancelledBuild != nil && cancelledBuild.JobName != "" {
		if s.builder == nil {
			return ErrNoBuilder
		}
		if err := s.builder.CancelBuild(ctx, cancelledBuild.JobName); err != nil {
			return fmt.Errorf("app: cancel build job: %w", err)
		}
	}
	return nil
}

// completeOperation fences the terminal attempt, deployment history, and
// active pointer in one transaction. Cancellation or lease reclaim clears the
// token first, so a displaced worker changes none of the three.
func (s *Service) completeOperation(ctx context.Context, op Operation, cause error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("app: begin operation completion: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	status, deployStatus, message := OperationSucceeded, DeploySucceeded, ""
	if cause != nil {
		status, deployStatus, message = OperationFailed, DeployFailed, cause.Error()
	}
	if op.ClaimToken == nil {
		return ErrOperationClaimLost
	}
	expected := op.Status
	if cause == nil {
		expected = OperationVerifying
	}
	n, err := q.FinishDeploymentOperation(ctx, dbgen.FinishDeploymentOperationParams{
		Status: status, Message: message, OwnerID: op.OwnerID, ID: op.ID,
		ExpectedStatus: expected, ClaimToken: pgUUID(*op.ClaimToken),
	})
	if err != nil {
		return fmt.Errorf("app: fence operation completion: %w", err)
	}
	if n != 1 {
		return ErrOperationClaimLost
	}
	if _, err := q.FinishDeployment(ctx, dbgen.FinishDeploymentParams{
		OwnerID: op.OwnerID, ID: op.DeploymentID,
		Status: deployStatus, Message: message,
	}); err != nil {
		return fmt.Errorf("app: finish fenced deployment: %w", err)
	}
	if cause == nil && op.ReleaseID != nil {
		n, err := q.SetActiveRelease(ctx, dbgen.SetActiveReleaseParams{
			OwnerID: op.OwnerID, AppID: op.AppID, ReleaseID: pgUUID(*op.ReleaseID),
		})
		if err != nil || n != 1 {
			if err == nil {
				err = fmt.Errorf("updated %d rows", n)
			}
			return fmt.Errorf("app: activate fenced release: %w", err)
		}
	}
	// The idle clock restarts when a deploy ends as well as when it begins: a
	// build can take longer than an app's idle time, and an app that slept the
	// moment its new version came up would greet whoever deployed it with the
	// waker.
	if err := q.ResetIdleClock(ctx, dbgen.ResetIdleClockParams{
		OwnerID: op.OwnerID, ID: op.AppID,
	}); err != nil {
		return fmt.Errorf("app: restart idle clock: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("app: commit operation completion: %w", err)
	}
	s.emitDeployFinished(ctx, op, cause)
	return cause
}

func (s *Service) operationApp(ctx context.Context, op Operation) (App, error) {
	row, err := s.q.GetAppByID(ctx, dbgen.GetAppByIDParams{
		OwnerID: op.OwnerID, ID: op.AppID,
	})
	if err != nil {
		return App{}, fmt.Errorf("app: read admitted app: %w", err)
	}
	return toApp(row), nil
}

func (s *Service) operationRelease(ctx context.Context, op Operation) (Release, error) {
	if op.ReleaseID == nil {
		return Release{}, errors.New("app: admitted operation has no release")
	}
	row, err := s.q.GetAppRelease(ctx, dbgen.GetAppReleaseParams{
		OwnerID: op.OwnerID, AppID: op.AppID, ID: *op.ReleaseID,
	})
	if err != nil {
		return Release{}, fmt.Errorf("app: read admitted release: %w", err)
	}
	return toRelease(row), nil
}

// recordBuiltRelease writes the built release and advances the operation to
// applying in one transaction, under the operation's row lock. The release is
// made here rather than before, so a worker that has lost its claim (stalled
// past its lease while another process took the operation over) makes no
// release at all, rather than one nothing points at. The digest is resolved
// by the caller, outside the lock, because it asks the registry.
func (s *Service) recordBuiltRelease(
	ctx context.Context, op *Operation, a App, sourceRevision, digest string,
) (App, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return a, fmt.Errorf("app: begin built release checkpoint: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := fencedBuildingOperation(ctx, tx, *op); err != nil {
		return a, err
	}
	q := s.q.WithTx(tx)
	// What deploys next carries every edit saved for it; see createRelease.
	if err := s.commitStaged(ctx, q, &a); err != nil {
		return a, err
	}
	release, err := s.recordRelease(ctx, q, a, sourceRevision, digest, "deployment")
	if err != nil {
		return a, err
	}
	if n, err := q.SetDeploymentRelease(ctx, dbgen.SetDeploymentReleaseParams{
		OwnerID: op.OwnerID, DeploymentID: op.DeploymentID,
		ReleaseID: pgUUID(release.ID),
	}); err != nil || n != 1 {
		if err == nil {
			err = fmt.Errorf("updated %d rows", n)
		}
		return a, fmt.Errorf("app: link built release: %w", err)
	}
	n, err := q.SetClaimedOperationRelease(ctx, dbgen.SetClaimedOperationReleaseParams{
		ReleaseID: pgUUID(release.ID), OwnerID: op.OwnerID, ID: op.ID,
		ExpectedStatus: OperationBuilding, ClaimToken: pgUUID(*op.ClaimToken),
	})
	if err != nil {
		return a, fmt.Errorf("app: attach built release: %w", err)
	}
	if n != 1 {
		return a, ErrOperationClaimLost
	}
	row, err := q.TransitionDeploymentOperation(ctx,
		dbgen.TransitionDeploymentOperationParams{
			NextStatus: OperationApplying, OwnerID: op.OwnerID, ID: op.ID,
			ExpectedStatus: OperationBuilding, ClaimToken: pgUUID(*op.ClaimToken),
		})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return a, ErrOperationClaimLost
		}
		return a, fmt.Errorf("app: advance built release to apply: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return a, fmt.Errorf("app: commit built release checkpoint: %w", err)
	}
	*op = toOperation(row)
	return a, nil
}

func fencedBuildingOperation(ctx context.Context, tx pgx.Tx, op Operation) error {
	if op.ClaimToken == nil {
		return ErrOperationClaimLost
	}
	var status string
	var token uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT status, claim_token
		FROM deployment_operations
		WHERE owner_id = $1 AND id = $2
		FOR UPDATE`, op.OwnerID, op.ID).Scan(&status, &token)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOperationClaimLost
		}
		return fmt.Errorf("app: lock building operation: %w", err)
	}
	if status != OperationBuilding || token != *op.ClaimToken {
		return ErrOperationClaimLost
	}
	return nil
}

// createFencedBuild linearizes the durable build row with operation ownership.
// Recovery takes the same operation row lock before deciding that a missing row
// is safe to retry, so exactly one side can win the crash window.
func (s *Service) createFencedBuild(
	ctx context.Context, op Operation, a App,
) (dbgen.Build, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return dbgen.Build{}, fmt.Errorf("app: begin fenced build row: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := fencedBuildingOperation(ctx, tx, op); err != nil {
		return dbgen.Build{}, err
	}
	q := s.q.WithTx(tx)
	if _, err := q.GetBuildMetaForDeployment(ctx, dbgen.GetBuildMetaForDeploymentParams{
		OwnerID: op.OwnerID, DeploymentID: op.DeploymentID,
	}); err == nil {
		return dbgen.Build{}, ErrOperationRecoveryPending
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return dbgen.Build{}, fmt.Errorf("app: inspect fenced build row: %w", err)
	}
	row, err := q.CreateBuild(ctx, dbgen.CreateBuildParams{
		OwnerID: op.OwnerID, AppID: a.ID, DeploymentID: op.DeploymentID,
		RepoUrl: a.Repo.URL, RepoRef: a.Repo.Ref(),
	})
	if err != nil {
		return dbgen.Build{}, fmt.Errorf("app: record fenced build: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return dbgen.Build{}, fmt.Errorf("app: commit fenced build row: %w", err)
	}
	return row, nil
}

func (s *Service) setFencedBuildJob(
	ctx context.Context, op Operation, buildID uuid.UUID, jobName string,
) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("app: begin fenced build job: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := fencedBuildingOperation(ctx, tx, op); err != nil {
		return err
	}
	if err := s.q.WithTx(tx).SetBuildJob(ctx, dbgen.SetBuildJobParams{
		ID: buildID, JobName: jobName,
	}); err != nil {
		return fmt.Errorf("app: record fenced build job: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("app: commit fenced build job: %w", err)
	}
	return nil
}

// finishFencedBuild records a build's result under the operation's row lock.
// A build that pushed also leaves, in the same transaction, everything the
// release after it is made from: the app's new image, the user the image
// runs as, and the names its Dockerfile declares. A process that stops after
// this commit leaves them for the reconciler, which resumes from them; one
// that wrote them after it would leave a release made without the user, which
// an image whose USER is a name cannot start under.
func (s *Service) finishFencedBuild(
	ctx context.Context, op Operation, buildID uuid.UUID,
	status, message, image string, result orchestrator.BuildResult,
) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("app: begin fenced build result: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := fencedBuildingOperation(ctx, tx, op); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	if _, err := q.FinishBuild(ctx, dbgen.FinishBuildParams{
		ID: buildID, Status: status, Message: message, Image: image, CommitSha: result.CommitSHA,
	}); err != nil {
		return fmt.Errorf("app: record fenced build result: %w", err)
	}
	if status == BuildSucceeded {
		if result.BuildArgs != nil {
			if err := q.SetBuildArgs(ctx, dbgen.SetBuildArgsParams{
				ID: buildID, BuildArgs: result.BuildArgs,
			}); err != nil {
				return fmt.Errorf("app: record the build's arguments: %w", err)
			}
		}
		if result.RunAsUser > 0 {
			if err := q.SetAppRunAsUser(ctx, dbgen.SetAppRunAsUserParams{
				OwnerID: op.OwnerID, ID: op.AppID, RunAsUser: result.RunAsUser,
			}); err != nil {
				return fmt.Errorf("app: record the image's user: %w", err)
			}
		}
		if _, err := q.SetAppImage(ctx, dbgen.SetAppImageParams{
			OwnerID: op.OwnerID, ID: op.AppID, Image: image,
		}); err != nil {
			return fmt.Errorf("app: record built image: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("app: commit fenced build result: %w", err)
	}
	return nil
}

// stopOrphanedBuild runs once a build's Job exists and stops it if the
// operation it was for is no longer this worker's. The job's name is recorded
// before the Job is made, so a cancellation landing between the two finds a
// name and nothing to delete under it; without this look the build would run
// on until the next lease renewal noticed. A cancellation after this look
// finds the Job and deletes it itself. A store that cannot be read is not
// evidence of either, and is left to the lease.
func (s *Service) stopOrphanedBuild(
	ctx context.Context, stop context.CancelFunc, op Operation, jobName string,
) {
	err := s.checkOperationClaim(ctx, op)
	if !errors.Is(err, ErrOperationClaimLost) && !errors.Is(err, pgx.ErrNoRows) {
		return
	}
	stop()
	// Bounded, because this runs inside the build: a cluster that does not
	// answer must not hold the worker past the deletion the build makes of
	// its own Job on the way out.
	del, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.builder.CancelBuild(del, jobName); err != nil {
		s.log.Warn("delete a build whose operation was lost",
			"operation_id", op.ID, "job", jobName, "error", err)
	}
}

func (s *Service) buildOperation(ctx context.Context, op *Operation, a App) (App, error) {
	if a.Source != SourceGit {
		return a, nil
	}
	if !s.CanBuild(ctx) {
		return a, ErrNoBuilder
	}
	// A deploy made by `up` builds the archive it was given in place of the
	// repository: the same build, with the clone swapped for a fetch. The
	// archive goes once the build is over, whichever way it went.
	upload, uploaded := s.uploadFor(ctx, *op)
	if uploaded {
		defer s.purgeUpload(ctx, op.OwnerID, upload)
	}
	image, err := s.images.ImageFor(ctx, op.OwnerID, a.Name, revisionFor(op.DeploymentID))
	if err != nil {
		return a, err
	}
	recorded := a
	if uploaded {
		// What the build row says it built from, since there is no
		// repository to name: the upload, which the deploy links to.
		recorded.Repo = Repo{URL: UploadTriggerPrefix + upload.ID.String(), Branch: "upload", Subdir: a.Repo.Subdir}
	}
	row, err := s.createFencedBuild(ctx, *op, recorded)
	if err != nil {
		return a, err
	}
	auth, err := s.images.DockerConfig(ctx)
	if err != nil {
		return a, err
	}
	var repoToken, sourceURL, sourceToken string
	if uploaded {
		sourceURL, sourceToken, err = s.sourceFetch(ctx, op.OwnerID, upload)
	} else {
		// A repository reached through the GitHub App is cloned with a token
		// for it alone, minted now and never stored. Refused here rather
		// than tried anonymously: a private repository's clone would fail
		// anyway, and a public one built after its access was taken away is
		// a build nobody allowed. Recorded on the build, so the page says
		// why.
		repoToken, err = s.gitHubCloneToken(ctx, a)
	}
	// The app's variables, for the Dockerfile's ARGs. A variable that cannot
	// be read fails the build here, said on the build, rather than building
	// an image without it.
	var vars map[string]string
	var redact []string
	if err == nil {
		vars, redact, err = s.buildVariables(ctx, op.OwnerID, a)
	}
	if err != nil {
		if finErr := s.finishFencedBuild(ctx, *op, row.ID, BuildFailed, err.Error(), "",
			orchestrator.BuildResult{}); finErr != nil {
			return a, finErr
		}
		return a, err
	}
	req := orchestrator.BuildRequest{
		Owner: orchestrator.OwnerID(op.OwnerID), App: a.Name, Image: image,
		RepoURL: a.Repo.URL, Ref: a.Repo.Ref(), Subdir: a.Repo.Subdir,
		Dockerfile: a.DockerfilePath,
		Insecure:   s.images.Insecure(ctx), RegistryAuth: auth,
		RepoToken: repoToken,
		Variables: vars, Redact: redact,
		Log:        s.buildLogger(ctx, row.ID),
		PushLayout: s.layoutPush(),
	}
	if uploaded {
		// The archive is the directory `up` was run in, which is the
		// subdirectory a monorepo's app builds from: nothing to descend into.
		req.RepoURL, req.Ref, req.Subdir = "", "", ""
		req.SourceURL, req.SourceToken = sourceURL, sourceToken
	}
	jobName := s.builder.BuildJobName(req)
	if err := s.setFencedBuildJob(ctx, *op, row.ID, jobName); err != nil {
		return a, err
	}
	buildCtx, stopBuild := context.WithCancel(ctx)
	defer stopBuild()
	req.Created = func() { s.stopOrphanedBuild(buildCtx, stopBuild, *op, jobName) }
	result, buildErr := s.builder.Build(buildCtx, req)
	status, message, pushed := BuildSucceeded, "", image
	if buildErr != nil {
		status, message, pushed = BuildFailed, buildErr.Error(), ""
	}
	if err := s.finishFencedBuild(ctx, *op, row.ID, status, message, pushed, result); err != nil {
		return a, err
	}
	if buildErr != nil {
		return a, buildErr
	}
	a.Image = image
	if fresh, readErr := s.Get(ctx, op.OwnerID, a.Name); readErr == nil {
		a = fresh
	}
	digest, err := s.releaseDigest(ctx, a)
	if err != nil {
		return a, err
	}
	return s.recordBuiltRelease(ctx, op, a,
		cmp.Or(result.CommitSHA, revisionFor(op.DeploymentID)), digest)
}

func rolloutHealthy(status orchestrator.AppStatus) bool {
	if status.ObservedGeneration < status.Generation {
		return false
	}
	if status.Desired == 0 {
		return status.Ready == 0 && status.Available == 0
	}
	// Ready and Available count every revision's pods. With an old pod still
	// serving beside a new one crash-looping, both read as enough, and the
	// deploy was passed: the rollout is through only when no pod of the old
	// revision is left, which with nothing unavailable allowed is only once
	// the new ones are available.
	return status.AvailableCondition &&
		status.Pods <= status.Updated &&
		status.Updated >= status.Desired &&
		status.Ready >= status.Desired &&
		status.Available >= status.Desired
}

func rolloutReason(status orchestrator.AppStatus) string {
	if status.Reason != "" && status.Message != "" {
		return status.Reason + ": " + status.Message
	}
	if status.Message != "" {
		return status.Message
	}
	if status.Reason != "" {
		return status.Reason
	}
	return fmt.Sprintf("%d/%d replicas updated, %d ready, %d available",
		status.Updated, status.Desired, status.Ready, status.Available)
}

// DefaultRolloutSettle is how long a new version must stay healthy, with no
// restart, before its deploy succeeds: long enough for a process that dies a
// few seconds into its start, as one with a bad flag or a missing variable
// does, to have died.
const DefaultRolloutSettle = 10 * time.Second

// rolloutBudget is how long a release's rollout is waited for: its
// healthcheck timeout when it has one, and the engine's otherwise. The
// release's rather than the app's, so a rollback is given the patience the
// release it restores was deployed with.
func (s *Service) rolloutBudget(release Release) time.Duration {
	if release.HealthTimeoutSeconds > 0 {
		return time.Duration(release.HealthTimeoutSeconds) * time.Second
	}
	return s.opts.RolloutTimeout
}

// readiness is what a release's pods must pass to be ready: its health check
// when it has one, and otherwise a connection to its port; neither for one
// with no port, which is ready when it starts. portVar is the PORT the
// release sets for itself, which then wins over the one datahuru would give
// it ("secret" when it is a secret, whose value is not ours to read).
type readiness struct {
	healthPath string
	port       int32
	portVar    string
}

func readinessOf(r Release) readiness {
	ready := readiness{healthPath: r.HealthPath, port: r.Port, portVar: r.Env["PORT"]}
	if slices.Contains(r.SecretKeys, "PORT") {
		ready.portVar = "secret"
	}
	return ready
}

// readinessLogTail is how many lines of the new version's output a failed
// readiness check quotes: enough for the error a process died with, few
// enough that the message stays a message.
const readinessLogTail = 5

// rolloutTimedOut is a rollout that ran out of budget, saying which budget
// when it was the app's own: "not ready within 30s" points at the setting
// somebody chose, where "timed out" leaves them to remember it.
//
// A readiness check that never passed is said in plain words with what to
// change, as Railway does, because the cluster's own reason ("0/1 replicas
// ready") says only that it failed: the port the check knocked on and the
// PORT the app was given, the health check's path, whether the old version
// is still serving, and how the new one last exited and what it printed,
// which is most often the answer.
func (s *Service) rolloutTimedOut(
	ctx context.Context, a App, budget time.Duration, ready readiness, status orchestrator.AppStatus,
) error {
	reason := rolloutReason(status)
	within := budget.String()
	if budget != s.opts.RolloutTimeout {
		within = "the healthcheck timeout of " + within
	}
	if ready.healthPath == "" && ready.port <= 0 {
		if budget != s.opts.RolloutTimeout {
			return fmt.Errorf("app: rollout verification timed out: not ready within %s: %s", within, reason)
		}
		return fmt.Errorf("app: rollout verification timed out: %s", reason)
	}

	serving := "so nothing is serving yet."
	if a.ActiveReleaseID != nil {
		serving = "so the previous version is still serving."
	}
	listen := fmt.Sprintf("Make your app listen on $PORT (%d)", ready.port)
	switch ready.portVar {
	case "", strconv.Itoa(int(ready.port)):
	case "secret":
		listen = fmt.Sprintf("Your PORT secret is used instead of %d: make it %d, or remove it, and make your app listen on $PORT",
			ready.port, ready.port)
	default:
		listen = fmt.Sprintf("Your PORT variable is %s, but traffic and the check go to port %d: remove PORT, or set the port in Settings to %s",
			ready.portVar, ready.port, ready.portVar)
	}

	var lines []string
	if ready.healthPath != "" {
		lines = append(lines,
			fmt.Sprintf("app: The new version's health check at %s never passed within %s, %s", ready.healthPath, within, serving),
			fmt.Sprintf("%s, and make %s answer with a 2xx once it is up, or change the health check path in Settings.",
				listen, ready.healthPath))
	} else {
		lines = append(lines,
			fmt.Sprintf("app: The new version never answered on port %d within %s, %s", ready.port, within, serving),
			fmt.Sprintf("%s, or set the port in Settings to the one it listens on.", listen))
	}
	if status.LastExit != "" {
		lines = append(lines, "It last exited with "+status.LastExit+".")
	}
	lines = append(lines, "Rollout: "+reason)
	if output := s.newVersionOutput(ctx, a); len(output) > 0 {
		lines = append(lines, "Its last output:")
		lines = append(lines, output...)
	}
	return errors.New(strings.Join(lines, "\n"))
}

// newVersionOutput is the last few lines a release's new pod printed, for a
// deploy that failed because of it; nil when there is none, or it cannot be
// read. Best effort: the deploy has failed either way, and a log the cluster
// is slow to give is not worth holding the failure up for.
//
// The new pod is the newest of the app's pods that is not ready, which is
// the one the rollout waited on: the old version's are ready, and serving.
// A pod that has restarted is read from its last run, which is the one that
// died and so the one with the reason in it.
func (s *Service) newVersionOutput(ctx context.Context, a App) []string {
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pods, err := s.orch.Pods(read, orchestrator.PodListOptions{
		Namespace: a.Namespace, ManagedOnly: true, Owner: orchestrator.OwnerID(a.OwnerID),
	})
	if err != nil {
		return nil
	}
	var newest *orchestrator.PodInfo
	for i, p := range pods {
		if p.App != a.Name || (p.Total > 0 && p.Ready >= p.Total) {
			continue
		}
		if newest == nil || p.CreatedAt.After(newest.CreatedAt) {
			newest = &pods[i]
		}
	}
	if newest == nil {
		return nil
	}
	got, err := s.orch.Logs(read, orchestrator.LogOptions{
		Namespace: newest.Namespace, Pod: newest.Name, Tail: readinessLogTail, Previous: newest.Restarts > 0,
	})
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range got {
		if text := strings.TrimRight(l.Text, " \r\n"); text != "" {
			out = append(out, "  "+text)
		}
	}
	return out
}

func (s *Service) verifyRollout(
	ctx context.Context, a App, releaseID uuid.UUID, configVersion int64, started time.Time,
	budget time.Duration, ready readiness,
) error {
	// The settle window comes on top of the budget, so a version that is
	// ready at the last moment of its healthcheck timeout is still watched
	// for the whole window rather than passed for want of time.
	//
	// Looks are a poll interval apart, so the one that ends the window can
	// fall after both are over. A version still in its window then is watched
	// to the end of it: given up on at the stroke, one that was up all along
	// was said never to have answered, and the one before was put back.
	giveUp := time.NewTimer(time.Until(started.Add(budget + s.opts.RolloutSettle)))
	defer giveUp.Stop()
	over := false
	// No look at the cluster, though, may hang for ever.
	verify, cancel := context.WithDeadline(ctx,
		started.Add(budget+s.opts.RolloutSettle+recoveredRolloutObservationTimeout))
	defer cancel()
	ticker := time.NewTicker(s.opts.RolloutPollInterval)
	defer ticker.Stop()
	var last orchestrator.AppStatus
	// healthySince is when the new version was first seen healthy in its
	// current run, and restarts how many restarts it had by then; zero time
	// while it is not.
	var healthySince time.Time
	var restarts int32
	for {
		looked := time.Now()
		status, err := s.orch.AppStatus(verify, a.Ref())
		if err == nil {
			last = status
			healthy := convergenceMatches(status, releaseID, configVersion) && rolloutHealthy(status)
			if status.Terminal && !healthy {
				if notReadyInTime(status) {
					return s.rolloutTimedOut(ctx, a, budget, ready, status)
				}
				return fmt.Errorf("app: rollout failed: %s", rolloutReason(status))
			}
			switch {
			case healthy && healthySince.IsZero():
				if looked.Sub(started) > budget {
					return s.rolloutTimedOut(ctx, a, budget, ready, status)
				}
				healthySince, restarts = time.Now(), status.Restarts
			case !healthySince.IsZero() && status.Restarts > restarts:
				// Ready, and then crashed: a version that dies a moment after it
				// starts is ready for that moment, and is not a deploy that
				// succeeded.
				return fmt.Errorf("app: rollout failed: %s", restartedReason(status, status.Restarts-restarts))
			case !healthy:
				// Ready and then not, without a crash: its health check stopped
				// passing. Not a failure yet; it has the rest of its budget to
				// pass again, and the window starts over when it does.
				healthySince = time.Time{}
			}
			if healthy && time.Since(healthySince) >= s.opts.RolloutSettle {
				return nil
			}
		} else if !errors.Is(err, orchestrator.ErrNotFound) {
			return fmt.Errorf("%w: %v", ErrClusterObservation, err)
		}

		if over && healthySince.IsZero() {
			return s.rolloutTimedOut(ctx, a, budget, ready, last)
		}
		select {
		case <-verify.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return s.rolloutTimedOut(ctx, a, budget, ready, last)
		case <-giveUp.C:
			over = true
			if healthySince.IsZero() {
				return s.rolloutTimedOut(ctx, a, budget, ready, last)
			}
		case <-ticker.C:
		}
	}
}

// restartedReason says why a version that became ready failed its settle
// window, in the words crashed looks for, so the deploy is reported as one
// that crashed.
func restartedReason(status orchestrator.AppStatus, n int32) string {
	times := "once"
	if n > 1 {
		times = fmt.Sprintf("%d times", n)
	}
	msg := fmt.Sprintf("Crashed: the new version became ready and then restarted %s", times)
	if status.LastExit != "" {
		msg += "; it last exited with " + status.LastExit
	}
	return msg
}

func (s *Service) verifyRecoveredRollout(
	ctx context.Context, a App, releaseID uuid.UUID, configVersion int64, started time.Time,
	budget time.Duration, ready readiness,
) error {
	if time.Now().Before(started.Add(budget)) {
		return s.verifyRollout(ctx, a, releaseID, configVersion, started, budget, ready)
	}

	observe, cancel := context.WithTimeout(ctx, recoveredRolloutObservationTimeout)
	defer cancel()
	status, err := s.orch.AppStatus(observe, a.Ref())
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, orchestrator.ErrNotFound) {
			return fmt.Errorf("%w: %v", ErrClusterObservation, err)
		}
		return errors.New("app: rollout verification timed out: workload not found")
	}
	if convergenceMatches(status, releaseID, configVersion) && rolloutHealthy(status) {
		return nil
	}
	if status.Terminal && !notReadyInTime(status) {
		return fmt.Errorf("app: rollout failed: %s", rolloutReason(status))
	}
	return s.rolloutTimedOut(ctx, a, budget, ready, status)
}

// notReadyInTime is whether a rollout the cluster failed failed for want of
// readiness: its progress deadline, which is the deploy's own budget, run
// out. That is the same failure as the budget running out here, and is said
// the same way. Both clocks start together, so the cluster's is often the
// first to be seen, and its "ReplicaSet … has timed out progressing" left
// out the port the app should listen on.
func notReadyInTime(status orchestrator.AppStatus) bool {
	return status.Reason == orchestrator.ReasonProgressDeadlineExceeded
}

func (s *Service) executeOperation(ctx context.Context, op Operation) (failed error) {
	ctx, stopLease := s.maintainOperationLease(ctx, op)
	defer stopLease()
	defer s.failPanickedOperation(ctx, &op, &failed)
	if op.Status != OperationClaimed || op.Checkpoint != OperationClaimed {
		return ErrOperationRecoveryPending
	}
	a, err := s.operationApp(ctx, op)
	if err != nil {
		_ = s.completeOperation(ctx, op, err)
		return err
	}
	if op.RequiresBuild {
		if err = s.transitionOperation(ctx, &op, OperationBuilding); err == nil {
			a, err = s.buildOperation(ctx, &op, a)
		}
	} else {
		err = s.transitionOperation(ctx, &op, OperationApplying)
	}
	return s.applyAndVerifyOperation(ctx, op, a, err)
}

func (s *Service) applyAndVerifyOperation(
	ctx context.Context, op Operation, a App, stageErr error,
) (failed error) {
	defer s.failPanickedOperation(ctx, &op, &failed)
	err := stageErr
	// Every operation that reaches here is about to change the release the
	// app runs — a build, a redeploy, a rollback, a settings rollout — and so
	// every one runs the release's pre-deploy command first. A failure ends
	// the operation here, before anything is applied. Every error fails the
	// deploy, as an apply error does in this path; it is recovery, which
	// observes the cluster rather than acting on it, that tells a command's
	// failure from a cluster that could not be asked.
	if err == nil {
		err = s.preDeployOperation(ctx, op)
	}
	var release Release
	if err == nil {
		err = s.withAppConvergenceLock(ctx, op.AppID, func() error {
			if claimErr := s.checkOperationClaim(ctx, op); claimErr != nil {
				return claimErr
			}
			var readErr error
			a, readErr = s.operationApp(ctx, op)
			if readErr != nil {
				return readErr
			}
			release, readErr = s.operationRelease(ctx, op)
			if readErr != nil {
				return readErr
			}
			return s.applyRelease(ctx, s.q, a, &release)
		})
	}
	if err == nil {
		err = s.transitionOperation(ctx, &op, OperationVerifying)
	}
	if err == nil {
		err = s.verifyRollout(ctx, a, release.ID, a.ConfigVersion, op.StageStartedAt, s.rolloutBudget(release), readinessOf(release))
		s.keepFailedRolloutLog(ctx, op, a, release.ID, err)
	}
	if errors.Is(err, ErrClusterObservation) {
		// An API outage says nothing about the rollout. Preserve the verifying
		// checkpoint and let the app reconciler observe it again rather than
		// publishing a wave of false failures.
		if releaseErr := s.releaseRecoverableOperation(ctx, op); releaseErr != nil {
			return releaseErr
		}
		return err
	}
	return s.completeOperation(ctx, op, err)
}

// executeRecoveredBuildOperation starts at applying only for the recovery
// transaction in reconcile.go. General applying-stage recovery lives in the
// app reconciler, which first observes whether ApplyApp already took effect.
func (s *Service) executeRecoveredBuildOperation(ctx context.Context, op Operation) error {
	ctx, stopLease := s.maintainOperationLease(ctx, op)
	defer stopLease()
	if op.Status != OperationApplying || op.Checkpoint != OperationApplying ||
		op.ReleaseID == nil {
		return ErrOperationRecoveryPending
	}
	a, err := s.operationApp(ctx, op)
	if err != nil {
		return s.completeOperation(ctx, op, err)
	}
	return s.applyAndVerifyOperation(ctx, op, a, nil)
}

// failPanickedOperation, deferred by whatever moves an operation through its
// stages, fails the deploy that panicked. Left as it was, its lease would run
// out and the next worker would claim it and panic on it again, for ever.
//
// Deferred by the function holding op, not around it: each stage is recorded
// in that function's own copy, and the store refuses an ending from any other.
//
// A build that is recorded is left alone. Its Job goes on in the cluster
// without this process, and the reconciler settles it as it does one whose
// worker went away. One that panicked before it was recorded has no Job, and
// the reconciler would only queue it to be claimed again: it fails here.
func (s *Service) failPanickedOperation(ctx context.Context, op *Operation, failed *error) {
	p := recover()
	if p == nil {
		return
	}
	*failed = s.guard.Recovered("deploy", p)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if op.Status == OperationBuilding {
		_, err := s.q.GetBuildMetaForDeployment(ctx, dbgen.GetBuildMetaForDeploymentParams{
			OwnerID: op.OwnerID, DeploymentID: op.DeploymentID,
		})
		if err == nil {
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			// Queued again when its lease runs out, and decided then.
			s.log.Error("could not read the build of a deploy that panicked", "operation_id", op.ID, "error", err)
			return
		}
	}
	if err := s.completeOperation(ctx, *op, *failed); err != nil && !errors.Is(err, *failed) {
		s.log.Error("could not fail a deploy that panicked", "operation_id", op.ID, "error", err)
	}
}

func (s *Service) startClaimedOperation(ctx context.Context, op Operation) {
	s.guard.Go("deploy", func() {
		work, cancel := context.WithTimeout(ctx, deployTimeout)
		defer cancel()
		if err := s.executeOperation(work, op); err != nil &&
			!errors.Is(err, ErrOperationClaimLost) &&
			!errors.Is(err, ErrOperationRecoveryPending) {
			s.log.Warn("admitted deploy failed", "operation_id", op.ID, "error", err)
		}
	})
}

func (s *Service) startRecoveredBuildOperation(ctx context.Context, op Operation) {
	s.guard.Go("deploy", func() {
		work, cancel := context.WithTimeout(ctx, deployTimeout)
		defer cancel()
		if err := s.executeRecoveredBuildOperation(work, op); err != nil &&
			!errors.Is(err, ErrOperationClaimLost) {
			s.log.Warn("recovered build deploy failed", "operation_id", op.ID, "error", err)
		}
	})
}

func (s *Service) executeRecoveredAppOperation(ctx context.Context, op Operation) (failed error) {
	ctx, stopLease := s.maintainOperationLease(ctx, op)
	defer stopLease()
	defer s.failPanickedOperation(ctx, &op, &failed)
	if op.ClaimToken == nil ||
		(op.Status != OperationApplying && op.Status != OperationVerifying) {
		return ErrOperationRecoveryPending
	}

	// An applying stage may have stopped before its pre-deploy command
	// finished, or before it started; see recoverPreDeploy. A verifying one
	// applied, so its command had already succeeded.
	if op.Status == OperationApplying {
		if err := s.recoverPreDeploy(ctx, op); err != nil {
			// Only the command's own answer ends the deploy. Anything else
			// is left as the stage's other failures are: given back, or left
			// for the lease to expire, and looked at again.
			var failed *PreDeployFailure
			switch {
			case errors.As(err, &failed), errors.Is(err, ErrNoPreDeployer):
				return s.completeOperation(ctx, op, err)
			case errors.Is(err, ErrClusterObservation):
				if releaseErr := s.releaseRecoverableOperation(ctx, op); releaseErr != nil {
					return releaseErr
				}
			}
			return err
		}
	}

	var a App
	var release Release
	err := s.withAppConvergenceLock(ctx, op.AppID, func() error {
		if claimErr := s.checkOperationClaim(ctx, op); claimErr != nil {
			return claimErr
		}
		var readErr error
		a, readErr = s.operationApp(ctx, op)
		if readErr != nil {
			return readErr
		}
		release, readErr = s.operationRelease(ctx, op)
		if readErr != nil {
			return readErr
		}
		status, observeErr := s.orch.AppStatus(ctx, a.Ref())
		if observeErr != nil && !errors.Is(observeErr, orchestrator.ErrNotFound) {
			return fmt.Errorf("%w: %v", ErrClusterObservation, observeErr)
		}
		if observeErr != nil || !convergenceMatches(status, release.ID, a.ConfigVersion) {
			if applyErr := s.applyRelease(ctx, s.q, a, &release); applyErr != nil {
				return fmt.Errorf("%w: %v", ErrClusterObservation, applyErr)
			}
		}
		if op.Status == OperationApplying {
			return s.transitionOperation(ctx, &op, OperationVerifying)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrClusterObservation) {
			if releaseErr := s.releaseRecoverableOperation(ctx, op); releaseErr != nil {
				return releaseErr
			}
			return err
		}
		return err
	}
	err = s.verifyRecoveredRollout(ctx, a, release.ID, a.ConfigVersion, op.StageStartedAt,
		s.rolloutBudget(release), readinessOf(release))
	s.keepFailedRolloutLog(ctx, op, a, release.ID, err)
	if errors.Is(err, ErrClusterObservation) {
		if releaseErr := s.releaseRecoverableOperation(ctx, op); releaseErr != nil {
			return releaseErr
		}
		return err
	}
	return s.completeOperation(ctx, op, err)
}

func (s *Service) startRecoveredAppOperation(ctx context.Context, op Operation) {
	s.guard.Go("deploy", func() {
		work, cancel := context.WithTimeout(ctx, deployTimeout)
		defer cancel()
		if err := s.executeRecoveredAppOperation(work, op); err != nil &&
			!errors.Is(err, ErrOperationClaimLost) &&
			!errors.Is(err, ErrClusterObservation) {
			s.log.Warn("recovered app deploy failed", "operation_id", op.ID, "error", err)
		}
	})
}

// RunOperationAdmission reclaims expired ownership and promotes durable queued
// work while this process is alive. The claim token fences any worker that
// returns after another process has reclaimed its lease.
func (s *Service) RunOperationAdmission(ctx context.Context) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		guard.Alive(ctx, time.Second)
		if err := s.reclaimOperations(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.log.Warn("operation reclaim paused", "error", err)
		}
		// Before claiming, so a push that waited for a deploy to end is queued
		// in the same pass that would have been idle.
		if err := s.admitPendingPushes(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.log.Warn("waiting push admission paused", "error", err)
		}
		for {
			guard.Alive(ctx, time.Second)
			op, err := s.ClaimOperation(ctx)
			if errors.Is(err, ErrNotFound) {
				break
			}
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					s.log.Warn("operation admission paused", "error", err)
				}
				break
			}
			s.startClaimedOperation(ctx, op)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func toOperation(row dbgen.DeploymentOperation) Operation {
	out := Operation{
		ID: row.ID, OwnerID: row.OwnerID, AppID: row.AppID,
		DeploymentID: row.DeploymentID, RequiresBuild: row.RequiresBuild,
		Status: row.Status, Message: row.Message, CreatedAt: row.CreatedAt,
		Checkpoint: row.Checkpoint, StageStartedAt: row.StageStartedAt,
	}
	if row.ReleaseID.Valid {
		id := uuid.UUID(row.ReleaseID.Bytes)
		out.ReleaseID = &id
	}
	if row.ClaimedAt.Valid {
		v := row.ClaimedAt.Time
		out.ClaimedAt = &v
	}
	if row.FinishedAt.Valid {
		v := row.FinishedAt.Time
		out.FinishedAt = &v
	}
	if row.ClaimToken.Valid {
		v := uuid.UUID(row.ClaimToken.Bytes)
		out.ClaimToken = &v
	}
	if row.LeaseExpiresAt.Valid {
		v := row.LeaseExpiresAt.Time
		out.LeaseExpiresAt = &v
	}
	if row.CancelledAt.Valid {
		v := row.CancelledAt.Time
		out.CancelledAt = &v
	}
	return out
}

func leaseInterval() pgtype.Interval {
	return pgtype.Interval{
		Microseconds: int64(operationLease / time.Microsecond), Valid: true,
	}
}

func pgOptionalUUID(id *uuid.UUID) (out pgtype.UUID) {
	if id != nil {
		out.Bytes, out.Valid = *id, true
	}
	return out
}
