package telegram

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/web"
)

type update struct {
	ID      int64 `json:"update_id"`
	Message struct {
		From struct {
			ID       int64
			Bot      bool   `json:"is_bot"`
			Language string `json:"language_code"`
		}
		Chat struct {
			ID   int64
			Type string
		}
		Forward json.RawMessage `json:"forward_origin"`
		Via     json.RawMessage `json:"via_bot"`
		Text    string
	}
}

func (s *Service) process(ctx context.Context, tx *sql.Tx, rev int64, u update) error {
	m := u.Message
	if m.Chat.Type != "private" || m.From.ID <= 0 || m.From.ID != m.Chat.ID || m.From.Bot || m.Forward != nil || m.Via != nil {
		return nil
	}
	chat := m.Chat.ID
	if m.Text == "/stop" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM telegram_pending WHERE sender=$1 AND chat=$1", chat); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM telegram_links WHERE sender=$1 AND chat=$1", chat)
		return err
	}
	if m.Text == "/start" {
		text := web.SelectLanguage(m.From.Language).T("Open Inbox in Watchtower and choose Connect Telegram.")
		_, err := tx.ExecContext(ctx, `INSERT INTO telegram_jobs(revision,chat,reply,expires)
 SELECT $1,$2,$3,now()+interval '2 minutes' WHERE NOT EXISTS(SELECT FROM telegram_jobs WHERE owner IS NULL AND chat=$2)`, rev, chat, s.seal(text, "reply"))
		return err
	}
	value, ok := strings.CutPrefix(m.Text, "/start ")
	if !ok || len(value) != 43 {
		return nil
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return err
	}
	code := fmt.Sprintf("%06d", n)
	var attempt uuid.UUID
	var language string
	err = tx.QueryRowContext(ctx, `UPDATE telegram_pending SET nonce=NULL,sender=$1,chat=$1,code=$2
 WHERE revision=$3 AND nonce=$4 AND expires>clock_timestamp() RETURNING attempt,language`, chat, s.digest(code), rev, s.digest(value)).Scan(&attempt, &language)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	text := web.SelectLanguage(language).T("Watchtower confirmation code · %s", code)
	_, err = tx.ExecContext(ctx, `INSERT INTO telegram_jobs(owner,revision,chat,attempt,reply,expires)
 SELECT owner,revision,chat,attempt,$2,least(expires,now()+interval '5 minutes') FROM telegram_pending WHERE attempt=$1`, attempt, s.seal(text, "reply"))
	return err
}

func (s *Service) poll(ctx context.Context, c *sql.Conn) error {
	var rev, offset int64
	var encrypted []byte
	// Telegram retains updates for 24 hours and may randomize IDs after a week of inactivity.
	err := c.QueryRowContext(ctx, `SELECT revision,CASE WHEN updated<now()-interval '2 days' THEN 0 ELSE telegram_offsets.next_update END,token
 FROM telegram_bot JOIN telegram_offsets USING(bot) WHERE NOT suspended AND retry_at<=now()`).Scan(&rev, &offset, &encrypted)
	if err != nil {
		return err
	}
	token, err := s.open(encrypted, "bot")
	if err != nil {
		_, err = c.ExecContext(ctx, "UPDATE telegram_bot SET suspended=true WHERE revision=$1", rev)
		return err
	}
	var batch []update
	result := s.call(ctx, token, "getUpdates", map[string]any{"offset": offset, "timeout": 7, "limit": 32, "allowed_updates": []string{"message"}}, &batch)
	if result.status != 200 {
		_, err = c.ExecContext(ctx, `UPDATE telegram_bot SET suspended=suspended OR $2,retry_at=greatest(retry_at,now()+$3*interval '1 second') WHERE revision=$1`, rev, result.status == 401 || result.status == 404, max(2, result.delay))
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var bot int64
	if err = tx.QueryRowContext(ctx, "SELECT bot FROM telegram_bot WHERE revision=$1 AND NOT suspended FOR UPDATE", rev).Scan(&bot); err != nil {
		return err
	}
	for _, u := range batch {
		if u.ID < offset {
			continue
		}
		if err = s.process(ctx, tx, rev, u); err != nil {
			return err
		}
		offset = u.ID + 1
	}
	if _, err = tx.ExecContext(ctx, "UPDATE telegram_offsets SET next_update=$1,updated=now() WHERE bot=$2", offset, bot); err != nil {
		return err
	}
	return tx.Commit()
}

// Keep polling and offset commits on the same session. Discard the connection
// if unlocking fails so a cancelled unlock can never strand a session lock in the pool.
func (s *Service) lead(ctx context.Context) {
	c, err := s.db.Conn(ctx)
	if err != nil {
		return
	}
	defer c.Close()
	var leader bool
	if c.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(730165104231)").Scan(&leader) != nil {
		c.Raw(func(any) error { return driver.ErrBadConn })
		return
	}
	if !leader {
		return
	}
	defer func() {
		unlock, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := c.ExecContext(unlock, "SELECT pg_advisory_unlock(730165104231)"); err != nil {
			c.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	for ctx.Err() == nil {
		if s.poll(ctx, c) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *Service) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			s.lead(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
	defer func() { <-done }()
	cleanup := time.NewTicker(time.Minute)
	defer cleanup.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-cleanup.C:
			s.db.ExecContext(ctx, `DELETE FROM telegram_pending WHERE expires<=now();
 DELETE FROM telegram_jobs WHERE expires<=now();
 DELETE FROM telegram_rate WHERE available<now()-interval '1 minute'`)
		case <-time.After(250 * time.Millisecond):
			s.send(ctx)
		}
	}
}
