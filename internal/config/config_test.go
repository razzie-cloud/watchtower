package config

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validEnv() map[string]string {
	return map[string]string{"ORIGIN": "http://watchtower.localhost:8080", "ACCESS_GATEWAY_URL": "http://access-gateway:8080", "POSTGRES_URI": "postgres://watchtower:password@localhost/watchtower"}
}

func TestLoadOriginsAndFlags(t *testing.T) {
	values := validEnv()
	c, err := Load([]string{"--port", "9090", "--log-level", "debug"}, func(k string) string { return values[k] })
	if err != nil || c.Port != "9090" || c.LogLevel != "DEBUG" || c.Address() != ":9090" {
		t.Fatalf("flag precedence: %+v, %v", c, err)
	}
	for _, tc := range []struct{ key, value string }{
		{"ORIGIN", "http://watchtower.localhost/"}, {"ORIGIN", "http://user:pass@watchtower.localhost"},
		{"ORIGIN", "http://watchtower.localhost?"}, {"ORIGIN", "http://watchtower.localhost:70000"},
		{"ORIGIN", "http://watchtower.localhost#"},
		{"ORIGIN", "http://watchtower.localhost:"},
		{"ACCESS_GATEWAY_URL", ""}, {"SERVICE_PORT", "0"}, {"LOG_LEVEL", "trace"},
	} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			env := validEnv()
			env[tc.key] = tc.value
			if _, err := Load(nil, func(k string) string { return env[k] }); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}

func TestDirectURIWinsAndPasswordFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("secret@with:reserved\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := Config{PostgresURI: "postgres://watchtower:old@localhost/watchtower", PostgresURIFrom: "invalid", BrokerTokenFile: "does-not-exist", PasswordFile: path}
	got, err := c.DatabaseURI(t.Context())
	if err != nil || !strings.Contains(got, "secret%40with%3Areserved@") {
		t.Fatalf("direct database config: %q %v", got, err)
	}
}

func TestAuthenticatedDiscovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	token := "v1.watchtower.1." + strings.Repeat("A", 43)
	if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("client") != "watchtower" || r.URL.Query().Get("token") != token {
			t.Error("missing scoped token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte("postgres://watchtower:fixture@localhost/watchtower"))
	}))
	defer server.Close()
	c := Config{PostgresURIFrom: server.URL + "/v1/instances/postgres/watchtower/uri?client=watchtower", BrokerTokenFile: path}
	got, err := c.DatabaseURI(t.Context())
	if err != nil || got != "postgres://watchtower:fixture@localhost/watchtower" {
		t.Fatalf("discovery: %q %v", got, err)
	}
}

func TestCollectionsConfig(t *testing.T) {
	for _, tc := range []struct {
		public, private string
		valid           bool
	}{
		{"", "", true}, {"https://collections.example", "http://collections:8082", true},
		{"https://collections.example", "", false}, {"", "http://collections:8082", false},
		{"https://collections.example/", "http://collections:8082", false}, {"https://collections.example", "http://user:pass@collections:8082", false},
		{"https://collections.example", "http://collections:8082?x=1", false}, {"https://collections.example", "http://*:8082", false},
	} {
		values := validEnv()
		values["COLLECTIONS_ORIGIN"] = tc.public
		values["COLLECTIONS_INGEST_ORIGIN"] = tc.private
		_, e := Load(nil, func(k string) string { return values[k] })
		if (e == nil) != tc.valid {
			t.Fatalf("valid=%t err=%v", tc.valid, e)
		}
	}
}

func TestTelegramWithoutScheduling(t *testing.T) {
	v := validEnv()
	v["TELEGRAM_ENABLED"] = "true"
	v["TELEGRAM_KEY_FILE"] = "/secrets/key"
	load := func() (Config, error) { return Load(nil, func(k string) string { return v[k] }) }
	if _, err := load(); err == nil {
		t.Fatal("missing eligibility accepted")
	}
	v["ELIGIBILITY_ORIGIN"] = "http://gateway:8081"
	v["ELIGIBILITY_TOKEN_FILE"] = v["TELEGRAM_KEY_FILE"]
	if _, err := load(); err == nil {
		t.Fatal("shared key accepted")
	}
	v["ELIGIBILITY_TOKEN_FILE"] = "/secrets/eligibility"
	if c, err := load(); err != nil || c.SchedulingEnabled || !c.TelegramEnabled {
		t.Fatal(err)
	}
}
