-- Public ports: ports on every machine whose number is the same outside and
-- inside the app. See the 00085 migration.

-- Claims one port for an app. No upsert: a conflict means the gap the
-- allocator chose was wrong or raced a write outside it, and the caller must
-- roll back and pick again rather than take another app's port.
-- name: CreatePublicPort :exec
INSERT INTO public_ports (owner_id, app_id, protocol, port)
VALUES (@owner_id, @app_id, @protocol, @port);

-- Everything an app holds, in the order the networking read turns into
-- ranges.
-- name: ListPublicPortsByApp :many
SELECT * FROM public_ports
WHERE owner_id = @owner_id AND app_id = @app_id
ORDER BY protocol, port;

-- Every row in the install's allocation range, so a new contiguous block is
-- picked from what is free. Not owner-scoped: one number on a machine belongs
-- to at most one app's protocol, whoever the owner is.
-- name: ListPublicPortHolds :many
SELECT * FROM public_ports
WHERE port BETWEEN @first AND @last
ORDER BY port, protocol;

-- How many a team holds, across all of its apps. Quota counts rows, not
-- ranges: a TCP port and the same number in UDP are two ports the machines
-- answer on.
-- name: CountPublicPorts :one
SELECT count(*)::bigint FROM public_ports
WHERE owner_id = @owner_id;

-- Serializes allocation across every Yacht replica for the length of the
-- transaction. The team quota's row lock cannot do it: two different teams
-- may not add the same port either, and a team with no quota row has no row
-- to lock. The key is arbitrary; it only has to be one no other use takes.
-- name: LockPublicPortAllocation :exec
SELECT pg_advisory_xact_lock(1497542998);

-- name: DeletePublicPorts :execrows
DELETE FROM public_ports
WHERE owner_id = @owner_id
  AND app_id = @app_id
  AND protocol = @protocol
  AND port BETWEEN @first AND @last;
