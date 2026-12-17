package ingest

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestClientClassifiesBoundedResponses(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{204, "", "accepted"}, {200, `{}`, "pending"}, {204, "x", "pending"}, {401, `{"code":"invalid_credential"}`, "unauthorized"},
		{409, `{"code":"paused"}`, "paused"}, {409, `{"code":"schema_changed"}`, "schema_changed"}, {409, `{"code":"quota_exceeded"}`, "quota_exceeded"}, {409, `{"code":"event_conflict"}`, "event_conflict"},
		{422, `{"code":"invalid_record"}`, "invalid_record"}, {429, `{"code":"rate_limited"}`, "pending"}, {500, `{}`, "pending"}, {302, "", "pending"}, {401, strings.Repeat("x", ControlLimit+1), "pending"},
	} {
		c := WithTransport("http://collections:8082", transport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "http://collections:8082/v1/ingest/append" || r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("Cookie") != "" {
				t.Fatal("request")
			}
			return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		}))
		if got := c.Send(context.Background(), "append", []byte(`{}`), "fixture"); got != tc.want {
			t.Fatal(tc.status, got, tc.want)
		}
	}
	c, e := NewClient("http://collections:8082")
	if e != nil || c.http.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("env proxy")
	}
}

func TestFieldErrorsAreBoundedMachineCodes(t *testing.T) {
	id := "505eaf28-f2ba-4360-b771-97b1674a9af1"
	for _, tc := range []struct{ body, want string }{
		{`{"code":"invalid_record","fields":{"` + id + `":"invalid_value"}}`, "invalid_record"},
		{`{"code":"invalid_record","fields":{"` + id + `":"private value"}}`, "pending"},
		{`{"code":"invalid_record","fields":{"not-a-field":"invalid_value"}}`, "pending"},
	} {
		c := WithTransport("http://collections:8082", transport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 422, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		}))
		got := c.Append(context.Background(), []byte(`{}`), "fixture")
		if got.Code != tc.want {
			t.Fatal(got)
		}
	}
}
