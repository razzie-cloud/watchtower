package telegram

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/web"
)

type Settings struct {
	Revision                                     int64
	Username, Outcome                            string
	Changed                                      time.Time
	Suspended, Delayed, Linked, Pending, Consent bool
	Generation                                   uuid.UUID
	Age                                          int
}

func (s *Service) Settings(ctx context.Context, o, m uuid.UUID) (v Settings, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT revision,username,changed,suspended,retry_at>now(),l.owner IS NOT NULL,
 coalesce(l.generation,'00000000-0000-0000-0000-000000000000'),
 EXISTS(SELECT FROM telegram_pending WHERE owner=$1 AND expires>now()),
 EXISTS(SELECT FROM telegram_rules WHERE owner=$1 AND monitor=$2),
 coalesce(st.outcome,''),coalesce(st.age,0)
 FROM telegram_bot LEFT JOIN telegram_links l ON l.owner=$1 LEFT JOIN telegram_status st ON st.owner=$1`, o, m).
		Scan(&v.Revision, &v.Username, &v.Changed, &v.Suspended, &v.Delayed, &v.Linked, &v.Generation, &v.Pending, &v.Consent, &v.Outcome, &v.Age)
	return
}

type Input struct {
	Revision, MonitorRevision int64
	Token, Code               string
	Confirm, Enabled          bool
	Monitor, Generation       uuid.UUID
}

var ErrChange = errors.New("Telegram settings changed or the code expired. Check your details and try again.")
var ErrBot = errors.New("Could not verify the bot. Check the token and remove any webhook.")
var ErrConfirm = errors.New("Confirm before replacing the bot and disconnecting all users.")

func (s *Service) Configure(ctx context.Context, in Input) error {
	token := strings.TrimSpace(in.Token)
	var me struct {
		ID       int64
		Username string
		Bot      bool `json:"is_bot"`
	}
	var hook struct{ URL *string }
	var encrypted []byte
	if token != "" {
		if s.call(ctx, token, "getMe", struct{}{}, &me).status != 200 || !me.Bot || me.ID <= 0 || !usernamePattern.MatchString(me.Username) ||
			s.call(ctx, token, "getWebhookInfo", struct{}{}, &hook).status != 200 || hook.URL == nil || *hook.URL != "" {
			return ErrBot
		}
		encrypted = s.seal(token, "bot")
	} else if !in.Confirm {
		return ErrConfirm
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old int64
	if err = tx.QueryRowContext(ctx, "SELECT bot FROM telegram_bot WHERE revision=$1 FOR UPDATE", in.Revision).Scan(&old); err != nil {
		if err == sql.ErrNoRows {
			return ErrChange
		}
		return err
	}
	if old != 0 && old != me.ID && !in.Confirm {
		return ErrConfirm
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM telegram_jobs; DELETE FROM telegram_pending"); err != nil {
		return err
	}
	if old != me.ID {
		if _, err = tx.ExecContext(ctx, "DELETE FROM telegram_links; DELETE FROM telegram_status; DELETE FROM telegram_rate"); err != nil {
			return err
		}
	}
	if me.ID != 0 {
		if _, err = tx.ExecContext(ctx, "INSERT INTO telegram_offsets(bot) VALUES($1) ON CONFLICT DO NOTHING", me.ID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE telegram_bot SET revision=revision+1,changed=now(),suspended=false,
 bot=$1,username=$2,token=$3,retry_at=now()`, me.ID, me.Username, encrypted)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type Result struct{ Link, Command string }

func (s *Service) Change(ctx context.Context, o uuid.UUID, lang web.Language, action string, in Input) (res Result, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	var name string
	if err = tx.QueryRowContext(ctx, `SELECT username FROM telegram_bot WHERE revision=$1 AND bot<>0 AND (NOT suspended OR $2) FOR SHARE`, in.Revision, action == "disconnect").Scan(&name); err != nil {
		return res, ErrChange
	}
	switch action {
	case "connect":
		var nonce [32]byte
		rand.Read(nonce[:])
		value := base64.RawURLEncoding.EncodeToString(nonce[:])
		res = Result{"https://t.me/" + name + "?start=" + value, "/start " + value}
		var linked bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM telegram_links WHERE owner=$1)", o).Scan(&linked); err != nil || linked {
			return res, ErrChange
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM telegram_pending WHERE owner=$1", o); err != nil {
			return res, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO telegram_pending(owner,revision,nonce,language,expires)
 VALUES($1,$2,$3,$4,now()+interval '10 minutes')`, o, in.Revision, s.digest(value), lang.Tag())
	case "confirm":
		var digest []byte
		var tries int
		if err = tx.QueryRowContext(ctx, `SELECT code,tries FROM telegram_pending WHERE owner=$1 AND revision=$2 AND expires>clock_timestamp() AND code IS NOT NULL FOR UPDATE`, o, in.Revision).Scan(&digest, &tries); err != nil {
			return res, ErrChange
		}
		if !hmac.Equal(digest, s.digest(in.Code)) {
			query := "UPDATE telegram_pending SET tries=tries+1 WHERE owner=$1"
			if tries >= 4 {
				query = "DELETE FROM telegram_pending WHERE owner=$1"
			}
			if _, err = tx.ExecContext(ctx, query, o); err != nil {
				return res, err
			}
			if err = tx.Commit(); err != nil {
				return res, err
			}
			return res, ErrChange
		}
		var linked uuid.UUID
		err = tx.QueryRowContext(ctx, `INSERT INTO telegram_links(owner,sender,chat,language)
 SELECT owner,sender,chat,language FROM telegram_pending WHERE owner=$1 AND expires>clock_timestamp() ON CONFLICT DO NOTHING RETURNING generation`, o).Scan(&linked)
		if err != nil {
			return res, ErrChange
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM telegram_status WHERE owner=$1", o); err != nil {
			return res, err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM telegram_pending WHERE owner=$1", o)
	case "disconnect":
		if _, err = tx.ExecContext(ctx, "DELETE FROM telegram_pending WHERE owner=$1", o); err != nil {
			return res, err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM telegram_links WHERE owner=$1 AND generation=$2", o, in.Generation)
	case "test":
		var id int64
		err = tx.QueryRowContext(ctx, `INSERT INTO telegram_jobs(owner,generation,chat,revision,reply,expires)
 SELECT owner,generation,chat,$3,$4,now()+interval '5 minutes' FROM telegram_links
 WHERE owner=$1 AND generation=$2 ON CONFLICT DO NOTHING
 RETURNING id`, o, in.Generation, in.Revision, s.seal(lang.T("Watchtower test message"), "reply")).Scan(&id)
	case "rule":
		var id uuid.UUID
		err = tx.QueryRowContext(ctx, `SELECT m.id FROM monitors m JOIN telegram_links l USING(owner)
 WHERE m.owner=$1 AND m.id=$2 AND m.revision=$3 AND l.generation=$4 FOR UPDATE OF m FOR SHARE OF l`, o, in.Monitor, in.MonitorRevision, in.Generation).Scan(&id)
		if err != nil {
			return res, ErrChange
		}
		if in.Enabled {
			_, err = tx.ExecContext(ctx, "INSERT INTO telegram_rules VALUES($1,$2,$3) ON CONFLICT DO NOTHING", o, id, in.Generation)
		} else {
			_, err = tx.ExecContext(ctx, "DELETE FROM telegram_rules WHERE owner=$1 AND monitor=$2", o, id)
		}
	default:
		return res, ErrChange
	}
	if err != nil {
		return res, err
	}
	return res, tx.Commit()
}
