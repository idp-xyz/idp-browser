package robots

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"idp-browser/internal/addr"
)

// site is an origin and a CONNECT proxy in front of it that knows one name for it, ok.test, and refuses private.test.
type site struct {
	c     *Checker
	calls atomic.Int64
	agent atomic.Value
	now   time.Time
}

func newSite(t *testing.T, h http.HandlerFunc) *site {
	s := &site{now: time.Now()}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			s.calls.Add(1)
			s.agent.Store(r.Header.Get("User-Agent"))
		}
		h(w, r)
	}))
	t.Cleanup(origin.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("not a CONNECT: %s %s", r.Method, r.URL)
			return
		}
		if strings.HasPrefix(r.Host, "private.test") {
			http.Error(w, "the browser may not reach private.test: not_public", http.StatusForbidden)
			return
		}
		up, err := net.Dial("tcp", strings.TrimPrefix(origin.URL, "http://"))
		if err != nil {
			http.Error(w, "no", http.StatusBadGateway)
			return
		}
		c, _, _ := w.(http.Hijacker).Hijack()
		io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() { io.Copy(up, c); up.Close() }()
		io.Copy(c, up)
		c.Close()
	}))
	t.Cleanup(proxy.Close)
	s.c = &Checker{Proxy: strings.TrimPrefix(proxy.URL, "http://"), Parse: addr.Target, now: func() time.Time { return s.now }}
	return s
}

func (s *site) check(t *testing.T, u string) error {
	t.Helper()
	a, err := addr.Target(u)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.c.Check(ctx, a)
}

func serve(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); io.WriteString(w, body) }
}

func TestARobotsTxtIsFetchedOnceAndJudgesEveryPath(t *testing.T) {
	s := newSite(t, serve(200, "User-agent: *\nDisallow: /private\n"))
	for i := 0; i < 3; i++ {
		if err := s.check(t, "http://ok.test/public"); err != nil {
			t.Fatal(err)
		}
		if err := s.check(t, "http://ok.test/private/x?y=1"); !errors.Is(err, ErrDisallowed) {
			t.Fatalf("%v", err)
		}
	}
	s.now = s.now.Add(59 * time.Minute)
	_ = s.check(t, "http://ok.test/public")
	if n := s.calls.Load(); n != 1 {
		t.Errorf("fetched %d times", n)
	}
	if ua, _ := s.agent.Load().(string); !strings.HasPrefix(ua, ProductToken+" ") {
		t.Errorf("asked as %q", ua)
	}
}

func TestAMissingRobotsTxtAllowsAndAnUnreachableOneDoesNot(t *testing.T) {
	loop := func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, r.URL.Path+"x", http.StatusFound) }
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		want error
	}{
		"404":               {serve(404, "User-agent: *\nDisallow: /"), nil},
		"403":               {serve(403, ""), nil},
		"500":               {serve(500, "User-agent: *\nDisallow:"), ErrUnreachable},
		"503":               {serve(503, ""), ErrUnreachable},
		"empty":             {serve(200, ""), nil},
		"cut":               {func(w http.ResponseWriter, _ *http.Request) { c, _, _ := w.(http.Hijacker).Hijack(); c.Close() }, ErrUnreachable},
		"a redirect loop":   {loop, nil},
		"a redirect inward": {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://10.0.0.1/robots.txt", 302) }, ErrUnreachable},
		"a redirect to another one": {func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/robots.txt" {
				http.Redirect(w, r, "/rules.txt", http.StatusMovedPermanently)
				return
			}
			io.WriteString(w, "User-agent: idp-web\nDisallow: /")
		}, ErrDisallowed},
	} {
		if err := newSite(t, c.h).check(t, "http://ok.test/page"); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func TestAFailureCountsForAMinuteAndRunningOutOfTimeIsNotOne(t *testing.T) {
	var slow atomic.Bool
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() {
			time.Sleep(300 * time.Millisecond)
		}
		w.WriteHeader(503)
	})
	slow.Store(true)
	a, _ := addr.Target("http://ok.test/")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.c.Check(ctx, a); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	slow.Store(false)
	for i := 0; i < 3; i++ {
		if err := s.check(t, "http://ok.test/"); !errors.Is(err, ErrUnreachable) {
			t.Fatal(err)
		}
	}
	if n := s.calls.Load(); n != 2 {
		t.Errorf("fetched %d times", n)
	}
	s.now = s.now.Add(61 * time.Second)
	_ = s.check(t, "http://ok.test/")
	if n := s.calls.Load(); n != 3 {
		t.Errorf("not asked again after a minute: %d", n)
	}
}

func TestAHostTheProxyRefusesIsRefusedAndNotAnAnswerOfTheSite(t *testing.T) {
	s := newSite(t, serve(200, ""))
	var r *Refused
	if err := s.check(t, "http://private.test/"); !errors.As(err, &r) || r.Reason != "not_public" {
		t.Errorf("%v", err)
	}
}

func TestTheOriginsOfOneSessionAreBounded(t *testing.T) {
	s := newSite(t, serve(404, ""))
	s.c.seen = map[string]*origin{}
	for i := 0; i < maxOrigins; i++ {
		s.c.seen[strings.Repeat("x", i+1)] = &origin{}
	}
	if err := s.check(t, "http://ok.test/"); !errors.Is(err, ErrUnreachable) {
		t.Errorf("%v", err)
	}
}
