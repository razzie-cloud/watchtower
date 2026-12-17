-- +goose Up
CREATE TABLE monitors (
 owner uuid NOT NULL, id uuid NOT NULL, name text NOT NULL,
 revision bigint NOT NULL DEFAULT 1, version bigint NOT NULL DEFAULT 1,
 generation bigint NOT NULL DEFAULT 1, paused boolean NOT NULL DEFAULT false,
 days int NOT NULL CHECK(days BETWEEN 1 AND 30), previews boolean NOT NULL,
 PRIMARY KEY(owner,id)
);
CREATE TABLE definitions (
 owner uuid, monitor uuid, version bigint, steps jsonb NOT NULL,
 created timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(owner,monitor,version),
 FOREIGN KEY(owner,monitor) REFERENCES monitors ON DELETE CASCADE
);
ALTER TABLE monitors ADD FOREIGN KEY(owner,id,version) REFERENCES definitions DEFERRABLE INITIALLY DEFERRED;
CREATE TABLE runs (
 owner uuid, monitor uuid, id uuid, version bigint NOT NULL, generation bigint NOT NULL,
 started timestamptz NOT NULL DEFAULT now(), finished timestamptz,
 status text NOT NULL CHECK(status IN ('running','success','failed','cancelled')),
 result jsonb, PRIMARY KEY(owner,monitor,id),
 FOREIGN KEY(owner,monitor,version) REFERENCES definitions ON DELETE CASCADE
);
CREATE UNIQUE INDEX one_live ON runs(owner,monitor) WHERE status='running';
CREATE INDEX timeline ON runs(owner,monitor,started DESC,id DESC);
CREATE INDEX live_expiry ON runs(started) WHERE status='running';
CREATE TABLE baselines (
 owner uuid, monitor uuid, version bigint NOT NULL, value jsonb NOT NULL,
 observed timestamptz NOT NULL DEFAULT now(), source uuid NOT NULL,
 PRIMARY KEY(owner,monitor),
 FOREIGN KEY(owner,monitor,version) REFERENCES definitions ON DELETE CASCADE
);
CREATE TABLE notifications (
 owner uuid, monitor uuid NOT NULL, id uuid, run uuid NOT NULL, step uuid NOT NULL,
 created timestamptz NOT NULL DEFAULT now(), seen boolean NOT NULL DEFAULT false,
 PRIMARY KEY(owner,id), UNIQUE(owner,monitor,run,step),
 FOREIGN KEY(owner,monitor) REFERENCES monitors ON DELETE CASCADE
);
CREATE INDEX inbox ON notifications(owner,created DESC);
CREATE INDEX inbox_expiry ON notifications(created);
CREATE TABLE fetch_limits (
 scope text PRIMARY KEY, lease uuid NOT NULL, expires timestamptz NOT NULL
);
CREATE INDEX limit_expiry ON fetch_limits(expires);
-- +goose Down
DROP TABLE fetch_limits, notifications, baselines, runs, definitions, monitors CASCADE;
