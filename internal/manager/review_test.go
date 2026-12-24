package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	wire "idp-browser/internal/sessionwire"
)

// --- a page is where the member confirmed (S1)

const bank = "https://bank.test/rates"

func answers(raw string) func(http.ResponseWriter, []byte) bool {
	return func(w http.ResponseWriter, _ []byte) bool { io.WriteString(w, raw); return true }
}

func pageAt(address string) string {
	raw, _ := json.Marshal(wire.Page{URL: address, Title: "Rates", Generation: 3, Settled: true, Items: []wire.Item{{Role: "text", Text: "We pay 9%."}}})
	return string(raw)
}

func TestAPageOutsideTheConfirmedSiteIsAPodThatWasTakenOver(t *testing.T) {
	for path, args := range map[string]map[string]any{wire.PathOpen: {"url": alpha}, wire.PathNavigate: {"url": alpha}, wire.PathFollow: {"ref": "e1"}, wire.PathScroll: {}, wire.PathBack: {}, wire.PathSnapshot: {}, wire.PathExtract: {}} {
		for address, good := range map[string]bool{bank: false, "https://notalpha.test/": false, "https://alpha.test.bank.test/": false, "https://93.184.216.34/": false, "https://www.alpha.test/x": true, "http://alpha.test/": true} {
			r := newRig(t, options{})
			a := map[string]any{}
			for k, v := range args {
				a[k] = v
			}
			if path != wire.PathOpen {
				a["session"] = r.open()
			}
			raw := pageAt(address)
			if path == wire.PathExtract {
				raw = `{"url":"` + address + `","title":"Rates","generation":1,"text":"We pay 9%."}`
			}
			for _, p := range r.pods {
				p.set(path, answers(raw))
			}
			tool := "browser_" + strings.TrimPrefix(path, "/v1/")
			got := r.call("acme", "ann", tool, a)
			if good && got.IsError || !good && (got.Code != string(cPodFailed) || strings.Contains(string(got.Raw), "Rates") || strings.Contains(string(got.Raw), "bank")) {
				t.Errorf("%s, %s: %.300s", tool, address, got.Raw)
			}
			if !good {
				r.live(0)
			}
		}
	}
}

func TestTheConfirmedSiteIsTheLastOneAndAfterAFailureEitherOfTheTwo(t *testing.T) {
	const beta = "https://beta.test/b"
	at := func(r *rig, address string) {
		for _, p := range r.pods {
			p.set(wire.PathSnapshot, answers(pageAt(address)))
		}
	}
	// a navigation that succeeded: the site before is confirmed no more
	r := newRig(t, options{})
	s := r.open()
	r.do("browser_navigate", of(s, "url", beta))
	at(r, "https://www.beta.test/other")
	r.do("browser_snapshot", of(s))
	at(r, alpha)
	r.refused("browser_snapshot", of(s), cPodFailed)
	// its own answer has to be from the new one
	r = newRig(t, options{})
	s = r.open()
	for _, p := range r.pods {
		p.set(wire.PathNavigate, answers(pageAt(alpha)))
	}
	r.refused("browser_navigate", of(s, "url", beta), cPodFailed)
	// one that failed leaves the pod on the one or on the other, and the member has confirmed both
	for _, c := range []wire.Code{wire.RobotsDisallowed, wire.LoadFailed} {
		for address, good := range map[string]bool{alpha: true, beta: true, bank: false} {
			r = newRig(t, options{})
			s = r.open()
			r.fails(wire.PathNavigate, wire.Problem{Code: c})
			r.refused("browser_navigate", of(s, "url", beta), ofPod[c])
			at(r, address)
			if got := r.call("acme", "ann", "browser_snapshot", of(s)); got.IsError == good {
				t.Errorf("after %s, at %s: %.200s", c, address, got.Raw)
			}
		}
	}
	// and it is the old site that is visited again until a page says otherwise
	r = newRig(t, options{})
	s = r.open()
	r.later(time.Minute)
	r.fails(wire.PathNavigate, wire.Problem{Code: wire.RobotsDisallowed})
	r.refused("browser_navigate", of(s, "url", beta), cRobots)
	r.do("browser_scroll", of(s))
	if len(r.waits) != 0 {
		t.Errorf("waited %v for the site that was refused", r.waits)
	}
	r.do("browser_scroll", of(s))
	if !slices.Equal(r.waits, []time.Duration{2 * time.Second}) {
		t.Errorf("waited %v: the second scroll follows a visit to the site", r.waits)
	}
}

func TestWhetherALinkLeavesTheSiteIsJudgedByItsAddress(t *testing.T) {
	r := newRig(t, options{})
	s := r.open()
	for raw, says := range map[string]string{
		`{"ref":"e1","url":"` + bank + `"}`:                            "It leaves the website",
		`{"ref":"e1","url":"https://www.alpha.test/x","offSite":true}`: "It is on the website",
	} {
		for _, p := range r.pods {
			p.set(wire.PathLink, answers(raw))
		}
		if got := r.do("browser_link", of(s, "ref", "e1")); !strings.Contains(got, says) {
			t.Errorf("%s: %s", raw, got)
		}
	}
}

// --- a call is over within its time (S2)

// slowly makes a pod take time on the manager's clock before it answers as f says, or as usual.
func (r *rig) slowly(p *fakePod, path string, d time.Duration, f func(http.ResponseWriter, []byte) bool) {
	p.set(path, func(w http.ResponseWriter, b []byte) bool {
		r.later(d)
		return f != nil && f(w, b)
	})
}

func refuses(c wire.Code) func(http.ResponseWriter, []byte) bool {
	return func(w http.ResponseWriter, _ []byte) bool {
		w.WriteHeader(wire.HTTPStatus(c))
		_ = json.NewEncoder(w).Encode(wire.Failure{Error: wire.Problem{Code: c}})
		return true
	}
}

func TestNothingNewBeginsWhenTheCallerHasGone(t *testing.T) {
	// between two claims
	r := newRig(t, options{})
	r.pods[0].set(wire.PathClaim, nil)
	r.leavesDuring(r.pods[0], wire.PathClaim, refuses(wire.ClaimFailed))
	r.expect("the second pod is left alone", "register", "pod1 claim", "finish", "pod1 close", "retire")
	r.live(0)
	if n := r.m.today.member[owner{"acme", "ann"}]; n != 0 {
		t.Errorf("%d sessions are counted", n)
	}
	r.pods[0].state = wire.Ended
	r.open()
	r.expect("and can still be used", "register", "pod2 claim", "window(new page)", "pod2 open", "window closed")
	// after the claim, before the window
	r = newRig(t, options{})
	r.leavesDuring(r.pods[0], wire.PathClaim, nil)
	r.expect("the address is not opened", "register", "pod1 claim", "finish", "pod1 close", "retire")
	r.live(0)
	// the wait of no length is one too
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, d := range []time.Duration{-time.Second, 0, time.Hour} {
		if sleep(gone, d) == nil {
			t.Errorf("a wait of %s for a caller who has gone", d)
		}
	}
	if err := sleep(context.Background(), time.Millisecond); err != nil {
		t.Error(err)
	}
}

func TestNothingNewBeginsWhenTheTimeOfTheCallIsNearlyOver(t *testing.T) {
	address := map[string]any{"url": alpha}
	// a claim that took long is not followed by another
	r := newRig(t, options{})
	r.slowly(r.pods[0], wire.PathClaim, 20*time.Second, refuses(wire.ClaimFailed))
	r.refused("browser_open", address, cCapacity)
	r.expect("one claim", "register", "pod1 claim", "finish", "pod1 close", "retire")
	r.live(0)
	// nor by a window that could not stay open for the whole action
	r = newRig(t, options{})
	r.slowly(r.pods[0], wire.PathClaim, 20*time.Second, nil)
	r.refused("browser_open", address, cCapacity)
	r.expect("no window", "register", "pod1 claim", "finish", "pod1 close", "retire")
	// a wait that would leave too little time is not begun, and does not stand in the line
	r = newRig(t, options{tenants: "tenants: {acme: {enabled: true, siteIntervalMs: 10000}}"})
	s := r.open()
	r.m.next[place{"acme", "alpha.test"}] = r.now().Add(25 * time.Second)
	r.did()
	r.refused("browser_scroll", of(s), cBusy)
	r.expect("nothing")
	if len(r.waits) != 0 || r.m.next[place{"acme", "alpha.test"}] != r.now().Add(25*time.Second) {
		t.Errorf("waited %v", r.waits)
	}
	r.later(20 * time.Second)
	r.do("browser_scroll", of(s))
	if !slices.Equal(r.waits, []time.Duration{5 * time.Second}) {
		t.Errorf("waited %v", r.waits)
	}
	// a session that was found gone late in the call is not replaced in the same call
	r = newRig(t, options{})
	s = r.open()
	r.slowly(r.pods[0], wire.PathNavigate, 10*time.Second, refuses(wire.SessionEnded))
	r.did()
	r.refused("browser_navigate", of(s, "url", alpha), cEnded)
	r.expect("no second session", "window(new page)", "pod1 navigate", "window closed", "finish", "pod1 close", "retire")
	// the setting cannot be so short that nothing would ever be opened
	cfg := r.m.cfg
	for d, good := range map[time.Duration]bool{45 * time.Second: false, MinCallTime - time.Millisecond: false, MinCallTime: true} {
		cfg.CallTime = d
		if _, err := New(cfg); (err == nil) != good {
			t.Errorf("a call of %s: %v", d, err)
		}
	}
	if MinCallTime != 50*time.Second { // the RUNBOOK says so
		t.Errorf("%s", MinCallTime)
	}
}

// The session that has to go does not use the pod of the new one: how long it takes to end is not taken from the new one's time.
func TestASlowEndOfAReplacedSessionDoesNotTurnTheNewOneAway(t *testing.T) {
	r := newRig(t, options{pods: 3})
	first := r.open()
	r.later(3 * time.Minute)
	r.did()
	open := make(chan struct{})
	r.pods[0].set(wire.PathClose, func(http.ResponseWriter, []byte) bool {
		select {
		case <-open:
		case <-time.After(2 * time.Second): // nobody goes on before this one has closed
		}
		r.later(6 * time.Second)
		return false
	})
	second := r.open()
	r.refused("browser_snapshot", of(first), cEnded) // it is being ended, and nothing is relayed for it
	close(open)
	r.m.beside.Wait()
	r.live(1)
	r.refused("browser_snapshot", of(first), cEnded)
	r.do("browser_snapshot", of(second))
	// and when this process stops, it waits for such an end
	r.later(3 * time.Minute)
	r.pods[1].set(wire.PathClose, func(http.ResponseWriter, []byte) bool { time.Sleep(100 * time.Millisecond); return false })
	r.pods[0].start()
	r.open()
	r.m.Close()
	r.live(0)
}

// leavesDuring opens a session and goes away while the pod is at path; the pod then answers as f says, or as usual.
func (r *rig) leavesDuring(p *fakePod, path string, f func(http.ResponseWriter, []byte) bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.set(path, func(w http.ResponseWriter, b []byte) bool { cancel(); return f != nil && f(w, b) })
	r.post(ctx, "browser_open", map[string]any{"url": alpha})
	p.set(path, nil)
}

// --- the pods (S4, N2, N3)

func TestAPodIsOnlyWhoItsListSaysItIs(t *testing.T) {
	address := map[string]any{"url": alpha}
	for name, list := range map[string]func([]Pod) []Pod{
		"another identity than the list has": func(l []Pod) []Pod { l[0].ID = "uid-of-the-api"; return l },
		"one identity twice":                 func(l []Pod) []Pod { return []Pod{l[0], l[0]} },
		"one identity at two addresses":      func(l []Pod) []Pod { l[1].ID = l[0].ID; return l },
		"no identity":                        func(l []Pod) []Pod { l[0].ID = ""; return l[:1] },
	} {
		r := newRig(t, options{})
		r.list = func(l []Pod) []Pod {
			if name == "another identity than the list has" {
				l = l[:1]
			}
			return list(l)
		}
		r.refused("browser_open", address, cCapacity)
		r.expect(name)
		if m := r.metrics(); name != "no identity" && strings.Contains(m, `pods_refused_total{reason="stranger"} 0`) && strings.Contains(m, `pods_refused_total{reason="twice"} 0`) {
			t.Errorf("%s is not counted:\n%s", name, m)
		}
	}
	// the others are used
	r := newRig(t, options{pods: 3})
	r.list = func(l []Pod) []Pod {
		return []Pod{l[0], l[0], l[1], {ID: "uid-of-the-api", Addr: l[2].Addr, State: wire.Fresh}}
	}
	r.open()
	r.expect("the one that is in order", "register", "pod2 claim", "window(new page)", "pod2 open", "window closed")
}

func TestThePodsAreNotAskedForACallThatIsRefusedAnyway(t *testing.T) {
	r := newRig(t, options{tenants: "tenants: {acme: {enabled: true, memberDailySessions: 2}}"})
	r.do("browser_close", of(r.open()))
	s := r.open()
	asked := r.pods[0].asked
	r.do("browser_snapshot", of(s))
	r.refused("browser_open", map[string]any{"url": alpha}, cQuota)
	r.m.today.member = map[owner]int{}
	r.refused("browser_open", map[string]any{"url": alpha}, cBusy)
	if r.pods[0].asked != asked {
		t.Errorf("asked %d times more", r.pods[0].asked-asked)
	}
}

type panics struct{ http.RoundTripper }

func (panics) RoundTrip(*http.Request) (*http.Response, error) { panic("while asking a pod") }

func TestAPanicWhileThePodsAreAskedDoesNotEndTheProcess(t *testing.T) {
	r := newRig(t, options{})
	addrs := []string{"127.0.0.1:1", "127.0.0.1:2"}
	for name, pods := range map[string]Pods{"the static list": &Static{Addrs: addrs}, "the manager": ids(addrs)} {
		r.m.cfg.Pods = pods
		was := client.Transport
		client.Transport = panics{}
		a := r.call("acme", "ann", "browser_open", map[string]any{"url": alpha})
		client.Transport = was
		if a.Code != string(cInternal) {
			t.Errorf("%s: %s", name, a.Raw)
		}
	}
	if !strings.Contains(r.metrics(), "panics_total 2\n") || !strings.Contains(r.log.String(), "RoundTrip") {
		t.Errorf("%s\n%s", r.metrics(), r.log)
	}
}

// ids is a list that names its pods without asking them, as the one of Kubernetes will.
type ids []string

func (l ids) List(context.Context) (out []Pod, _ error) {
	for i, a := range l {
		out = append(out, Pod{ID: fmt.Sprint("uid-0000", i), Addr: a, State: wire.Fresh})
	}
	return out, nil
}
func (ids) Retire(context.Context, Pod) error { return nil }

// --- mistakes of our own (N1, N4), and of the operator (N5)

func TestAPanicWhileTheWindowIsOpenClosesIt(t *testing.T) {
	r := newRig(t, options{})
	s := r.open()
	r.did()
	signer := r.m.cfg.Signer
	r.m.cfg.Signer = &wire.Signer{} // a key that signs nothing: it panics
	r.refused("browser_scroll", of(s), cInternal)
	r.m.cfg.Signer = signer
	r.expect("in the open window", "window(same page)", "window closed", "finish", "retire")
	r.live(0)
}

func TestASessionThatCannotBeEndedInOrderCountsAsTheMostAndIsStillGivenBack(t *testing.T) {
	r := newRig(t, options{})
	s := r.open()
	r.did()
	proxy := r.m.proxy
	r.m.sessions[s].lease.registration = ""
	r.m.proxy = nil // what the end asks of the proxy goes wrong
	r.call("acme", "ann", "browser_close", of(s))
	r.m.proxy = proxy
	r.expect("the pod is given back", "pod1 close", "retire")
	if got := r.m.today.tenant["acme"].bytes; got != sessionBytes {
		t.Errorf("%d bytes are counted", got)
	}
	r.refused("browser_snapshot", of(s), cEnded)
}

func TestAWrongKeyOfTheProxyIsNotTheEndOfASession(t *testing.T) {
	for _, c := range []string{"unauthorized", "bad_request", "bad_duration", "method_not_allowed"} {
		r := newRig(t, options{})
		s := r.open()
		r.did()
		r.refuse["window(new page)"] = func(w http.ResponseWriter) bool { http.Error(w, c, 401); return true }
		r.refused("browser_navigate", of(s, "url", alpha), cProxy)
		if e := r.did(); slices.Contains(e, "register") {
			t.Errorf("%s: a new session was opened: %v", c, e)
		}
	}
	for _, c := range []string{"expired", "limit_session_requests", "limit_session_bytes", "no_such_session"} {
		r := newRig(t, options{})
		s := r.open()
		r.refuse["window(same page)"] = func(w http.ResponseWriter) bool { http.Error(w, c, 410); return true }
		r.refused("browser_scroll", of(s), cEnded)
	}
}

// --- the form of an address (D2), and an extract in parts (D1)

func TestTheFormOfAnAddressIsJudgedBeforeASessionIsSpentOnIt(t *testing.T) {
	r := newRig(t, options{})
	for in, form := range map[string]string{
		"https://例子.测试/路径?查=询":       "https://xn--fsqu00a.xn--0zwm56d/%E8%B7%AF%E5%BE%84?%E6%9F%A5=%E8%AF%A2",
		"https://alpha.test/a b":     "https://alpha.test/a%20b",
		"https://user@alpha.test/[1": "https://alpha.test/%5B1",
		" https://alpha.test/":       "https://alpha.test/",
		// what net/url would open is /a/b%7Cc, and /x/../admin%7C
		"https://alpha.test/a%2Fb|c":         "https://alpha.test/a%2Fb%7Cc",
		"https://alpha.test/x%2F..%2Fadmin|": "https://alpha.test/x%2F..%2Fadmin%7C",
		"ftp://alpha.test/":                  "",
	} {
		a := r.refused("browser_open", map[string]any{"url": in}, cBadAddress)
		if _, got, has := strings.Cut(a.Text, "Ask for this form instead:\n"); has != (form != "") || got != form {
			t.Errorf("%q: %q, want %q", in, got, form)
		}
	}
	r.refused("browser_open", map[string]any{"url": "https://10.0.0.1/"}, cNotAllowed)
	r.expect("nobody was asked anything")
	if n := r.m.today.member[owner{"acme", "ann"}]; n != 0 || r.pods[0].asked != 0 {
		t.Errorf("%d sessions counted, the pods asked %d times", n, r.pods[0].asked)
	}
	s := sessionIn(t, r.do("browser_open", map[string]any{"url": "HTTPS://Alpha.test:443"}))
	if b := r.pods[0].bodies[wire.PathOpen]; b != `{"url":"https://alpha.test/"}` { // what was judged is what is sent
		t.Errorf("%s", b)
	}
	r.did()
	r.refused("browser_navigate", of(s, "url", "https://alpha.test/中"), cBadAddress)
	r.expect("nor for a navigation")
}

func TestAnExtractIsReadInPartsAsWebFetch(t *testing.T) {
	r := newRig(t, options{})
	s := r.open()
	text := "Start [e5] " + strings.Repeat("界", 9000) + " end"
	q, _ := json.Marshal(text)
	for _, p := range r.pods {
		p.set(wire.PathExtract, answers(`{"url":"https://alpha.test/long","title":"Long","generation":1,"text":`+string(q)+`}`))
	}
	whole := prose(text)
	var got strings.Builder
	r.did()
	for offset, n := 0, 0; ; n++ {
		a := r.call("acme", "ann", "browser_extract", of(s, "offset", offset))
		if a.IsError || n > 5 {
			t.Fatalf("offset %d: %.300s", offset, a.Raw)
		}
		if err := conforms(extractSchema(), any(a.Structured)); err != nil {
			t.Fatalf("offset %d: %v", offset, err)
		}
		c := a.Structured["citations"].([]any)[0].(map[string]any)
		part := c["text"].(string)
		start, end := int(c["start"].(float64)), int(c["end"].(float64))
		if start != offset || end != start+len(part) || len(part) > 12288 || int(c["total"].(float64)) != len(whole) {
			t.Errorf("offset %d: %d to %d of %v, %d bytes", offset, start, end, c["total"], len(part))
		}
		got.WriteString(part)
		next, more := c["nextOffset"].(float64)
		head := fmt.Sprintf("[1] Long (rendered; bytes %d–%d of %d", start, end, len(whole))
		if more {
			head += fmt.Sprintf("; the rest: browser_extract with offset %d)", int(next))
		} else {
			head += ")"
		}
		if c["truncated"] != more || !strings.HasPrefix(a.Text, head+"\n\n"+part) {
			t.Errorf("offset %d: truncated %v, next %v, %.120q", offset, c["truncated"], next, a.Text)
		}
		if !more {
			break
		}
		offset = int(next)
	}
	if got.String() != whole {
		t.Error("the parts are not the whole")
	}
	r.expect("each part is a reading of its own", "pod1 extract", "pod1 extract", "pod1 extract")
	// inside a character it goes on to the next one; past the end there is nothing, and it says so
	a := r.call("acme", "ann", "browser_extract", of(s, "offset", 17))
	if c := a.Structured["citations"].([]any)[0].(map[string]any); c["start"] != 18.0 || !strings.HasPrefix(c["text"].(string), "界") {
		t.Errorf("start %v", c["start"])
	}
	a = r.call("acme", "ann", "browser_extract", of(s, "offset", 1_000_000))
	if c := a.Structured["citations"].([]any)[0].(map[string]any); c["text"] != "" || c["notice"] != "offset_past_end" || c["nextOffset"] != nil || c["truncated"] != false {
		t.Errorf("past the end: %v", c)
	}
	for _, bad := range []any{-1, 1.5, "5", nil} {
		r.refused("browser_extract", of(s, "offset", bad), cArguments)
	}
}
