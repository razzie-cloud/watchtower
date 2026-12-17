package pipeline

import (
	"bytes"
	"encoding/json"
	"io"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"
)

// An exact decimal domain keeps JSONB round trips and threshold comparisons
// independent of floating point. Limit exponent before constructing a rational.
func number(n json.Number) (json.Number, error) {
	raw := n.String()
	if len(raw) > 64 {
		return "", ErrJSON
	}
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		e, err := strconv.Atoi(raw[i+1:])
		if err != nil || e < -36 || e > 36 {
			return "", ErrJSON
		}
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok {
		return "", ErrJSON
	}
	if r.IsInt() {
		if !r.Num().IsInt64() {
			return "", ErrJSON
		}
		return json.Number(r.Num().String()), nil
	}
	if p, exact := r.FloatPrec(); !exact || p > 18 || !new(big.Int).Quo(r.Num(), r.Denom()).IsInt64() {
		return "", ErrJSON
	}
	return json.Number(strings.TrimRight(r.FloatString(18), "0")), nil
}

func Parse(b []byte) (any, error) {
	if len(b) > maxInput || !utf8.Valid(b) {
		return nil, ErrJSON
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	remaining := 20000
	var read func(int) (any, error)
	read = func(depth int) (any, error) {
		remaining--
		if remaining < 0 || depth > 32 {
			return nil, ErrLimit
		}
		tok, e := d.Token()
		if e != nil {
			return nil, ErrJSON
		}
		switch v := tok.(type) {
		case json.Number:
			return number(v)
		case string:
			if strings.ContainsRune(v, 0) {
				return nil, ErrJSON
			}
		case json.Delim:
			if v == '{' {
				m := map[string]any{}
				for d.More() {
					key, e := d.Token()
					k, ok := key.(string)
					if e != nil || !ok || strings.ContainsRune(k, 0) {
						return nil, ErrJSON
					}
					if _, exists := m[k]; exists {
						return nil, ErrJSON
					}
					m[k], e = read(depth + 1)
					if e != nil {
						return nil, e
					}
				}
				if end, e := d.Token(); e != nil || end != json.Delim('}') {
					return nil, ErrJSON
				}
				return m, nil
			}
			if v != '[' {
				return nil, ErrJSON
			}
			a := []any{}
			for d.More() {
				item, e := read(depth + 1)
				if e != nil {
					return nil, e
				}
				a = append(a, item)
			}
			if end, e := d.Token(); e != nil || end != json.Delim(']') {
				return nil, ErrJSON
			}
			return a, nil
		}
		return tok, nil
	}
	v, e := read(0)
	if e != nil {
		return nil, e
	}
	if _, e = d.Token(); e != io.EOF {
		return nil, ErrJSON
	}
	return v, nil
}
