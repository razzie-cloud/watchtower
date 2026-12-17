package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
)

type RateError struct {
	At    time.Time
	After time.Duration
}

func (e RateError) Error() string { return ErrRate.Error() }
func (e RateError) Unwrap() error { return ErrRate }

func reserveSource(ctx context.Context, tx *sql.Tx, owner uuid.UUID, host string, lease uuid.UUID) error {
	// All callers take the monitor lock (if any) first, then this transaction
	// lock. The service-wide window already requires a shared serialization point.
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(794275601)"); err != nil {
		return err
	}
	var now, available time.Time
	err := tx.QueryRowContext(ctx, `WITH tick AS (SELECT clock_timestamp() AS t)
SELECT t,greatest(t,
 (SELECT expires FROM fetch_limits WHERE scope='owner/'||$1::uuid::text),
 (SELECT started+interval '1 minute' FROM source_starts WHERE started>t-interval '1 minute' ORDER BY started DESC OFFSET 59 LIMIT 1),
 (SELECT started+interval '1 minute' FROM source_starts WHERE owner=$1 AND started>t-interval '1 minute' ORDER BY started DESC OFFSET 5 LIMIT 1),
 (SELECT started+interval '1 hour' FROM source_starts WHERE owner=$1 AND started>t-interval '1 hour' ORDER BY started DESC OFFSET 59 LIMIT 1),
 (SELECT started+interval '1 hour' FROM source_starts WHERE owner=$1 AND host=$2 AND started>t-interval '1 hour' ORDER BY started DESC OFFSET 14 LIMIT 1),
 (SELECT started+interval '1 hour' FROM source_starts WHERE host=$2 AND started>t-interval '1 hour' ORDER BY started DESC OFFSET 119 LIMIT 1),
 (SELECT started+interval '1 second' FROM source_starts WHERE host=$2 AND started>t-interval '1 second' ORDER BY started DESC LIMIT 1),
 (SELECT expires FROM source_leases WHERE host=$2 AND expires>t ORDER BY expires DESC OFFSET 1 LIMIT 1))
FROM tick`, owner, host).Scan(&now, &available)
	if err != nil {
		return err
	}
	if available.After(now) {
		return RateError{At: available, After: available.Sub(now)}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO fetch_limits VALUES ('owner/'||$1::uuid::text,$2,$3::timestamptz+interval '35 seconds')
ON CONFLICT(scope) DO UPDATE SET lease=excluded.lease,expires=excluded.expires`, owner, lease, now)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO source_leases VALUES($1,$2,$3::timestamptz+interval '35 seconds')", lease, host, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO source_starts VALUES($1,$2,$3)", owner, host, now)
	return err
}

func (s *Store) releaseSource(owner, lease uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = s.db.ExecContext(ctx, `WITH released AS (DELETE FROM source_leases WHERE lease=$2)
UPDATE fetch_limits SET expires=clock_timestamp()+interval '1 second' WHERE scope=$1 AND lease=$2`, "owner/"+owner.String(), lease)
}
