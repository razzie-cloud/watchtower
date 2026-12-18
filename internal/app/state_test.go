package app

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/pipeline"
	"github.com/razzie-cloud/watchtower/internal/store"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(body string) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}
func sample() store.Monitor {
	m := store.Monitor{Name: "Latest release", Days: 7, Revision: 1}
	for _, kind := range []string{"fetch", "parse", "select", "compare", "condition", "notify"} {
		m.Steps = append(m.Steps, pipeline.Step{Kind: kind, ID: uuid.New(), Version: 1})
	}
	field := "version"
	m.Steps[0].URL = "https://feed.example/releases"
	m.Steps[0].Accept = "application/json"
	m.Steps[2].Path = []pipeline.Part{{Key: &field}}
	m.Steps[4].Rule = "changed"
	return m
}
func TestAcceptance(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	body := `{"version":"v1"}`
	calls := 0
	tr := transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if body == "" {
			return nil, errors.New("private upstream error")
		}
		return response(body)
	})
	s := store.WithTransport(db, tr)
	m := sample()
	m.Steps[5].Message = "{monitor} → {value}"
	o, other := uuid.New(), uuid.New()
	id, e := s.Change(ctx, o, uuid.Nil, "create", m, false)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Get(ctx, other, id); e != sql.ErrNoRows {
		t.Fatal(e)
	}
	if _, e = s.Change(ctx, other, id, "delete", m, true); e != sql.ErrNoRows {
		t.Fatal(e)
	}
	observe := func(d pipeline.Definition) store.Run {
		if _, e = db.Exec("DELETE FROM fetch_limits; DELETE FROM source_starts"); e != nil {
			t.Fatal(e)
		}
		r, e := s.Observe(ctx, o, id, uuid.New(), 1, d)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	if r := observe(nil); r.Notify || r.HasPrevious || r.Output != `"v1"` {
		t.Fatal(r)
	}
	if _, e = s.Observe(ctx, o, id, uuid.New(), 1, nil); !errors.Is(e, store.ErrRate) {
		t.Fatal(e)
	}
	body = ""
	if r := observe(nil); r.Status != "failed" || strings.Contains(r.Failure, "private") {
		t.Fatal(r)
	}
	body = `{"version":"v1"}`
	if r := observe(nil); r.Notify || !r.HasPrevious {
		t.Fatal(r)
	}
	body = `{"version":"v2"}`
	if r := observe(m.Steps); !r.Notify || !r.Changed {
		t.Fatal(r)
	}
	if ns, e := s.Inbox(ctx, o, "", "", 0); e != nil || len(ns) != 0 {
		t.Fatal(ns, e)
	}
	r := observe(nil)
	if !r.Notify {
		t.Fatal(r)
	}
	if again, e := store.WithTransport(db, tr).Observe(ctx, o, id, r.ID, 1, nil); e != nil || again.ID != r.ID || calls != 5 {
		t.Fatal(again, e, calls)
	}
	if observe(nil).Notify {
		t.Fatal("duplicate")
	}
	if history, e := s.History(ctx, o, id, uuid.Nil, 0); e != nil || len(history) != 5 {
		t.Fatal(history, e)
	}
	ns, e := s.Inbox(ctx, o, "", "", 0)
	if e != nil || len(ns) != 1 || !ns[0].Retained {
		t.Fatal(ns, e)
	}
	ids := []uuid.UUID{ns[0].ID}
	if s.DeleteNotices(ctx, o, ids, false) != store.ErrConflict || s.DeleteNotices(ctx, other, ids, true) != nil {
		t.Fatal("notification deletion confirmation or owner scope")
	}
	if s.Read(ctx, other, ns[0].ID) != sql.ErrNoRows || s.Read(ctx, o, ns[0].ID) != nil {
		t.Fatal("read scope")
	}
	if _, e = db.Exec("UPDATE runs SET started=now()-interval '10 days'"); e != nil {
		t.Fatal(e)
	}
	if e = s.Sweep(ctx); e != nil {
		t.Fatal(e)
	}
	if ns, e = s.Inbox(ctx, o, "", "", 0); e != nil || len(ns) != 1 || ns[0].Message != "Latest release → v2" || ns[0].Retained || !ns[0].Seen {
		t.Fatal(ns, e)
	}
	if r := observe(nil); !r.HasPrevious || r.Notify {
		t.Fatal(r)
	}
	if _, e = s.Change(ctx, o, id, "reset-baseline", m, true); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Change(ctx, o, id, "delete", m, true); e != store.ErrConflict {
		t.Fatal(e)
	}
	m.Revision++
	if _, e = s.Change(ctx, o, id, "delete", m, false); e != store.ErrConflict {
		t.Fatal(e)
	}
	if _, e = s.Change(ctx, o, id, "delete", m, true); e != nil {
		t.Fatal(e)
	}
	if ns, e = s.Inbox(ctx, o, "", "", 0); e != nil || len(ns) != 0 {
		t.Fatal(ns, e)
	}
}
func TestPauseDuringFetch(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	m := sample()
	o := uuid.New()
	second := store.New(db)
	id, e := second.Change(ctx, o, uuid.Nil, "create", m, false)
	if e != nil {
		t.Fatal(e)
	}
	first := store.WithTransport(db, transport(func(*http.Request) (*http.Response, error) {
		if _, e := second.Change(ctx, o, id, "pause", m, false); e != nil {
			t.Fatal(e)
		}
		return response(`{"version":"v2"}`)
	}))
	if _, e = first.Observe(ctx, o, id, uuid.New(), 1, nil); e != store.ErrConflict {
		t.Fatal(e)
	}
	history, e := second.History(ctx, o, id, uuid.Nil, 0)
	if e != nil || len(history) != 1 || history[0].Status != "cancelled" {
		t.Fatal(history, e)
	}
}

func TestDefinitionAndRetention(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	s := store.WithTransport(db, transport(func(*http.Request) (*http.Response, error) {
		return response(`{"version":123,"name":"v2"}`)
	}))
	o := uuid.New()
	m := sample()
	id, e := s.Change(ctx, o, uuid.Nil, "create", m, false)
	if e != nil {
		t.Fatal(e)
	}
	check := func(wantPrevious bool) {
		if _, e := db.Exec("DELETE FROM fetch_limits; DELETE FROM source_starts"); e != nil {
			t.Fatal(e)
		}
		r, e := s.Observe(ctx, o, id, uuid.New(), m.Revision, nil)
		if e != nil || r.Status != "success" || r.HasPrevious != wantPrevious {
			t.Fatal(r, e)
		}
	}
	check(false)
	mutate := func(op string) {
		if _, e := s.Change(ctx, o, id, op, m, true); e != nil {
			t.Fatal(e)
		}
		m.Revision++
	}
	m.Name = "Release"
	m.Days = 1
	mutate("save")
	mutate("clear-history")
	check(true)
	field := "name"
	m.Steps[2].Path[0].Key = &field
	mutate("save")
	check(false)
	mutate("reset-baseline")
	check(false)
	if _, e := db.Exec(`INSERT INTO runs(owner,monitor,id,version,generation,status)
 SELECT $1,$2,gen_random_uuid(),2,1,'failed' FROM generate_series(1,100)`, o, id); e != nil {
		t.Fatal(e)
	}
	check(true)
	if e := s.Sweep(ctx); e != nil {
		t.Fatal(e)
	}
	var n int
	if e := db.QueryRow("SELECT count(*) FROM runs WHERE owner=$1 AND monitor=$2", o, id).Scan(&n); e != nil || n != 100 {
		t.Fatal(n, e)
	}
	if e := db.QueryRow("SELECT count(*) FROM definitions WHERE owner=$1 AND monitor=$2", o, id).Scan(&n); e != nil || n != 1 {
		t.Fatal(n, e)
	}
}
