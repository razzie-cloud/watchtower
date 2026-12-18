package telegram

import (
	"context"
	"database/sql"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/web"
)

// Enqueue runs under the observation's monitor and owner locks.
func Enqueue(ctx context.Context, tx *sql.Tx, o, m, n uuid.UUID) error {
	var generation uuid.UUID
	var chat, rev int64
	err := tx.QueryRowContext(ctx, `SELECT l.generation,l.chat,b.revision FROM telegram_bot b,telegram_rules r
 JOIN telegram_links l USING(owner,generation) WHERE r.owner=$1 AND r.monitor=$2 AND b.bot<>0 AND NOT b.suspended
 FOR SHARE OF b,l,r`, o, m).Scan(&generation, &chat, &rev)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM telegram_jobs WHERE owner=$1 AND notice IS NOT NULL AND expires>now()", o).Scan(&count); err != nil {
		return err
	}
	if count >= 100 {
		return status(ctx, tx, o, "Telegram queue full", 0)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO telegram_jobs(owner,monitor,notice,generation,chat,revision,expires)
 VALUES($1,$2,$3,$4,$5,$6,now()+interval '24 hours')`, o, m, n, generation, chat, rev)
	return err
}

func status(ctx context.Context, tx *sql.Tx, o uuid.UUID, msg string, age int) error {
	if o == uuid.Nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO telegram_status(owner,outcome,age) VALUES($1,$2,$3)
 ON CONFLICT(owner) DO UPDATE SET outcome=excluded.outcome,age=excluded.age`, o, msg, age)
	return err
}

type job struct {
	id, chat, rev int64
	owner, lease  uuid.UUID
	tries         int
	created       time.Time
}

func (s *Service) send(ctx context.Context) error {
	j := job{lease: uuid.New()}
	err := s.db.QueryRowContext(ctx, `WITH candidate AS (
 SELECT j.id FROM telegram_jobs j JOIN telegram_bot b USING(revision)
 LEFT JOIN telegram_rate r USING(chat)
 WHERE NOT b.suspended AND b.retry_at<=now() AND b.send_at<=now() AND j.due<=now() AND j.expires>now()
 AND (r.available IS NULL OR r.available<=now()) ORDER BY j.due,j.id LIMIT 1 FOR UPDATE OF j SKIP LOCKED)
 UPDATE telegram_jobs j SET lease=$1,due=now()+interval '25 seconds' FROM candidate c WHERE j.id=c.id
 RETURNING j.id,j.chat,j.owner,j.revision,j.tries,j.created`, j.lease).Scan(&j.id, &j.chat, &j.owner, &j.rev, &j.tries, &j.created)
	if err != nil {
		return err
	}
	if j.owner != uuid.Nil {
		allowed, err := s.eligible(ctx, j.owner)
		if err != nil {
			return s.deferJob(ctx, j, 30)
		}
		if !allowed {
			return s.finish(ctx, j, outcome{400, 0})
		}
	}
	token, text, err := s.prepare(ctx, j)
	if err == sql.ErrNoRows {
		return s.deferJob(ctx, j, 2)
	}
	if err != nil {
		return err
	}
	runes := []rune(text)
	text = string(runes[:min(len(runes), 2000)])
	result := s.call(ctx, token, "sendMessage", map[string]any{"chat_id": j.chat, "text": text, "link_preview_options": map[string]bool{"is_disabled": true}}, nil)
	return s.finish(ctx, j, result)
}

func (s *Service) deferJob(ctx context.Context, j job, seconds int) error {
	_, err := s.db.ExecContext(ctx, "UPDATE telegram_jobs SET due=now()+$3*interval '1 second',lease=NULL WHERE id=$1 AND lease=$2", j.id, j.lease, seconds)
	return err
}

// Reserve shared rate limits only after eligibility and revalidate the claim.
// Deleting a binding, consent, pending attempt or inbox item cascades to jobs.
func (s *Service) prepare(ctx context.Context, j job) (string, string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	var encrypted, reply []byte
	var name, message, lang string
	err = tx.QueryRowContext(ctx, `SELECT b.token,j.reply,coalesce(m.name,''),coalesce(n.message,''),coalesce(l.language,'')
 FROM telegram_jobs j JOIN telegram_bot b USING(revision)
 LEFT JOIN telegram_links l ON l.owner=j.owner AND l.generation=j.generation AND l.chat=j.chat
 LEFT JOIN monitors m ON m.owner=j.owner AND m.id=j.monitor
 LEFT JOIN notifications n ON n.owner=j.owner AND n.id=j.notice
 WHERE j.id=$1 AND j.lease=$2 AND j.due>now() AND j.expires>now() AND NOT b.suspended
 AND b.retry_at<=now() AND b.send_at<=now() AND (j.generation IS NULL OR l.owner IS NOT NULL)
 AND (j.monitor IS NULL OR NOT m.paused AND n.id IS NOT NULL AND EXISTS(
 SELECT FROM telegram_rules r WHERE r.owner=j.owner AND r.monitor=j.monitor AND r.generation=j.generation))
 FOR UPDATE OF b,j`, j.id, j.lease).Scan(&encrypted, &reply, &name, &message, &lang)
	if err != nil {
		return "", "", err
	}
	token, err := s.open(encrypted, "bot")
	if err != nil {
		return "", "", err
	}
	if reply != nil {
		message, err = s.open(reply, "reply")
		if err != nil {
			return "", "", err
		}
	} else {
		if message == "" {
			message = web.SelectLanguage(lang).T("The saved condition matched.")
		}
		message = name + "\n" + message
	}
	var chat int64
	err = tx.QueryRowContext(ctx, `INSERT INTO telegram_rate VALUES($1,clock_timestamp()+interval '1 second')
 ON CONFLICT(chat) DO UPDATE SET available=excluded.available WHERE telegram_rate.available<=clock_timestamp() RETURNING chat`, j.chat).Scan(&chat)
	if err != nil {
		return "", "", err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE telegram_bot SET send_at=clock_timestamp()+interval '100 milliseconds'"); err != nil {
		return "", "", err
	}
	return token, message, tx.Commit()
}

func (s *Service) finish(ctx context.Context, j job, r outcome) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if r.status == 401 || r.status == 404 || r.status == 429 {
		_, err = tx.ExecContext(ctx, `UPDATE telegram_bot SET suspended=suspended OR $2,
 retry_at=greatest(retry_at,now()+$3*interval '1 second') WHERE revision=$1`, j.rev, r.status != 429, max(1, r.delay))
		if err != nil {
			return err
		}
	}
	retry := r.status == 429 || r.status >= 500 || r.status == 408
	if retry && j.tries < 7 {
		seconds := max(r.delay, (2<<j.tries)+rand.IntN(4))
		_, err = tx.ExecContext(ctx, `UPDATE telegram_jobs SET tries=tries+1,due=now()+$3*interval '1 second',lease=NULL WHERE id=$1 AND lease=$2`, j.id, j.lease, seconds)
		if err != nil {
			return err
		}
	} else {
		var generation uuid.UUID
		err = tx.QueryRowContext(ctx, "DELETE FROM telegram_jobs WHERE id=$1 AND lease=$2 RETURNING generation", j.id, j.lease).Scan(&generation)
		if err == sql.ErrNoRows {
			return tx.Commit()
		}
		if err != nil {
			return err
		}
		if r.status == 403 && generation != uuid.Nil {
			if _, err = tx.ExecContext(ctx, "DELETE FROM telegram_links WHERE owner=$1 AND generation=$2", j.owner, generation); err != nil {
				return err
			}
		}
	}
	msg := "Telegram delivery failed"
	if r.status == 200 {
		msg = "Telegram message sent"
	} else if retry && j.tries < 7 {
		msg = "Telegram retry pending"
	}
	if err = status(ctx, tx, j.owner, msg, max(0, int(time.Since(j.created).Seconds()))); err != nil {
		return err
	}
	return tx.Commit()
}
