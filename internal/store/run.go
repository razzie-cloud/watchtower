package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/pipeline"
	"github.com/razzie-cloud/watchtower/internal/telegram"
)

// Drafts use the same leases as observations, without writing a run.
func (s *Store) Observe(ctx context.Context, o, id, request uuid.UUID, revision int64, draft pipeline.Definition) (Run, error) {
	return s.observe(ctx, o, id, request, revision, draft, nil, nil)
}

func (s *Store) observe(ctx context.Context, o, id, request uuid.UUID, revision int64, draft pipeline.Definition, claim *scheduleClaim, eligible Eligibility) (Run, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var r Run
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return r, e
	}
	defer tx.Rollback()
	var m Monitor
	if id != uuid.Nil {
		m, e = load(ctx, tx, o, id, true)
		if e != nil {
			return r, e
		}
		if draft == nil {
			if request == uuid.Nil {
				return r, ErrConflict
			}
			prior, err := scanRun(tx.QueryRowContext(ctx, runSQL+" AND id=$3", o, id, request))
			if !errors.Is(err, sql.ErrNoRows) {
				return prior, err
			}
			if m.Paused {
				return r, ErrConflict
			}
		}
		if m.Revision != revision {
			return r, ErrConflict
		}
	} else if draft == nil {
		return r, ErrInvalid
	}
	var previous string
	if id != uuid.Nil && (draft == nil || reflect.DeepEqual(draft, m.Steps)) {
		e = tx.QueryRowContext(ctx, "SELECT value::text FROM baselines WHERE owner=$1 AND monitor=$2 AND version=$3", o, id, m.Version).Scan(&previous)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return r, e
		}
	}
	if draft != nil {
		m.Steps = draft
	}
	if e = m.Steps.Validate(); e != nil {
		return r, e
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return r, RateError{At: time.Now().Add(time.Second), After: time.Second}
	}
	lease := uuid.New()
	host, e := pipeline.Host(m.Steps[0].URL)
	if e != nil {
		return r, e
	}
	if e = reserveSource(ctx, tx, o, host, lease); e != nil {
		return r, e
	}
	r.Origin = "manual"
	if claim != nil {
		if e = consumeSchedule(ctx, tx, claim); e != nil {
			return r, e
		}
		r.Origin = "scheduled"
	}

	if draft == nil {
		r.ID = request
		r.Version = m.Version
		e = tx.QueryRowContext(ctx, `INSERT INTO runs(owner,monitor,id,version,generation,status,origin,started) VALUES($1,$2,$3,$4,$5,'running',$6,clock_timestamp()) ON CONFLICT DO NOTHING RETURNING started`, o, id, request, m.Version, m.Generation, r.Origin).Scan(&r.Started)
		if errors.Is(e, sql.ErrNoRows) {
			return r, ErrConflict
		}
		if e != nil {
			return r, e
		}
		if claim == nil {
			if _, e = tx.ExecContext(ctx, `UPDATE runs SET connection_revision=c.revision,connection_grant=c.grant_id FROM collection_connections c WHERE runs.owner=$1 AND runs.monitor=$2 AND runs.id=$3 AND (c.owner,c.monitor)=(runs.owner,runs.monitor) AND c.state='active'`, o, id, request); e != nil {
				return r, e
			}
		}
	}
	if e = tx.Commit(); e != nil {
		return r, e
	}
	defer s.releaseSource(o, lease)
	s.stats.starts.Add(1)
	if claim != nil {
		s.stats.scheduled.Add(1)
		lag := max(r.Started.Sub(*m.NextDue), 0)
		s.stats.lagMillis.Add(lag.Milliseconds())
		s.stats.missed.Add(int64(lag / (time.Duration(m.Frequency) * time.Minute)))
	}

	r.Result = m.Steps.Run(ctx, s.transport, previous, m.Previews)
	r.Status = "success"
	if r.Failure != "" {
		r.Status = "failed"
	}
	if draft != nil {
		return r, nil
	}
	if claim != nil {
		ok, err := eligible(ctx, o)
		if !ok || err != nil || ctx.Err() != nil {
			r.Result = pipeline.Result{}
			r.Status = "cancelled"
			if !errors.Is(ctx.Err(), context.Canceled) {
				r.scheduleState = "gateway"
			}
			if !ok && err == nil && ctx.Err() == nil {
				r.scheduleState = "suspended"
				s.stats.denied.Add(1)
			}
		} else {
			return r, s.finish(ctx, o, m, r, lease)
		}
	}
	finish, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer done()
	return r, s.finish(finish, o, m, r, lease)
}

func (s *Store) finish(ctx context.Context, o uuid.UUID, m Monitor, r Run, lease uuid.UUID) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	current, e := load(ctx, tx, o, m.ID, true)
	if e != nil {
		return e
	}
	if current.Paused || current.Generation != m.Generation || current.Version != m.Version {
		return ErrConflict
	}
	raw, e := json.Marshal(r.Result)
	if e != nil {
		return e
	}
	res, e := tx.ExecContext(ctx, `UPDATE runs SET result=$4,status=$5,finished=clock_timestamp()
 WHERE owner=$1 AND monitor=$2 AND id=$3 AND status='running' AND generation=$6 AND version=$7
 AND EXISTS(SELECT 1 FROM fetch_limits WHERE scope=$8 AND lease=$9 AND expires>clock_timestamp())`, o, m.ID, r.ID, raw, r.Status, m.Generation, m.Version, "owner/"+o.String(), lease)
	if e != nil {
		return e
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	if r.Origin == "scheduled" && (r.Status != "cancelled" || r.scheduleState != "") {
		if e = completeSchedule(ctx, tx, o, m, r); e != nil {
			return e
		}
	}
	if r.Status == "success" {
		if r.Origin == "manual" {
			if e = enqueueDelivery(ctx, tx, o, m, r); e != nil {
				return e
			}
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO baselines(owner,monitor,version,value,source) VALUES($1,$2,$3,$4,$5)
 ON CONFLICT(owner,monitor) DO UPDATE SET version=excluded.version,value=excluded.value,observed=now(),source=excluded.source`, o, m.ID, m.Version, r.Output, r.ID)
		if e != nil {
			return e
		}
		if r.Notify {
			notice := uuid.New()
			_, e = tx.ExecContext(ctx, "INSERT INTO notifications(owner,monitor,id,run,step,message) VALUES($1,$2,$3,$4,$5,$6)", o, m.ID, notice, r.ID, m.Steps[len(m.Steps)-1].ID, notificationMessage(m, r.Output))
			if e == nil && s.Telegram != nil {
				e = telegram.Enqueue(ctx, tx, o, m.ID, notice)
			}
			if e != nil {
				return e
			}
		}
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM runs WHERE owner=$1 AND monitor=$2 AND id IN (
 SELECT id FROM runs WHERE owner=$1 AND monitor=$2 AND status!='running' ORDER BY started DESC,id DESC OFFSET 100)`, o, m.ID); e != nil {
		return e
	}
	// Owner leases serialize finishes across replicas. Keep the newest observations
	// under a shared 32 MiB history budget, independently of the baseline.
	if _, e = tx.ExecContext(ctx, `WITH sizes AS (
      SELECT monitor,id,sum(coalesce(pg_column_size(result),0)) OVER (ORDER BY started DESC,id DESC,monitor) AS bytes
      FROM runs WHERE owner=$1 AND status!='running'
    ) DELETE FROM runs r USING sizes s WHERE r.owner=$1 AND r.monitor=s.monitor AND r.id=s.id AND s.bytes>33554432`, o); e != nil {
		return e
	}
	if r.Status == "success" && r.Notify {
		if _, e = tx.ExecContext(ctx, `DELETE FROM notifications WHERE owner=$1 AND id IN (
       SELECT id FROM notifications WHERE owner=$1 ORDER BY created DESC,id DESC OFFSET 1000)`, o); e != nil {
			return e
		}
	}
	return tx.Commit()
}

// Synchronous requests cannot be replayed after process loss. Expire orphaned
// observations without touching their baselines or issuing another fetch.
func (s *Store) Sweep(ctx context.Context) error {
	for _, stmt := range []string{
		`DELETE FROM source_starts WHERE ctid IN (SELECT ctid FROM source_starts WHERE started<=now()-interval '1 hour' ORDER BY started LIMIT 4000 FOR UPDATE SKIP LOCKED)`,
		`DELETE FROM source_leases WHERE ctid IN (SELECT ctid FROM source_leases WHERE expires<=now() LIMIT 100 FOR UPDATE SKIP LOCKED)`,
		`DELETE FROM collection_pairings WHERE state IN (SELECT state FROM collection_pairings WHERE expires_at<=clock_timestamp() LIMIT 100 FOR UPDATE SKIP LOCKED)`,
		`UPDATE runs SET status='failed',finished=now() WHERE ctid IN (SELECT ctid FROM runs WHERE status='running' AND started<now()-interval '40 seconds' LIMIT 100 FOR UPDATE SKIP LOCKED)`,
		`DELETE FROM fetch_limits WHERE ctid IN (SELECT ctid FROM fetch_limits WHERE expires<now() LIMIT 100 FOR UPDATE SKIP LOCKED)`,
		`DELETE FROM notifications WHERE ctid IN (SELECT ctid FROM notifications WHERE created<now()-interval '30 days' LIMIT 100 FOR UPDATE SKIP LOCKED)`,
		`DELETE FROM runs WHERE ctid IN (SELECT r.ctid FROM runs r JOIN monitors m ON (m.owner,m.id)=(r.owner,r.monitor) WHERE r.status!='running' AND r.started<now()-m.days*interval '1 day' LIMIT 100 FOR UPDATE OF r SKIP LOCKED)`,
		`DELETE FROM definitions WHERE ctid IN (SELECT d.ctid FROM definitions d JOIN monitors m ON (m.owner,m.id)=(d.owner,d.monitor) WHERE d.version<>m.version AND NOT EXISTS(SELECT 1 FROM runs r WHERE (r.owner,r.monitor,r.version)=(d.owner,d.monitor,d.version)) LIMIT 100 FOR UPDATE OF d SKIP LOCKED)`,
	} {
		if _, e := s.db.ExecContext(ctx, stmt); e != nil {
			return e
		}
	}
	return nil
}
func (s *Store) Maintain(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		sweep, cancel := context.WithTimeout(ctx, 10*time.Second)
		if e := s.Sweep(sweep); e != nil && ctx.Err() == nil {
			slog.Warn("History cleanup failed", "event", "history.cleanup_failed")
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			starts, scheduled := s.stats.starts.Swap(0), s.stats.scheduled.Swap(0)
			denied, delayed := s.stats.denied.Swap(0), s.stats.delayed.Swap(0)
			lag, missed := s.stats.lagMillis.Swap(0), s.stats.missed.Swap(0)
			if starts+scheduled+denied+delayed+lag+missed > 0 {
				slog.Info("Source check totals", "event", "source.check_totals", "starts", starts, "scheduled_starts", scheduled,
					"denials", denied, "quota_delays", delayed, "due_lag_milliseconds_total", lag, "missed_intervals", missed)
			}
		}
	}
}

// Render once so renames and history expiry cannot change an inbox item.
func notificationMessage(m Monitor, output string) string {
	message := strings.TrimSpace(m.Steps[len(m.Steps)-1].Message)
	if message == "" {
		return ""
	}
	if strings.HasPrefix(output, `"`) {
		var value string
		if json.Unmarshal([]byte(output), &value) == nil {
			output = value
		}
	}
	if preview := []rune(output); len(preview) > 256 {
		output = string(preview[:256]) + "…"
	}
	return strings.NewReplacer("{monitor}", m.Name, "{value}", output).Replace(message)
}
