package manager

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	wire "idp-browser/internal/sessionwire"
)

func TestTheTenantsFileIsOffByDefaultAndStrict(t *testing.T) {
	f, err := ParseTenants([]byte(`
default: {enabled: false}
tenants:
  plain: {enabled: true}
  all:
    enabled: true
    denyHosts: ["a.example", "*.b.example"]
    memberConcurrentSessions: 2
    memberDailySessions: 3
    concurrentSessions: 4
    dailySessions: 5
    dailyBytes: 6000000000
    siteIntervalMs: 0
    forms: true
    sessionSubmissions: 7
    memberDailySubmissions: 8
    dailySubmissions: 0
`))
	if err != nil {
		t.Fatal(err)
	}
	if p := f.For("plain"); !p.Enabled || p.MemberConcurrent != 1 || p.MemberDaily != 20 || p.Concurrent != -1 || p.Daily != 100 || p.DailyBytes != 2<<30 || p.Interval != 2*time.Second || p.deny.Match("a.example") {
		t.Errorf("the defaults of the design: %+v", p)
	}
	if p := f.For("all"); p.MemberConcurrent != 2 || p.MemberDaily != 3 || p.Concurrent != 4 || p.Daily != 5 || p.DailyBytes != 6_000_000_000 || p.Interval != 0 || !p.deny.Match("a.example") || !p.deny.Match("x.b.example") || p.deny.Match("b.example") {
		t.Errorf("%+v", p)
	}
	if p := f.For("plain"); p.Forms || p.SessionSubmissions != 10 || p.MemberDailySubmissions != 20 || p.DailySubmissions != 100 {
		t.Errorf("forms are off, and their quotas those of the design: %+v", p)
	}
	if p := f.For("all"); !p.Forms || p.SessionSubmissions != 7 || p.MemberDailySubmissions != 8 || p.DailySubmissions != 0 {
		t.Errorf("%+v", p)
	}
	if f.For("nobody").Enabled || f.Enabled() != 2 {
		t.Error("a tenant that is not named")
	}
	for name, file := range map[string]string{"an empty file": "", "no default": "tenants: {a: {enabled: true}}", "a default of nothing": "default:"} {
		if f, err := ParseTenants([]byte(file)); err != nil || f.For("nobody").Enabled {
			t.Errorf("%s: %v", name, err)
		}
	}
	if (*Tenants)(nil).For("a").Enabled {
		t.Error("no file at all")
	}
	if f, err := ParseTenants([]byte("default: {enabled: true}\ntenants: {a: {dailySessions: 1}}")); err != nil || !f.For("nobody").Enabled || f.For("a").Enabled {
		t.Errorf("an entry takes nothing from the default: %v", err)
	}
	for name, file := range map[string]string{
		"a key misspelt":      "default: {enabled: true, denyHost: [a.example]}",
		"a key beside":        "defaults: {enabled: true}",
		"a key twice":         "default: {enabled: false, enabled: true}",
		"a tenant twice":      "tenants: {a: {enabled: false}, a: {enabled: true}}",
		"no host":             "default: {denyHosts: ['https://a.example/']}",
		"a wildcard inside":   "default: {denyHosts: ['a.*.example']}",
		"half a session":      "default: {dailySessions: 1.5}",
		"less than nothing":   "default: {dailyBytes: -1}",
		"a word":              "default: {dailySessions: many}",
		"forms as a word":     "default: {forms: maybe}",
		"half a form":         "default: {sessionSubmissions: 0.5}",
		"fewer than no forms": "default: {memberDailySubmissions: -1}",
		"forms without end":   "default: {dailySubmissions: 1000001}",
		"no member at all":    "default: {memberConcurrentSessions: 0}",
		"a wait of a minute":  "default: {siteIntervalMs: 60000}",
		"a tenant of no name": "tenants: {'': {enabled: true}}",
		"not a map":           "- a",
	} {
		if _, err := ParseTenants([]byte(file)); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

func TestTheStaticListAsksEveryAddress(t *testing.T) {
	identity := func(raw string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			if q.URL.Path != wire.PathIdentity || q.Method != http.MethodGet || q.Header.Get("Authorization") != "" {
				t.Errorf("%s %s", q.Method, q.URL)
			}
			io.WriteString(w, raw)
		}))
		t.Cleanup(s.Close)
		return strings.TrimPrefix(s.URL, "http://")
	}
	fresh, claimed := identity(`{"pod":"boot-AAAAAAAA","state":"fresh"}`), identity(`{"pod":"boot-BBBBBBBB","state":"claimed"}`)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close() // it takes the connection and says nothing
	silent := l.Addr().String()
	_, port, _ := net.SplitHostPort(fresh)
	s := &Static{Addrs: []string{fresh, claimed, silent, "no..name:8591", "localhost:" + port}}
	start := time.Now()
	got, err := s.List(context.Background())
	if err != nil || time.Since(start) > 2*identityTime {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
	for _, want := range []Pod{{ID: "boot-AAAAAAAA", Addr: fresh, State: wire.Fresh}, {ID: "boot-BBBBBBBB", Addr: claimed, State: wire.Claimed}, {Addr: silent, State: Silent}, {Addr: "no..name:8591", State: Silent}} {
		if !slices.Contains(got, want) {
			t.Errorf("no %+v in %+v", want, got)
		}
	}
	if n := len(slices.DeleteFunc(slices.Clone(got), func(p Pod) bool { return p.ID != "boot-AAAAAAAA" })); n < 2 {
		t.Errorf("a name is not resolved: %+v", got)
	}
	for _, p := range got {
		if host, _, _ := net.SplitHostPort(p.Addr); p.State != Silent && net.ParseIP(host) == nil {
			t.Errorf("%+v: a name can be another pod's a moment later", p)
		}
	}
	if err := s.Retire(context.Background(), got[0]); err != nil {
		t.Error(err)
	}
}
