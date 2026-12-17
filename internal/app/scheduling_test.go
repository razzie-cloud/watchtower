package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
	"github.com/razzie-cloud/watchtower/internal/db"
	"github.com/razzie-cloud/watchtower/internal/store"
)

func TestHourlyScheduleMinimum(t *testing.T) {
	database := testDB(t)
	ctx := t.Context()
	migrator, err := goose.NewProvider(goose.DialectPostgres, database, os.DirFS("../db/migrations"), goose.WithLogger(goose.NopLogger()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.DownTo(ctx, 4); err != nil {
		t.Fatal(err)
	}

	s := store.New(database)
	owner := uuid.New()
	draft := sample()
	cases := []struct {
		frequency int
		paused    bool
		state     string
		id        uuid.UUID
	}{
		{frequency: 5},
		{frequency: 15, state: "suspended"},
		{frequency: 30, paused: true},
		{frequency: 60},
		{frequency: 0},
	}
	retry := time.Now().UTC().Truncate(time.Second).Add(3 * time.Hour)
	for i, entry := range cases {
		id, err := s.Change(ctx, owner, uuid.Nil, "create", draft, false)
		if err != nil {
			t.Fatal(err)
		}
		cases[i].id = id
		if _, err := database.ExecContext(ctx, `UPDATE monitors SET frequency=$3,paused=$4,schedule_state=$5,
            next_due=CASE WHEN $3>0 AND NOT $4 THEN now()-interval '1 minute' END,
            retry_at=CASE WHEN $3=5 THEN $6::timestamptz END,
            schedule_claim=CASE WHEN $3 BETWEEN 1 AND 59 THEN gen_random_uuid() END,
            claim_until=CASE WHEN $3 BETWEEN 1 AND 59 THEN now()+interval '60 seconds' END
            WHERE owner=$1 AND id=$2`, owner, id, entry.frequency, entry.paused, entry.state, retry); err != nil {
			t.Fatal(err)
		}
	}
	beforeMigration := time.Now()
	if err := db.Migrate(ctx, database); err != nil {
		t.Fatal(err)
	}
	for _, entry := range cases {
		got, err := s.Get(ctx, owner, entry.id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Version != 1 || got.Paused != entry.paused || got.ScheduleState != entry.state {
			t.Fatalf("definition or schedule state changed: %+v", got)
		}
		if entry.frequency == 0 || entry.frequency >= 60 {
			if got.Frequency != entry.frequency || got.Revision != 1 ||
				entry.frequency > 0 && (got.NextDue == nil || !got.NextDue.Before(beforeMigration)) {
				t.Fatalf("unaffected monitor changed: %+v", got)
			}
			continue
		}
		if got.Frequency != 60 || got.Revision != 2 ||
			entry.paused && got.NextDue != nil || !entry.paused && (got.NextDue == nil || got.NextDue.Before(beforeMigration.Add(59*time.Minute))) {
			t.Fatalf("schedule did not move to hourly: %+v", got)
		}
		if entry.frequency == 5 && (got.RetryAt == nil || !got.RetryAt.Equal(retry)) {
			t.Fatal("longer retry delay was lost")
		}
		var claimed bool
		if err := database.QueryRowContext(ctx, `SELECT schedule_claim IS NOT NULL OR claim_until IS NOT NULL
            FROM monitors WHERE owner=$1 AND id=$2`, owner, entry.id).Scan(&claimed); err != nil || claimed {
			t.Fatalf("obsolete claim remains: %v, %v", claimed, err)
		}
		draft.Frequency, draft.Revision = entry.frequency, got.Revision
		if _, err := s.Change(ctx, owner, uuid.Nil, "create", draft, false); !errors.Is(err, store.ErrFrequency) {
			t.Fatalf("sub-hourly create returned %v", err)
		}
		if _, err := s.Change(ctx, owner, entry.id, "save", draft, false); !errors.Is(err, store.ErrFrequency) {
			t.Fatalf("sub-hourly save returned %v", err)
		}
		if _, err := database.ExecContext(ctx, "UPDATE monitors SET frequency=$3 WHERE owner=$1 AND id=$2", owner, entry.id, entry.frequency); err == nil {
			t.Fatal("database accepted a sub-hourly interval")
		}
	}
}

func TestScheduleAdmission(t *testing.T) {
	db := testDB(t)
	a, b := store.New(db), store.New(db)
	owner := uuid.New()
	draft := sample()
	draft.Frequency = 60
	draft.Steps[0].URL = "https://BÜCHER.example./"
	first, err := a.Change(t.Context(), owner, uuid.Nil, "create", draft, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Change(t.Context(), owner, first, "pause", store.Monitor{Revision: 1}, false); err != nil {
		t.Fatal(err)
	}
	draft.Steps[0].URL = "https://xn--bcher-kva.example/"
	var wg sync.WaitGroup
	var created atomic.Int64
	for i := range 15 {
		wg.Go(func() {
			s := a
			if i%2 == 0 {
				s = b
			}
			_, err := s.Change(t.Context(), owner, uuid.Nil, "create", draft, false)
			switch {
			case err == nil:
				created.Add(1)
			case errors.Is(err, store.ErrBudget):
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if created.Load() != 14 {
		t.Fatalf("paused schedule and IDNA alias must count, got %d additional schedules", created.Load())
	}

	draft.Steps[0].URL = "https://other.example/"
	second, err := a.Change(t.Context(), owner, uuid.Nil, "create", draft, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.BeginPairing(t.Context(), owner, second, 1, "every", "https://collections.example"); !errors.Is(err, store.ErrScheduledConnection) {
		t.Fatalf("scheduled pairing: %v", err)
	}
	draft.Steps[0].URL = "https://BÜCHER.example./"
	if _, err := a.Change(t.Context(), owner, second, "save", draft, false); !errors.Is(err, store.ErrBudget) {
		t.Fatalf("edit over hostname budget: %v", err)
	}
}

func TestRollingSourceQuotas(t *testing.T) {
	db := testDB(t)
	var calls atomic.Int64
	s := store.WithTransport(db, transport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return response(`{"version":"v1"}`)
	}))
	draft := sample()
	draft.Steps[0].URL = "https://host.example"
	owner := uuid.New()
	cases := []struct{ name, setup string }{
		{"owner minute", `INSERT INTO source_starts SELECT $1,'other.example',now()-interval '30 seconds' FROM generate_series(1,6)`},
		{"owner hour", `INSERT INTO source_starts SELECT $1,'other.example',now()-interval '5 minutes' FROM generate_series(1,60)`},
		{"owner host hour", `INSERT INTO source_starts SELECT $1,'host.example',now()-interval '5 minutes' FROM generate_series(1,15)`},
		{"host cooldown", `INSERT INTO source_starts SELECT gen_random_uuid(),'host.example',now()-interval '200 milliseconds' WHERE $1::uuid IS NOT NULL`},
		{"host hour", `INSERT INTO source_starts SELECT gen_random_uuid(),'host.example',now()-interval '5 minutes' FROM generate_series(1,120) WHERE $1::uuid IS NOT NULL`},
		{"host concurrency", `INSERT INTO source_leases SELECT gen_random_uuid(),'host.example',now()+interval '20 seconds' FROM generate_series(1,2) WHERE $1::uuid IS NOT NULL`},
		{"service minute", `INSERT INTO source_starts SELECT gen_random_uuid(),'other.example',now()-interval '30 seconds' FROM generate_series(1,60) WHERE $1::uuid IS NOT NULL`},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.Exec("TRUNCATE source_starts,source_leases,fetch_limits"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tc.setup, owner); err != nil {
				t.Fatal(err)
			}
			_, err := s.Observe(t.Context(), owner, uuid.Nil, uuid.Nil, 0, draft.Steps)
			var rate store.RateError
			if !errors.As(err, &rate) || rate.After <= 0 || calls.Load() != int64(i) {
				t.Fatalf("calls=%d err=%v", calls.Load(), err)
			}
			if _, err := db.Exec("UPDATE source_starts SET started=now()-interval '1 hour'; UPDATE source_leases SET expires=now()"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Observe(t.Context(), owner, uuid.Nil, uuid.Nil, 0, draft.Steps); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != int64(i+1) {
				t.Fatal(calls.Load())
			}
		})
	}
}

func TestScheduledEligibilityAndRecovery(t *testing.T) {
	cases := []struct {
		name, runStatus, scheduleState  string
		denyAt, outageAt, calls, checks int64
		quota                           bool
	}{
		{name: "two replicas and expired claim", runStatus: "success", calls: 1, checks: 2},
		{name: "denied before fetch", scheduleState: "suspended", denyAt: 1, checks: 1},
		{name: "gateway outage before fetch", scheduleState: "gateway", outageAt: 1, checks: 1},
		{name: "denied after fetch", scheduleState: "suspended", runStatus: "cancelled", denyAt: 2, calls: 1, checks: 2},
		{name: "quota deferral", scheduleState: "quota", quota: true, checks: 1},
		{name: "gateway outage after fetch", scheduleState: "gateway", runStatus: "cancelled", outageAt: 2, calls: 1, checks: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testDB(t)
			var source, checks atomic.Int64
			tr := transport(func(*http.Request) (*http.Response, error) {
				source.Add(1)
				return response(`{"version":"v1"}`)
			})
			owner := uuid.New()
			m := sample()
			m.Frequency = 60
			m.Steps[4].Rule, m.Steps[4].Value = "equals", `"v1"`
			a, b := store.WithTransport(db, tr), store.WithTransport(db, tr)
			id, err := a.Change(t.Context(), owner, uuid.Nil, "create", m, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec(`UPDATE monitors SET next_due=now()-interval '3 hours 32 minutes',
 schedule_claim=gen_random_uuid(),claim_until=now()-interval '1 second' WHERE owner=$1 AND id=$2`, owner, id); err != nil {
				t.Fatal(err)
			}
			if tc.quota {
				if _, err := db.Exec(`INSERT INTO source_starts SELECT $1,'feed.example',now()-interval '30 seconds' FROM generate_series(1,6)`, owner); err != nil {
					t.Fatal(err)
				}
			}

			check := func(_ context.Context, id uuid.UUID) (bool, error) {
				if id != owner {
					t.Error("wrong eligibility owner")
				}
				i := checks.Add(1)
				if i == tc.outageAt {
					return false, errors.New("fixture outage")
				}
				return i != tc.denyAt, nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			var workers sync.WaitGroup
			defer func() { cancel(); workers.Wait() }()
			workers.Go(func() { a.Schedule(ctx, check) })
			workers.Go(func() { b.Schedule(ctx, check) })
			finished := func() bool {
				m, err := a.Get(t.Context(), owner, id)
				if err != nil {
					t.Fatal(err)
				}
				if m.ScheduleState != tc.scheduleState {
					return false
				}
				if tc.runStatus == "" {
					return true
				}
				runs, err := a.History(t.Context(), owner, id, uuid.Nil, 0)
				if err != nil {
					t.Fatal(err)
				}
				return len(runs) == 1 && runs[0].Status == tc.runStatus && runs[0].Origin == "scheduled"
			}
			for !finished() {
				select {
				case <-ctx.Done():
					t.Fatal("schedule did not settle")
				case <-time.After(10 * time.Millisecond):
				}
			}
			cancel()
			workers.Wait()
			if source.Load() != tc.calls || checks.Load() != tc.checks {
				t.Fatal(source.Load(), checks.Load())
			}
			var baselines, notices, deliveries, starts int
			if err = db.QueryRow(`SELECT (SELECT count(*) FROM baselines),(SELECT count(*) FROM notifications),
 (SELECT count(*) FROM collection_deliveries),(SELECT count(*) FROM source_starts)`).Scan(&baselines, &notices, &deliveries, &starts); err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.runStatus == "success" {
				want = 1
			}
			if tc.quota {
				starts -= 6
			}
			if baselines != want || notices != want || deliveries != 0 || starts != int(tc.calls) {
				t.Fatal(baselines, notices, deliveries, starts)
			}
			if tc.scheduleState == "suspended" {
				m.Revision = 1
				if _, err := a.Change(t.Context(), owner, id, "resume", m, false); !errors.Is(err, store.ErrScheduleResume) {
					t.Fatal(err)
				}
				if _, err := a.ChangeSchedule(t.Context(), owner, id, "resume", m, false, true); err != nil {
					t.Fatal(err)
				}
				got, err := a.Get(t.Context(), owner, id)
				if err != nil || got.ScheduleState != "" || got.NextDue == nil || time.Until(*got.NextDue) < 59*time.Minute {
					t.Fatal(got, err)
				}
			}
		})
	}
}

func TestFrequencyEditAndSourceRetryAfter(t *testing.T) {
	db := testDB(t)
	owner := uuid.New()
	draft := sample()
	draft.Frequency = 60
	var calls atomic.Int64
	s := store.WithTransport(db, transport(func(*http.Request) (*http.Response, error) {
		reply, err := response(`{"version":"v1"}`)
		if calls.Add(1) == 2 {
			reply.StatusCode = http.StatusTooManyRequests
			reply.Header = http.Header{"Retry-After": []string{"43200"}}
		}
		return reply, err
	}))
	id, err := s.Change(t.Context(), owner, uuid.Nil, "create", draft, false)
	if err != nil {
		t.Fatal(err)
	}
	request := uuid.New()
	r, err := s.Observe(t.Context(), owner, id, request, 1, nil)
	if err != nil || r.Status != "success" {
		t.Fatal(r, err)
	}
	if _, err := s.Observe(t.Context(), owner, id, request, 1, nil); err != nil {
		t.Fatal(err)
	}
	draft.Frequency = 180
	if _, err := s.Change(t.Context(), owner, id, "save", draft, false); err != nil {
		t.Fatal(err)
	}
	m, err := s.Get(t.Context(), owner, id)
	if err != nil || m.Version != 1 || m.Revision != 2 || m.NextDue == nil || time.Until(*m.NextDue) < 179*time.Minute || calls.Load() != 1 {
		t.Fatal(m, err, calls.Load())
	}
	if _, err := db.Exec(`UPDATE monitors SET next_due=now()-interval '1 second'; UPDATE fetch_limits SET expires=now();
 UPDATE source_starts SET started=now()-interval '2 seconds'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var worker sync.WaitGroup
	worker.Go(func() { s.Schedule(ctx, func(context.Context, uuid.UUID) (bool, error) { return true, nil }) })
	defer func() { cancel(); worker.Wait() }()
	for {
		current, err := s.Get(t.Context(), owner, id)
		if err != nil {
			t.Fatal(err)
		}
		if current.ScheduleState == "failure" {
			if current.RetryAt == nil || time.Until(*current.RetryAt) < 719*time.Minute {
				t.Fatalf("Retry-After was shortened: %+v", current)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("schedule did not record source backoff")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var startCount, baselineVersion int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM source_starts),version FROM baselines WHERE owner=$1 AND monitor=$2`, owner, id).Scan(&startCount, &baselineVersion); err != nil {
		t.Fatal(err)
	}
	if startCount != 2 || baselineVersion != 1 {
		t.Fatal(startCount, baselineVersion)
	}
}

func TestPauseDuringScheduledFetch(t *testing.T) {
	db := testDB(t)
	owner := uuid.New()
	draft := sample()
	draft.Frequency = 60
	started, resume := make(chan struct{}), make(chan struct{})
	a := store.WithTransport(db, transport(func(r *http.Request) (*http.Response, error) {
		close(started)
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-resume:
			return response(`{"version":"v1"}`)
		}
	}))
	b := store.New(db)
	id, err := b.Change(t.Context(), owner, uuid.Nil, "create", draft, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE monitors SET next_due=now()-interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	var worker sync.WaitGroup
	defer func() { cancel(); worker.Wait() }()
	worker.Go(func() { a.Schedule(ctx, func(context.Context, uuid.UUID) (bool, error) { return true, nil }) })
	select {
	case <-ctx.Done():
		t.Fatal("scheduled fetch did not start")
	case <-started:
	}
	if _, err := b.Change(t.Context(), owner, id, "pause", draft, false); err != nil {
		t.Fatal(err)
	}
	close(resume)
	cancel()
	worker.Wait()
	runs, err := b.History(t.Context(), owner, id, uuid.Nil, 0)
	if err != nil || len(runs) != 1 || runs[0].Status != "cancelled" || runs[0].Origin != "scheduled" {
		t.Fatal(runs, err)
	}
	var baselines int
	if err := db.QueryRow("SELECT count(*) FROM baselines").Scan(&baselines); err != nil || baselines != 0 {
		t.Fatal(baselines, err)
	}
}
