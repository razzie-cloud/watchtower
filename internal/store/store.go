// Package store serializes monitor changes and observation commits in PostgreSQL.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/pipeline"
	"github.com/razzie-cloud/watchtower/internal/telegram"
)

var (
	ErrInvalid  = errors.New("Enter a name and a history period of 1 to 30 days.")
	ErrConflict = errors.New("Busy or changed. Reload before trying again. Your draft is still here.")
	ErrLimit    = errors.New("You can save up to 20 monitors.")
	ErrRate     = errors.New("Please wait before running another check.")
)

type Store struct {
	Telegram  *telegram.Service
	db        *sql.DB
	slots     chan struct{}
	transport http.RoundTripper
	stats     struct{ starts, scheduled, denied, delayed, missed, lagMillis atomic.Int64 }
}

func New(db *sql.DB) *Store { return WithTransport(db, pipeline.Transport()) }
func WithTransport(db *sql.DB, t http.RoundTripper) *Store {
	return &Store{db: db, slots: make(chan struct{}, 2), transport: t}
}

type Monitor struct {
	ID                            uuid.UUID
	Revision, Version, Generation int64
	Name, Last                    string
	Days, Frequency               int
	NextDue, RetryAt              *time.Time
	ScheduleState                 string
	Previews, Paused              bool
	Steps                         pipeline.Definition
}

func (m Monitor) validate() error {
	if strings.TrimSpace(m.Name) == "" || len([]rune(m.Name)) > 100 || strings.ContainsRune(m.Name, 0) || m.Days < 1 || m.Days > 30 {
		return ErrInvalid
	}
	if !validFrequency(m.Frequency) {
		return ErrFrequency
	}
	return m.Steps.Validate()
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func load(ctx context.Context, q queryer, o, id uuid.UUID, lock bool) (m Monitor, e error) {
	stmt := `SELECT id,revision,m.version,generation,name,days,previews,paused,d.steps,m.frequency,m.next_due,m.retry_at,m.schedule_state FROM monitors m
 JOIN definitions d ON (d.owner,d.monitor,d.version)=(m.owner,m.id,m.version) WHERE m.owner=$1 AND id=$2`
	if lock {
		stmt += " FOR UPDATE OF m"
	}
	var raw []byte
	e = q.QueryRowContext(ctx, stmt, o, id).Scan(&m.ID, &m.Revision, &m.Version, &m.Generation, &m.Name, &m.Days, &m.Previews, &m.Paused, &raw, &m.Frequency, &m.NextDue, &m.RetryAt, &m.ScheduleState)
	if e == nil {
		e = json.Unmarshal(raw, &m.Steps)
	}
	return
}
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) Get(ctx context.Context, o, id uuid.UUID) (Monitor, error) {
	return load(ctx, s.db, o, id, false)
}
func (s *Store) List(ctx context.Context, o uuid.UUID) ([]Monitor, error) {
	rows, e := s.db.QueryContext(ctx, `SELECT id,revision,name,paused,coalesce((SELECT status FROM runs WHERE owner=m.owner AND monitor=m.id ORDER BY started DESC,id DESC LIMIT 1),'never') FROM monitors m WHERE owner=$1 ORDER BY name,id`, o)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Monitor
	for rows.Next() {
		var m Monitor
		if e = rows.Scan(&m.ID, &m.Revision, &m.Name, &m.Paused, &m.Last); e != nil {
			return nil, e
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) Change(ctx context.Context, o, id uuid.UUID, op string, in Monitor, confirmed bool) (uuid.UUID, error) {
	return s.ChangeSchedule(ctx, o, id, op, in, confirmed, false)
}

func (s *Store) ChangeSchedule(ctx context.Context, o, id uuid.UUID, op string, in Monitor, confirmed, resumeEligible bool) (uuid.UUID, error) {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return id, e
	}
	defer tx.Rollback()
	var host string
	if op == "create" || op == "save" {
		if e = in.validate(); e != nil {
			return id, e
		}
		if in.Frequency > 0 {
			host, e = pipeline.Host(in.Steps[0].URL)
			if e != nil {
				return id, e
			}
		}
		if _, e = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", o.String()); e != nil {
			return id, e
		}
	}
	if op == "create" {
		id = uuid.New()
		if e = checkBudget(ctx, tx, o, id, in.Frequency, host); e != nil {
			return id, e
		}
		var n int
		if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM monitors WHERE owner=$1", o).Scan(&n); e != nil {
			return id, e
		}
		if n >= 20 {
			return id, ErrLimit
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO monitors(owner,id,name,days,previews,frequency,schedule_host,next_due) VALUES($1,$2,$3,$4,$5,$6,nullif($7,''),CASE WHEN $6>0 THEN clock_timestamp()+($6*60+floor(random()*31))*interval '1 second' END)", o, id, in.Name, in.Days, in.Previews, in.Frequency, host)
		if e != nil {
			return id, e
		}
	} else {
		m, e := load(ctx, tx, o, id, true)
		if e != nil {
			return id, e
		}
		if m.Revision != in.Revision {
			return id, ErrConflict
		}
		if (op == "delete" || op == "clear-history" || op == "reset-baseline") && !confirmed {
			return id, ErrConflict
		}
		frequencyChanged := op == "save" && in.Frequency != m.Frequency
		if op == "save" {
			if e = checkBudget(ctx, tx, o, id, in.Frequency, host); e != nil {
				return id, e
			}
		}
		if op == "resume" && m.Frequency > 0 && m.ScheduleState == "suspended" && !resumeEligible {
			return id, ErrScheduleResume
		}
		if frequencyChanged {
			if _, e = tx.ExecContext(ctx, "UPDATE runs SET status='cancelled',finished=now() WHERE owner=$1 AND monitor=$2 AND status='running' AND origin='scheduled'", o, id); e != nil {
				return id, e
			}
		}
		changed := op == "save" && !reflect.DeepEqual(in.Steps, m.Steps)
		if changed || op == "save" && in.Name != m.Name {
			if _, e = tx.ExecContext(ctx, "DELETE FROM telegram_rules WHERE owner=$1 AND monitor=$2", o, id); e != nil {
				return id, e
			}
			if _, e = tx.ExecContext(ctx, `UPDATE collection_connections SET state='suspended',revision=revision+1 WHERE owner=$1 AND monitor=$2 AND state IN ('active','activating')`, o, id); e != nil {
				return id, e
			}
		}
		if changed || op == "pause" || op == "delete" || op == "reset-baseline" {
			m.Generation++
			if _, e = tx.ExecContext(ctx, "UPDATE runs SET status='cancelled',finished=now() WHERE owner=$1 AND monitor=$2 AND status='running'", o, id); e != nil {
				return id, e
			}
		}
		if changed || op == "reset-baseline" {
			if _, e = tx.ExecContext(ctx, "DELETE FROM baselines WHERE owner=$1 AND monitor=$2", o, id); e != nil {
				return id, e
			}
		}
		switch op {
		case "delete":
			var connected bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM collection_connections WHERE owner=$1 AND monitor=$2)`, o, id).Scan(&connected); e != nil {
				return id, e
			}
			if connected {
				return id, ErrDisconnect
			}
			if _, e = tx.ExecContext(ctx, "DELETE FROM monitors WHERE owner=$1 AND id=$2", o, id); e != nil {
				return id, e
			}
			return id, tx.Commit()
		case "pause", "resume":
			m.Paused = op == "pause"
		case "clear-history":
			if _, e = tx.ExecContext(ctx, "DELETE FROM runs WHERE owner=$1 AND monitor=$2 AND status!='running'", o, id); e != nil {
				return id, e
			}
		case "reset-baseline":
		case "save":
			m.Name, m.Days, m.Previews, m.Frequency = in.Name, in.Days, in.Previews, in.Frequency
			if changed {
				m.Version++
			}
		default:
			return id, sql.ErrNoRows
		}
		resetSchedule := frequencyChanged || changed || op == "pause" || op == "resume"
		_, e = tx.ExecContext(ctx, `UPDATE monitors SET name=$3,days=$4,previews=$5,revision=revision+1,version=$6,generation=$7,paused=$8,
 frequency=$9,schedule_host=CASE WHEN $10 THEN nullif($11,'') ELSE schedule_host END,
 schedule_claim=NULL,claim_until=NULL,
 next_due=CASE WHEN NOT $12 THEN next_due WHEN $9>0 AND NOT $8 THEN clock_timestamp()+($9*60+floor(random()*31))*interval '1 second' END,
 retry_at=CASE WHEN NOT $12 THEN retry_at END,
 schedule_state=CASE WHEN NOT $12 OR schedule_state='suspended' AND NOT $13 THEN schedule_state ELSE '' END,
 schedule_failures=CASE WHEN $12 THEN 0 ELSE schedule_failures END
 WHERE owner=$1 AND id=$2`, o, id, m.Name, m.Days, m.Previews, m.Version, m.Generation, m.Paused,
			m.Frequency, op == "save", host, resetSchedule, op == "resume" && resumeEligible)
		if e != nil {
			return id, e
		}
		if !changed {
			return id, tx.Commit()
		}
	}
	raw, e := json.Marshal(in.Steps)
	if e != nil {
		return id, e
	}
	if _, e = tx.ExecContext(ctx, "INSERT INTO definitions(owner,monitor,version,steps) SELECT owner,id,version,$3 FROM monitors WHERE owner=$1 AND id=$2", o, id, raw); e != nil {
		return id, e
	}
	return id, tx.Commit()
}

type Run struct {
	ID             uuid.UUID
	Version        int64
	Started        time.Time
	Status, Origin string
	scheduleState  string
	pipeline.Result
	Delivery *Delivery `json:"delivery,omitempty"`
}

func scanRun(row interface{ Scan(...any) error }) (r Run, e error) {
	var raw []byte
	e = row.Scan(&r.ID, &r.Version, &r.Started, &r.Status, &raw, &r.Origin)
	if e == nil && len(raw) > 0 {
		e = json.Unmarshal(raw, &r.Result)
	}
	return
}

const runSQL = "SELECT id,version,started,status,result,origin FROM runs WHERE owner=$1 AND monitor=$2"

func (s *Store) History(ctx context.Context, o, id, run uuid.UUID, page int) ([]Run, error) {
	if run != uuid.Nil {
		r, e := scanRun(s.db.QueryRowContext(ctx, runSQL+" AND id=$3", o, id, run))
		if e == nil {
			r.Delivery, e = s.Delivery(ctx, o, id, r.ID)
		}
		return []Run{r}, e
	}
	rows, e := s.db.QueryContext(ctx, runSQL+" ORDER BY started DESC,id DESC LIMIT 11 OFFSET $3", o, id, page*10)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, e := scanRun(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	rows.Close()
	for i := range out {
		out[i].Delivery, e = s.Delivery(ctx, o, id, out[i].ID)
		if e != nil {
			return nil, e
		}
	}
	return out, nil
}

type Notice struct {
	Message          string
	ID, Monitor, Run uuid.UUID
	Name             string
	Created          time.Time
	Seen, Retained   bool
}

func (s *Store) Inbox(ctx context.Context, o uuid.UUID, monitor string, status string, days int) ([]Notice, error) {
	rows, e := s.db.QueryContext(ctx, `SELECT n.message,n.id,n.monitor,n.run,m.name,n.created,n.seen,r.id IS NOT NULL FROM notifications n
 JOIN monitors m ON (m.owner,m.id)=(n.owner,n.monitor)
 LEFT JOIN runs r ON (r.owner,r.monitor,r.id)=(n.owner,n.monitor,n.run)
 WHERE n.owner=$1 AND ($2='' OR n.monitor=NULLIF($2,'')::uuid)
 AND ($3='' OR n.seen=($3='read'))
 AND ($4::int=0 OR n.created<now()-$4*interval '24 hours')
 ORDER BY n.created DESC,n.id DESC LIMIT 1000`, o, monitor, status, days)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Notice
	for rows.Next() {
		var n Notice
		if e = rows.Scan(&n.Message, &n.ID, &n.Monitor, &n.Run, &n.Name, &n.Created, &n.Seen, &n.Retained); e != nil {
			return nil, e
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
func (s *Store) Read(ctx context.Context, o, id uuid.UUID) error {
	return s.db.QueryRowContext(ctx, "UPDATE notifications SET seen=true WHERE owner=$1 AND id=$2 RETURNING id", o, id).Scan(&id)
}

// Delete only the IDs shown in the confirmed result set, even if new notices arrived.
func (s *Store) DeleteNotices(ctx context.Context, o uuid.UUID, ids []uuid.UUID, confirmed bool) error {
	if !confirmed || len(ids) == 0 || len(ids) > 1000 {
		return ErrConflict
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM notifications WHERE owner=$1 AND id IN
 (SELECT value::uuid FROM jsonb_array_elements_text($2::jsonb))`, o, raw)
	return err
}
