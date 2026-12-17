package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/ingest"
)

func (c Connection) Send(ctx context.Context, client *ingest.Client, action string) string {
	return client.Control(ctx, action, c.GrantID, c.secret)
}

type Delivery struct {
	Status      string            `json:"status"`
	Attempts    int               `json:"attempts"`
	LastAttempt *time.Time        `json:"last_attempt"`
	Error       string            `json:"error"`
	Retryable   bool              `json:"retryable"`
	Retained    bool              `json:"retained"`
	InFlight    bool              `json:"in_flight"`
	FieldErrors map[string]string `json:"field_errors,omitempty"`
}

func (s *Store) Delivery(ctx context.Context, o, id, run uuid.UUID) (*Delivery, error) {
	var d Delivery
	var fields []byte
	e := s.db.QueryRowContext(ctx, `SELECT d.status,d.attempts,d.last_attempt,d.error_code,
	 d.payload IS NOT NULL AND d.status IN ('pending','paused','quota_exceeded') AND c.state='active' AND NOT m.paused AND c.grant_id=d.grant_id AND (c.source->>'version')::bigint=m.version,
 d.payload IS NOT NULL,coalesce(d.lease_until>clock_timestamp(),false),d.field_errors
 FROM collection_deliveries d JOIN monitors m ON(m.owner,m.id)=(d.owner,d.monitor)
 LEFT JOIN collection_connections c ON(c.owner,c.monitor)=(d.owner,d.monitor)
	 WHERE d.owner=$1 AND d.monitor=$2 AND d.run=$3 ORDER BY d.event_id LIMIT 1`, o, id, run).Scan(&d.Status, &d.Attempts, &d.LastAttempt, &d.Error, &d.Retryable, &d.Retained, &d.InFlight, &fields)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e == nil {
		e = ingest.Decode(fields, &d.FieldErrors)
	}
	return &d, e
}
func enqueueDelivery(ctx context.Context, tx *sql.Tx, o uuid.UUID, m Monitor, r Run) error {
	var grant sql.NullString
	var revision sql.NullInt64
	if e := tx.QueryRowContext(ctx, `SELECT connection_grant,connection_revision FROM runs WHERE owner=$1 AND monitor=$2 AND id=$3`, o, m.ID, r.ID).Scan(&grant, &revision); e != nil {
		return e
	}
	if !grant.Valid || !revision.Valid {
		return nil
	}
	c, e := readConnection(ctx, tx, o, m.ID, true)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if c.State != "active" || c.GrantID != grant.String || c.Revision != revision.Int64 || c.Source.Version != m.Version {
		return nil
	}
	eligible := c.Source.Trigger == "every" || c.Source.Trigger == "changed" && r.HasPrevious && r.Changed || c.Source.Trigger == "matched" && r.Matched
	if !eligible {
		return nil
	}
	event := ingest.Event{GrantID: c.GrantID, EventID: uuid.NewString(), Data: json.RawMessage(r.Output)}
	var observed time.Time
	if e = tx.QueryRowContext(ctx, `SELECT finished FROM runs WHERE owner=$1 AND monitor=$2 AND id=$3`, o, m.ID, r.ID).Scan(&observed); e != nil {
		return e
	}
	event.ObservedAt = observed.UTC().Format(ingest.Timestamp)
	payload, e := json.Marshal(event)
	if e != nil {
		return e
	}
	var bytes int64
	if e = tx.QueryRowContext(ctx, `SELECT coalesce(sum(octet_length(payload)),0) FROM collection_deliveries WHERE owner=$1`, o).Scan(&bytes); e != nil {
		return e
	}
	status := "pending"
	if bytes+int64(len(payload)) > 8<<20 {
		status = "queue_full"
		payload = nil
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO collection_deliveries(owner,monitor,run,grant_id,event_id,payload,status,error_code) VALUES($1,$2,$3,$4,$5,$6,$7,CASE WHEN $7='queue_full' THEN 'queue_full' ELSE '' END)`, o, m.ID, r.ID, c.GrantID, event.EventID, payload, status)
	return e
}

type deliveryClaim struct {
	connection Connection
	payload    []byte
	token      uuid.UUID
}

func (s *Store) claimDelivery(ctx context.Context, o, id, run uuid.UUID, revision int64) (deliveryClaim, error) {
	var claim deliveryClaim
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return claim, e
	}
	defer tx.Rollback()
	m, e := load(ctx, tx, o, id, true)
	if e != nil {
		return claim, e
	}
	if m.Revision != revision || m.Paused {
		return claim, ErrConflict
	}
	c, e := readConnection(ctx, tx, o, id, true)
	if e != nil {
		return claim, e
	}
	if c.State != "active" || c.Source.Version != m.Version {
		return claim, ErrConnection
	}
	claim.connection = c
	claim.token = uuid.New()
	e = tx.QueryRowContext(ctx, `UPDATE collection_deliveries SET claim=$5,lease_until=clock_timestamp()+interval '15 seconds',attempts=attempts+1,last_attempt=clock_timestamp()
 WHERE owner=$1 AND monitor=$2 AND run=$3 AND grant_id=$4 AND payload IS NOT NULL AND status IN ('pending','paused','quota_exceeded') AND (lease_until IS NULL OR lease_until<=clock_timestamp()) RETURNING payload`, o, id, run, c.GrantID, claim.token).Scan(&claim.payload)
	if e != nil {
		return claim, e
	}
	if e = tx.Commit(); e != nil {
		return deliveryClaim{}, e
	}
	return claim, nil
}
func (s *Store) finishDelivery(ctx context.Context, o, id, run uuid.UUID, claim deliveryClaim, outcome ingest.Outcome) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = load(ctx, tx, o, id, true); e != nil {
		return e
	}
	c, e := readConnection(ctx, tx, o, id, true)
	if e != nil {
		return e
	}
	if c.GrantID != claim.connection.GrantID {
		return ErrConnection
	}
	keep := outcome.Code == "pending" || outcome.Code == "paused" || outcome.Code == "quota_exceeded"
	fields, _ := json.Marshal(outcome.Fields)
	if outcome.Fields == nil {
		fields = []byte(`{}`)
	}
	res, e := tx.ExecContext(ctx, `UPDATE collection_deliveries SET status=$6,error_code=CASE WHEN $6='accepted' THEN '' ELSE $6 END,payload=CASE WHEN $7 THEN payload ELSE NULL END,claim=NULL,lease_until=NULL,field_errors=$8
 WHERE owner=$1 AND monitor=$2 AND run=$3 AND grant_id=$4 AND claim=$5`, o, id, run, c.GrantID, claim.token, outcome.Code, keep, fields)
	if e != nil {
		return e
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	// Do not overwrite a disconnect or definition suspension that raced the call.
	if c.State == "active" && (outcome.Code == "unauthorized" || outcome.Code == "schema_changed") {
		next := "blocked"
		if outcome.Code == "schema_changed" {
			next = "suspended"
		}
		if _, e = tx.ExecContext(ctx, `UPDATE collection_connections SET state=$3,revision=revision+1 WHERE owner=$1 AND monitor=$2`, o, id, next); e != nil {
			return e
		}
	}
	return tx.Commit()
}

// Deliver is invoked only by signed run/retry handlers. It never fetches a source
// and never creates an event. Lease expiry permits an explicit identical retry.
func (s *Store) Deliver(ctx context.Context, o, id, run uuid.UUID, revision int64, client *ingest.Client) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 3500*time.Millisecond {
		return nil
	}
	claim, e := s.claimDelivery(ctx, o, id, run, revision)
	if e != nil {
		return e
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	outcome := client.Append(call, claim.payload, claim.connection.secret)
	cancel()
	finish, done := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer done()
	return s.finishDelivery(finish, o, id, run, claim, outcome)
}
