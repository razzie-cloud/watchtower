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
	"strings"
	"time"
)

const maxInput = 1 << 20

var secretName = regexp.MustCompile("(?i)auth|token|key|secret|pass|credential|sig|session|cookie|bearer|jwt|access|code|pwd")
var dnsName = regexp.MustCompile("^[a-zA-Z0-9.-]+$")

func source(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || strings.ContainsAny(raw, "#\\") || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || (u.Port() != "" && u.Port() != "443") || strings.HasSuffix(u.Host, ":") {
		return nil, ErrURL
	}
	h := u.Hostname()
	if ip, e := netip.ParseAddr(h); e == nil {
		if !public(ip) {
			return nil, ErrURL
		}
	} else if !dnsName.MatchString(h) || !strings.Contains(h, ".") || strings.HasSuffix(strings.ToLower(strings.TrimSuffix(h, ".")), ".localhost") {
		return nil, ErrURL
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
	if _, e := source(s.URL); e != nil {
		return nil, e
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, "GET", s.URL, nil)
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
