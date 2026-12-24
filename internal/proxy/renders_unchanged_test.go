package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// adminDo makes one admin request as the holder of key ("" for none) and returns the status and the body.
func adminDo(t *testing.T, srv *httptest.Server, method, path, key, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

// The pin of layer 1 (written and green before sessions existed, ADR-0001 D15): under the renderer's key a render has at
// most five minutes, its budgets end it as before, the bytes budget for good, and the sweeper forgets it one minute after
// its deadline.
func TestRenderRegistrationsBehaveAsBeforeSessions(t *testing.T) {
	const key = "kkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkk"
	e := newEnv(t, nil, 0, Limits{})
	clock := time.Now()
	e.p.Registry.now = func() time.Time { return clock }
	admin := httptest.NewServer(&Admin{Registry: e.p.Registry, Key: []byte(key)})
	defer admin.Close()
	token := strings.Repeat("a", 32)
	put := func(id string, lifeMs int, more string) (int, string) {
		return adminDo(t, admin, "PUT", "/v1/renders/"+id, key, fmt.Sprintf(`{"token":%q,"lifetimeMs":%d%s}`, token, lifeMs, more))
	}

	// the ceiling: five minutes and not a millisecond more
	if c, b := put("long", 5*60*1000+1, ""); c != 409 {
		t.Errorf("a render of five minutes and a millisecond: %d %s", c, b)
	}
	if c, b := put("five", 5*60*1000, ""); c != 204 {
		t.Fatalf("a render of five minutes: %d %s", c, b)
	}

	// a render may use the proxy from its registration on, with no window to open; its request budget refuses the next one
	if c, b := put("few", 60_000, `,"maxRequests":2`); c != 204 {
		t.Fatalf("%d %s", c, b)
	}
	for i := 0; i < 2; i++ {
		if r, _, _ := e.connect(t, "public.test:443", basic("few", token)); r.StatusCode != 200 {
			t.Fatalf("request %d: %d", i, r.StatusCode)
		}
	}
	for i := 0; i < 3; i++ { // each refusal is a line of its own, with the render's id
		n := len(e.audit.entries())
		if r, _, _ := e.connect(t, "public.test:443", basic("few", token)); r.StatusCode != 429 {
			t.Errorf("over the request budget: %d", r.StatusCode)
		}
		if es := e.audit.entries(); len(es) != n+1 || es[n].Reason != "limit_requests" || es[n].Render != "few" {
			t.Errorf("refusal %d: %v", i, es[n:])
		}
	}
	if c, b := adminDo(t, admin, "DELETE", "/v1/renders/few", key, ""); c != 200 ||
		b != `{"requests":2,"blocked":3,"bytesIn":0,"bytesOut":0,"limit":"requests","refused":[{"host":"public.test","port":443,"reason":"limit_requests"}]}` {
		t.Errorf("the usage of a render: %d %s", c, b)
	}

	// its byte budget ends it for good
	if c, _ := put("bytes", 60_000, `,"maxBytes":50000`); c != 204 {
		t.Fatal(c)
	}
	_, c1, br := e.connect(t, "public.test:80", basic("bytes", token))
	fmt.Fprint(c1, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
	io.Copy(io.Discard, br)
	if r, _, _ := e.connect(t, "public.test:80", basic("bytes", token)); r.StatusCode != 429 || e.audit.last(t).Reason != "limit_bytes" {
		t.Errorf("after the byte budget: %d %v", r.StatusCode, e.audit.last(t))
	}

	// the sweeper: a render is still there a minute after its deadline and is gone after that
	live := func(id string) bool {
		for _, x := range e.p.Registry.IDs() {
			if x == id {
				return true
			}
		}
		return false
	}
	clock = clock.Add(5*time.Minute + 59*time.Second)
	put("tick1", 1000, "")
	if !live("five") {
		t.Error("swept before the minute of grace was over")
	}
	if r, _, _ := e.connect(t, "public.test:443", basic("five", token)); r.StatusCode != 407 || e.audit.last(t).Reason != "expired" {
		t.Errorf("past its deadline: %d %v", r.StatusCode, e.audit.last(t))
	}
	clock = clock.Add(2 * time.Second)
	put("tick2", 1000, "")
	if live("five") {
		t.Error("a render outlived its deadline by more than a minute in the registry")
	}
}
