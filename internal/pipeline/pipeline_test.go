package pipeline

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type fixture string

func (f fixture) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" || len(r.Header) != 1 || r.Header.Get("Accept") != "application/json" {
		panic("unexpected request")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(f)))}, nil
}
func TestSource(t *testing.T) {
	for _, bad := range []string{"http://example.org", "https://user@example.org", "https://example.org/#", "https://example.org:8443", "https://example.org/?api_key=abc", "https://127.0.0.1", "https://169.254.169.254", "https://[::ffff:10.1.1.1]", "https://[fc00::1]", "https://[2001:db8::1]", "https://localhost", "https://example.org/?%74oken=abc"} {
		if _, e := source(bad); e == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, e := source("https://example.org:443/releases?page=2"); e != nil {
		t.Fatal(e)
	}
	if checked([]netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("192.168.3.2")}) {
		t.Fatal("mixed answers")
	}
	tr := Transport().(*http.Transport)
	if tr.Proxy != nil || !tr.DisableCompression || !tr.DisableKeepAlives || tr.MaxResponseHeaderBytes == 0 {
		t.Fatal("transport")
	}
	if _, e := tr.DialContext(t.Context(), "tcp", "127.0.0.1:443"); e != blocked {
		t.Fatal(e)
	}
}
func TestJSON(t *testing.T) {
	for _, bad := range []string{`{"a":1,"\u0061":null}`, `[]null`, `9223372036854775808`, "1e-19", "1e999999999", strings.Repeat("[", 40) + strings.Repeat("]", 40), "[" + strings.Repeat("0,", 20000) + "0]"} {
		if _, e := Parse([]byte(bad)); e == nil {
			t.Errorf("accepted %d bytes", len(bad))
		}
	}
}
func TestContract(t *testing.T) {
	d := Definition{}
	for _, k := range []string{"fetch", "parse", "select", "compare", "condition", "notify"} {
		d = append(d, Step{ID: uuid.New(), Kind: k, Version: 1})
	}
	d[0].URL = "https://feed.example"
	d[4].Rule = "changed"
	run := func(json, prev string) Result { return d.Run(context.Background(), fixture(json), prev, true) }
	for _, test := range []struct {
		json, prev string
		notify     bool
	}{
		{`{"a":1,"b":2}`, `{"b":2.0,"a":1}`, false},
		{`[1,2]`, `[2,1]`, true}, {`"1"`, "1", true}, {"null", "", false}, {"null", "null", false}, {"9007199254740993", "9007199254740992", true},
	} {
		if r := run(test.json, test.prev); r.Failure != "" || r.Notify != test.notify {
			t.Fatal(r)
		}
	}
	if run(strings.Repeat("a", maxInput+1), "").Failure != ErrLimit.Error() || run(`"`+strings.Repeat("x", 65536)+`"`, "").Failure != ErrLimit.Error() {
		t.Fatal("size limits")
	}
	key := "k"
	d[2].Path = []Part{{Key: &key}}
	if run("{}", "").Failure != ErrPath.Error() || run(`{"k":null}`, "").Output != "null" {
		t.Fatal("null and missing")
	}
	d[4].Rule = "above"
	d[4].Value = "0.1"
	if !run(`{"k":0.100000000000000001}`, "").Notify {
		t.Fatal("threshold")
	}
	d[2].Version = 2
	if d.Validate() == nil {
		t.Fatal("version")
	}
	d[2].Version = 1
	if append(d[:3:3], d[5]).Validate() == nil {
		t.Fatal("implicit action")
	}
}

// routeFixture substitutes a test-only loopback transport at the final hop.
type routeFixture struct{ server string }

func (f routeFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme = "http"
	r.URL.Host = f.server
	return http.DefaultTransport.RoundTrip(r)
}
func TestHTTPFixture(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Accept") != "application/json" {
			t.Error("unexpected headers or method")
		}
		switch r.URL.Path {
		case "/ok":
			io.WriteString(w, `{"version":"v1"}`)
		case "/redirect":
			http.Redirect(w, r, "/ok", 302)
		case "/encoded":
			w.Header().Set("Content-Encoding", "gzip")
			io.WriteString(w, "compressed")
		case "/large":
			io.WriteString(w, strings.Repeat("x", maxInput+1))
		default:
			w.WriteHeader(429)
		}
	}))
	defer server.Close()
	tr := routeFixture{strings.TrimPrefix(server.URL, "http://")}
	for path, want := range map[string]error{"/ok": nil, "/redirect": ErrFetch, "/encoded": ErrFetch, "/limited": ErrFetch, "/large": ErrLimit} {
		b, e := fetch(t.Context(), tr, Step{URL: "https://feed.example" + path})
		if e != want || e == nil && string(b) != `{"version":"v1"}` {
			t.Errorf("%s unexpected result %v", path, e)
		}
	}
}
