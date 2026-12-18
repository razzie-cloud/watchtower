package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/config"
	watchdb "github.com/razzie-cloud/watchtower/internal/db"
	"github.com/razzie-cloud/watchtower/internal/store"
	"github.com/razzie-cloud/watchtower/internal/telegram"
	"github.com/razzie-cloud/watchtower/internal/web"
)

const fakeToken = "123:abcdefghijklmnopqrstuvwxyz"

type fakeBot struct {
	updates                   chan string
	messages                  chan string
	polls, reply, eligibility atomic.Int32
}

func newBot() *fakeBot {
	return &fakeBot{updates: make(chan string, 10), messages: make(chan string, 20)}
}
func (b *fakeBot) check(context.Context, uuid.UUID) (bool, error) {
	switch b.eligibility.Load() {
	case 1:
		return false, nil
	case 2:
		return false, errors.New("offline")
	}
	return true, nil
}
func (b *fakeBot) service(t *testing.T, db *sql.DB) *telegram.Service {
	path := filepath.Join(t.TempDir(), "telegram.key")
	if err := os.WriteFile(path, []byte(strings.Repeat("ab", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := telegram.WithTransport(db, path, b.check, transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.telegram.org" || r.URL.Scheme != "https" || r.Method != "POST" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected bot request")
		}
		switch filepath.Base(r.URL.Path) {
		case "getMe":
			if strings.Contains(r.URL.Path, "other/") {
				return response(`{"ok":true,"result":{"is_bot":true,"id":456,"username":"OtherBot"}}`)
			}
			if strings.Contains(r.URL.Path, "bad") {
				return nil, errors.New(fakeToken)
			}
			return response(`{"ok":true,"result":{"is_bot":true,"id":123,"username":"ExampleBot"}}`)
		case "getWebhookInfo":
			if strings.Contains(r.URL.Path, "hook/") {
				return response(`{"ok":true,"result":{"url":"https://example.org"}}`)
			}
			return response(`{"ok":true,"result":{"url":""}}`)
		case "getUpdates":
			b.polls.Add(1)
			select {
			case msg := <-b.updates:
				return response(`{"ok":true,"result":[` + msg + `]}`)
			case <-time.After(80 * time.Millisecond):
				return response(`{"ok":true,"result":[]}`)
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		case "sendMessage":
			var body struct {
				Text    string
				Preview struct {
					Disabled bool `json:"is_disabled"`
				} `json:"link_preview_options"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || !body.Preview.Disabled || strings.Contains(body.Text, "feed.example") {
				t.Error("invalid delivery")
			}
			b.messages <- body.Text
			if code := b.reply.Load(); code != 0 {
				return response(fmt.Sprintf(`{"ok":false,"error_code":%d,"parameters":{"retry_after":60}}`, code))
			}
			return response(`{"ok":true,"result":{}}`)
		}
		return nil, errors.New("unexpected method")
	}))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func (b *fakeBot) start(id int, command string) {
	b.updates <- fmt.Sprintf(`{"update_id":%d,"message":{"from":{"id":789},"chat":{"id":789,"type":"private"},"text":%q}}`, id, command)
}
func (b *fakeBot) message(t *testing.T) string {
	t.Helper()
	select {
	case msg := <-b.messages:
		return msg
	case <-time.After(7 * time.Second):
		t.Fatal("no bot message")
		return ""
	}
}
func runBot(t *testing.T, s *telegram.Service) func() {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}
func awaitBot(t *testing.T, check func() bool) {
	t.Helper()
	end := time.Now().Add(6 * time.Second)
	for !check() {
		if time.Now().After(end) {
			t.Fatal("Telegram state timeout")
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func TestTelegram(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	bot := newBot()
	s := store.WithTransport(db, transport(func(*http.Request) (*http.Response, error) { return response(`{"version":42}`) }))
	service := bot.service(t, db)
	s.Telegram = service
	signer := newTestSigner(t, testOrigin)
	h, err := NewWithEligibility(config.Config{Origin: testOrigin, TelegramEnabled: true}, s, signer.verifier, nil, bot.check)
	if err != nil {
		t.Fatal(err)
	}
	o := uuid.New()
	configure := func(token string, want int) {
		r := httptest.NewRequest("POST", testOrigin+"/telegram/configure", strings.NewReader(fmt.Sprintf(`{"Token":%q,"Revision":0}`, token)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", testOrigin)
		signer.sign(r, testOrigin, o)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), fakeToken) || strings.Contains(w.Body.String(), "code expired") || strings.Contains(w.Body.String(), "telegram_offsets") {
			t.Fatal("configuration", w.Code)
		}
	}
	page := func(path string, want int) string {
		t.Helper()
		r := httptest.NewRequest("GET", testOrigin+path, nil)
		signer.sign(r, testOrigin, o)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != want || strings.Contains(body, fakeToken) || strings.Contains(body, "telegram-token") != (path == "/admin/telegram" && want == 200) {
			t.Fatal("unexpected settings response", path, w.Code)
		}
		return body
	}
	page("/admin/telegram", 403)
	if strings.Contains(page("/notifications", 200), "/admin/telegram") {
		t.Fatal("admin link visible to regular user")
	}
	configure(fakeToken, 403)
	signer.admin = true
	configure(fakeToken+"bad", 409)
	configure(fakeToken+"hook", 409)
	// Reproduce the early version 7 schema in this disposable test schema.
	if _, err := db.Exec(`DELETE FROM goose_db_version WHERE version_id=8;
 DROP TABLE telegram_offsets;
 DROP INDEX telegram_one_test;
 ALTER TABLE telegram_bot ADD COLUMN next_update bigint NOT NULL DEFAULT 0;`); err != nil {
		t.Fatal(err)
	}
	configure(fakeToken, 500)
	if _, err := db.Exec("UPDATE telegram_bot SET bot=123,next_update=1"); err != nil {
		t.Fatal(err)
	}
	if err := watchdb.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	configure(fakeToken, 200)
	configure(fakeToken, 409)
	var preserved bool
	if err := db.QueryRow("SELECT next_update=1 AND to_regclass('telegram_one_test') IS NOT NULL FROM telegram_offsets WHERE bot=123").Scan(&preserved); err != nil || !preserved {
		t.Fatal("missing cursor or index after upgrade", err)
	}
	page("/admin/telegram", 200)
	if !strings.Contains(page("/notifications", 200), "/admin/telegram") {
		t.Fatal("missing admin link")
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(q string) bool {
		t.Helper()
		var v bool
		if err := db.QueryRow("SELECT EXISTS(" + q + ")").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if exists("SELECT FROM telegram_bot WHERE position(convert_to('" + fakeToken + "','UTF8') in token)>0") {
		t.Fatal("plaintext token")
	}
	change := func(action string, in telegram.Input) telegram.Result {
		t.Helper()
		in.Revision = 1
		v, err := service.Change(ctx, o, web.English, action, in)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	stop := runBot(t, service)
	awaitBot(t, func() bool { return bot.polls.Load() > 0 })
	peer := newBot()
	stopPeer := runBot(t, peer.service(t, db))
	time.Sleep(300 * time.Millisecond)
	if peer.polls.Load() != 0 {
		t.Fatal("two leaders")
	}
	stop()
	awaitBot(t, func() bool { return peer.polls.Load() > 0 })
	first := change("connect", telegram.Input{})
	exec("UPDATE telegram_pending SET expires=now()")
	peer.start(1, first.Command)
	awaitBot(t, func() bool { return exists("SELECT FROM telegram_offsets WHERE next_update=2") })
	if exists("SELECT FROM telegram_jobs") {
		t.Fatal("expired nonce")
	}
	link := change("connect", telegram.Input{})
	peer.start(2, link.Command)
	peer.start(3, link.Command)
	msg := peer.message(t)
	code := msg[len(msg)-6:]
	in := telegram.Input{Code: code, Revision: 1}
	if _, err := service.Change(ctx, uuid.New(), web.English, "confirm", in); err == nil {
		t.Fatal("wrong owner")
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := service.Change(ctx, o, web.English, "confirm", in); results <- err }()
	}
	if (<-results == nil) == (<-results == nil) {
		t.Fatal("confirmation race")
	}
	m := sample()
	m.Steps[4].Rule = "above"
	m.Steps[4].Value = "1"
	m.Steps[5].Message = "Selected {value}"
	id, err := s.Change(ctx, o, uuid.Nil, "create", m, false)
	if err != nil {
		t.Fatal(err)
	}
	v, err := service.Settings(ctx, o, id)
	if err != nil || !v.Linked || v.Consent {
		t.Fatal(v, err)
	}
	in = telegram.Input{Generation: v.Generation, Monitor: id, MonitorRevision: 1, Enabled: true}
	change("rule", in)
	peer.reply.Store(429)
	run := uuid.New()
	for range 2 {
		if _, err = s.Observe(ctx, o, id, run, 1, nil); err != nil {
			t.Fatal(err)
		}
	}
	if msg := peer.message(t); msg != "Latest release\nSelected 42" {
		t.Fatal(msg)
	}
	awaitBot(t, func() bool {
		return exists("SELECT FROM telegram_jobs WHERE tries=1 AND due>now()+interval '50 seconds'")
	})
	exec("DELETE FROM notifications")
	if exists("SELECT FROM telegram_jobs") {
		t.Fatal("retained work")
	}
	exec("UPDATE telegram_bot SET retry_at=now()")
	peer.eligibility.Store(2)
	change("test", in)
	awaitBot(t, func() bool {
		return exists("SELECT FROM telegram_jobs WHERE lease IS NULL AND due>now()+interval '20 seconds'")
	})
	peer.eligibility.Store(1)
	exec("UPDATE telegram_jobs SET due=now()")
	awaitBot(t, func() bool { return !exists("SELECT FROM telegram_jobs") })
	if len(peer.messages) != 0 {
		t.Fatal("denied delivery")
	}
	m.Steps[5].Message = "Different text"
	if _, err = s.Change(ctx, o, id, "save", m, false); err != nil || exists("SELECT FROM telegram_rules") {
		t.Fatal("consent survived an edit", err)
	}
	if _, err = service.Change(ctx, o, web.English, "rule", telegram.Input{Revision: 1, Generation: v.Generation, Monitor: id, MonitorRevision: 1, Enabled: true}); err == nil {
		t.Fatal("accepted stale consent")
	}
	peer.eligibility.Store(0)
	peer.reply.Store(403)
	change("test", in)
	peer.message(t)
	awaitBot(t, func() bool { return !exists("SELECT FROM telegram_links") })
	stopPeer()
	change("connect", telegram.Input{})
	if err = service.Configure(ctx, telegram.Input{Token: fakeToken, Revision: 1}); err != nil || exists("SELECT FROM telegram_pending") {
		t.Fatal("rotation", err)
	}
}

func TestTelegramRegistrationAndRotation(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	bot := newBot()
	s := bot.service(t, db)
	if err := s.Configure(ctx, telegram.Input{Token: fakeToken}); err != nil {
		t.Fatal(err)
	}
	o := uuid.New()
	input := telegram.Input{Revision: 1}
	change := func(action string) telegram.Result {
		t.Helper()
		v, err := s.Change(ctx, o, web.English, action, input)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	settings := func() telegram.Settings {
		t.Helper()
		v, err := s.Settings(ctx, o, uuid.Nil)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	stop := runBot(t, s)
	link := change("connect")
	bot.updates <- fmt.Sprintf(`{"update_id":1,"message":{"from":{"id":789},"chat":{"id":789,"type":"private"},"forward_origin":{},"text":%q}},
 {"update_id":2,"message":{"from":{"id":789,"is_bot":true},"chat":{"id":789,"type":"private"},"text":%q}},
 {"update_id":3,"message":{"from":{"id":789},"chat":{"id":789,"type":"group"},"text":%q}}`, link.Command, link.Command, link.Command)
	awaitBot(t, func() bool {
		var ok bool
		return db.QueryRow("SELECT next_update=4 AND NOT EXISTS(SELECT FROM telegram_jobs) FROM telegram_offsets").Scan(&ok) == nil && ok
	})
	bot.start(4, link.Command)
	bot.message(t)
	for range 5 {
		if _, err := s.Change(ctx, o, web.English, "confirm", input); err == nil {
			t.Fatal("accepted incorrect code")
		}
	}
	if settings().Pending {
		t.Fatal("attempt limit")
	}
	enroll := func(id int) {
		link := change("connect")
		bot.start(id, link.Command)
		msg := bot.message(t)
		input.Code = msg[len(msg)-6:]
		change("confirm")
		input.Generation = settings().Generation
	}
	enroll(5)
	bot.start(6, "/stop")
	awaitBot(t, func() bool { return !settings().Linked })
	enroll(7)
	stop()
	change("test")
	if err := s.Configure(ctx, telegram.Input{Revision: 1, Token: fakeToken}); err != nil || !settings().Linked {
		t.Fatal("lost link on rotation", err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM telegram_jobs").Scan(&count); err != nil || count != 0 {
		t.Fatal("old jobs retained", err)
	}
	other := telegram.Input{Revision: 2, Token: fakeToken + "other"}
	if err := s.Configure(ctx, other); err != telegram.ErrConfirm || !settings().Linked {
		t.Fatal("unconfirmed change", err)
	}
	other.Confirm = true
	if err := s.Configure(ctx, other); err != nil || settings().Linked {
		t.Fatal("bot replacement", err)
	}
	if err := s.Configure(ctx, telegram.Input{Revision: 3, Confirm: true}); err != nil || settings().Username != "" {
		t.Fatal("bot removal", err)
	}
}

func TestTelegramQueueAndSuspension(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	bot := newBot()
	s := bot.service(t, db)
	if err := s.Configure(ctx, telegram.Input{Token: fakeToken}); err != nil {
		t.Fatal(err)
	}
	o, g := uuid.New(), uuid.New()
	storage := store.WithTransport(db, transport(func(*http.Request) (*http.Response, error) { return response(`{"version":42}`) }))
	storage.Telegram = s
	m := sample()
	m.Steps[4].Rule = "above"
	m.Steps[4].Value = "1"
	id, err := storage.Change(ctx, o, uuid.Nil, "create", m, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO telegram_links(owner,generation,chat,sender,language) VALUES($1,$2,789,789,'en')", o, g); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Change(ctx, o, web.English, "rule", telegram.Input{Generation: g, Revision: 1, Monitor: id, MonitorRevision: 1, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`WITH notices AS (
 INSERT INTO notifications(owner,id,monitor,run,step) SELECT $1,gen_random_uuid(),$2,gen_random_uuid(),gen_random_uuid() FROM generate_series(1,100) RETURNING *)
 INSERT INTO telegram_jobs(owner,monitor,notice,generation,chat,revision,expires) SELECT owner,monitor,id,$3,789,1,now()+interval '1 day' FROM notices`, o, id, g); err != nil {
		t.Fatal(err)
	}
	if _, err = storage.Observe(ctx, o, id, uuid.New(), 1, nil); err != nil {
		t.Fatal(err)
	}
	v, err := s.Settings(ctx, o, id)
	if err != nil || v.Outcome != "Telegram queue full" {
		t.Fatal(v, err)
	}
	var inbox, jobs int
	if err = db.QueryRow("SELECT (SELECT count(*) FROM notifications),(SELECT count(*) FROM telegram_jobs)").Scan(&inbox, &jobs); err != nil || inbox != 101 || jobs != 100 {
		t.Fatal(inbox, jobs, err)
	}
	bot.reply.Store(401)
	runBot(t, s)
	bot.message(t)
	awaitBot(t, func() bool { v, e := s.Settings(ctx, o, id); return e == nil && v.Suspended })
}
