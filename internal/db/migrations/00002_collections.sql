-- +goose Up
CREATE TABLE collection_pairings (
 owner uuid NOT NULL, monitor uuid NOT NULL,
 state text NOT NULL UNIQUE, verifier text NOT NULL,
 source jsonb NOT NULL, monitor_revision bigint NOT NULL,
 claimed boolean NOT NULL DEFAULT false,
 expires_at timestamptz NOT NULL DEFAULT (clock_timestamp()+interval '10 minutes'),
 PRIMARY KEY(owner,monitor),
 FOREIGN KEY(owner,monitor) REFERENCES monitors(owner,id) ON DELETE CASCADE
);
CREATE INDEX collection_pairing_expiry ON collection_pairings(expires_at);
CREATE TABLE collection_connections (
 owner uuid NOT NULL, monitor uuid NOT NULL,
 grant_id uuid NOT NULL UNIQUE, secret text NOT NULL,
 source jsonb NOT NULL, collection_name text NOT NULL,
 state text NOT NULL CHECK(state IN ('activating','active','suspended','blocked','revoking')),
 revision bigint NOT NULL DEFAULT 1,
 PRIMARY KEY(owner,monitor),
 FOREIGN KEY(owner,monitor) REFERENCES monitors(owner,id) ON DELETE CASCADE
);
ALTER TABLE runs ADD COLUMN connection_revision bigint;
ALTER TABLE runs ADD COLUMN connection_grant uuid;
CREATE TABLE collection_deliveries (
 owner uuid NOT NULL, monitor uuid NOT NULL, run uuid NOT NULL, grant_id uuid NOT NULL,
 event_id uuid NOT NULL UNIQUE, payload bytea,
 status text NOT NULL CHECK(status IN ('pending','paused','quota_exceeded','accepted','unauthorized','schema_changed','event_conflict','invalid_record','queue_full','discarded')),
 claim uuid, lease_until timestamptz,
 attempts int NOT NULL DEFAULT 0, last_attempt timestamptz, error_code text NOT NULL DEFAULT '',
 PRIMARY KEY(owner,monitor,run,grant_id),
 FOREIGN KEY(owner,monitor,run) REFERENCES runs(owner,monitor,id) ON DELETE CASCADE
);
CREATE INDEX collection_queue_owner ON collection_deliveries(owner) WHERE payload IS NOT NULL;
-- +goose Down
DROP TABLE collection_deliveries;
ALTER TABLE runs DROP COLUMN connection_revision, DROP COLUMN connection_grant;
DROP TABLE collection_connections,collection_pairings;
