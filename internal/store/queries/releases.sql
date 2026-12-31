-- Release snapshots are owner-scoped at every read and write, like every
-- other resource. There is intentionally no update query: a release is a fact
-- about a past deployment, not editable configuration.

-- name: CreateAppRelease :one
INSERT INTO app_releases (
    owner_id, app_id, image_ref, image_digest, source, source_revision,
    replicas, port, cpu_request, cpu_limit, memory_request, memory_limit,
    internal, run_as_user, fs_group, scratch_paths,
    writable_root_filesystem, health_path, health_liveness,
    start_command, pre_deploy_command,
    cron_schedule, restart_policy, restart_max_retries, health_timeout_seconds,
    env, secret_keys, config_version, origin, args
)
VALUES (
    @owner_id, @app_id, @image_ref, @image_digest, @source, @source_revision,
    @replicas, @port, @cpu_request, @cpu_limit, @memory_request, @memory_limit,
    @internal, @run_as_user, @fs_group, @scratch_paths,
    @writable_root_filesystem, @health_path, @health_liveness,
    @start_command, @pre_deploy_command,
    @cron_schedule, @restart_policy, @restart_max_retries, @health_timeout_seconds,
    @env, @secret_keys, @config_version, @origin, @args
)
RETURNING *;

-- name: GetAppRelease :one
SELECT * FROM app_releases
WHERE owner_id = @owner_id AND app_id = @app_id AND id = @id;

-- name: ListAppReleases :many
SELECT * FROM app_releases
WHERE owner_id = @owner_id AND app_id = @app_id
ORDER BY created_at DESC, id DESC
LIMIT @result_limit;

-- name: SetDeploymentRelease :execrows
-- The release's image becomes the deployment's: for a deploy that built,
-- the first moment there is one to name.
UPDATE deployments
SET release_id = @release_id,
    image = COALESCE((SELECT r.image_ref FROM app_releases r WHERE r.id = @release_id), deployments.image)
WHERE deployments.owner_id = @owner_id AND deployments.id = @deployment_id
  AND deployments.release_id IS NULL
  AND EXISTS (
      SELECT 1 FROM app_releases r
      WHERE r.id = @release_id AND r.owner_id = @owner_id
        AND r.app_id = deployments.app_id
  );

-- name: SetActiveRelease :execrows
UPDATE apps
SET active_release_id = @release_id, updated_at = now()
WHERE apps.owner_id = @owner_id AND apps.id = @app_id
  AND EXISTS (
      SELECT 1 FROM app_releases r
      WHERE r.id = @release_id AND r.owner_id = @owner_id
        AND r.app_id = @app_id
  );

-- name: ListPendingReleaseBackfills :many
SELECT sqlc.embed(a), b.state, b.last_error, b.attempts
FROM app_release_backfills b
JOIN apps a ON a.id = b.app_id AND a.owner_id = b.owner_id
WHERE b.state IN ('pending', 'image_unavailable', 'blocked')
  AND b.next_attempt_at <= now()
  AND a.active_release_id IS NULL
ORDER BY b.next_attempt_at, b.app_id
LIMIT @result_limit;

-- name: GetAppForReleaseBackfill :one
SELECT * FROM apps
WHERE owner_id = @owner_id AND id = @app_id
FOR UPDATE;

-- name: SetReleaseBackfillState :execrows
-- Never over ready: another replica may have finished the app while this one
-- was failing at it.
UPDATE app_release_backfills
SET state = @state, last_error = @last_error,
    attempts = attempts + 1,
    next_attempt_at = CASE
        WHEN @state = 'pending' THEN now() + interval '1 minute'
        WHEN @state IN ('image_unavailable', 'blocked')
            THEN now() + interval '15 minutes'
        ELSE now()
    END,
    updated_at = now()
WHERE owner_id = @owner_id AND app_id = @app_id AND state <> 'ready';

-- name: GetReleaseBackfillState :one
SELECT * FROM app_release_backfills
WHERE owner_id = @owner_id AND app_id = @app_id;

-- name: CountPendingReleaseBackfills :one
SELECT count(*) FROM app_release_backfills WHERE state = 'pending';

-- name: NormalizeLegacyDeploymentStatuses :execrows
UPDATE deployments
SET status = 'succeeded', finished_at = COALESCE(finished_at, started_at)
WHERE status IN ('active', 'superseded');

-- name: IncrementAppConfigVersion :one
UPDATE apps
SET config_version = config_version + 1, updated_at = now()
WHERE owner_id = @owner_id AND id = @app_id
RETURNING config_version;

-- name: RestoreAppFromRelease :one
-- Rollback makes the app's desired state the release's again, so the next edit
-- builds on what is running rather than quietly rolling forward to what was
-- replaced. Only release-owned fields: hostnames, networking, storage and the
-- repository are current state and stay as they are. The uid is a build's
-- discovery for a Git app, and belongs to the image being restored.
UPDATE apps
SET image           = r.image_ref,
    replicas        = r.replicas,
    port            = r.port,
    cpu_request     = r.cpu_request,
    cpu_limit       = r.cpu_limit,
    memory_request  = r.memory_request,
    memory_limit    = r.memory_limit,
    internal        = r.internal,
    health_path     = r.health_path,
    health_liveness = r.health_liveness,
    start_command      = r.start_command,
    pre_deploy_command = r.pre_deploy_command,
    cron_schedule          = r.cron_schedule,
    restart_policy         = r.restart_policy,
    restart_max_retries    = r.restart_max_retries,
    health_timeout_seconds = r.health_timeout_seconds,
    run_as_user     = CASE WHEN apps.source = 'git' THEN r.run_as_user ELSE apps.run_as_user END,
    config_version  = apps.config_version + 1,
    updated_at      = now()
FROM app_releases r
WHERE apps.owner_id = @owner_id AND apps.id = @app_id
  AND r.id = @release_id AND r.owner_id = @owner_id AND r.app_id = apps.id
RETURNING apps.*;
