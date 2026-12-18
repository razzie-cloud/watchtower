-- +goose Up
CREATE TABLE telegram_bot (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 revision bigint NOT NULL DEFAULT 0, bot bigint NOT NULL DEFAULT 0,
 username text NOT NULL DEFAULT '', token bytea, suspended boolean NOT NULL DEFAULT false,
 changed timestamptz NOT NULL DEFAULT now(),
 retry_at timestamptz NOT NULL DEFAULT now(), send_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO telegram_bot DEFAULT VALUES;
CREATE TABLE telegram_offsets (
 bot bigint PRIMARY KEY, next_update bigint NOT NULL DEFAULT 0, updated timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE telegram_pending (
 owner uuid PRIMARY KEY, attempt uuid UNIQUE NOT NULL DEFAULT gen_random_uuid(),
 revision bigint NOT NULL, nonce bytea UNIQUE, expires timestamptz NOT NULL,
 language text NOT NULL, sender bigint, chat bigint, code bytea, tries int NOT NULL DEFAULT 0
);
CREATE TABLE telegram_links (
 owner uuid PRIMARY KEY, generation uuid UNIQUE NOT NULL DEFAULT gen_random_uuid(),
 sender bigint UNIQUE NOT NULL, chat bigint UNIQUE NOT NULL, language text NOT NULL,
 UNIQUE(owner,generation)
);
CREATE TABLE telegram_rules (
 owner uuid, monitor uuid, generation uuid NOT NULL,
 PRIMARY KEY(owner,monitor), FOREIGN KEY(owner,monitor) REFERENCES monitors ON DELETE CASCADE,
 FOREIGN KEY(owner,generation) REFERENCES telegram_links(owner,generation) ON DELETE CASCADE
);
CREATE TABLE telegram_jobs (
 id bigserial PRIMARY KEY, revision bigint NOT NULL, owner uuid, chat bigint NOT NULL,
 generation uuid REFERENCES telegram_links(generation) ON DELETE CASCADE,
 attempt uuid REFERENCES telegram_pending(attempt) ON DELETE CASCADE,
 monitor uuid, notice uuid, reply bytea, created timestamptz NOT NULL DEFAULT now(),
 expires timestamptz NOT NULL, due timestamptz NOT NULL DEFAULT now(), lease uuid, tries int NOT NULL DEFAULT 0,
 FOREIGN KEY(owner,monitor) REFERENCES telegram_rules ON DELETE CASCADE,
 FOREIGN KEY(owner,notice) REFERENCES notifications ON DELETE CASCADE,
 UNIQUE(notice,generation)
);
CREATE UNIQUE INDEX telegram_one_test ON telegram_jobs(generation) WHERE notice IS NULL;
CREATE INDEX telegram_due ON telegram_jobs(due,id);
CREATE INDEX telegram_owner ON telegram_jobs(owner);
CREATE INDEX telegram_chat ON telegram_jobs(chat);
CREATE TABLE telegram_rate (chat bigint PRIMARY KEY, available timestamptz NOT NULL);
CREATE TABLE telegram_status (owner uuid PRIMARY KEY, outcome text NOT NULL, age int NOT NULL DEFAULT 0);
-- +goose Down
DROP TABLE telegram_status,telegram_rate,telegram_jobs,telegram_rules,telegram_links,telegram_pending,telegram_offsets,telegram_bot;
