-- Deploy-on-push webhooks. See migration 00028.

-- name: UpsertAppHook :one
-- A new secret replaces the old one outright, so regenerating is also how a
-- leaked secret is revoked.
INSERT INTO app_hooks (app_id, owner_id, secret)
VALUES (@app_id, @owner_id, @secret)
ON CONFLICT (app_id) DO UPDATE
SET secret = excluded.secret, created_at = now(),
    last_delivery_at = NULL, last_delivery = ''
RETURNING *;

-- name: GetAppHook :one
SELECT * FROM app_hooks WHERE owner_id = @owner_id AND app_id = @app_id;

-- name: DeleteAppHook :execrows
DELETE FROM app_hooks WHERE owner_id = @owner_id AND app_id = @app_id;

-- name: GetHookForDelivery :one
-- By app id alone: a delivery carries no session and no owner. The signature,
-- checked against the secret read here, is what authorises it. A row with no
-- secret holds pushes from the GitHub App and is no webhook at all.
SELECT sqlc.embed(a), h.secret
FROM app_hooks h
JOIN apps a ON a.id = h.app_id AND a.owner_id = h.owner_id
WHERE h.app_id = @app_id AND h.secret IS NOT NULL;

-- name: RecordHookDelivery :exec
-- An upsert, because a push through the GitHub App reaches apps that have no
-- webhook of their own; the row it makes has no secret.
INSERT INTO app_hooks (app_id, owner_id, last_delivery_at, last_delivery)
VALUES (@app_id, @owner_id, now(), @result)
ON CONFLICT (app_id) DO UPDATE
SET last_delivery_at = now(), last_delivery = excluded.last_delivery;

-- name: MarkHookPending :exec
INSERT INTO app_hooks (app_id, owner_id, pending_at, pending_revision)
VALUES (@app_id, @owner_id, now(), @revision)
ON CONFLICT (app_id) DO UPDATE
SET pending_at = now(), pending_revision = excluded.pending_revision;

-- name: ListAdmissiblePushes :many
-- Pushes waiting behind a deploy that has since ended. An app whose deploy is
-- still live is left out, rather than tried and refused every half second, and
-- so are those the caller is holding back: they would fill the limit in front
-- of the ones that can go.
SELECT sqlc.embed(a), h.pending_revision
FROM app_hooks h
JOIN apps a ON a.id = h.app_id AND a.owner_id = h.owner_id
WHERE h.pending_at IS NOT NULL
  AND h.app_id <> ALL (coalesce(@held_back::uuid[], '{}'))
  AND NOT EXISTS (
      SELECT 1 FROM deployment_operations o
      WHERE o.app_id = h.app_id
        AND o.status IN ('queued', 'claimed', 'building', 'applying', 'verifying')
  )
ORDER BY h.pending_at
LIMIT @result_limit;

-- name: TakeHookPending :execrows
-- Cleared in the same transaction that admits the deploy, so a push is either
-- still waiting or has a deployment — never neither.
UPDATE app_hooks
SET pending_at = NULL, pending_revision = ''
WHERE app_id = @app_id AND pending_at IS NOT NULL;

-- name: DropHookPending :execrows
-- A queued push refused when its turn came, taken out only if it is still
-- the one that was refused: a newer push queued meanwhile stays, to be asked
-- about in its own turn. Why it was refused becomes the last delivery in the
-- same write, so nobody reads the slot empty with no reason given.
UPDATE app_hooks
SET pending_at = NULL, pending_revision = '',
    last_delivery_at = now(), last_delivery = @result
WHERE app_id = @app_id AND owner_id = @owner_id
  AND pending_at IS NOT NULL AND pending_revision = @revision;
