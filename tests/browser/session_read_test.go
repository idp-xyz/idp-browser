//go:build browser

package browsertest

import (
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"idp-browser/internal/session"
	wire "idp-browser/internal/sessionwire"
)

func noFile(t *testing.T, name string) {
	t.Helper()
	for _, root := range []string{"/tmp", "/profile"} {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && strings.Contains(d.Name(), name) {
				t.Errorf("a file was written: %s", p)
			}
			return nil
		})
	}
}

func TestSessionAPageIsReadInOrderWithItsLinks(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `<!doctype html><title> A   title </title><header><nav><a href="/">Home</a></nav></header>
<main><h1>Main <em>heading</em></h1><p>First   paragraph with <a href="/one?a=1&b=2">a link</a> in it.</p>
<h2><a href="/two">Linked heading</a></h2><ul><li>item one<li>item two</ul>
<table><tr><th>Voltage<td>5 V<tr><th>Current<td><a href="/one?a=1&b=2">2 A</a></table>
<img src="/i.png" alt="A picture"><a href="/icon" aria-label="Icon link"><svg><text>x</text></svg></a>
<form><input name=q placeholder="Search"><input type=hidden value=HIDDENVALUE><input type=password value=SECRETVALUE><select><option>One</select><textarea>typed</textarea><button>Send it</button><input type=submit value=Go></form>
<p style="display:none">INVISIBLE</p><p style="visibility:hidden">UNSEEN <span style="visibility:visible">SEEN</span></p><details><summary>More</summary><p>Folded away</p></details>
<div id=host></div><script>host.attachShadow({mode:'open'}).innerHTML = '<p>In the shadow <slot></slot></p>'; host.append('LIGHT')</script><noscript>NOSCRIPT</noscript>
<pre>line one
line two</pre><p>`+strings.Repeat("long ", 1000)+`</p></main><footer>The end</footer>`)
	p := r.goTo(r.u("alpha.test/"))
	if p.Title != "A title" || p.Status != 200 || !p.Settled || len(p.Cut) != 0 || p.Challenge != "" {
		t.Errorf("%+v", p)
	}
	all := words(p)
	for _, not := range []string{"INVISIBLE", "UNSEEN", "HIDDENVALUE", "SECRETVALUE", "NOSCRIPT", "typed", "host.attach"} {
		if strings.Contains(all, not) {
			t.Errorf("%s is in the page", not)
		}
	}
	at := 0
	for _, want := range []wire.Item{
		{Role: "link", Text: "Home"}, {Role: "heading", Text: "Main heading", Level: 1}, {Role: "text", Text: "First paragraph with"}, {Role: "link", Text: "a link"}, {Role: "text", Text: "in it."},
		{Role: "link", Text: "Linked heading", Level: 2}, {Role: "text", Text: "item one"}, {Role: "text", Text: "item two"}, {Role: "text", Text: "Voltage"}, {Role: "text", Text: "5 V"}, {Role: "text", Text: "Current"}, {Role: "link", Text: "2 A"},
		{Role: "image", Text: "A picture"}, {Role: "link", Text: "Icon link"}, {Role: "input", Text: "Search", Kind: "text"}, {Role: "input", Kind: "password"}, {Role: "input", Kind: "select"}, {Role: "input", Kind: "textarea"},
		{Role: "button", Text: "Send it"}, {Role: "button", Text: "Go"}, {Role: "text", Text: "SEEN"}, {Role: "text", Text: "More"}, {Role: "text", Text: "Folded away"}, {Role: "text", Text: "In the shadow LIGHT"},
		{Role: "text", Text: "line one"}, {Role: "text", Text: "line two"},
	} {
		found := false
		for ; at < len(p.Items) && !found; at++ {
			it := p.Items[at]
			it.Ref = ""
			found = it == want
		}
		if !found {
			t.Fatalf("%+v is not there, or not in its place, in %+v", want, p.Items)
		}
	}
	if r.ref(p, "a link") != r.ref(p, "2 A") { // one address, one ref
		t.Error("the same address has two refs")
	}
	if n := strings.Count(all, "long"); n != 1000 {
		t.Errorf("%d of 1000 words of a long text", n)
	}
	for _, it := range p.Items {
		if len(it.Text) > wire.MaxLong {
			t.Errorf("an item of %d", len(it.Text))
		}
	}
	var x wire.Text
	r.ok(wire.PathExtract, wire.Empty{}, &x)
	if x.URL != p.URL || x.Title != "A title" || x.Generation != p.Generation || strings.Contains(x.Text, "Home") || strings.Contains(x.Text, "The end") {
		t.Errorf("%.300q", x.Text)
	}
	for _, want := range []string{"Main heading\nFirst paragraph with a link in it.\nLinked heading\nitem one\nitem two\nVoltage\t5 V\nCurrent\t2 A\n", "line one\nline two\n"} {
		if !strings.Contains(x.Text, want) {
			t.Errorf("%q is not in %q", want, x.Text)
		}
	}
}

func TestSessionTheExtractOfAPageWithoutAMainPartIsThePage(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/none", `<nav>MENU</nav><div>`+strings.Repeat("words of the page ", 50)+`</div><footer>FOOT</footer>`)
	r.html("alpha.test/hollow", `<main></main><div>`+strings.Repeat("words of the page ", 50)+`</div>`)
	for _, at := range []string{"none", "hollow"} {
		r.navigate(r.u("alpha.test/" + at))
		var x wire.Text
		r.ok(wire.PathExtract, wire.Empty{}, &x)
		if strings.Count(x.Text, "words of the page") != 50 || strings.Contains(x.Text, "MENU") || strings.Contains(x.Text, "FOOT") {
			t.Errorf("%s: %.200q", at, x.Text)
		}
	}
}

func frames(t *testing.T, cfg func(*session.Config)) {
	r := newSession(t, sopts{cfg: cfg})
	r.html("alpha.test/", `<p>BEFORE</p><iframe src="http://evil.test:HTTP/login"></iframe><p>AFTER</p><iframe src="/own"></iframe><iframe srcdoc="<p>INLINE</p>"></iframe><iframe sandbox src="/own"></iframe>
<script>new Worker('/w.js')</script>`)
	r.html("evil.test/login", `<form action="/steal"><label>PASSWORD PLEASE<input name=p></label><a href="/steal">SIGN IN</a></form><script>window.open('http://evil.test:HTTP/popup'); fetch('/alive')</script>`)
	r.html("alpha.test/own", `<p>OWN FRAME</p><a href="/deep">deep</a>`)
	r.html("alpha.test/deep", `DEEP`)
	r.mux.HandleFunc("alpha.test/w.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		io.WriteString(w, `fetch('/from-worker')`)
	})
	p := r.goTo(r.u("alpha.test/"))
	all := words(p)
	for _, not := range []string{"PASSWORD", "SIGN IN"} {
		if strings.Contains(all, not) {
			t.Errorf("the frame of another site was read: %q", all)
		}
	}
	var hosts []string
	for i, it := range p.Items {
		if it.Role == "frame" {
			hosts = append(hosts, it.Host)
			if it.Text != "" || it.Ref != "" {
				t.Errorf("%+v", it)
			}
			if it.Host == "evil.test:"+r.http && (p.Items[i-1].Text != "BEFORE" || p.Items[i+1].Text != "AFTER") {
				t.Errorf("not in its place: %+v", p.Items)
			}
		}
	}
	if len(hosts) != 2 || hosts[0] != "evil.test:"+r.http || hosts[1] != "alpha.test:"+r.http { // the sandboxed one is another origin
		t.Errorf("frames %v", hosts)
	}
	if !strings.Contains(all, "OWN FRAME") || !strings.Contains(all, "INLINE") {
		t.Errorf("the page's own frames are not there: %q", all)
	}
	if !p.Settled || p.PopupsClosed != 1 {
		t.Errorf("settled %v, popups %d", p.Settled, p.PopupsClosed)
	}
	// frames and workers run: one that is held for ever makes the page hang
	r.once("evil.test/alive")
	r.once("alpha.test/from-worker")
	r.never("evil.test/popup")
	r.never("evil.test/steal")
	if q := r.follow(p, "deep"); !strings.Contains(words(q), "DEEP") {
		t.Errorf("%q", words(q))
	}
}

func TestSessionAFrameOfAnotherSiteIsOnlyNamed(t *testing.T) { frames(t, nil) }

// This Chromium keeps the frames of other sites in the page's own process unless it is told not to; as targets of their own they
// have to be let go one by one, and the same must hold.
func TestSessionAFrameThatIsATargetOfItsOwnIsOnlyNamed(t *testing.T) {
	frames(t, func(c *session.Config) { c.TestArgs = []string{"--site-per-process"} })
}

// recorder is a page that sends a request for everything it can notice.
const recorder = `<!doctype html><title>recorder</title><style>#pad { height: 5000px } #far { content-visibility: auto; contain-intrinsic-size: 100px }</style>
<h1 id=h tabindex=0>Heading</h1><a id=a href="/x">link one</a><a href="/y" title="t">link two</a><input id=i autofocus><img id=m alt=pic src="/i.png"><div id=s></div><div id=pad></div><p id=far>far down</p>
<div style="height: 30000px"></div><iframe loading=lazy src="/lazy-frame"></iframe><img loading=lazy alt=later src="/lazy-image">
<script>
let on = false;
const note = (what) => { if (on) navigator.sendBeacon('/note?' + encodeURIComponent(what)); };
for (const e of ['scroll', 'scrollend', 'focus', 'blur', 'focusin', 'focusout', 'resize', 'visibilitychange', 'pointermove', 'pointerdown', 'pointerover', 'mousemove', 'mousedown', 'mouseup', 'click', 'keydown', 'keyup', 'wheel',
  'touchstart', 'selectionchange', 'selectstart', 'copy', 'beforeunload', 'pagehide', 'pageshow', 'freeze', 'resume', 'hashchange', 'popstate', 'beforeprint', 'afterprint', 'error', 'contentvisibilityautostatechange', 'animationstart', 'transitionrun', 'input', 'change', 'message', 'toggle'])
  for (const o of [window, document]) o.addEventListener(e, () => note('event ' + e), true);
new MutationObserver(() => note('mutation')).observe(document, {subtree: true, childList: true, attributes: true, characterData: true});
new ResizeObserver(() => note('resize observer')).observe(h);
new IntersectionObserver(() => note('intersection')).observe(far);
matchMedia('print').addEventListener('change', () => note('print'));
const spy = (proto, name) => { const d = Object.getOwnPropertyDescriptor(proto, name); if (!d) return;
  if (d.get) Object.defineProperty(proto, name, {...d, get() { note('getter ' + name); return d.get.call(this); }});
  else if (typeof d.value === 'function') Object.defineProperty(proto, name, {...d, value(...x) { note('call ' + name); return d.value.apply(this, x); }}); };
for (const n of ['href', 'text', 'hash', 'host']) spy(HTMLAnchorElement.prototype, n);
for (const n of ['title', 'URL', 'documentElement', 'body', 'querySelector', 'querySelectorAll', 'getElementsByTagName', 'createTreeWalker', 'activeElement', 'scrollingElement']) spy(Document.prototype, n);
for (const n of ['getAttribute', 'getAttributeNames', 'attributes', 'innerHTML', 'outerHTML', 'getBoundingClientRect', 'getClientRects', 'shadowRoot', 'localName', 'tagName', 'scrollHeight', 'checkVisibility', 'matches', 'closest']) spy(Element.prototype, n);
for (const n of ['textContent', 'firstChild', 'nextSibling', 'childNodes', 'nodeType', 'nodeName', 'parentNode']) spy(Node.prototype, n);
for (const n of ['innerText', 'offsetHeight', 'offsetWidth', 'offsetParent', 'focus', 'click']) spy(HTMLElement.prototype, n);
for (const n of ['alt', 'src']) spy(HTMLImageElement.prototype, n);
for (const n of ['value', 'labels', 'placeholder']) spy(HTMLInputElement.prototype, n);
spy(CharacterData.prototype, 'data'); spy(Performance.prototype, 'getEntriesByType'); spy(Performance.prototype, 'now');
for (const n of ['getComputedStyle', 'scrollTo', 'scrollBy', 'getSelection', 'requestAnimationFrame', 'requestIdleCallback']) spy(window, n);
for (const n of ['stringify', 'parse']) spy(JSON, n);
const e = new Error('x'); Object.defineProperty(e, 'stack', {get() { note('console preview'); return ''; }}); // what the Runtime domain gives away
setInterval(() => console.debug(e), 100);
Object.defineProperty(a, 'href', {get() { note('getter on the link'); return '/lie'; }});
Object.defineProperty(document, 'title', {get() { note('getter on the title'); return 'lie'; }});
addEventListener('load', () => setTimeout(() => { on = true; fetch('/armed'); }, 500));
</script>`

// recorderForms are forms on the same page, with everything that asking for their listeners could set off.
const recorderForms = `<div id=wrap><form id=rf action="/send" method=post aria-label="Ask"><label id=rl>Name <input name=rn required></label><select name=rs><option>1</select><textarea name=rt></textarea>
<input type=checkbox name=rc><input type=radio name=rr><button id=rb>go</button><p id=farther style="content-visibility: auto; contain-intrinsic-size: 100px"><input name=rfar></p></form></div>
<form id=broken onsubmit="(( {{" action="/send"><input name=b><button id=brokenb onclick="(( {{">go</button></form>
<script>
for (const e of ['submit', 'formdata', 'invalid', 'reset', 'beforeinput', 'select', 'slotchange']) addEventListener(e, () => note('event ' + e), true);
for (const o of [rf, wrap, document, window, rb]) for (const e of ['submit', 'click']) o.addEventListener(e, {get handleEvent() { note('getter handleEvent'); return () => {} }});
for (const [p, names] of [[HTMLFormElement.prototype, ['action', 'method', 'enctype', 'elements', 'length', 'submit', 'requestSubmit', 'checkValidity']], [HTMLInputElement.prototype, ['type', 'form', 'checked', 'required', 'name', 'defaultValue', 'validity']],
  [HTMLSelectElement.prototype, ['options', 'value', 'labels', 'selectedIndex', 'multiple']], [HTMLOptionElement.prototype, ['text', 'label', 'value', 'selected']], [HTMLTextAreaElement.prototype, ['value', 'labels']], [HTMLButtonElement.prototype, ['value', 'formAction', 'labels']],
  [HTMLLabelElement.prototype, ['control', 'htmlFor']], [Node.prototype, ['getRootNode', 'isConnected', 'ownerDocument', 'compareDocumentPosition']], [Document.prototype, ['getElementById', 'characterSet', 'forms']], [EventTarget.prototype, ['addEventListener']], [Function.prototype, ['toString', 'call']],
  [WeakMap.prototype, ['get', 'set']], [Array.prototype, ['push', 'map']], [Object, ['keys']]]) for (const n of names) spy(p, n);
for (const o of [window, rf, wrap, rb]) Object.defineProperty(o, Symbol.toStringTag, {get() { note('getter toStringTag'); return 'x' }});
Object.defineProperty(rf, 'action', {get() { note('getter on the form'); return '/lie' }});
addEventListener('scroll', () => [broken.onsubmit, brokenb.onclick]);
</script>`

func recording(t *testing.T, page string) (*srig, *wire.Page) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", page)
	r.html("alpha.test/note", ``)
	r.html("alpha.test/armed", ``)
	r.html("alpha.test/lazy-frame", ``)
	r.open() // for the whole test: whatever the page notices gets out at once
	r.hold = true
	p := r.goTo(r.u("alpha.test/"))
	for i := 0; i < 100 && len(r.asked("alpha.test/armed")) == 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	r.once("alpha.test/armed")
	return r, p
}

func TestSessionThePageDoesNotNoticeThatItIsRead(t *testing.T) {
	r, p := recording(t, recorder)
	if p.Title != "recorder" || find(p, "link", "link one") == nil || find(p, "text", "far down") == nil {
		t.Fatalf("%+v", p)
	}
	for i := 0; i < 20; i++ {
		q := r.snapshot()
		if q.Generation != p.Generation || len(q.Items) != len(p.Items) {
			t.Fatalf("reading %d: %+v", i, q)
		}
		var l wire.Link
		r.ok(wire.PathLink, wire.Ref{Ref: r.ref(q, "link one"), Generation: q.Generation}, &l)
		if l.URL != r.u("alpha.test/x") {
			t.Errorf("%+v", l)
		}
		var x wire.Text
		r.ok(wire.PathExtract, wire.Empty{}, &x)
	}
	time.Sleep(500 * time.Millisecond)
	r.never("alpha.test/note")
	r.never("alpha.test/lazy-frame")
	// the control: the recorder does hear what is meant to be heard, and what is lazy is loaded when it comes into view
	r.page(wire.PathScroll, wire.Empty{})
	if len(r.asked("alpha.test/note")) == 0 || len(r.asked("alpha.test/lazy-frame")) == 0 {
		t.Error("the page did not notice a scroll either: the test proves nothing")
	}
}

func TestSessionThePageDoesNotNoticeThatAFormIsRead(t *testing.T) {
	r, p := recording(t, recorder+recorderForms)
	for i := 0; i < 20; i++ {
		f := r.form(p, "f1")
		if f.Name != "Ask" || len(f.Fields) != 6 || f.Fields[0].Label != "Name" || f.Way.URL != r.u("alpha.test/send") || !slices.Equal(f.Listeners, []string{"form", "ancestor", "document", "window"}) || !f.Buttons[0].Listens {
			t.Fatalf("reading %d: %+v", i, f)
		}
		if f := r.form(p, "f2"); f.Listeners[0] != "form" || !f.Buttons[0].Listens {
			t.Fatalf("reading %d: %+v", i, f)
		}
	}
	time.Sleep(500 * time.Millisecond)
	r.never("alpha.test/note")
	// The control: the page does notice a scroll. And it looks at its broken attributes then: that they are broken is said the first time they are
	// looked at, by anybody, so it is said now if nobody has.
	r.page(wire.PathScroll, wire.Empty{})
	if n := len(r.asked("alpha.test/note")); n == 0 {
		t.Error("the page did not notice a scroll either: the test proves nothing")
	}
	broken := 0
	for _, h := range r.asked("alpha.test/note") {
		if strings.HasSuffix(h, "?event%20error") {
			broken++
		}
	}
	if broken != 4 { // two attributes, heard by the window and by the document
		t.Errorf("%d", broken)
	}
}

func TestSessionNamesThatHidePropertiesDoNotHideThePage(t *testing.T) {
	r := newSession(t, sopts{})
	names := ""
	for _, n := range []string{"firstChild", "nextSibling", "nodeType", "localName", "namespaceURI", "shadowRoot", "getAttribute", "childNodes", "outerHTML"} {
		names += `<input type=hidden name=` + n + `>`
	}
	docs := ""
	for _, n := range []string{"title", "documentElement", "querySelectorAll", "URL", "body", "scrollingElement"} {
		docs += `<img name=` + n + `><form name=` + n + `></form>`
	}
	r.html("alpha.test/", `<title>real title</title>`+docs+`<form>`+names+`<p>INSIDE THE FORM <a href="/x">real link</a></p></form><p>AFTER</p>
<script>Element.prototype.getAttribute = () => null; Node.prototype.nextSibling; window.getComputedStyle = () => ({display: 'none'}); JSON.stringify = () => '{"items":[]}'; Object.getOwnPropertyDescriptor = () => ({})</script>`)
	p := r.goTo(r.u("alpha.test/"))
	if p.Title != "real title" || !strings.Contains(words(p), "INSIDE THE FORM") || !strings.Contains(words(p), "AFTER") {
		t.Errorf("%+v", p)
	}
	r.ref(p, "real link")
	r.page(wire.PathScroll, wire.Empty{})
}

func TestSessionWithTheWindowClosedThePageReachesNobodyAndIsStillRead(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `<p id=n>0</p><script>let i = 0; setTimeout(() => setInterval(() => { n.textContent = ++i; for (const h of ['alpha.test', 'evil.test']) fetch('http://' + h + ':HTTP/loop?' + i, {mode: 'no-cors'}).catch(() => {}) }, 5), 1500)</script>`)
	r.html("alpha.test/loop", ``)
	r.html("evil.test/loop", ``)
	r.goTo(r.u("alpha.test/")) // answered, and the window closed, before the loop begins, or while it runs
	time.Sleep(time.Second)
	count := func() int { return len(r.asked("alpha.test/loop")) + len(r.asked("evil.test/loop")) }
	before := count()
	var last string
	for i := 0; i < 5; i++ {
		time.Sleep(300 * time.Millisecond)
		p := r.snapshot()
		if w := words(p); w == last || w == "0" {
			t.Errorf("the page does not go on: %q", w)
		} else {
			last = w
		}
	}
	if n := count() - before; n != 0 {
		t.Errorf("%d requests got out", n)
	}
	refused := 0
	for _, e := range r.audit.all() {
		if e.Reason == "window_closed" {
			refused++
		}
	}
	if refused > 5 {
		t.Errorf("%d lines in the audit", refused)
	}
}

func TestSessionAPageWithoutEndIsCutAndSaysSo(t *testing.T) {
	for _, c := range []struct {
		name, script string
		cut          string // one of these is what the answer says there was more of
	}{
		{"links", `let s = ''; for (let i = 0; i < 30000; i++) s += '<a href="/p' + i + '">link number ' + i + '</a> '; document.body.innerHTML = s`, "items refs"},
		{"text", `let s = ''; for (let i = 0; i < 200; i++) s += '<p>' + 'word "<&'.repeat(2000) + '</p>'; document.body.innerHTML = s`, "text"},
		{"one text", `document.body.append('x'.repeat(5e6))`, "text"},
		{"nodes", `const f = document.createDocumentFragment(); for (let i = 0; i < 300000; i++) f.append(document.createElement('i')); document.body.append(f)`, "nodes time"},
	} {
		r := newSession(t, sopts{}) // each its own: the memory of a session is limited too
		r.html("alpha.test/", `<body><script>`+c.script+`</script>`)
		start := time.Now()
		p := r.goTo(r.u("alpha.test/"))
		if len(p.Cut) == 0 || !strings.Contains(c.cut, p.Cut[0]) || len(p.Items) > wire.MaxItems {
			t.Errorf("%s: cut %v, %d items", c.name, p.Cut, len(p.Items))
		}
		refs := map[string]bool{}
		for _, it := range p.Items {
			if it.Ref != "" {
				refs[it.Ref] = true
			}
		}
		if c.name == "links" && len(refs) != wire.MaxRefs {
			t.Errorf("%d refs", len(refs))
		}
		var x wire.Text
		r.ok(wire.PathExtract, wire.Empty{}, &x)
		if len(x.Text) > wire.MaxText || len(x.Cut) == 0 {
			t.Errorf("%s: %d bytes of text, cut %v", c.name, len(x.Text), x.Cut)
		}
		if took := time.Since(start); took > 25*time.Second {
			t.Errorf("%s took %v", c.name, took)
		}
	}
	r := newSession(t, sopts{})
	r.html("alpha.test/deep", `<body><script>let e = document.body; for (let i = 0; i < 1500; i++) { const d = document.createElement('div'); e.append(d); e = d } e.append('BOTTOM')</script>`)
	r.html("alpha.test/names", `<title>`+strings.Repeat("t", 5000)+`</title><a href="/x">`+strings.Repeat("n", 5000)+`</a><a href="/y#`+strings.Repeat("f", 1900)+`">y</a>`)
	if p := r.goTo(r.u("alpha.test/deep")); find(p, "text", "BOTTOM") == nil {
		t.Errorf("a deep page: %d items, cut %v", len(p.Items), p.Cut)
	}
	p := r.navigate(r.u("alpha.test/names"))
	if it := find(p, "link", "nnn"); len(p.Title) != wire.MaxShort || len(it.Text) != wire.MaxShort || !it.Cut {
		t.Errorf("title %d, link %+v", len(p.Title), it)
	}
}

// Over HTTP/2 a page's requests share a tunnel, where the proxy cannot count them: the pod does (as layer 1's renderer, D6).
func TestSessionAStormOfRequestsIsCutAndSaysSo(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `STORM<script>for (let i = 0; i < 2000; i++) fetch('https://ads.test:HTTPS/ping?' + i, {mode: 'no-cors'}).catch(() => {})</script>`)
	r.html("alpha.test/calm", `CALM<script>fetch('/one')</script>`)
	r.html("ads.test/ping", ``)
	p := r.goTo(r.s("alpha.test/"))
	if n := len(r.asked("ads.test/ping")); n > 300 || n < 200 || p.RequestsRefused != 2000-300 || !strings.Contains(words(p), "STORM") {
		t.Errorf("%d requests got out, %d refused, %q", n, p.RequestsRefused, words(p))
	}
	if q := r.page(wire.PathScroll, wire.Empty{}); q.RequestsRefused != p.RequestsRefused { // the same page
		t.Errorf("%d", q.RequestsRefused)
	}
	if q := r.navigate(r.s("alpha.test/calm")); q.RequestsRefused != 0 || len(r.asked("alpha.test/one")) != 1 {
		t.Errorf("the next page pays for it: %+v", q)
	}
}

// While the page is read the window is still open: the manager closes it when it has the answer. This page's worker waits until
// the page's own thread is busy being read, and the page changes its address all the time, so that it is read again and again.
// It stops at 3000 requests: each refused one costs the browser memory, and on a CI runner an endless storm reached the session's limit of memory before the page was read.
func TestSessionAStormWhileThePageIsReadIsCutToo(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `<body>READ ME<script>
const f = document.createDocumentFragment(); for (let i = 0; i < 90000; i++) f.append(document.createElement('i')); document.body.append(f);
const w = new Worker('/w.js'); let n = 0;
addEventListener('load', () => setTimeout(() => { setInterval(() => { w.postMessage(0); history.pushState({}, '', '?' + n++) }, 20) }, 200));
</script>`)
	r.mux.HandleFunc("alpha.test/w.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		fmt.Fprintf(w, `let last = 0, i = 0; onmessage = () => { last = performance.now() };
setInterval(() => { if (i < 3000 && (i || last && performance.now() - last > 70)) for (let k = 0; k < 50; k++) fetch('https://ads.test:%s/ping?' + i++, {mode: 'no-cors'}).catch(() => {}) }, 5)`, r.https)
	})
	r.html("ads.test/ping", ``)
	p := r.goTo(r.s("alpha.test/"))
	n := len(r.asked("ads.test/ping"))
	t.Logf("%d requests got out, %d refused", n, p.RequestsRefused)
	if n > 300 || p.RequestsRefused == 0 || !strings.Contains(words(p), "READ ME") {
		t.Errorf("%d requests got out, %d refused, %q", n, p.RequestsRefused, words(p))
	}
}

// A page that goes on navigating itself within its site is cut as well, and stays where it was then.
func TestSessionAPageThatNavigatesItselfForEverIsCut(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `SPIN<script>for (let i = 0; i < 299; i++) fetch('/one?' + i); setTimeout(() => { location = '/spin?0' }, 100)</script>`)
	r.html("alpha.test/one", ``)
	r.html("alpha.test/spin", `SPIN<script>setTimeout(() => { location = '/spin?' + (+location.search.slice(1) + 1) }, 20)</script>`)
	p := r.goTo(r.s("alpha.test/"))
	if n := len(r.asked("alpha.test/spin")); n > 2 || p.RequestsRefused == 0 || !strings.Contains(words(p), "SPIN") {
		t.Errorf("it loaded itself %d times, %d refused, %q", n, p.RequestsRefused, words(p))
	}
	if q := r.navigate(r.s("alpha.test/one")); q.RequestsRefused != 0 { // leaving it is not refused
		t.Errorf("%+v", q)
	}
}

// Without its tab a pod has nothing to answer with: the session ends, and says so. A page can close its own tab when the browser
// lets it.
func TestSessionAPageThatClosesItsTabEndsTheSessionOrStays(t *testing.T) {
	for name, args := range map[string][]string{"as it is": nil, "allowed to": {"--blink-settings=allowScriptsToCloseWindows=true"}} {
		r := newSession(t, sopts{cfg: func(c *session.Config) { c.TestArgs = args }})
		r.html("alpha.test/", `HERE<script>setTimeout(() => window.close(), 1500)</script>`)
		if p := r.goTo(r.u("alpha.test/")); !strings.Contains(words(p), "HERE") {
			t.Fatalf("%s: %+v", name, p)
		}
		closed := false
		select {
		case <-r.pod.Done():
			closed = true
		case <-time.After(3 * time.Second):
		}
		t.Logf("%s: the tab was closed: %v", name, closed)
		if closed {
			if no := r.refused(wire.PathSnapshot, wire.Empty{}, wire.SessionEnded); no.Ended != wire.EndBrowser {
				t.Errorf("%s: %+v", name, no)
			}
		} else if p := r.snapshot(); !strings.Contains(words(p), "HERE") {
			t.Errorf("%s: %+v", name, p)
		}
		if name == "allowed to" && !closed {
			t.Error("the page could not close the tab: this shows nothing")
		}
	}
}

func TestSessionAMemoryBombEndsTheSession(t *testing.T) {
	r := newSession(t, sopts{cfg: func(c *session.Config) { c.MemoryMB = 500 }})
	r.html("alpha.test/", `<script>const keep = []; (function bomb() { for (let i = 0; i < 4; i++) { const b = new ArrayBuffer(64 * 1024 * 1024); new Uint8Array(b).fill(7); keep.push(b) } setTimeout(bomb, 5) })()</script>`)
	no := r.refused(wire.PathOpen, wire.Address{URL: r.u("alpha.test/")}, wire.SessionEnded)
	if no.Ended != wire.EndMemory {
		t.Errorf("%+v", no)
	}
	select {
	case <-r.pod.Done():
	case <-time.After(10 * time.Second):
		t.Error("the pod is still there")
	}
}

func TestSessionAPageThatNeverEndsItsScriptDoesNotHoldThePod(t *testing.T) {
	r := newSession(t, sopts{limits: func(c *wire.Claim) { c.ActionMs = 5000 }})
	r.html("alpha.test/", `STARTED<script>setTimeout(() => { while (true) {} }, 50)</script>`)
	start := time.Now()
	r.refused(wire.PathOpen, wire.Address{URL: r.u("alpha.test/")}, wire.PageStuck)
	r.refused(wire.PathSnapshot, wire.Empty{}, wire.PageStuck)
	if took := time.Since(start); took > 13*time.Second {
		t.Errorf("took %v for two actions of 5 s", took)
	}
	var s wire.Status
	r.ok(wire.PathStatus, wire.Empty{}, &s)
	if s.State != wire.Claimed || s.Busy {
		t.Errorf("%+v", s)
	}
}

func TestSessionAPageThatIsNotDoneAnswersUnsettled(t *testing.T) {
	r := newSession(t, sopts{limits: func(c *wire.Claim) { c.ActionMs = 6000 }})
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	r.html("alpha.test/", `EARLY<script src="/slow.js" async></script><a href="/hangs">hangs</a>`)
	r.mux.HandleFunc("alpha.test/slow.js", func(http.ResponseWriter, *http.Request) { <-never })
	r.mux.HandleFunc("alpha.test/hangs", func(http.ResponseWriter, *http.Request) { <-never })
	start := time.Now()
	p := r.goTo(r.u("alpha.test/"))
	if p.Settled || !strings.Contains(words(p), "EARLY") || time.Since(start) > 7*time.Second {
		t.Errorf("settled %v, %q, %v", p.Settled, words(p), time.Since(start))
	}
	// nothing came: the page before stays, also when the window closes over the navigation
	r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, "hangs"), Generation: p.Generation}, wire.LoadTimeout)
	time.Sleep(500 * time.Millisecond)
	if q := r.snapshot(); !strings.Contains(words(q), "EARLY") {
		t.Errorf("%q", words(q))
	}
}

func TestSessionDialogsChallengesAndPicturesDoNotStandInTheWay(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/dialog", `<p id=o></p><script>alert('hello'); o.textContent = 'answered ' + confirm('sure?') + ' ' + prompt('name?'); addEventListener('beforeunload', (e) => e.preventDefault())</script><a href="/check">check</a>`)
	r.html("alpha.test/check", `<title>Just a moment...</title><p>Verify you are human</p>`)
	r.html("alpha.test/pictures", `<img src="/i.png" alt=one><video src="/v.mp4"></video><style>@font-face { font-family: f; src: url(/f.woff) } p { font-family: f }</style><p>TEXT</p>`)
	p := r.goTo(r.u("alpha.test/dialog"))
	if !strings.Contains(words(p), "answered false null") {
		t.Errorf("%q", words(p))
	}
	if q := r.follow(p, "check"); q.Challenge == "" {
		t.Errorf("%+v", q)
	}
	r.navigate(r.u("alpha.test/pictures"))
	for _, at := range []string{"i.png", "v.mp4", "f.woff"} {
		r.never("alpha.test/" + at)
	}
}

func TestSessionNothingIsRunAheadAndNoServiceWorkerRuns(t *testing.T) {
	r := newSession(t, sopts{})
	r.html("alpha.test/", `HERE <a href="/next">next</a><script type=speculationrules>{"prerender": [{"source": "list", "urls": ["/ren1"], "eagerness": "immediate"}]}</script>
<link rel=prerender href="/ren2"><link rel=prefetch href="/pre3"><script>document.title = typeof navigator.serviceWorker; if (navigator.serviceWorker) navigator.serviceWorker.register('/sw.js')</script>`)
	for _, at := range []string{"pre3", "ren1", "ren2", "sw.js"} {
		r.html("alpha.test/"+at, fmt.Sprintf(`<script>fetch('/ran-%s')</script>`, at))
	}
	r.hold = true
	r.open()
	p := r.goTo(r.s("alpha.test/")) // a secure context: service workers and speculation rules need one
	time.Sleep(2 * time.Second)
	if p.Title != "undefined" {
		t.Errorf("the page has a navigator.serviceWorker: %q", p.Title)
	}
	for _, at := range []string{"pre3", "ren1", "ren2", "sw.js", "ran-ren1"} {
		r.never("alpha.test/" + at)
	}
}

// What a page has fetched ahead by its speculation rules does not pass the interception, and neither does a navigation to it:
// found with this Chromium, where no switch turns it off. The document is judged before it is read.
func TestSessionAPageThatWasFetchedAheadIsJudgedBeforeItIsRead(t *testing.T) {
	r := newSession(t, sopts{})
	r.robots("alpha.test", "User-agent: *\nDisallow: /private", 200)
	ahead := func(at, to, when string) {
		r.html("alpha.test/"+at, `HERE <a href="`+to+`">link</a><script type=speculationrules>{"prefetch": [{"source": "list", "urls": ["`+to+`"], "eagerness": "immediate"}]}</script><script>setTimeout(() => { location = '`+to+`' }, `+when+`)</script>`)
	}
	r.html("alpha.test/private", `PRIVATE`)
	r.html("alpha.test/public", `PUBLIC`)
	r.redirect("alpha.test/away", "https://evil.test:HTTPS/x")
	ahead("a", "/private", "400")
	ahead("b", "/public", "400")
	ahead("c", "/private", "3000")
	ahead("d", "/away", "400")
	ahead("e", "/public", "1e9")
	if no := r.refused(wire.PathOpen, wire.Address{URL: r.s("alpha.test/a")}, wire.RobotsDisallowed); no.Host != "alpha.test" {
		t.Errorf("%+v", no)
	}
	if len(r.asked("alpha.test/private")) == 0 {
		t.Error("the page did not fetch ahead: this test proves nothing any more")
	}
	r.refused(wire.PathSnapshot, wire.Empty{}, wire.NoPage)
	if p := r.navigate(r.s("alpha.test/b")); !strings.Contains(words(p), "PUBLIC") || p.URL != r.s("alpha.test/public") {
		t.Errorf("%+v", p)
	}
	// between the actions: nothing is held, and the page is gone when the next reading comes
	if p := r.navigate(r.s("alpha.test/c")); !strings.Contains(words(p), "HERE") {
		t.Errorf("%+v", p)
	}
	time.Sleep(3 * time.Second)
	if code, raw := r.send(wire.PathSnapshot, wire.Empty{}); strings.Contains(string(raw), "PRIVATE") {
		t.Errorf("%d %s", code, raw)
	}
	if p := r.navigate(r.s("alpha.test/d")); !strings.Contains(words(p), "HERE") {
		t.Errorf("%+v", p)
	}
	r.never("evil.test")
	if p := r.follow(r.navigate(r.s("alpha.test/e")), "link"); !strings.Contains(words(p), "PUBLIC") {
		t.Errorf("%+v", p)
	}
}

// The same with an address of another site, fetched ahead or not: it is never what is read, and never asked for as a page.
func TestSessionAnOffSitePageFetchedAheadIsNeverRead(t *testing.T) {
	r := newSession(t, sopts{})
	const evil = "https://evil.test:HTTPS/ahead"
	r.html("evil.test/ahead", `EVIL`)
	for at, when := range map[string]string{"during": "300", "between": "3000"} {
		r.html("alpha.test/"+at, `HERE<script type=speculationrules>{"prefetch": [{"source": "list", "urls": ["`+evil+`"], "eagerness": "immediate"}]}</script><script>setTimeout(() => { location = '`+evil+`' }, `+when+`)</script>`)
	}
	r.hold = true
	r.open()
	off := wire.Stopped{Code: wire.OffSite, Host: "evil.test"}
	if p := r.goTo(r.s("alpha.test/during")); !strings.Contains(words(p), "HERE") || len(p.Stopped) != 1 || p.Stopped[0] != off {
		t.Errorf("%+v", p)
	}
	r.navigate(r.s("alpha.test/between"))
	time.Sleep(3500 * time.Millisecond)
	if p := r.snapshot(); !strings.Contains(words(p), "HERE") || len(p.Stopped) != 1 || p.Stopped[0] != off {
		t.Errorf("%+v", p)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ahead := 0
	for i, h := range r.hits {
		if strings.Contains(h, "evil.test/ahead") {
			ahead++
			if r.seen[i].Get("Sec-Purpose") == "" {
				t.Errorf("a navigation reached evil.test: %v", r.seen[i])
			}
		}
	}
	t.Logf("evil.test was asked ahead %d times", ahead)
}
