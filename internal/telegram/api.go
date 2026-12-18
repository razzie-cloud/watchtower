// Package telegram owns Watchtower's private bot credentials and delivery queue.
package telegram

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Service struct {
	db       *sql.DB
	client   *http.Client
	box      cipher.AEAD
	key      []byte
	eligible func(context.Context, uuid.UUID) (bool, error)
}

func New(db *sql.DB, file string, check func(context.Context, uuid.UUID) (bool, error)) (*Service, error) {
	return WithTransport(db, file, check, &http.Transport{MaxResponseHeaderBytes: 16 << 10, DisableKeepAlives: true})
}

// WithTransport lets integration tests replace the Bot API with an in-memory fixture.
func WithTransport(db *sql.DB, file string, check func(context.Context, uuid.UUID) (bool, error), transport http.RoundTripper) (*Service, error) {
	raw, err := os.ReadFile(file)
	key, e := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || e != nil || len(key) != 32 || check == nil {
		return nil, errors.New("Telegram requires eligibility and a 32-byte hex key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 12 * time.Second, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	digestKey, err := hkdf.Key(sha256.New, key, nil, "watchtower/telegram/digest", 32)
	if err != nil {
		return nil, err
	}
	return &Service{db, client, box, digestKey, check}, nil
}

func (s *Service) digest(value string) []byte {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(value))
	return mac.Sum(nil)
}
func (s *Service) seal(value, purpose string) []byte {
	return s.box.Seal(nil, nil, []byte(value), []byte(purpose))
}
func (s *Service) open(data []byte, purpose string) (string, error) {
	plain, err := s.box.Open(nil, nil, data, []byte(purpose))
	return string(plain), err
}

var tokenPattern = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,128}$`)
var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

type outcome struct{ status, delay int }

// Never propagate a transport error. Even its URL contains a credential.
func (s *Service) call(ctx context.Context, token, method string, input, result any) outcome {
	failed := outcome{503, 0}
	if !tokenPattern.MatchString(token) {
		return failed
	}
	body, _ := json.Marshal(input)
	req, err := http.NewRequestWithContext(ctx, "POST", "https://api.telegram.org/bot"+token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return failed
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return failed
	}
	defer resp.Body.Close()
	var envelope struct {
		OK         bool
		Result     json.RawMessage
		Error      int `json:"error_code"`
		Parameters struct {
			Delay int `json:"retry_after"`
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return failed
	}
	valid := json.Unmarshal(data, &envelope) == nil
	if resp.StatusCode != 200 || !envelope.OK {
		status := resp.StatusCode
		if status == 200 {
			status = envelope.Error
			if status < 400 {
				return failed
			}
		}
		return outcome{status, envelope.Parameters.Delay}
	}
	if !valid || result != nil && (string(envelope.Result) == "null" || json.Unmarshal(envelope.Result, result) != nil) {
		return failed
	}
	return outcome{200, 0}
}
