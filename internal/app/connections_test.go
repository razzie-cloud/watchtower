package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/ingest"
	"github.com/razzie-cloud/watchtower/internal/pipeline"
	"github.com/razzie-cloud/watchtower/internal/store"
)

func TestDeliveryDurability(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	o := uuid.New()
	calls := 0
	source := transport(func(*http.Request) (*http.Response, error) {
		calls++
		return response(`{"price":42.75,"currency":"HUF"}`)
	})
	s := store.WithTransport(db, source)
	replica := store.WithTransport(db, source)
	m := sample()
	m.Steps = m.Steps[:3]
	m.Steps[2].Path = nil
	id, e := s.Change(ctx, o, uuid.Nil, "create", m, false)
	if e != nil {
		t.Fatal(e)
	}
	pair := func(trigger string) string {
		t.Helper()
		uri, e := s.BeginPairing(ctx, o, id, m.Revision, trigger, "https://collections.example")
		if e != nil {
			t.Fatal(e)
		}
		u, _ := url.Parse(uri)
		q, _ := url.ParseQuery(u.Fragment)
		in, e := replica.ClaimPairing(ctx, o, q.Get("state"), ingest.Random())
		if e != nil {
			t.Fatal(e)
		}
		if _, e = s.ClaimPairing(ctx, o, q.Get("state"), ingest.Random()); e != store.ErrConnection {
			t.Fatal("claimed twice", e)
		}
		cred := ingest.Credential{GrantID: uuid.NewString(), Secret: ingest.Random(), Collection: "Prices"}
		if e = s.SaveCredential(ctx, o, in, cred); e != nil {
			t.Fatal(e)
		}
		c, e := s.ConnectionAction(ctx, o, id, m.Revision, "finish", false)
		if e != nil {
			t.Fatal(e)
		}
		if e = s.FinishConnection(ctx, o, id, c, "accepted"); e != nil {
			t.Fatal(e)
		}
		return cred.GrantID
	}
	grant := pair("every")
	if _, e = s.BeginPairing(ctx, o, id, 1, "every", "https://collections.example"); e != store.ErrDisconnect {
		t.Fatal(e)
	}
	run, e := s.Observe(ctx, o, id, uuid.New(), 1, nil)
	if e != nil {
		t.Fatal(e)
	}
	d, e := s.Delivery(ctx, o, id, run.ID)
	if e != nil || d == nil || !d.Retryable {
		t.Fatal(d, e)
	}
	var first []byte
	var mu sync.Mutex
	attempts := 0
	accepted := 0
	client := ingest.WithTransport("http://collections:8082", transport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if r.Header.Get("X-Auth-Request-Token") != "" || r.Header.Get("Cookie") != "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("channel headers")
		}
		raw, _ := io.ReadAll(r.Body)
		var event ingest.Event
		if ingest.Object(raw, &event) != nil || event.GrantID != grant || string(event.Data) != `{"currency":"HUF","price":42.75}` {
			t.Error("event", string(raw))
		}
		if first == nil {
			first = raw
			accepted++
			return nil, errors.New("lost response after commit")
		}
		if string(raw) != string(first) {
			t.Error("retry changed bytes")
		}
		return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(""))}, nil
	}))
	if e = s.Deliver(ctx, o, id, run.ID, 1, client); e != nil {
		t.Fatal(e)
	}
	// A response lost after commit stays pending, with identical serialized bytes.
	d, e = s.Delivery(ctx, o, id, run.ID)
	if e != nil || d.Status != "pending" || d.Attempts != 1 {
		t.Fatal(d, e)
	}
	if _, e = db.Exec(`UPDATE collection_deliveries SET last_attempt=clock_timestamp()-interval '25 hours'`); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, st := range []*store.Store{s, replica} {
		wg.Go(func() { <-start; errs <- st.Deliver(ctx, o, id, run.ID, 1, client) })
	}
	close(start)
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil && !errors.Is(e, sql.ErrNoRows) && e != store.ErrConflict {
			t.Fatal(e)
		}
	}
	if accepted != 1 || attempts != 2 || calls != 1 {
		t.Fatal(accepted, attempts, calls)
	}
	again, e := replica.Observe(ctx, o, id, run.ID, 1, nil)
	if e != nil || again.ID != run.ID || calls != 1 {
		t.Fatal(again, e)
	}
	if _, e = s.Change(ctx, o, id, "delete", m, true); e != store.ErrDisconnect {
		t.Fatal("delete connected", e)
	}
	c, e := s.ConnectionAction(ctx, o, id, 1, "disconnect", true)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.FinishConnection(ctx, o, id, c, "unauthorized"); e != nil {
		t.Fatal(e)
	}
	cptr, _ := s.Connection(ctx, o, id)
	if cptr == nil || cptr.State != "revoking" {
		t.Fatal("401 proved revocation")
	}
	if _, e = s.ConnectionAction(ctx, o, id, 1, "forget", true); e != nil {
		t.Fatal(e)
	}
	data, _ := json.Marshal(cptr)
	if strings.Contains(string(data), "secret") {
		t.Fatal("secret in DTO")
	}
	if _, e = s.Change(ctx, o, id, "delete", m, true); e != nil {
		t.Fatal(e)
	}
}

func TestDeliveryEligibilityAndHistoryBound(t *testing.T) {
	for _, trigger := range []string{"every", "changed", "matched"} {
		t.Run(trigger, func(t *testing.T) {
			db := testDB(t)
			o := uuid.New()
			ctx := t.Context()
			body := `{"version":1}`
			s := store.WithTransport(db, transport(func(*http.Request) (*http.Response, error) {
				if body == "" {
					return nil, errors.New("fixture fetch failed")
				}
				return response(body)
			}))
			m := sample()
			m.Steps[4].Rule = "equals"
			m.Steps[4].Value = "1"
			id, e := s.Change(ctx, o, uuid.Nil, "create", m, false)
			if e != nil {
				t.Fatal(e)
			}
			uri, e := s.BeginPairing(ctx, o, id, 1, trigger, "https://collections.example")
			if e != nil {
				t.Fatal(e)
			}
			u, _ := url.Parse(uri)
			q, _ := url.ParseQuery(u.Fragment)
			in, e := s.ClaimPairing(ctx, o, q.Get("state"), ingest.Random())
			if e != nil {
				t.Fatal(e)
			}
			if e = s.SaveCredential(ctx, o, in, ingest.Credential{GrantID: uuid.NewString(), Secret: ingest.Random(), Collection: "Values"}); e != nil {
				t.Fatal(e)
			}
			c, e := s.ConnectionAction(ctx, o, id, 1, "finish", false)
			if e != nil {
				t.Fatal(e)
			}
			if e = s.FinishConnection(ctx, o, id, c, "accepted"); e != nil {
				t.Fatal(e)
			}
			observe := func(draft bool) store.Run {
				t.Helper()
				if _, e = db.Exec(`DELETE FROM fetch_limits; DELETE FROM source_starts`); e != nil {
					t.Fatal(e)
				}
				var d pipeline.Definition
				if draft {
					d = m.Steps
				}
				r, e := s.Observe(ctx, o, id, uuid.New(), 1, d)
				if e != nil {
					t.Fatal(e)
				}
				return r
			}
			count := func(want int) {
				var n int
				if e = db.QueryRow(`SELECT count(*) FROM collection_deliveries`).Scan(&n); e != nil || n != want {
					t.Fatal(n, e)
				}
			}
			observe(true)
			count(0)
			body = ""
			observe(false)
			count(0)
			body = `{"version":1}`
			first := observe(false)
			want := 1
			if trigger == "changed" {
				want = 0
			}
			count(want)
			body = `{"version":2}`
			observe(false)
			if trigger == "every" {
				want = 2
			} else {
				want = 1
			}
			count(want)
			if trigger == "every" {
				if _, e = db.Exec(`UPDATE collection_deliveries SET payload=decode(repeat('00',8388608),'hex') WHERE run=$1`, first.ID); e != nil {
					t.Fatal(e)
				}
				full := observe(false)
				delivery, e := s.Delivery(ctx, o, id, full.ID)
				if e != nil || delivery.Status != "queue_full" || delivery.Retryable {
					t.Fatal(delivery, e)
				}
			}
			if _, e = s.Change(ctx, o, id, "clear-history", m, true); e != nil {
				t.Fatal(e)
			}
			count(0)
			m.Revision = 2
			m.Steps[4].Value = "2"
			if _, e = s.Change(ctx, o, id, "save", m, false); e != nil {
				t.Fatal(e)
			}
			conn, e := s.Connection(ctx, o, id)
			if e != nil || conn.State != "suspended" {
				t.Fatal(conn, e)
			}
		})
	}
}
