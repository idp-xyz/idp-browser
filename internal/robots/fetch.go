package robots

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"

	"idp-browser/internal/addr"
)

const (
	maxRedirects = 5         // RFC 9309 2.3.1.2; more is treated as no robots.txt
	maxBody      = 512 << 10 // as idp-web: what is beyond it is not read
	failTTL      = time.Minute
	maxOrigins   = 256 // of one session; the hosts of a site's names could go on for ever
)

var (
	// ErrDisallowed: the site's robots.txt says no.
	ErrDisallowed = errors.New("robots.txt disallows the address")
	// ErrUnreachable: there may be a robots.txt and it cannot be had, so nothing may be read (RFC 9309 2.3.1.4).
	ErrUnreachable = errors.New("robots.txt cannot be read")
)

// Refused: the egress proxy does not connect to the host at all. That is the answer about the address, not one about its
// robots.txt. Reason is the proxy's code, or empty.
type Refused struct{ Reason string }

func (e *Refused) Error() string { return "the proxy refused the host: " + e.Reason }

// Checker holds the robots.txt of every origin one session has asked for: each is fetched once, a failed fetch counts for a
// minute. It asks through the session's own registration at the egress proxy, by CONNECT for http too: so what the proxy
// refuses is never taken for an answer of the site.
type Checker struct {
	Proxy string // host:port that takes CONNECT without a credential: the session's hop
	Parse func(rawURL string) (addr.Address, error)
	Roots *x509.CertPool // nil: the binary's own (cmd/idp-browser-session)

	mu   sync.Mutex
	seen map[string]*origin
	now  func() time.Time
}

type origin struct {
	mu    sync.Mutex // held while it is fetched: a second navigation waits for the first one's answer
	rules *Rules
	until time.Time // zero: for the whole session
}

// Check says whether a may be opened: nil, ErrDisallowed, ErrUnreachable, *Refused, or the error of ctx.
func (c *Checker) Check(ctx context.Context, a addr.Address) error {
	key := a.Scheme + "://" + a.HostPort()
	c.mu.Lock()
	if c.seen == nil {
		c.seen = map[string]*origin{}
		if c.now == nil {
			c.now = time.Now
		}
	}
	o := c.seen[key]
	if o == nil {
		if len(c.seen) >= maxOrigins {
			c.mu.Unlock()
			return ErrUnreachable
		}
		o = &origin{}
		c.seen[key] = o
	}
	c.mu.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rules == nil || !o.until.IsZero() && !c.now().Before(o.until) {
		rules, err := c.fetch(ctx, a)
		var refused *Refused
		switch {
		case ctx.Err() != nil:
			return ctx.Err() // out of time is not an answer, and is not remembered
		case errors.As(err, &refused):
			return refused
		case err != nil:
			o.rules, o.until = &Rules{denyAll: true}, c.now().Add(failTTL)
		default:
			o.rules, o.until = rules, time.Time{}
		}
	}
	switch {
	case o.rules.denyAll:
		return ErrUnreachable
	case !o.rules.allowed(a.Path):
		return ErrDisallowed
	}
	return nil
}

// fetch reads the robots.txt of a's origin. An error means that it cannot be reached.
func (c *Checker) fetch(ctx context.Context, a addr.Address) (*Rules, error) {
	tr := &http.Transport{DialContext: c.dial, TLSClientConfig: &tls.Config{RootCAs: c.Roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second, MaxResponseHeaderBytes: 64 << 10, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a.Path = "/robots.txt"
	for hop := 0; ; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", ProductToken+" (+https://github.com/idp-xyz/idp-web)")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		loc := resp.Header.Get("Location")
		switch code := resp.StatusCode; {
		case code >= 300 && code < 400 && loc != "":
			if hop >= maxRedirects {
				return &Rules{}, nil // RFC 9309 2.3.1.2: as if there were none
			}
			next, err := req.URL.Parse(loc)
			if err != nil {
				return nil, err
			}
			next.Fragment = ""
			if a, err = c.Parse(next.String()); err != nil {
				return nil, err
			}
		case code >= 200 && code < 300:
			if rerr != nil {
				return nil, rerr
			}
			return parse(body, ProductToken), nil
		case code >= 400 && code < 500:
			return &Rules{}, nil // RFC 9309 2.3.1.3: no robots.txt, no restrictions
		default:
			return nil, fmt.Errorf("status %d", code)
		}
	}
}

var proxyReason = regexp.MustCompile(`: ([a-z_]{2,32})\s*$`)

// dial opens a tunnel to address through the proxy.
func (c *Checker) dial(ctx context.Context, _, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", c.Proxy)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: address}, Host: address, Header: http.Header{}}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 4<<10)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		why, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		conn.Close()
		if resp.StatusCode == http.StatusForbidden {
			e := &Refused{}
			if m := proxyReason.FindSubmatch(why); m != nil {
				e.Reason = string(m[1])
			}
			return nil, e
		}
		return nil, fmt.Errorf("the proxy answered %d", resp.StatusCode)
	}
	if br.Buffered() > 0 { // the server speaks first in neither http nor TLS
		conn.Close()
		return nil, errors.New("the tunnel spoke first")
	}
	return conn, nil
}
