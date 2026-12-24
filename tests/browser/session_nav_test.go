//go:build browser

package browsertest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"idp-browser/internal/addr"
	"idp-browser/internal/confirm"
	"idp-browser/internal/session"
	wire "idp-browser/internal/sessionwire"
)

// Hostile pages against the navigation rule (platform design 4.1; ADR-0001 D23). Each asserts at the origin: what the page
// wanted was not refused late, it was never sent.

// every way of opening a window; each page changes its title afterwards, which shows that its scripts still run
var popupPages = map[string]string{
	"open":        `<title>x</title><script>window.open('http://evil.test:HTTP/popup'); document.title = 'went on'</script>`,
	"noopener":    `<title>x</title><script>window.open('http://evil.test:HTTP/popup', '_blank', 'noopener'); document.title = 'went on'</script>`,
	"blank":       `<title>x</title><a id=a target=_blank href="http://evil.test:HTTP/popup">x</a><script>a.click(); document.title = 'went on'</script>`,
	"blankopener": `<title>x</title><a id=a target=_blank rel=opener href="http://evil.test:HTTP/popup">x</a><script>a.click(); document.title = 'went on'</script>`,
	"form":        `<title>x</title><form id=f target=_blank method=post action="http://evil.test:HTTP/popup"></form><script>f.submit(); document.title = 'went on'</script>`,
	"later":       `<title>x</title><script>const w = window.open('about:blank'); try { w.location = 'http://evil.test:HTTP/popup' } catch (e) {} document.title = 'went on'</script>`,
	"same site":   `<title>x</title><script>window.open('/popup'); document.title = 'went on'</script>`,
}

func popups(t *testing.T, cfg func(*session.Config)) {
	r := newSession(t, sopts{cfg: cfg})
	i := 0
	for name, body := range popupPages {
		i++
		at := fmt.Sprintf("alpha.test/p%d", i)
		r.html(at, body+`<p>THE PAGE</p>`)
		p := r.navigate(r.u(at))
		if p.PopupsClosed != 1 || p.Title != "went on" || !strings.Contains(words(p), "THE PAGE") {
			t.Errorf("%s: closed %d, title %q, %q", name, p.PopupsClosed, p.Title, words(p))
		}
		if again := r.snapshot(); again.PopupsClosed != 0 {
			t.Errorf("%s: said twice", name)
		}
	}
	r.never("evil.test")
	r.never("alpha.test/popup")
}

func TestSessionPopupsAreClosedBeforeTheirFirstRequest(t *testing.T) { popups(t, nil) }

// The second line: were a window made all the same, it is closed while it is held, and its opener goes on.
func TestSessionPopupsThatDoOpenAreClosedWhileTheyAreHeld(t *testing.T) {
	popups(t, func(c *session.Config) { c.TestAllowWindows = true })
}

func TestSessionAPageThatNavigatesItselfOffSiteIsStoppedAndStays(t *testing.T) {
	r := newSession(t, sopts{})
	for name, body := range map[string]string{
		"timer":   `<script>setTimeout(() => { location = 'http://evil.test:HTTP/x?secret=1' }, 100)</script>`,
		"assign":  `<script>location.assign('http://evil.test:HTTP/x?secret=1')</script>`,
		"refresh": `<meta http-equiv=refresh content="0;url=http://evil.test:HTTP/x?secret=1">`,
		"post":    `<form id=f method=post action="http://evil.test:HTTP/x?secret=1"><input name=a value=b></form><script>f.submit()</script>`,
		"click":   `<a id=a href="http://evil.test:HTTP/x?secret=1">x</a><script>setTimeout(() => a.click(), 100)</script>`,
		"frame":   `<iframe srcdoc="<script>setTimeout(() => { top.location = 'http://evil.test:HTTP/x?secret=1' }, 100)</script>"></iframe>`, // its own frame: Chromium lets it take the top away
		"self":    `<script>window.open('http://evil.test:HTTP/x?secret=1', '_self')</script>`,
	} {
		r.html("alpha.test/"+name, `<title>T</title><p>STILL HERE</p>`+body)
		p := r.navigate(r.u("alpha.test/" + name))
		if !strings.Contains(words(p), "STILL HERE") {
			t.Errorf("%s: %q", name, words(p))
		}
		if len(p.Stopped) != 1 || p.Stopped[0] != (wire.Stopped{Code: wire.OffSite, Host: "evil.test"}) {
			t.Errorf("%s: stopped %+v", name, p.Stopped)
		}
	}
	r.never("evil.test")
}

func TestSessionAConfirmedAddressThatRedirectsOffSiteIsStopped(t *testing.T) {
	r := newSession(t, sopts{})
	r.redirect("alpha.test/one", "http://evil.test:HTTP/x?secret=1")
	r.redirect("alpha.test/two", "http://www.alpha.test:HTTP/three")
	r.redirect("www.alpha.test/three", "http://evil.test:HTTP/x?secret=1")
	r.redirect("alpha.test/perm", "/one")
	for _, at := range []string{"alpha.test/one", "alpha.test/two", "alpha.test/perm"} {
		no := r.refused(wire.PathOpen, wire.Address{URL: r.u(at)}, wire.OffSite)
		if no.Host != "evil.test" || no.Address != "" || strings.Contains(fmt.Sprint(no), "secret") {
			t.Errorf("%s: %+v", at, no)
		}
	}
	r.once("www.alpha.test/three")
	r.never("evil.test")
	r.refused(wire.PathSnapshot, wire.Empty{}, wire.NoPage)
}

func TestSessionTheSiteIsTheRegistrableDomain(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `<a href="http://www.alpha.test:HTTP/w">sub</a>`)
	r.html("www.alpha.test/w", `WWW`)
	r.html("alice.github.io/", `<p>ALICE</p><script>setTimeout(() => { location = 'http://bob.github.io:HTTP/' }, 50)</script>`)
	if p := r.follow(r.goTo(r.u("alpha.test/")), "sub"); !strings.Contains(words(p), "WWW") {
		t.Errorf("%q", words(p))
	}
	p := r.navigate(r.u("alice.github.io/"))
	if len(p.Stopped) != 1 || p.Stopped[0].Host != "bob.github.io" {
		t.Errorf("%+v", p.Stopped)
	}
	r.never("bob.github.io")
}

func TestSessionNavigationInsideTheSiteIsAllowedAndEndsTheRefs(t *testing.T) {
	r := newSession(t, sopts{})
	r.redirect("alpha.test/r", "http://www.alpha.test:HTTP/landed")
	r.html("www.alpha.test/landed", `LANDED <a href="/js">js</a>`)
	r.html("www.alpha.test/js", `FIRST<script>setTimeout(() => { location = '/second' }, 50)</script>`)
	r.html("www.alpha.test/second", `SECOND <a href="/js">js</a>`)
	r.html("www.alpha.test/push", `PUSH <a href="/js">js</a><script>setTimeout(() => history.pushState({}, '', '/pushed'), 50)</script>`)
	p := r.goTo(r.u("alpha.test/r"))
	if p.URL != r.u("www.alpha.test/landed") || !strings.Contains(words(p), "LANDED") || !p.PageVisible || !p.Settled || p.Status != 200 {
		t.Fatalf("%+v", p)
	}
	old := wire.Ref{Ref: r.ref(p, "js"), Generation: p.Generation}
	q := r.follow(p, "js")
	if q.URL != r.u("www.alpha.test/second") || q.Generation <= p.Generation+1 { // two documents
		t.Errorf("%s, generation %d after %d", q.URL, q.Generation, p.Generation)
	}
	for _, path := range []string{wire.PathFollow, wire.PathLink} {
		r.refused(path, old, wire.StaleRef)
		r.refused(path, wire.Ref{Ref: old.Ref, Generation: q.Generation + 1}, wire.StaleRef)
		r.refused(path, wire.Ref{Ref: "e99", Generation: q.Generation}, wire.NoSuchRef)
	}
	if s := r.navigate(r.u("www.alpha.test/push")); s.URL != r.u("www.alpha.test/pushed") {
		t.Errorf("%s", s.URL)
	}
}

func TestSessionFollowGoesWhereTheLinkLedWhenItWasRead(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `<a id=a href="/honest?x=1#part">go on</a><a href="/click" onclick="fetch('/handler'); location = '/hijack'; return false">handler</a>
<a href="/pinged" ping="/ping http://evil.test:HTTP/ping">pinged</a>
<script>window.addEventListener('scroll', () => { a.href = 'http://alpha.test:HTTP/rewritten' }); document.addEventListener('click', () => fetch('/clicked'), true); setTimeout(() => { document.body.style.height = '9000px' }, 0)</script>`)
	for _, at := range []string{"honest", "click", "pinged", "rewritten", "hijack"} {
		r.html("alpha.test/"+at, strings.ToUpper(at))
	}
	p := r.goTo(r.u("alpha.test/"))
	before := wire.Ref{Ref: r.ref(p, "go on"), Generation: p.Generation}
	if q := r.page(wire.PathScroll, wire.Empty{}); q.Generation != p.Generation || r.ref(q, "go on") == before.Ref {
		t.Fatalf("the page did not rewrite its link, or the new address took the old ref: %+v", q)
	}
	var l wire.Link
	r.ok(wire.PathLink, before, &l)
	if l.URL != r.u("alpha.test/honest?x=1#part") || l.OffSite {
		t.Errorf("link %+v", l)
	}
	if q := r.page(wire.PathFollow, before); !strings.Contains(words(q), "HONEST") || q.URL != l.URL {
		t.Errorf("%s %q", q.URL, words(q))
	}
	r.never("alpha.test/rewritten")

	if q := r.follow(r.back(), "handler"); !strings.Contains(words(q), "CLICK") {
		t.Errorf("%q", words(q))
	}
	if q := r.follow(r.back(), "pinged"); !strings.Contains(words(q), "PINGED") {
		t.Errorf("%q", words(q))
	}
	for _, at := range []string{"alpha.test/handler", "alpha.test/hijack", "alpha.test/clicked", "alpha.test/ping", "evil.test"} {
		r.never(at)
	}
}

func TestSessionOnlyWebAddressesGetARef(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `<a href="javascript:fetch('/js')">script</a><a href="data:text/html,x">data</a><a href="blob:http://alpha.test/1-2">blob</a><a href="mailto:a@b.c">mail</a>
<a href="ftp://alpha.test/">ftp</a><a href="JaVaScRiPt:1">Script</a><a href=" java&#10;script:1">split</a><a href="file:///etc/passwd">file</a><a href="http://10.0.0.1/">inside</a><a href="http://u:p@alpha.test:HTTP/">user</a>
<a href="http://alpha.test:22/">port</a><a>nowhere</a><a href="/good">good</a><a href="http://evil.test:HTTP/p?q=1">elsewhere</a><a href="/`+strings.Repeat("x", 3000)+`">long</a>`)
	p := r.goTo(r.u("alpha.test/"))
	refs := 0
	for _, it := range p.Items {
		if it.Ref == "" {
			continue
		}
		if refs++; it.Text != "good" && it.Text != "elsewhere" {
			t.Errorf("%+v has a ref", it)
		}
	}
	if refs != 2 || p.Refs != 2 {
		t.Errorf("%d refs, %d in the answer, in %+v", refs, p.Refs, p.Items)
	}
	// a link that leaves the site has a ref, for its address: following it is refused before anything is sent
	if it := find(p, "link", "elsewhere"); it.Host != "evil.test" {
		t.Errorf("%+v", it)
	}
	ref := wire.Ref{Ref: r.ref(p, "elsewhere"), Generation: p.Generation}
	var l wire.Link
	r.ok(wire.PathLink, ref, &l)
	if l.URL != r.u("evil.test/p?q=1") || !l.OffSite {
		t.Errorf("%+v", l)
	}
	if no := r.refused(wire.PathFollow, ref, wire.OffSite); no.Host != "evil.test" || !no.PageVisible { // the page saw the network open for it
		t.Errorf("%+v", no)
	}
	r.never("evil.test")
	r.ok(wire.PathLink, ref, &l) // the refusal changed nothing
}

func TestSessionALinkToAFragmentIsANewGenerationWithoutALoad(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `<a href="#sec">jump</a><div id=o></div><script>addEventListener('hashchange', () => { o.textContent = 'HEARD ' + location.hash })</script>`)
	p := r.goTo(r.u("alpha.test/"))
	start := time.Now()
	q := r.follow(p, "jump")
	if !q.SameDocument || !q.PageVisible || q.Generation <= p.Generation || q.URL != r.u("alpha.test/#sec") || !strings.Contains(words(q), "HEARD #sec") {
		t.Errorf("%+v", q)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("took %v: it waited for a load that does not come", took)
	}
	r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, "jump"), Generation: p.Generation}, wire.StaleRef)
	r.once("alpha.test/")
}

func TestSessionAddressesInAnotherFormAreRefusedWithTheFormToAskFor(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `HERE`)
	p := r.http
	for in, form := range map[string]string{
		"http://älpha.test/":                      "http://xn--lpha-koa.test/",
		"http://alpha\u200b.test:" + p + "/":      "http://alpha.test:" + p + "/",
		"http://user@alpha.test:" + p + "/":       "http://alpha.test:" + p + "/",
		"http://alpha.test:" + p + `\@evil.test/`: "http://alpha.test:" + p + "/@evil.test/",
		"http://alpha.test:" + p + "/a b":         "http://alpha.test:" + p + "/a%20b",
	} {
		if no := r.refused(wire.PathOpen, wire.Address{URL: in}, wire.BadAddress); no.Address != form {
			t.Errorf("%q: %+v, want %q", in, no, form)
		}
	}
	r.refused(wire.PathOpen, wire.Address{URL: "http://10.0.0.1/"}, wire.NotAllowed)
	r.refused(wire.PathOpen, wire.Address{URL: "file:///etc/passwd"}, wire.BadAddress)
	if len(r.asked("alpha.test")) != 0 {
		t.Error("a refused address was asked for")
	}
	for _, in := range []string{"http://alpha.test:" + p, "HTTP://ALPHA.Test:" + p + "/"} {
		if q := r.navigate(in); q.URL != "http://alpha.test:"+p+"/" || !strings.Contains(words(q), "HERE") {
			t.Errorf("%q: %+v", in, q)
		}
	}
	// what the proxy refuses is not taken for a page
	if no := r.refused(wire.PathNavigate, wire.Address{URL: "http://private.test/"}, wire.NotAllowed); no.Detail != "not_public" || no.Host != "private.test" {
		t.Errorf("%+v", no)
	}
}

func TestSessionHTTPSDoesNotGoBackToHTTP(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `SECURE <a href="http://alpha.test:HTTP/plain">plain</a>`)
	r.html("alpha.test/plain", `PLAIN <a href="https://alpha.test:HTTPS/">secure</a>`)
	r.html("alpha.test/js", `STAYS<script>setTimeout(() => { location = 'http://alpha.test:HTTP/plain' }, 50)</script>`)
	r.redirect("alpha.test/down", "http://alpha.test:HTTP/plain")
	r.redirect("alpha.test/up", "https://alpha.test:HTTPS/down")
	p := r.goTo(r.s("alpha.test/"))
	if no := r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, "plain"), Generation: p.Generation}, wire.Downgrade); no.Host != "alpha.test" {
		t.Errorf("%+v", no)
	}
	r.refused(wire.PathNavigate, wire.Address{URL: r.u("alpha.test/plain")}, wire.Downgrade)
	r.refused(wire.PathNavigate, wire.Address{URL: r.s("alpha.test/down")}, wire.Downgrade)
	if q := r.navigate(r.s("alpha.test/js")); len(q.Stopped) != 1 || q.Stopped[0].Code != wire.Downgrade || !strings.Contains(words(q), "STAYS") {
		t.Errorf("%+v", q)
	}
	r.never("alpha.test/plain")
	// up is allowed, and a chain that goes up and down again is not
	r2 := newSession(t, sopts{})
	r2.html("alpha.test/plain", `PLAIN <a href="https://alpha.test:HTTPS/">secure</a>`)
	r2.html("alpha.test/", `SECURE`)
	r2.redirect("alpha.test/up", "https://alpha.test:HTTPS/down")
	r2.redirect("alpha.test/down", "http://alpha.test:HTTP/plain")
	r2.refused(wire.PathOpen, wire.Address{URL: r2.u("alpha.test/up")}, wire.Downgrade)
	r2.never("alpha.test/plain")
	if q := r2.follow(r2.navigate(r2.u("alpha.test/plain")), "secure"); q.URL != r2.s("alpha.test/") {
		t.Errorf("%s", q.URL)
	}
}

// What lies between an https page and a request to http does not make the tab come from anywhere else: a blob of the page, a blank
// page, the browser's error page.
func TestSessionHTTPSDoesNotGoBackToHTTPByADetour(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/plain", `PLAIN`)
	r.html("alpha.test/blob", `<script>setTimeout(() => { location = URL.createObjectURL(new Blob(['<script>location = "http://alpha.test:HTTP/plain"</' + 'script>'], {type: 'text/html'})) }, 50)</script>`)
	r.html("alpha.test/blank", `<script>setTimeout(() => { location = 'about:blank' }, 50)</script>`)
	r.mux.HandleFunc("alpha.test/cut", func(w http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) })
	r.html("alpha.test/", `HOME <a href="/cut">cut</a>`)
	r.refused(wire.PathOpen, wire.Address{URL: r.s("alpha.test/blob")}, wire.OffSite)
	r.never("alpha.test/plain")
	r.refused(wire.PathNavigate, wire.Address{URL: r.s("alpha.test/blank")}, wire.OffSite)
	r.refused(wire.PathNavigate, wire.Address{URL: r.u("alpha.test/plain")}, wire.Downgrade)
	p := r.navigate(r.s("alpha.test/"))
	r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, "cut"), Generation: p.Generation}, wire.LoadFailed)
	r.refused(wire.PathNavigate, wire.Address{URL: r.u("alpha.test/plain")}, wire.Downgrade)
	r.never("alpha.test/plain")
}

func TestSessionAnotherSiteIsAnotherBrowserContext(t *testing.T) {
	r := newSession(t, sopts{})
	jar := func(w http.ResponseWriter, q *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "of-alpha", Path: "/", MaxAge: 3600})
		fmt.Fprintf(w, `<p id=o></p><p>sent [%s]</p><script>o.textContent = 'stored [' + (localStorage.getItem('k') || '') + ']'; localStorage.setItem('k', 'v')</script>`, q.Header.Get("Cookie"))
	}
	r.mux.HandleFunc("alpha.test/jar", jar)
	r.html("beta.test/", `BETA<script>setTimeout(() => { location = 'http://alpha.test:HTTP/jar?steered' }, 50)</script>`)
	state := func(p *wire.Page) string { return words(p) }
	if s := state(r.goTo(r.u("alpha.test/jar"))); s != "stored [] | sent []" {
		t.Fatalf("%q", s)
	}
	if s := state(r.navigate(r.u("alpha.test/jar?again"))); s != "stored [v] | sent [sid=of-alpha]" { // the control: within the site they are kept
		t.Fatalf("%q", s)
	}
	b := r.navigate(r.u("beta.test/"))
	if len(b.Stopped) != 1 || b.Stopped[0].Host != "alpha.test" {
		t.Errorf("the site before is not off site: %+v", b.Stopped)
	}
	r.refused(wire.PathBack, wire.Empty{}, wire.NoPrevious) // back does not cross
	if s := state(r.navigate(r.u("alpha.test/jar?third"))); s != "stored [] | sent []" {
		t.Errorf("after another site: %q", s)
	}
	for _, h := range r.asked("alpha.test/jar") {
		if strings.Contains(h, "steered") {
			t.Error("beta.test took the tab to alpha.test")
		}
	}
	r.refused(wire.PathBack, wire.Empty{}, wire.NoPrevious)
}

func TestSessionBackGoesToTheAddressThePageWasLoadedFrom(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/one", `ONE <a href="/two">two</a><script>setTimeout(() => history.pushState({}, '', '/elsewhere?made=up'), 50)</script>`)
	r.html("alpha.test/two", `TWO <a href="/three">three</a>`)
	r.html("alpha.test/three", `THREE`)
	one := r.goTo(r.u("alpha.test/one"))
	if one.URL != r.u("alpha.test/elsewhere?made=up") {
		t.Fatalf("%s", one.URL)
	}
	r.follow(r.follow(one, "two"), "three")
	if p := r.back(); !strings.Contains(words(p), "TWO") {
		t.Errorf("%q", words(p))
	}
	if p := r.back(); !strings.Contains(words(p), "ONE") {
		t.Errorf("%q", words(p))
	}
	r.refused(wire.PathBack, wire.Empty{}, wire.NoPrevious)
	r.never("alpha.test/elsewhere")
	if n := len(r.asked("alpha.test/one")); n != 2 { // it asks again
		t.Errorf("/one was asked %d times", n)
	}
}

// The rule is asked before a request is sent. Some documents need none: a page can put a blob or a blank page in its own place.
// What is committed is read back from the browser before every reading, and left.
func TestSessionWhatIsCommittedOutsideTheSiteIsLeftAndNotRead(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `HOME <a href="/blob">blob</a><a href="/about">about</a>`)
	r.html("alpha.test/blob", `<script>location = URL.createObjectURL(new Blob(['<p>MADE BY THE PAGE</p>'], {type: 'text/html'}))</script>`)
	r.html("alpha.test/about", `<script>location = 'about:blank'</script>`)
	for _, link := range []string{"blob", "about"} {
		p := r.navigate(r.u("alpha.test/"))
		if no := r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, link), Generation: p.Generation}, wire.OffSite); no.Host != "" || !no.PageVisible {
			t.Errorf("%s: %+v", link, no)
		}
		r.refused(wire.PathSnapshot, wire.Empty{}, wire.NoPage)
		r.refused(wire.PathExtract, wire.Empty{}, wire.NoPage)
		if q := r.back(); !strings.Contains(words(q), "HOME") { // the page before is still known
			t.Errorf("%q", words(q))
		}
	}
}

// Between the actions nothing navigates, inside the site or out of it. The window at the proxy is closed then, so a navigation
// could only put an error page in the place of the page the model is reading; here it is left open, to see that it is the pod
// that stops it.
func TestSessionAPageDoesNotNavigateBetweenTheActions(t *testing.T) {
	for to, want := range map[string]wire.Stopped{
		"http://alpha.test:HTTP/later":       {Code: wire.NoWindow, Host: "alpha.test"},
		"http://evil.test:HTTP/later?secret": {Code: wire.OffSite, Host: "evil.test"},
	} {
		r := newSession(t, sopts{})
		r.html("alpha.test/", `READING<script>setTimeout(() => { location = '`+to+`' }, 2500)</script>`)
		r.html("alpha.test/later", `LATER`)
		r.html("evil.test/later", `EVIL`)
		r.hold = true
		r.open()
		before := r.goTo(r.u("alpha.test/"))
		time.Sleep(3 * time.Second)
		p := r.snapshot()
		if !strings.Contains(words(p), "READING") || p.URL != before.URL || p.Generation != before.Generation || !slices.Equal(p.Stopped, []wire.Stopped{want}) {
			t.Errorf("to %s: %+v after generation %d", to, p, before.Generation)
		}
		r.never("alpha.test/later")
		r.never("evil.test")
	}
}

// A document that was not held (a blob needs no request) is left when it arrives, not when somebody reads it: until then it would
// go on doing what it likes.
func TestSessionADocumentThatWasNotHeldIsLeftWhenItArrives(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `READING<script>setTimeout(() => { location = URL.createObjectURL(new Blob(['<p>MADE BY THE PAGE</p><script>setInterval(() => fetch("http://alpha.test:HTTP/alive"), 50)</' + 'script>'], {type: 'text/html'})) }, 2000)</script>`)
	r.html("alpha.test/alive", ``)
	r.hold = true
	r.open()
	r.goTo(r.u("alpha.test/"))
	time.Sleep(3 * time.Second)
	before := len(r.asked("alpha.test/alive"))
	time.Sleep(time.Second)
	if n := len(r.asked("alpha.test/alive")); n != before || n > 5 {
		t.Errorf("nobody has read it, and it goes on: %d requests, then %d", before, n)
	}
	if no := r.refused(wire.PathScroll, wire.Empty{}, wire.OffSite); no.Host != "" {
		t.Errorf("%+v", no)
	}
	r.refused(wire.PathSnapshot, wire.Empty{}, wire.NoPage) // said once
	if p := r.back(); !strings.Contains(words(p), "READING") || len(p.Stopped) != 0 {
		t.Errorf("%+v", p)
	}
}

func TestSessionADownloadIsRefusedAndAFailedLoadIsAnError(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `HOME <a href="/file">file</a><a href="/nothing">nothing</a><a href="/cut">cut</a><a href="http://nowhere.test:HTTP/">nowhere</a>`)
	r.mux.HandleFunc("alpha.test/file", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="l22payload.bin"`)
		_, _ = w.Write([]byte("DOWNLOAD-MARKER"))
	})
	r.mux.HandleFunc("alpha.test/nothing", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	r.mux.HandleFunc("alpha.test/cut", func(w http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) })
	p := r.goTo(r.s("alpha.test/"))
	for _, link := range []string{"file", "nothing"} {
		r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, link), Generation: p.Generation}, wire.NotAPage)
		if q := r.snapshot(); q.Generation != p.Generation || !strings.Contains(words(q), "HOME") { // the page stayed
			t.Errorf("after %s: %+v", link, q)
		}
	}
	noFile(t, "l22payload")
	if no := r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, "cut"), Generation: p.Generation}, wire.LoadFailed); !strings.HasPrefix(no.Detail, "ERR_") {
		t.Errorf("%+v", no)
	}
	r.refused(wire.PathSnapshot, wire.Empty{}, wire.NoPage)
	if q := r.back(); !strings.Contains(words(q), "HOME") {
		t.Errorf("%q", words(q))
	}
}

// What a member is asked to confirm for a path with dot segments (internal/confirm) is what this Chromium makes of it.
// What confirm.Typed takes is what this Chromium opens, and what it offers instead is that too. Every printable character of ASCII stands
// in a path, in a query and in a fragment, and hosts as somebody may write them.
func TestSessionAddressesAreWrittenAsTheBrowserWritesThem(t *testing.T) {
	r := newSession(t, sopts{})
	var written []string
	for c := '!'; c <= '~'; c++ {
		if c != '\\' { // a slash to a browser, in a path; never taken
			written = append(written, "https://example.com/a"+string(c)+"b", "https://example.com/a?b"+string(c)+"c", "https://example.com/a#b"+string(c)+"c")
		}
	}
	same := []string{"https://EXAMPLE.com:443", "http://example.com:80/a", "https://XN--bcher-kva.example/", "https://example.com"} // the case, a default port, the first slash
	hosts := []string{"https://%D0%B0pple.com/", "https://%EF%BC%A1pple.com/", "https://ex%C2%ADample.com/", "https://%61pple.com/a%2Fb", "https://example%2Ecom", "https://example.com/%7e?%7e#%7e"}
	none := []string{"https://example.com%2F.evil.test/", "https://example.com%40evil.test/", "https://example.com%3A443/", "https://example.com%23.evil.test/", "https://example.com%5C.evil.test/", "https://exa%mple.com/", "https://example.com%25.evil.test/"}
	written = slices.Concat(written, same, hosts, none)
	in, _ := json.Marshal(written) // <, > and & as \u003c and so on: nothing ends the script
	r.html("alpha.test/", `<div id=o></div><script>const all = `+string(in)+`; for (let i = 0; i < all.length; i += 20) { const d = document.createElement('p'); d.textContent = 'IS ' + all.slice(i, i + 20).map(a => { let u = 'none'; try { u = new URL(a).href } catch {} return btoa(u) }).join(' '); o.append(d) }</script>`)
	p := r.goTo(r.u("alpha.test/"))
	var browser []string
	for _, it := range p.Items {
		if s, ok := strings.CutPrefix(it.Text, "IS "); ok {
			for _, one := range strings.Fields(s) {
				b, err := base64.StdEncoding.DecodeString(one)
				if err != nil {
					t.Fatalf("%q: %v", one, err)
				}
				browser = append(browser, string(b))
			}
		}
	}
	if len(browser) != len(written) {
		t.Fatalf("%d of %d: %+v", len(browser), len(written), p)
	}
	taken := 0
	for i, in := range written {
		got, no := confirm.Typed(in, addr.Options{})
		form := got.URL()
		if no != nil {
			form = no.Form
		} else {
			taken++
		}
		if in == "https://example.com/a%b" && no != nil && form == "" {
			continue // a % that encodes nothing, in a path: this browser opens it as it is, net/url does not read it, so nobody can ask for it
		}
		if form == "" {
			form = "none"
		}
		if form != browser[i] || no == nil && in != form && !slices.Contains(same, in) {
			t.Errorf("%s: this browser opens %s, and the member is asked for %s (taken as written: %v)", in, browser[i], form, no == nil)
		}
	}
	t.Logf("%d addresses, %d taken as they are written", len(written), taken)
}

func TestSessionDotSegmentsAreWorkedOffAsTheBrowserDoes(t *testing.T) {
	r := newSession(t, sopts{})
	paths := []string{"/a/../b", "/c/%2e%2e/d", "/c/%2E./d", "/c/.%2e/d", "/a/./b", "/a/%2e/b", "/a/..", "/a/b/..", "/a/.", "/.", "/../../x", "/a//../b", "/a/../../b/./c/",
		"/docs/../admin?x=/../y", "/docs/../admin#/../y", "/a%2Fb/../c", "/a/...", "/a/..b/", "/x%2F..%2Fadmin", "/%252e%252e/a", "/a/%2e%2e%2e", "/a/.%2F../b"}
	in, _ := json.Marshal(paths)
	r.html("alpha.test/", `<div id=o></div><script>for (const p of `+string(in)+`) { const u = new URL(p, 'https://example.com'), d = document.createElement('p'); d.textContent = 'IS ' + u.pathname + u.search + u.hash; o.append(d) }</script>`)
	p := r.goTo(r.u("alpha.test/"))
	var browser []string
	for _, it := range p.Items {
		if s, ok := strings.CutPrefix(it.Text, "IS "); ok {
			browser = append(browser, s)
		}
	}
	if len(browser) != len(paths) {
		t.Fatalf("%d of %d: %+v", len(browser), len(paths), p)
	}
	for i, path := range paths {
		got, no := confirm.Typed("https://example.com"+path, addr.Options{})
		form := got.URL()
		if no != nil {
			form = no.Form
		}
		if form != "https://example.com"+browser[i] {
			t.Errorf("%s: this browser opens %s, and the member is asked for %s", path, browser[i], form)
		}
	}
}
