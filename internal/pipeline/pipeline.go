// Package pipeline implements the closed, versioned Watchtower pipeline.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

var (
	ErrURL   = errors.New("Use a public HTTPS URL on port 443 without credentials.")
	ErrSteps = errors.New("Check the pipeline order, path and condition.")
	ErrLimit = errors.New("The input, result or JSON structure exceeds the limit.")
	ErrJSON  = errors.New("Invalid JSON, duplicate key or unsupported number.")
	ErrFetch = errors.New("The public source could not be read.")
	ErrPath  = errors.New("The selected path does not exist.")
	ErrType  = errors.New("The threshold requires a number.")
)

type Part struct {
	Key   *string
	Index *int
}
type Step struct {
	ID          uuid.UUID
	Kind        string
	Version     int
	URL, Accept string
	Path        []Part
	Rule, Value string
	Message     string `json:",omitempty"`
}
type Definition []Step
type Detail struct {
	ID               uuid.UUID
	Kind             string
	Micros, Bytes    int64
	Preview, Failure string
}
type Result struct {
	Output                                string
	Type                                  string
	HasPrevious, Changed, Matched, Notify bool
	Steps                                 []Detail
	Failure                               string
	RetryAt                               time.Time `json:"-"`
}
type state struct {
	Result
	raw               []byte
	current, previous any
	transport         http.RoundTripper
}
type component struct {
	order         int
	input, output string
	apply         func(context.Context, *state, Step) error
}
type key struct {
	kind    string
	version int
}

var registry = map[key]component{
	{"fetch", 1}: {1, "", "bytes", func(ctx context.Context, x *state, s Step) error {
		var e error
		x.raw, e = fetch(ctx, x.transport, s)
		return e
	}},
	{"parse", 1}:   {2, "bytes", "json", func(_ context.Context, x *state, _ Step) error { var e error; x.current, e = Parse(x.raw); return e }},
	{"select", 1}:  {3, "json", "value", selectPath},
	{"project", 1}: {4, "value", "value", selectPath},
	{"compare", 1}: {5, "value", "value", func(_ context.Context, x *state, _ Step) error {
		x.Changed = x.HasPrevious && !reflect.DeepEqual(x.current, x.previous)
		return nil
	}},
	{"condition", 1}: {6, "value", "predicate", condition},
	{"notify", 1}:    {7, "predicate", "action", func(_ context.Context, x *state, _ Step) error { x.Notify = x.Matched; return nil }},
}

func (d Definition) Validate() error {
	if len(d) < 3 || len(d) > 12 {
		return ErrSteps
	}
	typ := ""
	order := 0
	seen := map[uuid.UUID]bool{}
	compare := false
	for _, s := range d {
		c, ok := registry[key{s.Kind, s.Version}]
		if !ok || s.ID == uuid.Nil || seen[s.ID] || c.input != typ || c.order <= order {
			return ErrSteps
		}
		if s.Message != "" && (s.Kind != "notify" || utf8.RuneCountInString(s.Message) > 500 || strings.ContainsRune(s.Message, 0)) {
			return ErrSteps
		}
		seen[s.ID] = true
		typ = c.output
		order = c.order
		if s.Kind != "fetch" && (s.URL != "" || s.Accept != "") || s.Kind != "condition" && (s.Rule != "" || s.Value != "") || s.Kind != "select" && s.Kind != "project" && len(s.Path) > 0 {
			return ErrSteps
		}
		switch s.Kind {
		case "fetch":
			if _, e := source(s.URL); e != nil {
				return e
			}
			if s.Accept != "" && s.Accept != "application/json" && s.Accept != "application/vnd.github+json" {
				return ErrSteps
			}
		case "select", "project":
			if len(s.Path) > 32 || s.Kind == "project" && (len(s.Path) != 1 || s.Path[0].Key == nil) {
				return ErrSteps
			}
			for _, p := range s.Path {
				if (p.Key == nil) == (p.Index == nil) || p.Key != nil && (len(*p.Key) > 256 || strings.ContainsRune(*p.Key, 0)) || p.Index != nil && (*p.Index < 0 || *p.Index >= 20000) {
					return ErrSteps
				}
			}
		case "compare":
			compare = true
		case "condition":
			switch s.Rule {
			case "changed":
				if !compare || s.Value != "" {
					return ErrSteps
				}
			case "above", "below", "equals":
				if len(s.Value) > 2048 {
					return ErrSteps
				}
				v, e := Parse([]byte(s.Value))
				_, numeric := v.(json.Number)
				if e != nil || s.Rule != "equals" && !numeric {
					return ErrSteps
				}
			default:
				return ErrSteps
			}
		}
	}
	return nil
}
func selectPath(_ context.Context, x *state, s Step) error {
	for _, part := range s.Path {
		if part.Key != nil {
			m, ok := x.current.(map[string]any)
			if !ok {
				return ErrPath
			}
			x.current, ok = m[*part.Key]
			if !ok {
				return ErrPath
			}
		} else {
			a, ok := x.current.([]any)
			if !ok || *part.Index >= len(a) {
				return ErrPath
			}
			x.current = a[*part.Index]
		}
	}
	switch x.current.(type) {
	case nil:
		x.Type = "null"
	case bool:
		x.Type = "boolean"
	case json.Number:
		x.Type = "number"
	case string:
		x.Type = "string"
	case []any:
		x.Type = "array"
	default:
		x.Type = "object"
	}
	b, e := json.Marshal(x.current)
	if e != nil || len(b) > 64<<10 {
		return ErrLimit
	}
	x.Output = string(b)
	return nil
}
func condition(_ context.Context, x *state, s Step) error {
	if s.Rule == "changed" {
		x.Matched = x.HasPrevious && x.Changed
		return nil
	}
	target, e := Parse([]byte(s.Value))
	if e != nil {
		return ErrSteps
	}
	if s.Rule == "equals" {
		x.Matched = reflect.DeepEqual(x.current, target)
		return nil
	}
	n, ok := x.current.(json.Number)
	if !ok {
		return ErrType
	}
	a, _ := new(big.Rat).SetString(n.String())
	b, _ := new(big.Rat).SetString(target.(json.Number).String())
	x.Matched = s.Rule == "above" && a.Cmp(b) > 0 || s.Rule == "below" && a.Cmp(b) < 0
	return nil
}

func (d Definition) Run(ctx context.Context, t http.RoundTripper, previous string, previews bool) Result {
	if e := d.Validate(); e != nil {
		return Result{Failure: e.Error()}
	}
	x := state{transport: t}
	if previous != "" {
		v, e := Parse([]byte(previous))
		if e != nil {
			return Result{Failure: ErrJSON.Error()}
		}
		x.previous = v
		x.HasPrevious = true
	}
	for _, s := range d {
		start := time.Now()
		e := registry[key{s.Kind, s.Version}].apply(ctx, &x, s)
		info := Detail{ID: s.ID, Kind: s.Kind, Micros: time.Since(start).Microseconds(), Bytes: int64(len(x.raw))}
		if ctx.Err() != nil {
			e = ErrFetch
		}
		if e != nil {
			var retry retryError
			if errors.As(e, &retry) {
				x.RetryAt = retry.Time
			}
			info.Failure = e.Error()
			x.Failure = info.Failure
			x.Output = ""
			x.Notify = false
		}
		if x.Output != "" {
			info.Bytes = int64(len(x.Output))
		}
		if previews && (s.Kind == "select" || s.Kind == "project") {
			info.Preview = x.Output
			if len(info.Preview) > 2048 {
				info.Preview = strings.ToValidUTF8(info.Preview[:2048], "")
			}
		}
		x.Steps = append(x.Steps, info)
		if e != nil {
			break
		}
	}
	return x.Result
}
