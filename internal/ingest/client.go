package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

// Client is separate from the public-source pipeline and never uses env proxies.
type Client struct {
	origin string
	http   *http.Client
}

func NewClient(origin string) (*Client, error) {
	if !Origin(origin) {
		return nil, ErrInvalid
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DisableCompression = true
	tr.MaxConnsPerHost = 8
	tr.MaxResponseHeaderBytes = 8 << 10
	tr.ResponseHeaderTimeout = 3 * time.Second
	return &Client{origin: origin, http: &http.Client{Transport: tr, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// WithTransport is for deterministic loopback fixtures, never source configuration.
func WithTransport(origin string, tr http.RoundTripper) *Client {
	return &Client{origin: origin, http: &http.Client{Transport: tr, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (c *Client) post(ctx context.Context, action string, raw []byte, secret string) (int, []byte, error) {
	if c == nil {
		return 0, nil, ErrInvalid
	}
	req, e := http.NewRequestWithContext(ctx, "POST", c.origin+"/v1/ingest/"+action, bytes.NewReader(raw))
	if e != nil {
		return 0, nil, ErrInvalid
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	res, e := c.http.Do(req)
	if e != nil {
		return 0, nil, errors.New("channel unavailable")
	}
	defer res.Body.Close()
	body, e := io.ReadAll(io.LimitReader(res.Body, ControlLimit+1))
	if e != nil || len(body) > ControlLimit || res.Header.Get("Content-Encoding") != "" {
		return 0, nil, errors.New("invalid channel response")
	}
	if res.StatusCode != 204 {
		kind, params, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if err != nil || kind != "application/json" {
			return 0, nil, ErrInvalid
		}
		for k, v := range params {
			if k != "charset" || !strings.EqualFold(v, "utf-8") {
				return 0, nil, ErrInvalid
			}
		}
	}
	return res.StatusCode, body, nil
}
func (c *Client) Exchange(ctx context.Context, in Exchange) (Credential, error) {
	var out Credential
	raw, _ := json.Marshal(in)
	status, body, e := c.post(ctx, "exchange", raw, "")
	if e != nil || status != 201 || Object(body, &out) != nil || !ID(out.GrantID) || !Token(out.Secret) || !Text(out.Collection, 100) {
		return Credential{}, errors.New("connection exchange failed")
	}
	return out, nil
}

// Send returns classified outcomes only. Ambiguous responses always retain the
// original bytes for an explicit retry. A 401 never proves remote revocation.
type Outcome struct {
	Code   string
	Fields map[string]string
}

func (c *Client) Send(ctx context.Context, action string, raw []byte, secret string) string {
	return c.send(ctx, action, raw, secret).Code
}
func (c *Client) Append(ctx context.Context, raw []byte, secret string) Outcome {
	return c.send(ctx, "append", raw, secret)
}
func (c *Client) send(ctx context.Context, action string, raw []byte, secret string) Outcome {
	status, body, e := c.post(ctx, action, raw, secret)
	if e != nil {
		return Outcome{Code: "pending"}
	}
	if status == 204 && len(body) == 0 {
		return Outcome{Code: "accepted"}
	}
	var failure Failure
	if Object(body, &failure) != nil {
		return Outcome{Code: "pending"}
	}
	switch status {
	case 401:
		if failure.Code == "invalid_credential" {
			return Outcome{Code: "unauthorized"}
		}
	case 409:
		switch failure.Code {
		case "paused", "schema_changed", "quota_exceeded", "event_conflict":
			return Outcome{Code: failure.Code}
		}
	case 422:
		if failure.Code == "invalid_record" {
			fields := map[string]string{}
			if len(failure.Fields) > 20 {
				return Outcome{Code: "pending"}
			}
			for id, code := range failure.Fields {
				if !ID(id) || code != "invalid_value" {
					return Outcome{Code: "pending"}
				}
				fields[id] = code
			}
			return Outcome{Code: "invalid_record", Fields: fields}
		}
	case 400, 413, 415:
		if strings.Contains("|malformed|too_large|unsupported|", "|"+failure.Code+"|") {
			return Outcome{Code: "invalid_record"}
		}
	}
	return Outcome{Code: "pending"}
}
func (c *Client) Control(ctx context.Context, action, id, secret string) string {
	raw, _ := json.Marshal(GrantRequest{GrantID: id})
	return c.Send(ctx, action, raw, secret)
}
