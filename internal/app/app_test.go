package app

import (
	"aidanwoods.dev/go-paseto"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/razzie-cloud/watchtower/internal/config"
	"github.com/razzie-cloud/watchtower/internal/db"
	"github.com/razzie-cloud/watchtower/internal/gatewayidentity"
	"github.com/razzie-cloud/watchtower/internal/store"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const testOrigin = "https://watchtower.example"
const testIssuer = "https://auth.example"

type testSigner struct {
	admin    bool
	key      paseto.V4AsymmetricSecretKey
	id       string
	now      time.Time
	verifier *gatewayidentity.Verifier
}

func newTestSigner(t *testing.T, audience string) testSigner {
	t.Helper()
	s := testSigner{key: paseto.NewV4AsymmetricSecretKey(), now: time.Now().UTC().Truncate(time.Second)}
	id := sha256.Sum256(s.key.Public().ExportBytes())
	s.id = hex.EncodeToString(id[:16])
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": testIssuer, "expires_at": s.now.Add(5 * time.Minute),
			"keys": []map[string]any{{
				"kid": s.id, "public_key": s.key.Public().ExportHex(),
				"not_before": s.now.Add(-time.Minute), "expires_at": s.now.Add(time.Hour),
			}},
		})
	}))
	t.Cleanup(discovery.Close)
	var err error
	s.verifier, err = gatewayidentity.New(t.Context(), discovery.URL, audience)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s testSigner) sign(r *http.Request, audience string, owner uuid.UUID) {
	token := paseto.NewToken()
	token.SetIssuer(testIssuer)
	token.SetAudience(audience)
	token.SetSubject(owner.String())
	token.SetIssuedAt(s.now)
	token.SetNotBefore(s.now)
	token.SetExpiration(s.now.Add(time.Minute))
	token.SetString("name", "Alice")
	token.SetString("method", r.Method)
	token.SetString("uri", r.URL.RequestURI())
	_ = token.Set("admin", s.admin)
	token.SetFooter([]byte(s.id))
	r.Header.Set(gatewayidentity.Header, token.V4Sign(s.key, nil))
	r.Header.Set("X-Auth-Request-User", owner.String())
	r.Header.Set("X-Auth-Request-Name", "Alice")
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("set disposable loopback TEST_DATABASE_URL")
	}
	u, e := url.Parse(raw)
	if e != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") {
		t.Fatal("integration database must be loopback")
	}
	admin, e := sql.Open("pgx", raw)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { admin.Close() })
	schema := "watchtower_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, e = admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	database, e := sql.Open("pgx", u.String())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(4)
	if e = db.Migrate(t.Context(), database); e != nil {
		t.Fatal(e)
	}
	return database
}
func TestProtectedBoundaries(t *testing.T) {
	signer := newTestSigner(t, testOrigin)
	handler, e := New(config.Config{Origin: testOrigin}, nil, signer.verifier, nil)
	if e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		method, path, origin, body string
		signed                     bool
		want                       int
	}{
		{"GET", "/static/watchtower.js", "", "", false, 200}, {"GET", "/static/", "", "", false, 404}, {"POST", "/static/watchtower.js", testOrigin, "{}", false, 405},
		{"GET", "/monitors", "", "", false, 401}, {"GET", "/healthz", "", "", true, 404}, {"GET", "http://127.0.0.1:8080/healthz", "", "", false, 200}, {"GET", "https://other.example/static/watchtower.js", "", "", false, 404},
		{"POST", "/monitors", "https://other.example", "{}", true, 403}, {"POST", "/monitors", testOrigin, `{"name":"x","unexpected":true}`, true, 422}, {"POST", "/monitors", testOrigin, strings.Repeat("x", 70000), true, 422},
	} {
		t.Run(fmt.Sprint(tc.method, tc.path, tc.want), func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if strings.HasPrefix(tc.path, "/") {
				r.URL.Scheme = "https"
				r.URL.Host = "watchtower.example"
				r.Host = "watchtower.example"
			}
			r.Header.Set("Content-Type", "application/json")
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			r.Header.Set("X-Auth-Request-User", uuid.NewString())
			r.Header.Set("X-Auth-Request-Name", "spoofed")
			if tc.signed {
				signer.sign(r, testOrigin, uuid.New())
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestSignedMonitorAPI(t *testing.T) {
	db := testDB(t)
	s := store.WithTransport(db, transport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get(gatewayidentity.Header) != "" || r.Header.Get("Cookie") != "" {
			t.Fatal("forwarded browser identity")
		}
		return response(`{"version":1}`)
	}))
	signer := newTestSigner(t, testOrigin)
	handler, e := New(config.Config{Origin: testOrigin}, s, signer.verifier, nil)
	if e != nil {
		t.Fatal(e)
	}
	o := uuid.New()
	send := func(method, path string, owner uuid.UUID, v any, status int) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(v)
		r := httptest.NewRequest(method, testOrigin+path, strings.NewReader(string(b)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", testOrigin)
		r.Header.Set("Cookie", "fixture=true")
		signer.sign(r, testOrigin, owner)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s got %d %s", method, path, w.Code, w.Body.String())
		}
		return w
	}
	send("POST", "/monitors", o, map[string]string{"owner": uuid.NewString()}, 422)
	m := sample()
	in := input{Name: m.Name, Steps: m.Steps, Days: 7}
	w := send("POST", "/monitors", o, in, 201)
	var created struct{ ID uuid.UUID }
	if e = json.Unmarshal(w.Body.Bytes(), &created); e != nil {
		t.Fatal(e)
	}
	base := "/monitors/" + created.ID.String()
	in.Revision = 1
	in.Request = uuid.New()
	for _, path := range []string{base, base + "/runs"} {
		send("GET", path, uuid.New(), nil, 404)
	}
	send("POST", base+"/test", uuid.New(), in, 404)
	w = send("POST", base+"/runs", o, in, 200)
	send("GET", w.Header().Get("Location"), o, nil, 200)
	send("POST", base+"/pause", o, in, 200)
	send("PATCH", base, o, in, 409)
	in.Revision++
	send("DELETE", base, o, in, 409)
	in.Confirm = true
	send("DELETE", base, o, in, 200)
	send("GET", base, o, nil, 404)
}
