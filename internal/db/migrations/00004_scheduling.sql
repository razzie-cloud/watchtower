-- +goose Up
ALTER TABLE monitors
 ADD COLUMN frequency int NOT NULL DEFAULT 0 CHECK(frequency IN (0,5,15,30,60,180,360,720,1440)),
 ADD COLUMN schedule_host text,
 ADD COLUMN next_due timestamptz,
 ADD COLUMN retry_at timestamptz,
 ADD COLUMN schedule_state text NOT NULL DEFAULT '' CHECK(schedule_state IN ('','quota','busy','gateway','failure','suspended')),
 ADD COLUMN schedule_failures int NOT NULL DEFAULT 0,
 ADD COLUMN schedule_claim uuid,
 ADD COLUMN claim_until timestamptz;
CREATE INDEX scheduled_due ON monitors ((greatest(next_due,retry_at)),owner,id)
 WHERE frequency>0 AND NOT paused AND schedule_state<>'suspended';

ALTER TABLE runs ADD COLUMN origin text NOT NULL DEFAULT 'manual' CHECK(origin IN ('manual','scheduled'));

CREATE TABLE source_starts (owner uuid NOT NULL, host text NOT NULL, started timestamptz NOT NULL);
CREATE INDEX source_starts_time ON source_starts(started);
CREATE INDEX source_starts_owner ON source_starts(owner,started);
CREATE INDEX source_starts_host ON source_starts(host,started);
CREATE INDEX source_starts_owner_host ON source_starts(owner,host,started);
CREATE TABLE source_leases (lease uuid PRIMARY KEY, host text NOT NULL, expires timestamptz NOT NULL);
CREATE INDEX source_leases_host ON source_leases(host,expires);
CREATE INDEX source_leases_expiry ON source_leases(expires);

-- +goose Down
DROP TABLE source_leases,source_starts;
DROP INDEX scheduled_due;
ALTER TABLE runs DROP COLUMN origin;
ALTER TABLE monitors DROP COLUMN frequency,DROP COLUMN schedule_host,DROP COLUMN next_due,
 DROP COLUMN retry_at,DROP COLUMN schedule_state,DROP COLUMN schedule_failures,DROP COLUMN schedule_claim,DROP COLUMN claim_until;
