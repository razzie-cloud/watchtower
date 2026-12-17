// Package ingest defines the version 1 private, append-only channel contract.
// Keep the independent Watchtower and Collections copies and fixtures in sync.
package ingest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"io"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const Callback = "/connections/collections/callback"
const Timestamp = "2006-01-02T15:04:05.000000Z"
const ControlLimit = 8 << 10
const AppendLimit = 128 << 10

var ErrInvalid = errors.New("invalid ingestion request")

type Source struct {
	Client  string `json:"client"`
	State   string `json:"state"`
	Monitor string `json:"monitor"`
	Version int64  `json:"version"`
	Name    string `json:"name"`
	Trigger string `json:"trigger"`
}

func (s Source) Valid() bool {
	return s.Client == "watchtower" && Token(s.State) && ID(s.Monitor) && s.Version > 0 && Text(s.Name, 100) && (s.Trigger == "every" || s.Trigger == "changed" || s.Trigger == "matched")
}

type Handoff struct {
	Source
	Challenge string `json:"challenge"`
}
type Exchange struct {
	Source
	Code     string `json:"code"`
	Verifier string `json:"verifier"`
	Owner    string `json:"owner"`
}
type Credential struct {
	GrantID    string `json:"grant_id"`
	Secret     string `json:"secret"`
	Collection string `json:"collection"`
}
type GrantRequest struct {
	GrantID string `json:"grant_id"`
}
type Event struct {
	GrantID    string          `json:"grant_id"`
	EventID    string          `json:"event_id"`
	ObservedAt string          `json:"observed_at"`
	Data       json.RawMessage `json:"data"`
}
type Failure struct {
	Code   string            `json:"code"`
	Fields map[string]string `json:"fields,omitempty"`
}

func ID(s string) bool { v, e := uuid.Parse(s); return e == nil && v != uuid.Nil && v.String() == s }
func Text(s string, n int) bool {
	return utf8.ValidString(s) && strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= n && !strings.ContainsRune(s, 0)
}
func Random() string {
	var b [32]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic(e)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}
func Token(s string) bool {
	b, e := base64.RawURLEncoding.Strict().DecodeString(s)
	return e == nil && len(b) == 32 && base64.RawURLEncoding.EncodeToString(b) == s
}
func Challenge(s string) string {
	b := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(b[:])
}
func Digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func Origin(s string) bool {
	u, e := url.Parse(s)
	if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(s, "#*\\% \r\n\t") || u.Opaque != "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if p := u.Port(); p != "" {
		n, e := strconv.Atoi(p)
		if e != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return true
}
func Time(s string) (time.Time, error) {
	t, e := time.Parse(Timestamp, s)
	if e != nil || t.Year() < 1 || t.Year() > 9999 || t.UTC().Format(Timestamp) != s {
		return time.Time{}, ErrInvalid
	}
	return t, nil
}

// Object uses exact envelope names; encoding/json alone also accepts case aliases.
func Object(raw []byte, dst any) error {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return ErrInvalid
	}
	var fields map[string]json.RawMessage
	if e := Decode(raw, &fields); e != nil {
		return e
	}
	known := map[string]bool{}
	var add func(reflect.Type)
	add = func(t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.Anonymous {
				add(f.Type)
				continue
			}
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name != "" && name != "-" {
				known[name] = true
			}
		}
	}
	t := reflect.TypeOf(dst)
	if t.Kind() != reflect.Pointer {
		return ErrInvalid
	}
	t = t.Elem()
	if t.Kind() == reflect.Struct {
		add(t)
		for key := range fields {
			if !known[key] {
				return ErrInvalid
			}
		}
	}
	return Decode(raw, dst)
}
func CheckJSON(raw []byte) error {
	if !utf8.Valid(raw) || bytes.Contains(raw, []byte{0}) {
		return ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 32 {
			return ErrInvalid
		}
		t, e := d.Token()
		if e != nil {
			return ErrInvalid
		}
		switch v := t.(type) {
		case json.Delim:
			if v != '{' && v != '[' {
				return ErrInvalid
			}
			keys := map[string]bool{}
			for d.More() {
				if v == '{' {
					k, e := d.Token()
					if e != nil {
						return ErrInvalid
					}
					s, ok := k.(string)
					if !ok || keys[s] || strings.ContainsRune(s, 0) {
						return ErrInvalid
					}
					keys[s] = true
				}
				if e := walk(depth + 1); e != nil {
					return e
				}
			}
			end, e := d.Token()
			if e != nil || v == '{' && end != json.Delim('}') || v == '[' && end != json.Delim(']') {
				return ErrInvalid
			}
		case string:
			if strings.ContainsRune(v, 0) {
				return ErrInvalid
			}
		}
		return nil
	}
	if e := walk(0); e != nil {
		return e
	}
	if _, e := d.Token(); e != io.EOF {
		return ErrInvalid
	}
	return nil
}

func Decode(raw []byte, dst any) error {
	if e := CheckJSON(raw); e != nil {
		return e
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	d.DisallowUnknownFields()
	if e := d.Decode(dst); e != nil {
		return ErrInvalid
	}
	return nil
}
