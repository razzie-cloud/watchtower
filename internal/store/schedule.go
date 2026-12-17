package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
)

var (
	ErrFrequency           = errors.New("Choose a supported frequency.")
	ErrBudget              = errors.New("Schedules allow 48 checks per hour per account and 15 per hostname.")
	ErrScheduledConnection = errors.New("Disconnect Collections before scheduling, or choose Manual before pairing.")
	ErrSchedulingOff       = errors.New("Scheduling is disabled by the operator.")
	ErrScheduleResume      = errors.New("Gateway could not approve resuming this schedule.")
)

func validFrequency(minutes int) bool {
	switch minutes {
	case 0, 60, 180, 360, 720, 1440:
		return true
	}
	return false
}

// Returning the previous cost lets the editor preview the proposed total.
func (s *Store) ScheduleUsage(ctx context.Context, owner, id uuid.UUID) (total, current int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT coalesce(sum(1440/nullif(frequency,0)),0),
coalesce(sum(1440/nullif(frequency,0)) FILTER (WHERE id=$2),0) FROM monitors WHERE owner=$1`, owner, id).Scan(&total, &current)
	return
}

func checkBudget(ctx context.Context, tx *sql.Tx, owner, id uuid.UUID, minutes int, host string) error {
	if minutes == 0 {
		return nil
	}
	var total, sameHost int
	var connected bool
	err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(1440/nullif(frequency,0)),0),
 coalesce(sum(1440/nullif(frequency,0)) FILTER (WHERE schedule_host=$3),0),
 EXISTS(SELECT 1 FROM collection_connections WHERE owner=$1 AND monitor=$2)
 FROM monitors WHERE owner=$1 AND id<>$2`, owner, id, host).Scan(&total, &sameHost, &connected)
	if err != nil {
		return err
	}
	if connected {
		return ErrScheduledConnection
	}
	if cost := 1440 / minutes; total+cost > 1152 || sameHost+cost > 360 {
		return ErrBudget
	}
	return nil
}

type Eligibility func(context.Context, uuid.UUID) (allowed bool, err error)

type scheduleClaim struct {
	owner, id, token     uuid.UUID
	revision, generation int64
}

func (s *Store) claimSchedule(ctx context.Context) (c scheduleClaim, err error) {
	c.token = uuid.New()
	err = s.db.QueryRowContext(ctx, `WITH due AS (
 SELECT owner,id FROM monitors WHERE frequency>0 AND NOT paused AND schedule_state<>'suspended'
 AND greatest(next_due,retry_at)<=statement_timestamp() AND (claim_until IS NULL OR claim_until<=statement_timestamp())
 ORDER BY greatest(next_due,retry_at),owner,id LIMIT 1 FOR UPDATE SKIP LOCKED
) UPDATE monitors m SET schedule_claim=$1,claim_until=clock_timestamp()+interval '60 seconds'
 FROM due WHERE (m.owner,m.id)=(due.owner,due.id) RETURNING m.owner,m.id,m.revision,m.generation`, c.token).Scan(&c.owner, &c.id, &c.revision, &c.generation)
	return
}

func (s *Store) deferSchedule(ctx context.Context, c scheduleClaim, state string, at time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var retry any
	if !at.IsZero() {
		retry = at
	}
	_, err := s.db.ExecContext(ctx, `UPDATE monitors SET schedule_claim=NULL,claim_until=NULL,
 schedule_state=$4,
 retry_at=CASE $4 WHEN 'suspended' THEN NULL WHEN 'gateway' THEN
   greatest(next_due,clock_timestamp()+least(86400,frequency*60*power(2,least(schedule_failures+1,9)))*interval '1 second')
 ELSE greatest(clock_timestamp(),$5::timestamptz)+$6::int*interval '1 second' END,
 schedule_failures=least(9,schedule_failures+CASE WHEN $4='gateway' THEN 1 ELSE 0 END)
 WHERE owner=$1 AND id=$2 AND schedule_claim=$3 AND claim_until>clock_timestamp()`,
		c.owner, c.id, c.token, state, retry, 1+rand.IntN(10))
	return err
}

func (s *Store) pollSchedule(ctx context.Context, eligible Eligibility) error {
	poll, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	c, err := s.claimSchedule(poll)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ok, err := eligible(poll, c.owner)
	if err != nil {
		return s.deferSchedule(poll, c, "gateway", time.Time{})
	}
	if !ok {
		s.stats.denied.Add(1)
		return s.deferSchedule(poll, c, "suspended", time.Time{})
	}
	_, err = s.observe(ctx, c.owner, c.id, uuid.New(), c.revision, nil, &c, eligible)
	var rate RateError
	if errors.As(err, &rate) {
		s.stats.delayed.Add(1)
		return s.deferSchedule(ctx, c, "quota", rate.At)
	}
	if errors.Is(err, ErrConflict) || errors.Is(err, sql.ErrNoRows) {
		return s.deferSchedule(ctx, c, "busy", time.Time{})
	}
	return err
}

func (s *Store) Schedule(ctx context.Context, eligible Eligibility) {
	for ctx.Err() == nil {
		timer := time.NewTimer(time.Duration(13+rand.IntN(5)) * time.Second)
		if err := s.pollSchedule(ctx, eligible); err != nil && ctx.Err() == nil {
			slog.Warn("Scheduled check failed to complete", "event", "schedule.check_failed")
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Advance on claim so a process loss cannot repeat an ambiguous source request.
func consumeSchedule(ctx context.Context, tx *sql.Tx, c *scheduleClaim) error {
	res, err := tx.ExecContext(ctx, `UPDATE monitors SET schedule_claim=NULL,claim_until=NULL,retry_at=NULL,
 schedule_state='',next_due=next_due+interval '1 minute'*frequency*
 (1+floor(extract(epoch FROM statement_timestamp()-next_due)/(60*frequency)))
 WHERE owner=$1 AND id=$2 AND schedule_claim=$3 AND claim_until>clock_timestamp()
 AND revision=$4 AND generation=$5 AND frequency>0 AND NOT paused AND schedule_state<>'suspended'
 AND greatest(next_due,retry_at)<=statement_timestamp()`, c.owner, c.id, c.token, c.revision, c.generation)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	return nil
}

func completeSchedule(ctx context.Context, tx *sql.Tx, owner uuid.UUID, m Monitor, r Run) error {
	var sourceRetry any
	if !r.RetryAt.IsZero() {
		sourceRetry = r.RetryAt
	}
	state := r.scheduleState
	if state == "" && r.Status != "success" {
		state = "failure"
	}
	_, err := tx.ExecContext(ctx, `UPDATE monitors SET schedule_state=$3,
 schedule_failures=CASE WHEN $3='' THEN 0 ELSE least(9,schedule_failures+1) END,
 retry_at=CASE WHEN $3 IN ('','suspended') THEN NULL ELSE greatest($4::timestamptz,next_due,
 clock_timestamp()+least(86400,frequency*60*power(2,least(schedule_failures+1,9)))*interval '1 second') END
 WHERE owner=$1 AND id=$2`, owner, m.ID, state, sourceRetry)
	return err
}
