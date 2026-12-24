package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testRenderKey  = "rrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrr"
	testSessionKey = "ssssssssssssssssssssssssssssssss"
	testTag        = "5e55104a5e55104a"
	testTenantTag  = "7e4a47007e4a4700"
)

// senv is env with sessions: the proxy, the admin port with both keys, and an origin that also drips.
type senv struct {
	*env
	g     *Sessions
	admin *httptest.Server
	drips atomic.Int64 // drip responses the origin is writing now
}

func newSessionEnv(t *testing.T, mut func(*Proxy)) *senv {
	t.Helper()
	s := &senv{}
	s.env = newEnv(t, func(p *Proxy) {
		p.Sessions = &Sessions{Audit: p.Audit}
		if mut != nil {
			mut(p)
		}
	}, 0, Limits{})
	s.g = s.p.Sessions
	plain := s.origin.Config.Handler
	s.origin.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drip":
		case "/forty":
			w.Write(make([]byte, 40_000))
			return
		case "/flood":
			for {
				if _, err := w.Write(make([]byte, 64<<10)); err != nil {
					return
				}
			}
		default:
			plain.ServeHTTP(w, r)
			return
		}
		s.hits.Add(1)
		s.drips.Add(1)
		defer s.drips.Add(-1)
		for i := 0; i < 2000; i++ { // 20 s if nobody ends it, no Content-Length
			if _, err := io.WriteString(w, "drip drip\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	})
	s.admin = httptest.NewServer(&Admin{Registry: s.p.Registry, Key: []byte(testRenderKey), Sessions: s.g, SessionKey: []byte(testSessionKey)})
	t.Cleanup(s.admin.Close)
	return s
}

func sid(n int) string { return fmt.Sprintf("%032x", n) }

func sessionToken(id string) string { return "tok-" + id + "-tok" }

func sessionBody(id string, lifeMs int, more string) string {
	return fmt.Sprintf(`{"token":%q,"lifetimeMs":%d,"session":%q,"tenant":%q%s}`, sessionToken(id), lifeMs, testTag, testTenantTag, more)
}

func (s *senv) do(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	return adminDo(t, s.admin, method, path, testSessionKey, body)
}

// register makes a session of an hour; more is appended to the JSON (",\"maxPageRequests\":3").
func (s *senv) register(t *testing.T, id, more string) {
	t.Helper()
	if c, b := s.do(t, "PUT", "/v1/sessions/"+id, sessionBody(id, 60*60*1000, more)); c != 204 {
		t.Fatalf("register %s: %d %s", id, c, b)
	}
}

func (s *senv) open(t *testing.T, id string, ms int, newPage bool) {
	t.Helper()
	if c, b := s.do(t, "PUT", "/v1/sessions/"+id+"/window", fmt.Sprintf(`{"durationMs":%d,"newPage":%v}`, ms, newPage)); c != 204 {
		t.Fatalf("open the window of %s: %d %s", id, c, b)
	}
}

func (s *senv) shut(t *testing.T, id string) {
	t.Helper()
	if c, b := s.do(t, "DELETE", "/v1/sessions/"+id+"/window", ""); c != 204 {
		t.Fatalf("close the window of %s: %d %s", id, c, b)
	}
}

func (s *senv) finish(t *testing.T, id string) SessionUsage {
	t.Helper()
	c, b := s.do(t, "DELETE", "/v1/sessions/"+id, "")
	if c != 200 {
		t.Fatalf("end %s: %d %s", id, c, b)
	}
	var u SessionUsage
	if err := json.Unmarshal([]byte(b), &u); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return u
}

// connect is env.connect with an end: a tunnel that nothing cuts fails its test instead of holding it.
func (s *senv) connect(t *testing.T, authority, auth string) (*http.Response, net.Conn, *bufio.Reader) {
	t.Helper()
	r, c, br := s.env.connect(t, authority, auth)
	c.SetReadDeadline(time.Now().Add(8 * time.Second))
	return r, c, br
}

func sauth(id string) string { return basic(id, sessionToken(id)) }

// status asks for a tunnel to a public host as the session and gives the answer's status; a tunnel is left open.
func (s *senv) status(t *testing.T, id string) int {
	t.Helper()
	r, _, _ := s.connect(t, "public.test:443", sauth(id))
	return r.StatusCode
}

func (s *senv) lines(reason string) []Entry {
	var out []Entry
	for _, e := range s.audit.entries() {
		if e.Reason == reason {
			out = append(out, e)
		}
	}
	return out
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("not in 5 s: %s", what)
}

// idle: no request is in the proxy any more, so the goroutines of every tunnel have ended too (the handler waits for them).
func (s *senv) idle(t *testing.T) {
	t.Helper()
	eventually(t, "every connection of the proxy ended", func() bool { return s.p.active.Load() == 0 })
}

// drip opens a tunnel on which bytes keep coming, and has seen some.
func (s *senv) drip(t *testing.T, id string) *bufio.Reader {
	t.Helper()
	r, c, br := s.connect(t, "public.test:80", sauth(id))
	if r.StatusCode != 200 {
		t.Fatalf("no tunnel: %d", r.StatusCode)
	}
	fmt.Fprint(c, "GET /drip HTTP/1.1\r\nHost: x\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	for i := 0; i < 8; i++ {
		if _, err := br.ReadString('\n'); err != nil {
			t.Fatalf("the tunnel carries nothing: %v", err)
		}
	}
	return br
}

// ended reads what is left of a tunnel and fails when it goes on for a second.
func ended(t *testing.T, what string, br *bufio.Reader) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, br); done <- err }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Errorf("%s: bytes still flow a second later", what)
	}
}

// ---- the two keys

func TestEachAdminKeyOpensItsOwnDoorOnly(t *testing.T) {
	s := newSessionEnv(t, nil)
	id := sid(1)
	s.register(t, id, "")
	s.open(t, id, 20_000, true)
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/v1/sessions/" + sid(2), sessionBody(sid(2), 1000, "")},
		{"PUT", "/v1/sessions/" + id + "/window", `{"durationMs":1000,"newPage":true}`},
		{"DELETE", "/v1/sessions/" + id + "/window", ""},
		{"DELETE", "/v1/sessions/" + id, ""},
	} {
		for name, key := range map[string]string{"the render key": testRenderKey, "no key": "", "an unknown key": strings.Repeat("z", 32)} {
			if code, b := adminDo(t, s.admin, c.method, c.path, key, c.body); code != 401 || b != "unauthorized" {
				t.Errorf("%s %s with %s: %d %s", c.method, c.path, name, code, b)
			}
		}
	}
	if s.g.Live() != 1 || s.status(t, id) != 200 {
		t.Errorf("the render key changed a session: %d live, status %d", s.g.Live(), s.status(t, id))
	}

	// the session key makes and ends no render
	render := `{"token":"` + strings.Repeat("a", 32) + `","lifetimeMs":20000}`
	if c, _ := s.do(t, "PUT", "/v1/renders/x1", render); c != 401 {
		t.Errorf("the session key registered a render: %d", c)
	}
	if c, _ := s.do(t, "DELETE", "/v1/renders/r1", ""); c != 401 {
		t.Errorf("the session key ended a render: %d", c)
	}
	if got := s.p.Registry.IDs(); !reflect.DeepEqual(got, []string{"r1"}) {
		t.Errorf("renders %v", got)
	}

	// a render registered under the session's own id is another registration: it neither replaces nor blocks the session
	if c, b := adminDo(t, s.admin, "PUT", "/v1/renders/"+id, testRenderKey, render); c != 204 {
		t.Fatalf("%d %s", c, b)
	}
	if got := s.status(t, id); got != 200 {
		t.Errorf("a render of the same id shut the session out: %d", got)
	}
	if c, _ := adminDo(t, s.admin, "DELETE", "/v1/renders/"+id, testRenderKey, ""); c != 200 {
		t.Errorf("%d", c)
	}
	if got := s.status(t, id); got != 200 {
		t.Errorf("ending a render of the same id ended the session: %d", got)
	}
}

func TestWithoutASessionKeyThereAreNoSessions(t *testing.T) {
	for name, key := range map[string][]byte{"none": nil, "a short one": []byte("short")} {
		g := &Sessions{}
		admin := httptest.NewServer(&Admin{Registry: &Registry{}, Key: []byte(testRenderKey), Sessions: g, SessionKey: key})
		for _, c := range []struct{ method, path, body string }{
			{"PUT", "/v1/sessions/" + sid(1), sessionBody(sid(1), 1000, "")},
			{"PUT", "/v1/sessions/" + sid(1) + "/window", `{"durationMs":1000}`},
			{"DELETE", "/v1/sessions/" + sid(1) + "/window", ""},
			{"DELETE", "/v1/sessions/" + sid(1), ""},
		} {
			for _, k := range []string{"", testRenderKey, testSessionKey, string(key)} {
				if code, _ := adminDo(t, admin, c.method, c.path, k, c.body); code != 401 {
					t.Errorf("session key: %s; %s %s with key %q: %d", name, c.method, c.path, k, code)
				}
			}
		}
		if g.Live() != 0 {
			t.Error("a session exists")
		}
		// and the renders are served as ever
		if code, _ := adminDo(t, admin, "PUT", "/v1/renders/x1", testRenderKey, `{"token":"`+strings.Repeat("a", 32)+`","lifetimeMs":20000}`); code != 204 {
			t.Errorf("a render: %d", code)
		}
		admin.Close()
	}
}

func TestTheAdminKeysMustDiffer(t *testing.T) {
	a, b := []byte(testRenderKey), []byte(testSessionKey)
	for _, c := range []struct {
		name            string
		render, session []byte
		ok              bool
	}{
		{"both", a, b, true}, {"no session key", a, nil, true}, {"equal", a, []byte(testRenderKey), false},
		{"no render key", nil, b, false}, {"a short render key", a[:31], b, false}, {"a short session key", a, b[:31], false},
	} {
		if err := CheckAdminKeys(c.render, c.session); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// ---- strictness

func TestTheSessionAdminRefusesWhatItDoesNotKnowWithAFixedCode(t *testing.T) {
	s := newSessionEnv(t, nil)
	id := sid(1)
	s.register(t, id, "")
	n := sid(9)
	many := `,"denyHosts":["a.test"` + strings.Repeat(`,"a.test"`, MaxDenyHosts) + `]`
	reg := func(old, new string) string { return strings.Replace(sessionBody(n, 60000, ""), old, new, 1) }
	for _, c := range []struct {
		method, path, body string
		code               int
		reason             string
	}{
		{"PUT", "/v1/sessions/" + n, "", 400, "bad_request"},
		{"PUT", "/v1/sessions/" + n, "[]", 400, "bad_request"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"extra":1`), 400, "bad_request"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, "") + "{}", 400, "bad_request"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"denyHosts":["`+strings.Repeat("a", 300<<10)+`"]`), 400, "bad_request"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"maxPageRequests":"3"`), 400, "bad_request"},
		{"PUT", "/v1/sessions/short", sessionBody(n, 60000, ""), 400, "bad_id"},
		{"PUT", "/v1/sessions/" + strings.Repeat("z", 32), sessionBody(n, 60000, ""), 400, "bad_id"},
		{"PUT", "/v1/sessions/" + strings.Repeat("a", 65), sessionBody(n, 60000, ""), 400, "bad_id"},
		{"PUT", "/v1/sessions/" + n, reg(sessionToken(n), "too-short"), 400, "bad_token"},
		{"PUT", "/v1/sessions/" + n, reg(sessionToken(n), strings.Repeat("a", 257)), 400, "bad_token"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 0, ""), 400, "bad_lifetime"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, -1, ""), 400, "bad_lifetime"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60*60*1000+1, ""), 400, "bad_lifetime"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 18446744073710, ""), 400, "bad_lifetime"}, // wraps to about 448 microseconds when multiplied into nanoseconds
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"maxPageRequests":-1`), 400, "bad_limit"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"maxPageBytes":-1`), 400, "bad_limit"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"maxResponseBytes":-1`), 400, "bad_limit"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"maxRequests":-1`), 400, "bad_limit"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"maxBytes":-1`), 400, "bad_limit"},
		{"PUT", "/v1/sessions/" + n, reg(testTag, ""), 400, "bad_tag"},
		{"PUT", "/v1/sessions/" + n, reg(testTag, "member@example.com"), 400, "bad_tag"},
		{"PUT", "/v1/sessions/" + n, reg(testTag, "5E55104A5E55104A"), 400, "bad_tag"},
		{"PUT", "/v1/sessions/" + n, reg(testTag, "abc123"), 400, "bad_tag"},
		{"PUT", "/v1/sessions/" + n, reg(testTag, strings.Repeat("a", 65)), 400, "bad_tag"},
		{"PUT", "/v1/sessions/" + n, reg(testTag, "5e55104a5e55104a /p?q"), 400, "bad_tag"},
		{"PUT", "/v1/sessions/" + n, reg(testTenantTag, "Acme Ltd"), 400, "bad_tag"},
		{"PUT", "/v1/sessions/" + n, reg(testTenantTag, ""), 400, "bad_tag"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, many), 400, "too_many_deny_hosts"},
		{"PUT", "/v1/sessions/" + n, sessionBody(n, 60000, `,"denyHosts":["ok.test","https://evil.test/"]`), 400, "bad_deny_host"},
		{"PUT", "/v1/sessions/" + id, sessionBody(id, 60000, ""), 409, "id_in_use"},
		{"PUT", "/v1/sessions/" + id + "/window", `{"durationMs":0}`, 400, "bad_duration"},
		{"PUT", "/v1/sessions/" + id + "/window", `{"durationMs":-5,"newPage":true}`, 400, "bad_duration"},
		{"PUT", "/v1/sessions/" + id + "/window", `{"durationMs":30001,"newPage":true}`, 400, "bad_duration"},
		{"PUT", "/v1/sessions/" + id + "/window", `{"durationMs":18446744073710,"newPage":true}`, 400, "bad_duration"},
		{"PUT", "/v1/sessions/" + id + "/window", `{"durationMs":1000,"new_page":true}`, 400, "bad_request"},
		{"PUT", "/v1/sessions/" + id + "/window", `{"durationMs":1000} x`, 400, "bad_request"},
		{"PUT", "/v1/sessions/" + n + "/window", `{"durationMs":1000}`, 404, "no_such_session"},
		{"DELETE", "/v1/sessions/" + n + "/window", "", 404, "no_such_session"},
		{"DELETE", "/v1/sessions/" + n, "", 404, "no_such_session"},
		{"POST", "/v1/sessions/" + id, "", 405, "method_not_allowed"},
		{"GET", "/v1/sessions/" + id + "/window", "", 405, "method_not_allowed"},
		{"PUT", "/v1/sessions/" + id + "/life", `{"lifetimeMs":1000}`, 404, "not_found"},
		{"PUT", "/v1/sessions/", sessionBody(n, 60000, ""), 404, "not_found"},
	} {
		if code, b := s.do(t, c.method, c.path, c.body); code != c.code || b != c.reason {
			t.Errorf("%s %s %.90s: %d %.60q, want %d %s", c.method, c.path, c.body, code, b, c.code, c.reason)
		}
	}
	if s.g.Live() != 1 {
		t.Errorf("%d sessions, want the first one only", s.g.Live())
	}
	s.assertUntouched(t)
}

func TestThereIsAMostOfLiveSessions(t *testing.T) {
	s := newSessionEnv(t, func(p *Proxy) { p.Sessions.Max = 2 })
	s.register(t, sid(1), "")
	s.register(t, sid(2), "")
	if c, b := s.do(t, "PUT", "/v1/sessions/"+sid(3), sessionBody(sid(3), 1000, "")); c != 409 || b != "too_many_sessions" {
		t.Errorf("the third of two: %d %s", c, b)
	}
	s.finish(t, sid(1))
	s.register(t, sid(3), "")
}

// ---- life

func TestASessionOutlivesALongPauseAndNotItsHour(t *testing.T) {
	s := newSessionEnv(t, nil)
	var skew atomic.Int64
	s.g.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	pause := func(d time.Duration) { skew.Add(int64(d)) }
	id := sid(1)
	s.register(t, id, "")
	s.open(t, id, 20_000, true)
	if c := s.status(t, id); c != 200 {
		t.Fatalf("in the first window: %d", c)
	}
	s.shut(t, id)

	// far longer than the sweeper's minute after a render, twice, with every call that sweeps
	for i := 0; i < 2; i++ {
		pause(25 * time.Minute)
		s.register(t, sid(100+i), "")
		if n := s.g.Live(); n != 2+i {
			t.Fatalf("pause %d: %d live sessions", i, n)
		}
		s.open(t, id, 20_000, false)
		if c := s.status(t, id); c != 200 {
			t.Fatalf("after %d pauses of 25 minutes: %d", i+1, c)
		}
		s.shut(t, id)
	}

	// it cannot be made longer: a second registration of the id is refused, and the hour is over when it was
	if c, b := s.do(t, "PUT", "/v1/sessions/"+id, sessionBody(id, 60*60*1000, "")); c != 409 || b != "id_in_use" {
		t.Errorf("registered again: %d %s", c, b)
	}
	pause(10*time.Minute - 5*time.Second)
	s.open(t, id, 30_000, false) // five seconds before the end: the window ends with the life
	if c := s.status(t, id); c != 200 {
		t.Errorf("in the last seconds: %d", c)
	}
	pause(6 * time.Second)
	if c := s.status(t, id); c != 407 {
		t.Errorf("past the hour: %d", c)
	}
	if e := s.audit.last(t); e.Reason != "expired" {
		t.Errorf("past the hour: %v", e)
	}
	if c, b := s.do(t, "PUT", "/v1/sessions/"+id+"/window", `{"durationMs":1000,"newPage":true}`); c != 410 || b != "expired" {
		t.Errorf("a window past the hour: %d %s", c, b)
	}
	if n := s.g.Live(); n != 2 {
		t.Errorf("%d live sessions, want the two later ones", n)
	}
	// what it used is still there for whoever ends it, once
	if u := s.finish(t, id); u.Requests != 4 || u.Ended != "expired" {
		t.Errorf("usage %+v", u)
	}
	if c, b := s.do(t, "DELETE", "/v1/sessions/"+id, ""); c != 404 || b != "no_such_session" {
		t.Errorf("ended twice: %d %s", c, b)
	}
	// a session nobody ends is forgotten in the end
	pause(2 * time.Hour)
	if n := s.g.Live(); n != 0 {
		t.Errorf("%d live", n)
	}
	if n := len(s.g.byID); n != 0 {
		t.Errorf("%d sessions are kept in memory for ever", n)
	}
}

// With the real clock: the end of the life cuts the tunnels and writes the summary, though nobody calls.
func TestTheEndOfTheLifeNeedsNobodyToCall(t *testing.T) {
	s := newSessionEnv(t, nil)
	id := sid(1)
	if c, b := s.do(t, "PUT", "/v1/sessions/"+id, sessionBody(id, 1500, "")); c != 204 {
		t.Fatalf("%d %s", c, b)
	}
	for i := 0; i < 3; i++ {
		s.status(t, id) // no window yet
	}
	s.open(t, id, 30_000, true)
	s.shut(t, id)
	for i := 0; i < 5; i++ {
		s.status(t, id)
	}
	eventually(t, "the summary at the end of the life", func() bool { return len(s.lines("window_closed")) == 2 })
	if got := s.lines("window_closed"); got[0].Count != 3 || got[1].Count != 5 {
		t.Errorf("summaries %v", got)
	}
	id = sid(2)
	if c, b := s.do(t, "PUT", "/v1/sessions/"+id, sessionBody(id, 800, "")); c != 204 {
		t.Fatalf("%d %s", c, b)
	}
	s.open(t, id, 30_000, true)
	br := s.drip(t, id)
	time.Sleep(800 * time.Millisecond)
	ended(t, "past the life", br)
	s.idle(t)
}

// ---- the window

func TestASessionReachesNothingOutsideItsWindow(t *testing.T) {
	var lookups atomic.Int64
	s := newSessionEnv(t, func(p *Proxy) { p.Resolver = countingResolver{p.Resolver.(resolver), &lookups} })
	id := sid(1)
	s.register(t, id, "")
	refused := func(when string) {
		t.Helper()
		if c := s.status(t, id); c != 503 {
			t.Errorf("%s: a tunnel: %d", when, c)
		}
		resp, body, err := s.get(t, "http://public.test/", sauth(id))
		if err != nil || resp.StatusCode != 503 || !strings.Contains(string(body), "window_closed") {
			t.Errorf("%s: a plain request: %v %q %v", when, resp, body, err)
		}
	}
	refused("before the first window")
	if s.assertUntouched(t); lookups.Load() != 0 {
		t.Errorf("%d names were looked up while the window was closed", lookups.Load())
	}

	s.open(t, id, 20_000, true)
	if c := s.status(t, id); c != 200 {
		t.Errorf("open: %d", c)
	}
	if _, body, err := s.get(t, "http://public.test/", sauth(id)); err != nil || string(body) != "from the origin" {
		t.Errorf("open, plain: %q %v", body, err)
	}
	s.shut(t, id)
	refused("closed")
	s.shut(t, id) // closing a closed window is what was wanted

	// a window that nobody closes closes itself, at its end and not before; also when nothing happens then: a tunnel without a
	// byte, and no call to the proxy
	s.open(t, id, 300, false)
	r, _, idle := s.connect(t, "public.test:443", sauth(id))
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	time.Sleep(300 * time.Millisecond)
	ended(t, "an idle tunnel past the window's end", idle)
	s.open(t, id, 700, false)
	br := s.drip(t, id)
	time.Sleep(750 * time.Millisecond)
	refused("past the window's end")
	ended(t, "past the window's end", br)
	s.idle(t)
	if u := s.finish(t, id); u.RefusedWhileClosed != 6 || u.Requests != 4 || u.Blocked != 6 {
		t.Errorf("usage %+v", u)
	}
}

func TestAWindowIsThirtySecondsAtMost(t *testing.T) {
	s := newSessionEnv(t, nil)
	var skew atomic.Int64
	s.g.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	id := sid(1)
	s.register(t, id, "")
	if c, b := s.do(t, "PUT", "/v1/sessions/"+id+"/window", `{"durationMs":30001,"newPage":true}`); c != 400 || b != "bad_duration" {
		t.Errorf("more than 30 s is refused, not shortened: %d %s", c, b)
	}
	if c := s.status(t, id); c != 503 {
		t.Errorf("a refused opening opened: %d", c)
	}
	s.open(t, id, 30_000, true)
	skew.Store(int64(29 * time.Second))
	if c := s.status(t, id); c != 200 {
		t.Errorf("at 29 s: %d", c)
	}
	skew.Store(int64(31 * time.Second))
	if c := s.status(t, id); c != 503 {
		t.Errorf("at 31 s: %d", c)
	}
}

func TestClosingTheWindowEndsItsTunnels(t *testing.T) {
	s := newSessionEnv(t, nil)
	id, other := sid(1), sid(2)
	s.register(t, id, "")
	s.register(t, other, "")
	s.open(t, id, 20_000, true)
	s.open(t, other, 20_000, true)
	a, b, keep := s.drip(t, id), s.drip(t, id), s.drip(t, other)
	s.shut(t, id)
	ended(t, "closed", a)
	ended(t, "closed", b)
	eventually(t, "the tunnels' goroutines ended", func() bool { return s.p.active.Load() == 1 })
	eventually(t, "the origin was let go", func() bool { return s.drips.Load() == 1 })
	if got := s.lines("window_closed"); len(got) != 2 || got[0].Decision != "allow" || got[0].Bytes == 0 || got[0].Host != "public.test" {
		t.Errorf("the lines of the two tunnels: %v", got)
	}
	if _, err := keep.ReadString('\n'); err != nil {
		t.Errorf("another session's tunnel ended too: %v", err)
	}

	// opening again, closed or not, starts with no old tunnel: none survives from one window into the next
	s.open(t, id, 20_000, false)
	old := s.drip(t, id)
	s.open(t, id, 20_000, false)
	ended(t, "a new window over an open one", old)
	if c := s.status(t, id); c != 200 {
		t.Errorf("in the new window: %d", c)
	}
	s.finish(t, id)
	s.finish(t, other)
	ended(t, "the session's end", keep)
	s.idle(t)
}

// What is under way when the window closes ends with it, whatever it is waiting for: a lookup, a connection, a response, a
// browser that does not read. And a response that is cut looks cut.
func TestClosingTheWindowEndsPlainRequestsLookupsAndDials(t *testing.T) {
	hang := make(chan string, 8)
	s := newSessionEnv(t, func(p *Proxy) {
		p.Resolver = hangingResolver{p.Resolver.(resolver), hang}
	})
	dial := s.p.dialFn
	s.p.dialFn = func(ctx context.Context, network, address string) (net.Conn, error) {
		if strings.HasPrefix(address, "151.101.0.223") {
			hang <- "dial"
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return dial(ctx, network, address)
	}
	s.p.Resolver.(hangingResolver).r["slowdial.test"] = []netip.Addr{netip.MustParseAddr("151.101.0.223")}
	id := sid(1)
	s.register(t, id, "")
	proxyConn := func(request string) net.Conn {
		c, err := net.Dial("tcp", strings.TrimPrefix(s.srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		fmt.Fprintf(c, "%s\r\nProxy-Authorization: %s\r\n\r\n", request, sauth(id))
		return c
	}
	for _, name := range []string{"slowdns.test", "slowdial.test"} {
		s.open(t, id, 20_000, true)
		for _, q := range []string{"CONNECT " + name + ":443 HTTP/1.1\r\nHost: " + name, "GET http://" + name + "/ HTTP/1.1\r\nHost: " + name} {
			proxyConn(q)
			select {
			case <-hang:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: nothing was asked for %s", q, name)
			}
		}
		s.shut(t, id)
		s.idle(t)
		for _, e := range s.audit.entries() {
			if e.Host == name && e.Reason != "window_closed" {
				t.Errorf("%v", e)
			}
		}
	}

	// a plain response in the middle: broken, not short and complete
	s.open(t, id, 20_000, true)
	c := proxyConn("GET http://public.test/drip HTTP/1.1\r\nHost: public.test")
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 50)); err != nil {
		t.Fatal(err)
	}
	s.shut(t, id)
	if b, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("a response cut by the window looked complete after %d more bytes", len(b))
	}
	s.idle(t)
	if e := s.audit.last(t); e.Reason != "window_closed" || e.Bytes == 0 {
		t.Errorf("%v", e)
	}

	// a browser that asks for much and reads nothing does not keep its connection past the window
	s.open(t, id, 20_000, true)
	proxyConn("GET http://public.test/flood HTTP/1.1\r\nHost: public.test")
	eventually(t, "the request is being served", func() bool { return s.p.active.Load() == 1 })
	time.Sleep(200 * time.Millisecond) // the buffers fill and the proxy blocks on the write
	s.shut(t, id)
	s.idle(t)
}

type hangingResolver struct {
	r    resolver
	hang chan string
}

func (h hangingResolver) LookupNetIP(ctx context.Context, n, host string) ([]netip.Addr, error) {
	if host == "slowdns.test" {
		h.hang <- "lookup"
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.r.LookupNetIP(ctx, n, host)
}

// ---- the log

func TestRequestsRefusedWhileClosedAreCountedAndLoggedOnce(t *testing.T) {
	s := newSessionEnv(t, nil)
	id := sid(1)
	s.register(t, id, "")
	s.open(t, id, 20_000, true)
	s.shut(t, id)
	ask := func(n int) {
		for i := 0; i < n; i++ {
			switch i % 3 { // whatever is asked for, also what is refused for another reason when the window is open
			case 0:
				s.connect(t, "public.test:443", sauth(id))
			case 1:
				s.connect(t, "public.test:0", sauth(id))
			case 2:
				s.get(t, "http://10.0.0.1/", sauth(id))
			}
		}
	}
	ask(30)
	if got := s.audit.entries(); len(got) != 0 {
		t.Errorf("%d lines while the window is closed: %v", len(got), got[0])
	}
	s.open(t, id, 20_000, false)
	got := s.audit.entries()
	if len(got) != 1 {
		t.Fatalf("%d lines for 30 refusals: %v", len(got), got)
	}
	if want := (Entry{Render: id, Session: testTag, Tenant: testTenantTag, Decision: "deny", Reason: "window_closed", Count: 30}); got[0] != want {
		t.Errorf("the summary is %+v, want %+v", got[0], want)
	}
	s.shut(t, id)
	ask(7)
	denied := s.p.Denied.Load()
	if u := s.finish(t, id); u.RefusedWhileClosed != 37 || u.Blocked != 37 || u.Requests != 0 || len(u.Refused) != 0 {
		t.Errorf("usage %+v", u)
	}
	if got := s.audit.entries(); len(got) != 2 || got[1].Count != 7 || got[1].Reason != "window_closed" {
		t.Errorf("after the end: %v", got)
	}
	if denied != 37 {
		t.Errorf("the metric counts %d refusals", denied)
	}
	// after the end too: a page that goes on asking until its pod is gone writes one line, not one each
	ask(20)
	if got := s.lines("expired"); len(got) != 1 || got[0].Session != testTag {
		t.Errorf("after the end: %v", got)
	}
	s.assertUntouched(t)
}

// Every refusal that costs a page nothing (it is refused before it is counted against a budget) is one line a window and a count.
func TestAPageThatGoesOnAskingDoesNotFloodTheLog(t *testing.T) {
	s := newSessionEnv(t, nil)
	id := sid(1)
	s.register(t, id, `,"maxPageRequests":2`)
	for w := 0; w < 2; w++ {
		s.open(t, id, 20_000, false)
		for i := 0; i < 20; i++ {
			s.status(t, id)
		}
		s.shut(t, id)
	}
	s.finish(t, id)
	s.idle(t)
	var single, counted int64
	for _, e := range s.lines("limit_page_requests") {
		if e.Count == 0 {
			single++
		} else {
			counted += e.Count
		}
	}
	if single != 2 || counted != 17+19 {
		t.Errorf("%d lines of their own and %d counted, for 18 and 20 refusals in two windows: %v", single, counted, s.lines("limit_page_requests"))
	}
}

func TestSessionLinesCarryTheTagsAndNeverAPathOrAQuery(t *testing.T) {
	var buf strings.Builder
	var mu sync.Mutex
	s := newSessionEnv(t, func(p *Proxy) {
		p.Audit = SlogAuditor{slog.New(slog.NewJSONHandler(&lockedWriter{&mu, &buf}, nil))}
		p.Sessions.Audit = p.Audit
	})
	id := sid(1)
	s.register(t, id, `,"denyHosts":["denied.test"]`)
	s.get(t, "http://public.test/secret/closed?token=abc123", sauth(id))
	s.open(t, id, 20_000, true)
	s.get(t, "http://public.test/secret/path?token=abc123&q=hello", sauth(id))
	s.get(t, "http://private.test/admin/users?id=77", sauth(id))
	s.get(t, "http://denied.test/secret?token=abc123", sauth(id))
	r, c, br := s.connect(t, "public.test:443", sauth(id))
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	fmt.Fprint(c, "POST /tunnel/path?k=v HTTP/1.1\r\nHost: x\r\nContent-Length: 11\r\nConnection: close\r\n\r\nsecret-body")
	io.Copy(io.Discard, br)
	s.idle(t)
	s.finish(t, id)
	s.get(t, "http://public.test/render/path?token=abc123", s.goodAuth()) // and a render's line has no tag
	s.idle(t)
	mu.Lock()
	out := strings.TrimSpace(buf.String())
	mu.Unlock()
	for _, bad := range []string{"secret", "token", "tok-", "abc123", "hello", "admin", "users", "tunnel", "path", "k=v", "?", "/"} {
		if strings.Contains(out, bad) {
			t.Errorf("the audit holds %q:\n%s", bad, out)
		}
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 6 {
		t.Fatalf("%d lines:\n%s", len(lines), out)
	}
	for i, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		if i == 5 {
			_, a := m["session"]
			_, b := m["tenant"]
			_, c := m["count"]
			if a || b || c || m["render"] != "r1" {
				t.Errorf("a render's line has changed: %s", l)
			}
			continue
		}
		if m["session"] != testTag || m["tenant"] != testTenantTag || m["render"] != id {
			t.Errorf("without its tags: %s", l)
		}
	}
	if !strings.Contains(lines[0], `"reason":"window_closed"`) || !strings.Contains(lines[0], `"count":1`) {
		t.Errorf("the summary: %s", lines[0])
	}
}

// ---- budgets

func TestAPageOverItsRequestsIsOverAndTheSessionIsNot(t *testing.T) {
	s := newSessionEnv(t, nil)
	id := sid(1)
	s.register(t, id, `,"maxPageRequests":3`)
	s.open(t, id, 20_000, true)
	for i := 0; i < 3; i++ {
		if c := s.status(t, id); c != 200 {
			t.Fatalf("request %d: %d", i, c)
		}
	}
	over := func(when string) {
		t.Helper()
		if c := s.status(t, id); c != 429 {
			t.Errorf("%s: %d", when, c)
		}
	}
	over("the fourth of three")
	if e := s.audit.last(t); e.Reason != "limit_page_requests" {
		t.Errorf("%v", e)
	}
	over("a page that reloads itself") // a reload is only more requests of the browser: nobody opened a window for a new page
	s.open(t, id, 20_000, false)
	over("another window, the same page")
	s.shut(t, id)
	s.open(t, id, 20_000, false)
	over("closed and opened, the same page")
	s.open(t, id, 20_000, true)
	for i := 0; i < 3; i++ {
		if c := s.status(t, id); c != 200 {
			t.Errorf("a new page, request %d: %d", i, c)
		}
	}
	over("the new page, its fourth")
	if u := s.finish(t, id); u.Requests != 6 || u.Limit != "requests" || u.SessionLimit != "" || u.Ended != "" {
		t.Errorf("usage %+v", u)
	}
}

func TestAPageOverItsBytesIsOverAndTheSessionIsNot(t *testing.T) {
	s := newSessionEnv(t, nil)
	id := sid(1)
	s.register(t, id, `,"maxPageBytes":50000`)
	s.open(t, id, 20_000, true)
	side := s.drip(t, id)
	r, c, br := s.connect(t, "public.test:80", sauth(id))
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	fmt.Fprint(c, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
	if n, _ := io.Copy(io.Discard, br); n >= 100_000 {
		t.Errorf("%d bytes through a page budget of 50000", n)
	}
	ended(t, "the page's other tunnel", side)
	s.idle(t)
	for _, e := range s.audit.entries() {
		if e.Reason != "limit_page_bytes" {
			t.Errorf("%v", e)
		}
	}
	if c := s.status(t, id); c != 429 {
		t.Errorf("a page over its bytes: %d", c)
	}
	s.open(t, id, 20_000, false)
	if c := s.status(t, id); c != 429 {
		t.Errorf("the same page in another window: %d", c)
	}
	s.open(t, id, 20_000, true)
	if _, body, err := s.get(t, "http://public.test/", sauth(id)); err != nil || string(body) != "from the origin" {
		t.Errorf("a new page: %q %v", body, err)
	}
	if _, _, err := s.get(t, "http://public.test/stream", sauth(id)); err == nil {
		t.Error("a plain response cut by the page budget looked complete")
	}
	if e := s.audit.last(t); e.Reason != "limit_page_bytes" {
		t.Errorf("%v", e)
	}
	if u := s.finish(t, id); u.Limit != "bytes" || u.SessionLimit != "" || u.Ended != "" || u.BytesIn < 50_000 {
		t.Errorf("usage %+v", u)
	}
}

func TestTheResponseCapHoldsForASessionAndDoesNotEndThePage(t *testing.T) {
	s := newSessionEnv(t, nil)
	id := sid(1)
	s.register(t, id, `,"maxResponseBytes":100000`)
	s.open(t, id, 20_000, true)
	if resp, _, err := s.get(t, "http://public.test/big", sauth(id)); err != nil || resp.StatusCode != 502 {
		t.Errorf("announced: %v %v", resp, err)
	}
	if _, body, err := s.get(t, "http://public.test/stream", sauth(id)); err == nil {
		t.Errorf("a cut response looked complete: %d bytes", len(body))
	}
	_, c, br := s.connect(t, "public.test:80", sauth(id))
	fmt.Fprint(c, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
	if n, _ := io.Copy(io.Discard, br); n > 100_000+64<<10 {
		t.Errorf("%d bytes through a tunnel of 100000", n)
	}
	s.idle(t)
	for _, e := range s.audit.entries() {
		if e.Reason != "limit_response" {
			t.Errorf("%v", e)
		}
	}
	if c := s.status(t, id); c != 200 {
		t.Errorf("the page goes on: %d", c)
	}
	if u := s.finish(t, id); u.Limit != "response" || u.SessionLimit != "" {
		t.Errorf("usage %+v", u)
	}
}

func TestASessionOverItsCeilingIsEnded(t *testing.T) {
	for _, c := range []struct{ more, limit, reason string }{
		{`,"maxRequests":4,"maxPageRequests":3`, "requests", "limit_session_requests"},
		{`,"maxBytes":60000,"maxPageBytes":50000`, "bytes", "limit_session_bytes"},
	} {
		s := newSessionEnv(t, nil)
		id := sid(1)
		s.register(t, id, c.more)
		s.open(t, id, 20_000, true)
		side := s.drip(t, id)
		// page after page, each inside its own budget: the total is never given back
		for i := 0; i < 2; i++ {
			if c.limit == "requests" {
				s.status(t, id)
				s.status(t, id)
			} else {
				s.get(t, "http://public.test/forty", sauth(id))
			}
			if i == 0 {
				s.open(t, id, 20_000, true)
				ended(t, "the page before", side)
				side = s.drip(t, id)
			}
		}
		ended(t, c.limit+": the session's tunnels", side)
		s.idle(t)
		if got := s.status(t, id); got != 429 {
			t.Errorf("%s: after the ceiling: %d", c.limit, got)
		}
		if len(s.lines(c.reason)) == 0 {
			t.Errorf("%s: no line says so: %v", c.limit, s.audit.entries())
		}
		if code, b := s.do(t, "PUT", "/v1/sessions/"+id+"/window", `{"durationMs":1000,"newPage":true}`); code != 410 || b != c.reason {
			t.Errorf("%s: a new page after the ceiling: %d %s", c.limit, code, b)
		}
		s.shut(t, id)
		if n := s.g.Live(); n != 0 {
			t.Errorf("%s: %d live", c.limit, n)
		}
		if u := s.finish(t, id); u.SessionLimit != c.limit || u.Ended != c.reason {
			t.Errorf("%s: usage %+v", c.limit, u)
		}
	}
}

func TestTheBudgetsOfASessionOnlyGoDown(t *testing.T) {
	s := newSessionEnv(t, func(p *Proxy) { p.Sessions.Page = Limits{MaxRequests: 100} })
	s.register(t, sid(1), "")
	s.register(t, sid(2), `,"maxPageRequests":1000,"maxPageBytes":99999999999,"maxResponseBytes":99999999999,"maxRequests":999999,"maxBytes":99999999999`)
	s.register(t, sid(3), `,"maxPageRequests":1,"maxPageBytes":2,"maxResponseBytes":3,"maxRequests":4,"maxBytes":5`)
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	full := Limits{MaxRequests: 100, MaxBytes: 20 << 20, MaxResponseBytes: 10 << 20}
	for i, want := range []sessionBudget{{full, 5000, 300 << 20}, {full, 5000, 300 << 20}, {Limits{1, 2, 3}, 4, 5}} {
		if got := s.g.byID[sid(i+1)].budget; got != want {
			t.Errorf("session %d: %+v, want %+v", i+1, got, want)
		}
	}
	if DefaultLimits != (Limits{MaxRequests: 300, MaxBytes: 20 << 20, MaxResponseBytes: 10 << 20}) {
		t.Errorf("a render's budget, and so a page's, is %+v", DefaultLimits)
	}
}

// ---- connections

func TestConnectionsAreLimitedPerSessionAndForAllSessions(t *testing.T) {
	s := newSessionEnv(t, nil)
	var open []net.Conn
	take := func(id string, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			r, c, _ := s.connect(t, "public.test:443", sauth(id))
			if r.StatusCode != 200 {
				t.Fatalf("connection %d of %s: %d", i, id, r.StatusCode)
			}
			open = append(open, c)
		}
	}
	for i := 1; i <= 5; i++ {
		s.register(t, sid(i), "")
		s.open(t, sid(i), 30_000, true)
	}
	take(sid(1), 32)
	n := len(s.audit.entries())
	if c := s.status(t, sid(1)); c != 503 {
		t.Errorf("the 33rd connection of a session: %d", c)
	}
	if es := s.audit.entries(); len(es) != n+1 || es[n].Reason != "limit_connections" || es[n].Decision != "deny" || es[n].Session != testTag {
		t.Errorf("%v", es[n:])
	}
	take(sid(2), 32) // another session still connects
	take(sid(3), 32)
	take(sid(4), 32)
	if c := s.status(t, sid(5)); c != 503 {
		t.Errorf("the 129th connection of all sessions: %d", c)
	}
	if e := s.audit.last(t); e.Reason != "limit_all_connections" {
		t.Errorf("%v", e)
	}
	if r, _, _ := s.connect(t, "public.test:443", s.goodAuth()); r.StatusCode != 200 {
		t.Errorf("a render, with every session connection taken: %d", r.StatusCode)
	}
	// a connection that ends gives its place back
	open[len(open)-1].Close()
	eventually(t, "a freed place", func() bool { return s.status(t, sid(5)) == 200 })
	if u := s.finish(t, sid(1)); u.Requests != 32 || u.Blocked != 1 || u.Limit != "" {
		t.Errorf("refused connections are counted and use no budget: %+v", u)
	}
	for i := 2; i <= 5; i++ {
		s.finish(t, sid(i))
	}
	eventually(t, "every place given back", func() bool { s.g.mu.Lock(); defer s.g.mu.Unlock(); return s.g.conns == 0 })
}

// The sessions' share is half of the proxy's connections when the operator allows fewer than 256.
func TestTheSessionsNeverTakeMoreThanHalfOfTheConnections(t *testing.T) {
	s := newSessionEnv(t, func(p *Proxy) { p.MaxConns = 6 })
	s.register(t, sid(1), "")
	s.open(t, sid(1), 20_000, true)
	for i, want := range []int{200, 200, 200, 503} {
		if c := s.status(t, sid(1)); c != want {
			t.Errorf("connection %d of 6/2: %d, want %d", i+1, c, want)
		}
	}
	if r, _, _ := s.connect(t, "public.test:443", s.goodAuth()); r.StatusCode != 200 {
		t.Errorf("a render: %d", r.StatusCode)
	}
}

// ---- the deny list

func TestADeniedHostIsRefusedBeforeItsNameIsResolved(t *testing.T) {
	var lookups atomic.Int64
	s := newSessionEnv(t, func(p *Proxy) {
		p.Resolver = countingResolver{p.Resolver.(resolver), &lookups}
		p.Sessions.Deny, _ = ParseHosts([]string{"global.test", "*.global-suffix.test"})
	})
	free, id := sid(1), sid(2)
	s.register(t, free, "")
	s.register(t, id, `,"denyHosts":["public.test","*.Ads.Test","bücher.test","93.184.216.34"]`)
	s.open(t, id, 20_000, true)
	s.open(t, free, 20_000, true)
	denied := func(who, authority string) {
		t.Helper()
		lookups.Store(0)
		r, _, _ := s.connect(t, authority, sauth(who))
		if e := s.audit.last(t); r.StatusCode != 403 || e.Reason != "denied_host" || lookups.Load() != 0 {
			t.Errorf("CONNECT %s: %d %v, %d lookups", authority, r.StatusCode, e, lookups.Load())
		}
	}
	for _, a := range []string{"public.test:443", "PUBLIC.test:443", "public.test.:443", "public.test:80", "a.ads.test:443", "b.a.ADS.test:443", "xn--bcher-kva.test:443",
		"93.184.216.34:443", "global.test:443", "x.global-suffix.test:443"} {
		denied(id, a)
	}
	denied(free, "global.test:443") // the operator's list is every session's
	denied(free, "x.global-suffix.test:443")
	denied(id, "[::ffff:93.184.216.34]:443") // the same address in the other family's spelling
	// a subresource of a page of another host: a plain request that is not the page itself
	lookups.Store(0)
	if resp, _, err := s.get(t, "http://cdn.ads.test/pixel.gif", sauth(id)); err != nil || resp.StatusCode != 403 || lookups.Load() != 0 {
		t.Errorf("a subresource: %v %v, %d lookups", resp, err, lookups.Load())
	}
	s.assertUntouched(t)
	// what only looks like it is not denied by the list: it is looked up like any other name
	for _, a := range []string{"notpublic.test:443", "public.test.example:443", "ads.test:443", "badads.test:443", "global-suffix.test:443"} {
		lookups.Store(0)
		s.connect(t, a, sauth(id))
		if e := s.audit.last(t); e.Reason != "unresolved" || lookups.Load() != 1 {
			t.Errorf("CONNECT %s: %v, %d lookups", a, e, lookups.Load())
		}
	}
	// the lists are the sessions': the other session and a render reach the host
	if c := s.status(t, free); c != 200 {
		t.Errorf("a session without the entry: %d", c)
	}
	if r, _, _ := s.connect(t, "public.test:443", s.goodAuth()); r.StatusCode != 200 {
		t.Errorf("a render: %d", r.StatusCode)
	}
	if u := s.finish(t, id); u.Blocked != 17 || len(u.Refused) == 0 || u.Refused[0] != (Refusal{"public.test", 443, "denied_host"}) {
		t.Errorf("usage %+v", u)
	}
}

func TestMalformedDenyPatternsAreRefused(t *testing.T) {
	for _, bad := range []string{"", "*", "*.", ".", "*.*.test", "a.*.test", "*a.test", "a..test", ".a.test", "https://a.test", "a.test/", "a.test/p", "a.test?q", "a.test#f",
		"u@a.test", "a.test:443", "a b.test", " a.test", "a.test\n", "a%2etest", "a\\test", "[::1]", "*.1.2.3.4", "*.34", "127.1", "2130706433", strings.Repeat("a", 64) + ".test",
		strings.Repeat("a.", 127) + "test"} {
		if l, err := ParseHosts([]string{"good.test", bad}); err == nil {
			t.Errorf("%q was taken: %+v", bad, l)
		}
	}
	if _, err := ParseHosts(make([]string, MaxDenyHosts+1)); err == nil {
		t.Error("a list of any length was taken")
	}
	for _, good := range []string{"a.test", "A.Test", "a.test.", "*.a.test", "*.test", "bücher.test", "a_b.test", "10.0.0.1", "93.184.216.34", "2606:4700::1"} {
		if _, err := ParseHosts([]string{good}); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	var none *HostList
	if none.Match("a.test") {
		t.Error("no list denies a host")
	}
}

// ---- metrics

func TestTheMetricsOfSessions(t *testing.T) {
	s := newSessionEnv(t, nil)
	metric := func(name string) string {
		var b strings.Builder
		s.p.WriteMetrics(&b)
		m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + ` (\d+)$`).FindStringSubmatch(b.String())
		if m == nil {
			t.Fatalf("no %s in\n%s", name, b.String())
		}
		return m[1]
	}
	id := sid(1)
	s.register(t, id, `,"maxRequests":1`)
	s.register(t, sid(2), "")
	s.status(t, id)
	s.status(t, id)
	s.open(t, id, 20_000, true)
	s.status(t, id)
	s.status(t, id) // over the session's ceiling
	s.status(t, id)
	s.open(t, sid(2), 20_000, true)
	s.open(t, sid(2), 20_000, true)
	s.idle(t)
	for name, want := range map[string]string{
		"idp_browser_proxy_live_sessions":                            "1",
		"idp_browser_proxy_session_windows_opened_total":             "3",
		"idp_browser_proxy_session_refused_while_closed_total":       "2",
		`idp_browser_proxy_session_ceilings_total{limit="requests"}`: "1",
		`idp_browser_proxy_session_ceilings_total{limit="bytes"}`:    "0",
		`idp_browser_proxy_requests_total{decision="allow"}`:         "1",
		`idp_browser_proxy_requests_total{decision="deny"}`:          "4",
		"idp_browser_proxy_live_renders":                             "1",
	} {
		if got := metric(name); got != want {
			t.Errorf("%s is %s, want %s", name, got, want)
		}
	}
	// a proxy that never heard of sessions has the lines too, at zero, and the renders' lines first and as they were
	var b strings.Builder
	(&Proxy{Registry: &Registry{}}).WriteMetrics(&b)
	if !strings.HasPrefix(b.String(), "idp_browser_proxy_requests_total{decision=\"allow\"} 0\nidp_browser_proxy_requests_total{decision=\"deny\"} 0\nidp_browser_proxy_live_renders 0\n") ||
		!strings.Contains(b.String(), "\nidp_browser_proxy_live_sessions 0\n") {
		t.Errorf("%s", b.String())
	}
}

// ---- all at once, for the race detector

func TestSessionsUnderConcurrentUse(t *testing.T) {
	s := newSessionEnv(t, nil)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 1; i <= 3; i++ {
		id := sid(i)
		s.register(t, id, `,"maxPageRequests":20,"maxPageBytes":200000`)
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := 0; ; n++ {
					select {
					case <-stop:
						return
					default:
					}
					c, err := net.Dial("tcp", strings.TrimPrefix(s.srv.URL, "http://"))
					if err != nil {
						continue
					}
					c.SetDeadline(time.Now().Add(3 * time.Second))
					path := []string{"/", "/stream", "/drip"}[n%3]
					fmt.Fprintf(c, "GET http://public.test%s HTTP/1.1\r\nHost: public.test\r\nConnection: close\r\nProxy-Authorization: %s\r\n\r\n", path, sauth(id))
					io.CopyN(io.Discard, c, 30_000)
					c.Close()
				}
			}()
		}
	}
	for n := 0; n < 40; n++ {
		id := sid(n%3 + 1)
		s.open(t, id, 20_000, n%2 == 0)
		time.Sleep(10 * time.Millisecond)
		if n%4 != 0 {
			s.shut(t, id)
		}
		s.g.Live()
	}
	for i := 1; i <= 3; i++ {
		s.finish(t, sid(i))
	}
	close(stop)
	wg.Wait()
	s.idle(t)
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	if s.g.conns != 0 {
		t.Errorf("%d connections are still counted", s.g.conns)
	}
}
