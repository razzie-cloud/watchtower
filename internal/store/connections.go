package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/ingest"
)

var ErrConnection = errors.New("The connection changed or expired. Reload and start again.")
var ErrDisconnect = errors.New("Disconnect first. If Watchtower cannot reach Collections, revoke there and confirm local removal.")

type Connection struct {
	GrantID    string        `json:"grant_id"`
	Collection string        `json:"collection"`
	State      string        `json:"state"`
	Revision   int64         `json:"revision"`
	Source     ingest.Source `json:"source"`
	secret     string
}

func readConnection(ctx context.Context, q queryer, o, id uuid.UUID, lock bool) (c Connection, e error) {
	stmt := `SELECT grant_id,collection_name,state,revision,source,secret FROM collection_connections WHERE owner=$1 AND monitor=$2`
	if lock {
		stmt += " FOR UPDATE"
	}
	var raw []byte
	e = q.QueryRowContext(ctx, stmt, o, id).Scan(&c.GrantID, &c.Collection, &c.State, &c.Revision, &raw, &c.secret)
	if e == nil {
		e = ingest.Decode(raw, &c.Source)
	}
	return
}
func (s *Store) Connection(ctx context.Context, o, id uuid.UUID) (*Connection, error) {
	c, e := readConnection(ctx, s.db, o, id, false)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, e
}
func supports(m Monitor, trigger string) bool {
	has := func(kind string) bool {
		for _, step := range m.Steps {
			if step.Kind == kind {
				return true
			}
		}
		return false
	}
	return trigger == "every" || trigger == "changed" && has("compare") || trigger == "matched" && has("condition")
}
func (s *Store) BeginPairing(ctx context.Context, o, id uuid.UUID, revision int64, trigger, origin string) (string, error) {
	if !ingest.Origin(origin) {
		return "", ErrConnection
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return "", e
	}
	defer tx.Rollback()
	m, e := load(ctx, tx, o, id, true)
	if e != nil {
		return "", e
	}
	if m.Frequency > 0 {
		return "", ErrScheduledConnection
	}
	if m.Revision != revision || m.Paused || !supports(m, trigger) {
		return "", ErrConnection
	}
	c, e := readConnection(ctx, tx, o, id, true)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return "", e
	}
	if e == nil && (c.State == "active" || c.State == "activating" || c.State == "revoking") {
		return "", ErrDisconnect
	}
	source := ingest.Source{Client: "watchtower", State: ingest.Random(), Monitor: id.String(), Version: m.Version, Name: m.Name, Trigger: trigger}
	verifier := ingest.Random()
	raw, _ := json.Marshal(source)
	_, e = tx.ExecContext(ctx, `INSERT INTO collection_pairings(owner,monitor,state,verifier,source,monitor_revision) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(owner,monitor) DO UPDATE SET state=excluded.state,verifier=excluded.verifier,source=excluded.source,monitor_revision=excluded.monitor_revision,claimed=false,expires_at=excluded.expires_at`, o, id, source.State, verifier, raw, m.Revision)
	if e != nil {
		return "", e
	}
	if e = tx.Commit(); e != nil {
		return "", e
	}
	fragment := url.Values{"client": {source.Client}, "state": {source.State}, "challenge": {ingest.Challenge(verifier)}, "monitor": {id.String()}, "version": {strconv.FormatInt(m.Version, 10)}, "name": {m.Name}, "trigger": {trigger}}
	return origin + "/connections/new#" + fragment.Encode(), nil
}
func (s *Store) ClaimPairing(ctx context.Context, o uuid.UUID, state, code string) (ingest.Exchange, error) {
	var in ingest.Exchange
	if !ingest.Token(state) || !ingest.Token(code) {
		return in, ErrConnection
	}
	// The state lookup is always scoped to the signed owner.
	var id uuid.UUID
	if e := s.db.QueryRowContext(ctx, `SELECT monitor FROM collection_pairings WHERE owner=$1 AND state=$2`, o, state).Scan(&id); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return in, ErrConnection
		}
		return in, e
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return in, e
	}
	defer tx.Rollback()
	m, e := load(ctx, tx, o, id, true)
	if e != nil {
		return in, e
	}
	var raw []byte
	var revision int64
	e = tx.QueryRowContext(ctx, `UPDATE collection_pairings SET claimed=true WHERE owner=$1 AND monitor=$2 AND state=$3 AND NOT claimed AND expires_at>clock_timestamp() RETURNING source,verifier,monitor_revision`, o, id, state).Scan(&raw, &in.Verifier, &revision)
	if errors.Is(e, sql.ErrNoRows) {
		return in, ErrConnection
	}
	if e != nil {
		return in, e
	}
	if e = ingest.Decode(raw, &in.Source); e != nil {
		return in, e
	}
	if m.Revision != revision || m.Version != in.Version || m.Paused || m.Frequency > 0 {
		return in, ErrConnection
	}
	in.Code = code
	in.Owner = o.String()
	if e = tx.Commit(); e != nil {
		return ingest.Exchange{}, e
	}
	return in, nil
}
func (s *Store) SaveCredential(ctx context.Context, o uuid.UUID, in ingest.Exchange, cred ingest.Credential) error {
	id, _ := uuid.Parse(in.Monitor)
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	m, e := load(ctx, tx, o, id, true)
	if e != nil {
		return e
	}
	var revision int64
	var raw []byte
	e = tx.QueryRowContext(ctx, `SELECT monitor_revision,source FROM collection_pairings WHERE owner=$1 AND monitor=$2 AND state=$3 AND claimed AND expires_at>clock_timestamp() FOR UPDATE`, o, id, in.State).Scan(&revision, &raw)
	if e != nil {
		return ErrConnection
	}
	var bound ingest.Source
	if ingest.Decode(raw, &bound) != nil || bound != in.Source || m.Revision != revision || m.Version != in.Version || m.Paused || m.Frequency > 0 {
		return ErrConnection
	}
	if _, e = readConnection(ctx, tx, o, id, true); e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO collection_connections(owner,monitor,grant_id,secret,source,collection_name,state) VALUES($1,$2,$3,$4,$5,$6,'activating') ON CONFLICT(owner,monitor) DO UPDATE SET grant_id=excluded.grant_id,secret=excluded.secret,source=excluded.source,collection_name=excluded.collection_name,state='activating',revision=collection_connections.revision+1`, o, id, cred.GrantID, cred.Secret, raw, cred.Collection)
	if e != nil {
		return e
	}
	// Queued events retain their original destination; replacement discards them.
	if _, e = tx.ExecContext(ctx, `UPDATE collection_deliveries SET payload=NULL,status='discarded',claim=NULL,lease_until=NULL WHERE owner=$1 AND monitor=$2 AND payload IS NOT NULL`, o, id); e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM collection_pairings WHERE owner=$1 AND monitor=$2`, o, id); e != nil {
		return e
	}
	return tx.Commit()
}

// ConnectionAction claims no network work. The caller must be in a fresh signed
// request, perform I/O after commit, and finish using the same grant and revision.
func (s *Store) ConnectionAction(ctx context.Context, o, id uuid.UUID, revision int64, action string, confirmed bool) (Connection, error) {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return Connection{}, e
	}
	defer tx.Rollback()
	m, e := load(ctx, tx, o, id, true)
	if e != nil {
		return Connection{}, e
	}
	if m.Revision != revision {
		return Connection{}, ErrConflict
	}
	c, e := readConnection(ctx, tx, o, id, true)
	if e != nil {
		return c, e
	}
	switch action {
	case "reconnect":
		if !confirmed || c.State == "revoking" || c.State == "activating" {
			return c, ErrConnection
		}
		c.State = "suspended"
		c.Revision++
		_, e = tx.ExecContext(ctx, `UPDATE collection_connections SET state='suspended',revision=revision+1 WHERE owner=$1 AND monitor=$2`, o, id)
	case "finish":
		if c.State != "activating" || m.Version != c.Source.Version || m.Name != c.Source.Name || m.Paused {
			return c, ErrConnection
		}
	case "disconnect":
		if !confirmed {
			return c, ErrDisconnect
		}
		if c.State != "revoking" {
			c.State = "revoking"
			c.Revision++
			_, e = tx.ExecContext(ctx, `UPDATE collection_connections SET state='revoking',revision=revision+1 WHERE owner=$1 AND monitor=$2`, o, id)
		}
	case "forget":
		if !confirmed || c.State != "revoking" {
			return c, ErrDisconnect
		}
		e = discardConnection(ctx, tx, o, id)
	default:
		return c, ErrConnection
	}
	if e != nil {
		return c, e
	}
	if e = tx.Commit(); e != nil {
		return Connection{}, e
	}
	return c, nil
}
func discardConnection(ctx context.Context, tx *sql.Tx, o, id uuid.UUID) error {
	if _, e := tx.ExecContext(ctx, `UPDATE collection_deliveries SET payload=NULL,status='discarded',claim=NULL,lease_until=NULL WHERE owner=$1 AND monitor=$2 AND payload IS NOT NULL`, o, id); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `DELETE FROM collection_pairings WHERE owner=$1 AND monitor=$2`, o, id); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, `DELETE FROM collection_connections WHERE owner=$1 AND monitor=$2`, o, id)
	return e
}
func (s *Store) FinishConnection(ctx context.Context, o, id uuid.UUID, c Connection, outcome string) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	m, e := load(ctx, tx, o, id, true)
	if e != nil {
		return e
	}
	current, e := readConnection(ctx, tx, o, id, true)
	if e != nil {
		return e
	}
	if current.GrantID != c.GrantID || current.Revision != c.Revision {
		return ErrConnection
	}
	if c.State == "revoking" {
		if outcome != "accepted" {
			return nil
		}
		if e = discardConnection(ctx, tx, o, id); e != nil {
			return e
		}
	} else if c.State == "activating" {
		if outcome != "accepted" {
			return nil
		}
		if m.Version != c.Source.Version || m.Name != c.Source.Name {
			return ErrConnection
		}
		_, e = tx.ExecContext(ctx, `UPDATE collection_connections SET state='active',revision=revision+1 WHERE owner=$1 AND monitor=$2`, o, id)
	} else {
		return ErrConnection
	}
	if e != nil {
		return e
	}
	return tx.Commit()
}
