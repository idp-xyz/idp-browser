package session

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	wire "idp-browser/internal/sessionwire"
)

// sent is a browser that keeps what it is told, with a tab T of https://example.com/ that has a frame F.
type sent struct {
	*browser
	mu    sync.Mutex
	calls map[string]string // request -> what became of it
	crash chan struct{}
}

func pretend(t *testing.T) *sent {
	s := &sent{calls: map[string]string{}, crash: make(chan struct{}, 9)}
	s.browser = &browser{rules: &rules{}, site: siteOf(mustParse(t, "https://example.com/").Address), gone: map[string]bool{}, refOf: map[string]string{},
		skip: map[string]bool{"Image": true}, crash: func() { s.crash <- struct{}{} },
		tab: &tab{target: "T", session: "S", inflight: map[string]fetching{}, frames: map[string]bool{"F": true}, hops: map[string]string{}, stops: map[string]*refusal{}, passed: map[string]string{}}}
	s.robots = s.newRobots("127.0.0.1:1", nil) // nobody is there: every robots.txt is unreachable
	s.send = func(_, method string, params any) {
		o, _ := params.(obj)
		if id, ok := o["requestId"].(string); ok {
			s.mu.Lock()
			s.calls[id] = method
			if r, ok := o["errorReason"].(string); ok {
				s.calls[id] = r
			}
			s.mu.Unlock()
		}
	}
	return s
}

func (s *sent) request(id, kind, frame, url string) {
	b, _ := json.Marshal(obj{"requestId": id, "resourceType": kind, "frameId": frame, "networkId": "L" + id, "request": obj{"url": url, "headers": obj{}}})
	s.event("", "Fetch.requestPaused", b)
}

// commit is a document of a navigation that was held and let through.
func (s *sent) commit(loader, url string) {
	s.browser.mu.Lock()
	s.tab.passed[loader] = url
	s.browser.mu.Unlock()
	b, _ := json.Marshal(obj{"frame": obj{"id": "T", "loaderId": loader, "url": url}})
	s.event("S", "Page.frameNavigated", b)
}

func (s *sent) became(t *testing.T, id string) string {
	t.Helper()
	for i := 0; i < 300; i++ {
		s.mu.Lock()
		c := s.calls[id]
		s.mu.Unlock()
		if c != "" {
			return c
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("nothing became of %s", id)
	return ""
}

const goesOn, isBlocked, isStopped = "Fetch.continueRequest", "BlockedByClient", "Aborted"

func TestTheRequestsOfAPageAreCounted(t *testing.T) {
	s := pretend(t)
	s.browser.action, s.browser.counting = context.Background(), true
	ask := func(from, to int) (n int) {
		for i := from; i < to; i++ {
			id := fmt.Sprint(i)
			s.request(id, "Fetch", "T", "https://other.net/")
			if s.became(t, id) == goesOn {
				n++
			}
		}
		return n
	}
	s.request("image", "Image", "T", "https://example.com/i.png") // never sent, not counted
	if n := ask(0, maxRequests+50); n != maxRequests || s.tab.refused != 50 {
		t.Errorf("%d went on, %d were refused", n, s.tab.refused)
	}
	s.commit("L1", "https://example.com/again") // the page loads itself again: that is no new budget
	if n := ask(1000, 1010); n != 0 {
		t.Errorf("%d went on after the page navigated itself", n)
	}
	s.request("itself", "Document", "T", "https://example.com/again")                                   // nor does it get to load itself for ever
	if got := s.became(t, "itself"); got != isStopped || s.tab.stops["Litself"].Code != wire.NoWindow { // by the count, not by robots.txt
		t.Errorf("the page navigated itself beyond its requests: %s, %+v", got, s.tab.stops["Litself"])
	}
	s.browser.counting = false // between the actions: nothing is counted, and a page that has used up its requests gets no more
	was := s.tab.refused
	if n := ask(2000, 2010); n != 0 || s.tab.refused != was {
		t.Errorf("%d went on after the answer, %d were counted as refused", n, s.tab.refused-was)
	}
	s.tab.going = true // this process goes on to another page: the page before cannot use that up
	s.request("ours", "Document", "T", "https://evil.net/")
	if s.became(t, "ours"); s.tab.stops["Lours"].Code != wire.OffSite { // it met the rule, not the count
		t.Errorf("%+v", s.tab.stops["Lours"])
	}
	s.commit("L2", "https://example.com/next")
	s.tab.going, s.browser.counting = false, true
	if n := ask(3000, 3010); n != 10 || s.tab.requests != 10 || s.tab.refused != 0 {
		t.Errorf("the next page: %d of 10 went on, %d counted", n, s.tab.requests)
	}
	s.browser.counting = false
	if n := ask(4000, 4010); n != 10 || s.tab.requests != 10 { // the proxy refuses those
		t.Errorf("%d went on, %d counted between the actions", n, s.tab.requests)
	}
}

// The window is open until the manager has the answer: what is sent while the page is read counts like the rest.
func TestTheRequestsWhileThePageIsReadAreCounted(t *testing.T) {
	p, s := stub(t)
	if code, _, raw := p.say(s, wire.PathClaim, goodClaim); code != 200 {
		t.Fatalf("%s", raw)
	}
	f := pretend(t)
	p.b.tab, p.b.send = f.tab, f.send
	_, err := action(true, func(p *Pod, _ context.Context, _ []byte) (any, error) {
		p.b.finish() // the page has settled, and is read now
		for i := 0; i < maxRequests+7; i++ {
			(&sent{browser: p.b}).request(fmt.Sprint(i), "Fetch", "T", "https://other.net/")
		}
		return nil, nil
	})(p, wire.Claims{}, nil)
	if err != nil || f.tab.requests != maxRequests+7 || f.tab.refused != 7 {
		t.Errorf("%v: %d counted, %d refused", err, f.tab.requests, f.tab.refused)
	}
	if p.b.counting {
		t.Error("the count goes on after the answer")
	}
}

func TestADocumentOfNoFrameOfTheTabIsRefused(t *testing.T) {
	s := pretend(t)
	s.request("known", "Document", "F", "https://other.net/")
	s.request("unknown", "Document", "X", "https://other.net/")
	s.request("late", "Document", "G", "https://other.net/")
	s.event("S2", "Page.frameAttached", json.RawMessage(`{"frameId":"G","parentFrameId":"F"}`)) // the two come by different ways
	for id, want := range map[string]string{"known": goesOn, "late": goesOn, "unknown": isBlocked} {
		if got := s.became(t, id); got != want {
			t.Errorf("%s: %s", id, got)
		}
	}
}

func TestWhereTheTabComesFromIsItsLastWebDocument(t *testing.T) {
	s := pretend(t)
	s.browser.action = context.Background()
	s.commit("L1", "https://example.com/")
	for i, u := range []string{"about:blank", "blob:https://example.com/1-2", "chrome-error://chromewebdata/"} {
		// (as error pages, so that there is nothing to judge, and to leave, in this test)
		b, _ := json.Marshal(obj{"frame": obj{"id": "T", "loaderId": fmt.Sprint("B", i), "url": u, "unreachableUrl": "x"}})
		s.event("S", "Page.frameNavigated", b)
		if got := s.schemeNow(); got != "https" {
			t.Errorf("after %s the tab comes from %q", u, got)
		}
		id := fmt.Sprint("n", i)
		s.request(id, "Document", "T", "http://example.com/plain")
		if got := s.became(t, id); got != isStopped || s.tab.stops["L"+id].Code != wire.Downgrade {
			t.Errorf("after %s: %s", u, got)
		}
	}
	p := pretend(t) // let through to https, and the word that it is committed is not here yet
	p.tab.scheme, p.tab.pending, p.tab.passed["L9"] = "http", "L9", "https://example.com/"
	if got := p.schemeNow(); got != "https" {
		t.Errorf("%q", got)
	}
}

// A navigation is held while robots.txt is asked for. When the answer comes after the action has ended, it is too late.
func TestANavigationThatIsHeldPastItsActionIsStopped(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s := pretend(t)
	go func() { // the proxy and the site: no robots.txt, but the action ends before that is said
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		_, _ = http.ReadRequest(br)
		fmt.Fprint(c, "HTTP/1.1 200 OK\r\n\r\n")
		_, _ = http.ReadRequest(br)
		s.finish()
		fmt.Fprint(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
	}()
	s.robots = s.newRobots(l.Addr().String(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.browser.action = ctx
	s.request("held", "Document", "T", "http://example.com/next")
	if got := s.became(t, "held"); got != isStopped || s.tab.stops["Lheld"].Code != wire.NoWindow {
		t.Errorf("%s %+v", got, s.tab.stops)
	}
	s.browser.action = ctx // robots.txt is known now: the same step goes on while an action is under way
	s.request("again", "Document", "T", "http://example.com/next")
	if got := s.became(t, "again"); got != goesOn {
		t.Errorf("%s", got)
	}
}

func TestTheEndOfTheTabIsTheEndOfTheSession(t *testing.T) {
	s := pretend(t)
	s.event("", "Target.detachedFromTarget", json.RawMessage(`{"sessionId":"a worker","targetId":"W"}`))
	select {
	case <-s.crash:
		t.Error("the session ended with a worker")
	case <-time.After(50 * time.Millisecond):
	}
	s.event("", "Target.detachedFromTarget", json.RawMessage(`{"sessionId":"S","targetId":"T"}`))
	select {
	case <-s.crash:
	case <-time.After(5 * time.Second):
		t.Error("the session goes on without its tab")
	}
}
