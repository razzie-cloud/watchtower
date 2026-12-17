package pipeline

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/idna"
)

const maxInput = 1 << 20

var secretName = regexp.MustCompile("(?i)auth|token|key|secret|pass|credential|sig|session|cookie|bearer|jwt|access|code|pwd")
var dnsName = regexp.MustCompile("^[a-zA-Z0-9.-]+$")

func source(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || strings.ContainsAny(raw, "#\\") || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || (u.Port() != "" && u.Port() != "443") || strings.HasSuffix(u.Host, ":") {
		return nil, ErrURL
	}
	port := u.Port()
	h, e := canonicalHost(u.Hostname())
	if e != nil {
		return nil, e
	}
	u.Host = h
	if strings.Contains(h, ":") {
		u.Host = "[" + h + "]"
	}
	if port != "" {
		u.Host = net.JoinHostPort(h, port)
	}
	q, e := url.ParseQuery(u.RawQuery)
	if e != nil {
		return nil, ErrURL
	}
	for k, values := range q {
		if k == "" || secretName.MatchString(k) {
			return nil, ErrURL
		}
		for _, v := range values {
			if len(v) > 128 || strings.ContainsAny(v, "@?#&=") || strings.HasPrefix(strings.ToLower(v), "bearer ") {
				return nil, ErrURL
			}
		}
	}
	return u, nil
}

// Host returns the same hostname used for TLS and the guarded dial.
func Host(raw string) (string, error) {
	u, err := source(raw)
	if err != nil {
		return "", err
	}
	return u.Hostname(), nil
}

func canonicalHost(raw string) (string, error) {
	if ip, err := netip.ParseAddr(raw); err == nil {
		if public(ip) {
			return ip.Unmap().String(), nil
		}
		return "", ErrURL
	}
	h, err := idna.Lookup.ToASCII(raw)
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if err != nil || !dnsName.MatchString(h) || strings.HasSuffix(h, ".") || strings.HasSuffix(h, ".localhost") {
		return "", ErrURL
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		if public(ip) {
			return ip.Unmap().String(), nil
		}
		return "", ErrURL
	}
	if !strings.Contains(h, ".") {
		return "", ErrURL
	}
	return h, nil
}

type retryError struct {
	time.Time
}

func (retryError) Error() string { return ErrFetch.Error() }

func sourceRetryAfter(raw string) time.Time {
	if seconds, err := strconv.ParseUint(raw, 10, 63); err == nil {
		// Keep the timestamp representable in JSON and PostgreSQL.
		return time.Now().Add(time.Duration(min(seconds, uint64((1<<63-1)/time.Second))) * time.Second)
	}
	at, _ := http.ParseTime(raw)
	return at
}

// Match Notes' special-use exclusions, also limiting IPv6 to global allocations.
func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"} {
		if netip.MustParsePrefix(s).Contains(ip) {
			return false
		}
	}
	return true
}

var blocked = errors.New("destination unavailable")

func checked(ips []netip.Addr) bool {
	if len(ips) == 0 || len(ips) > 32 {
		return false
	}
	for _, ip := range ips {
		if !public(ip) {
			return false
		}
	}
	return true
}

func Transport() http.RoundTripper {
	return &http.Transport{DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, e := net.SplitHostPort(addr)
			if e != nil || port != "443" {
				return nil, blocked
			}
			if _, err := netip.ParseAddr(host); err != nil {
				host += "."
			}
			ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if e != nil || !checked(ips) {
				return nil, blocked
			}
			var d net.Dialer
			for _, ip := range ips {
				conn, e := d.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
				if e == nil {
					return conn, nil
				}
			}
			return nil, blocked
		}}
}

func fetch(ctx context.Context, transport http.RoundTripper, s Step) ([]byte, error) {
	u, e := source(s.URL)
	if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if e != nil {
		return nil, ErrURL
	}
	req.Header.Set("Accept", "application/json")
	if s.Accept != "" {
		req.Header.Set("Accept", s.Accept)
	}
	// A single RoundTrip cannot follow a redirect or attach a cookie jar.
	res, e := transport.RoundTrip(req)
	if e != nil {
		return nil, ErrFetch
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 || res.Header.Get("Content-Encoding") != "" {
		if at := sourceRetryAfter(res.Header.Get("Retry-After")); !at.IsZero() {
			return nil, retryError{at}
		}
		return nil, ErrFetch
	}
	body, e := io.ReadAll(io.LimitReader(res.Body, maxInput+1))
	if e != nil {
		return nil, ErrFetch
	}
	if len(body) > maxInput {
		return nil, ErrLimit
	}
	return body, nil
}
