// Package ingestfixture hosts production handlers with disposable data and a
// local Gateway signing fixture. It is never imported by the application.
package ingestfixture

import (
	"aidanwoods.dev/go-paseto"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/razzie-cloud/watchtower/internal/db"
	"github.com/razzie-cloud/watchtower/internal/gatewayidentity"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type Signer struct {
	key    paseto.V4AsymmetricSecretKey
	kid    string
	Owner  uuid.UUID
	Offset atomic.Int64
}

func (s *Signer) Wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UTC().Truncate(time.Second).Add(time.Duration(s.Offset.Load()))
		token := paseto.NewToken()
		token.SetIssuer("https://auth.fixture")
		token.SetAudience("http://" + r.Host)
		token.SetSubject(s.Owner.String())
		token.SetIssuedAt(now)
		token.SetNotBefore(now)
		token.SetExpiration(now.Add(time.Minute))
		token.SetString("name", "Fixture owner")
		_ = token.Set("admin", false)
		token.SetString("method", r.Method)
		token.SetString("uri", r.URL.RequestURI())
		token.SetFooter([]byte(s.kid))
		r.Header.Set(gatewayidentity.Header, token.V4Sign(s.key, nil))
		r.Header.Set("X-Auth-Request-User", s.Owner.String())
		r.Header.Set("X-Auth-Request-Name", "Fixture owner")
		h.ServeHTTP(w, r)
	})
}
func signer(t *testing.T, o uuid.UUID, origin string) (*Signer, *gatewayidentity.Verifier) {
	s := &Signer{key: paseto.NewV4AsymmetricSecretKey(), Owner: o}
	sum := sha256.Sum256(s.key.Public().ExportBytes())
	s.kid = hex.EncodeToString(sum[:16])
	now := time.Now().UTC()
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": "https://auth.fixture", "expires_at": now.Add(time.Hour), "keys": []map[string]any{{"kid": s.kid, "public_key": s.key.Public().ExportHex(), "not_before": now.Add(-time.Hour), "expires_at": now.Add(time.Hour)}}})
	}))
	t.Cleanup(discovery.Close)
	verifier, e := gatewayidentity.New(t.Context(), discovery.URL, origin)
	if e != nil {
		t.Fatal(e)
	}
	return s, verifier
}
func database(t *testing.T) *sql.DB {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("set disposable loopback TEST_DATABASE_URL")
	}
	u, e := url.Parse(raw)
	if e != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") {
		t.Fatal("database must be loopback")
	}
	admin, e := sql.Open("pgx", raw)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { admin.Close() })
	schema := "watchtower_ingest_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, e = admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	database, e := sql.Open("pgx", u.String())
	if e != nil {
		t.Fatal(e)
	}
	database.SetMaxOpenConns(8)
	t.Cleanup(func() { database.Close() })
	if e = db.Migrate(t.Context(), database); e != nil {
		t.Fatal(e)
	}
	return database
}

// replica opens an independent pool against this fixture's existing schema.
func replica(t *testing.T, first *sql.DB) *sql.DB {
	var schema string
	if e := first.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema); e != nil {
		t.Fatal(e)
	}
	u, e := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if e != nil {
		t.Fatal(e)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	second, e := sql.Open("pgx", u.String())
	if e != nil {
		t.Fatal(e)
	}
	second.SetMaxOpenConns(8)
	t.Cleanup(func() { second.Close() })
	return second
}
