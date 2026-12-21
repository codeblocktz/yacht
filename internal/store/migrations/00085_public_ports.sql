-- Public ports: a range of ports on every machine, the same number outside
-- as the app listens on inside, for protocols whose peers are told the port
-- — WebRTC and SIP media, mostly.

-- +goose Up
-- +goose StatementBegin

-- One row per protocol and port. Unlike a TCP proxy there is one Service for
-- all of an app's rows rather than one row for the app: an app may hold
-- several ranges, and may hold the same number in TCP and UDP when the media
-- stack uses both.
CREATE TABLE public_ports (
    app_id     uuid NOT NULL REFERENCES apps (id) ON DELETE CASCADE,
    owner_id   text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,

    protocol   text NOT NULL CHECK (protocol IN ('tcp', 'udp')),

    -- The public port, which is also the port the app listens on. Unique
    -- with its protocol across the install, because every machine answers on
    -- every public port. The allocator also refuses a number another app
    -- holds in the other protocol; a unique key cannot express that while
    -- still letting one app hold both, so the allocation transaction does.
    port       integer NOT NULL CHECK (port BETWEEN 1 AND 65535),

    created_at timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (protocol, port)
);

CREATE INDEX public_ports_app_id_idx ON public_ports (app_id, protocol, port);
CREATE INDEX public_ports_owner_id_idx ON public_ports (owner_id);

-- How many public ports a team may hold, and a switch that refuses them
-- outright. Zero is unlimited, as in every other quota column; existing rows
-- mean what they did because both default to today's unlimited, allowed
-- behaviour.
ALTER TABLE team_quotas ADD COLUMN public_ports integer NOT NULL DEFAULT 0 CHECK (public_ports >= 0);
ALTER TABLE team_quotas ADD COLUMN no_public_ports boolean NOT NULL DEFAULT false;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE team_quotas DROP COLUMN IF EXISTS no_public_ports;
ALTER TABLE team_quotas DROP COLUMN IF EXISTS public_ports;
DROP TABLE IF EXISTS public_ports;
-- +goose StatementEnd
