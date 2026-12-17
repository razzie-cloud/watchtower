package ingestfixture

import (
	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/app"
	"github.com/razzie-cloud/watchtower/internal/config"
	"github.com/razzie-cloud/watchtower/internal/pipeline"
	"github.com/razzie-cloud/watchtower/internal/store"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type source struct {
	Calls atomic.Int64
	Fail  atomic.Bool
}

func (s *source) RoundTrip(*http.Request) (*http.Response, error) {
	s.Calls.Add(1)
	if s.Fail.Load() {
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"price":42.75,"currency":"HUF"}`))}, nil
}

type Fixture struct {
	Public         *httptest.Server
	Signer         *Signer
	Store          *store.Store
	Owner, Monitor uuid.UUID
	Source         *source
}

func New(t *testing.T, o uuid.UUID) *Fixture {
	f := &Fixture{Owner: o, Public: httptest.NewUnstartedServer(nil), Source: &source{}}
	t.Cleanup(f.Public.Close)
	f.Public.URL = "http://" + f.Public.Listener.Addr().String()
	f.Store = store.WithTransport(database(t), f.Source)
	return f
}
func (f *Fixture) Start(t *testing.T, receiver, private string) {
	signer, v := signer(t, f.Owner, f.Public.URL)
	f.Signer = signer
	h, e := app.New(config.Config{Origin: f.Public.URL, LandingOrigin: "https://home.fixture", CollectionsOrigin: receiver, CollectionsIngestOrigin: private}, f.Store, v, nil)
	if e != nil {
		t.Fatal(e)
	}
	secondStore := store.WithTransport(replica(t, f.Store.DB()), f.Source)
	second, e := app.New(config.Config{Origin: f.Public.URL, LandingOrigin: "https://home.fixture", CollectionsOrigin: receiver, CollectionsIngestOrigin: private}, secondStore, v, nil)
	if e != nil {
		t.Fatal(e)
	}
	var requests atomic.Uint64
	f.Public.Config.Handler = signer.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1)%2 == 0 {
			second.ServeHTTP(w, r)
		} else {
			h.ServeHTTP(w, r)
		}
	}))
	f.Public.Start()
}
func (f *Fixture) CreateMonitor(t *testing.T) {
	m := store.Monitor{Name: "Fixture price", Days: 7}
	for _, kind := range []string{"fetch", "parse", "select", "compare"} {
		m.Steps = append(m.Steps, pipeline.Step{ID: uuid.New(), Kind: kind, Version: 1})
	}
	m.Steps[0].URL = "https://price.fixture/feed"
	id, e := f.Store.Change(t.Context(), f.Owner, uuid.Nil, "create", m, false)
	if e != nil {
		t.Fatal(e)
	}
	f.Monitor = id
}
