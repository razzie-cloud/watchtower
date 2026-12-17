// Package eligibility checks the current Watchtower policy over private HTTP.
package eligibility

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/gatewayidentity"
)

const endpoint = "/internal/watchtower/eligible"

var unavailable = errors.New("Gateway eligibility unavailable")

type Client struct {
	url, token string
	http       *http.Client
}

func New(origin, tokenFile string) (*Client, error) {
	if !strings.HasPrefix(origin, "http://") || gatewayidentity.ValidateURL(origin) != nil {
		return nil, errors.New("invalid Gateway eligibility origin")
	}
	const maxBytes = 256
	f, err := os.Open(tokenFile)
	if err != nil {
		return nil, errors.New("cannot read Gateway eligibility token file")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	token := strings.TrimSpace(string(raw))
	decoded, decodeErr := hex.DecodeString(token)
	if err != nil || len(raw) > maxBytes || decodeErr != nil || len(decoded) != 32 {
		return nil, errors.New("invalid Gateway eligibility token file")
	}
	transport := &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 8 << 10}
	return &Client{url: origin + endpoint, token: token, http: &http.Client{
		Timeout: 2 * time.Second, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Client) Check(ctx context.Context, owner uuid.UUID) (bool, error) {
	raw, _ := json.Marshal(struct {
		Owner uuid.UUID `json:"owner"`
	}{owner})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(raw))
	if err != nil {
		return false, unavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, unavailable
	}
	defer resp.Body.Close()
	if (resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusForbidden) ||
		resp.ContentLength > 0 || resp.Header.Get("Location") != "" {
		return false, unavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1))
	if err != nil || len(body) != 0 {
		return false, unavailable
	}
	return resp.StatusCode == http.StatusNoContent, nil
}
