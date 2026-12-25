package session

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"idp-browser/internal/addr"
	"idp-browser/internal/devtools"
	"idp-browser/internal/proxy"
	"idp-browser/internal/render"
	"idp-browser/internal/robots"
	wire "idp-browser/internal/sessionwire"
)

// browser is the session's one Chromium, with one browser context and one tab in it. It is driven by one action at a time
// (pod.go); the events of the page come at any time and are handled in event.
//
// Every request of every target is held by the browser until this process has decided about it: the Fetch domain is switched on
// for the browser itself, not for a page, so there is no target (a frame, a worker, a window) that it could be forgotten in.
type browser struct {
	conn   *devtools.Conn
	send   func(session, method string, params any) // conn.Send
	rules  *rules
	settle time.Duration
	skip   map[string]bool // resource types that are not fetched (CDP names)
	dir    string
	crash  func() // the page's process, or the tab, is gone

	hop   string // the proxy of the session's browser context
	roots *x509.CertPool

	goes     sync.Mutex // one navigation of this process at a time: an action's, or the leaving of a page (leave)
	mu       sync.Mutex
	robots   *robots.Checker
	site     site
	tab      *tab
	expect   string // the browser context whose next page is the tab
	arrived  chan *tab
	gone     map[string]bool // pages that are not the tab: windows the page opened, and the tab of the site before. Their requests are refused
	gen      int64
	action   context.Context // of the loading action under way, until the page is read; nil: nothing may navigate
	counting bool            // a loading action is under way, the reading included: the manager closes the window after the answer
	popups   int
	stopped  []stop
	refs     []target          // of this generation: refs[0] is e1
	refOf    map[string]string // address -> ref
	previous []target          // the pages before this one, oldest first, by the address they were loaded from
	shown    page              // the page the last answer was about
	left     *stop             // the document that was left, until an answer has said so
	sending  *sending          // the form on its way: from the blank page to the next document, or the next load (submit.go)
}

// tab is the one page.
type tab struct {
	context, target, session string
	doc                      document
	scheme                   string          // of the last http or https document: a blob, a blank or an error page in between does not change where the tab comes from
	blanking                 bool            // the next blank page is this process's
	frames                   map[string]bool // the frames below the main one
	requests, refused        int             // of the page the last navigation of this process went to; its own navigations do not start them afresh
	going                    bool            // this process is navigating: what is committed now begins a page
	inflight                 map[string]fetching
	lastNet                  time.Time
	hops                     map[string]string   // main-frame request -> its scheme, for the redirect that may follow it
	stops                    map[string]*refusal // navigation (its loader) -> why it was stopped
	passed                   map[string]string   // navigation -> the last address of it that was let through
	pending                  string              // a navigation that was let through and has not been committed
}

// fetching is a request under way: the document and the frame it is for.
type fetching struct{ loader, frame string }

// document is what the main frame has committed.
type document struct {
	loader    string
	url       string // at the time it was committed, not what the page made of it later
	at        time.Time
	dom, load bool
	void      bool             // the browser's own error page, or a blank one: nothing to read
	first     int64            // the generation it began with
	forms     map[string]*form // what was read of its forms, by their numbers
	answer    bool             // it is what a website answered to a form: back does not return to it, which would ask again
	// judged: every step of the navigation that led here was held and let through (hold), or its address has passed since
	// (late). A document that is not judged is judged as soon as it is committed, and left if it does not pass; from is the scheme
	// the tab had before it.
	judged bool
	from   string
}

// begins starts the count of a page's requests afresh, when it is this process that went there. mu held.
func (t *tab) begins() {
	if t.going {
		t.requests, t.refused = 0, 0
	}
}

// stop forgets a navigation that is not let through. mu held.
func (t *tab) stop(loader string, no *refusal) {
	if len(t.stops) > 1000 {
		clear(t.stops)
	}
	t.stops[loader] = no
	delete(t.inflight, loader)
	if t.pending == loader {
		t.pending = ""
	}
}

// webScheme is http or https, or empty for any other address.
func webScheme(u string) string {
	if s, _, _ := strings.Cut(u, ":"); s == "http" || s == "https" {
		return s
	}
	return ""
}

// comesFrom is the scheme a navigation that begins now comes from. One that was let through to https and is not committed yet
// counts too: what the browser says about a commit and about the next request come by different ways. mu held.
func (t *tab) comesFrom() string {
	if t.pending != "" && webScheme(t.passed[t.pending]) == "https" {
		return "https"
	}
	return t.scheme
}

type page struct {
	loader string
	at     target
	answer bool // document.answer
}

type stop struct {
	loader string
	wire.Stopped
}

// startBrowser starts Chromium with an empty profile. It has no way out until connect.
func startBrowser(cfg *Config, crash func()) (*browser, error) {
	dir := filepath.Join(cfg.ProfileDir, "session")
	for _, sub := range []string{"", "/config", "/cache", "/tmp"} {
		if err := os.MkdirAll(dir+sub, 0o700); err != nil {
			return nil, err
		}
	}
	b := &browser{rules: &rules{testOrigins: cfg.TestOrigins, ports: cfg.Ports}, settle: cfg.Settle, skip: map[string]bool{}, dir: dir, crash: crash,
		gone: map[string]bool{}, arrived: make(chan *tab, 1)}
	for _, t := range []string{"Image", "Media", "Font"} {
		b.skip[t] = true
	}
	conn, err := devtools.Start(cfg.ChromePath, commandLine(cfg, dir), render.ChromeEnv(dir), b.event)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	b.conn, b.send = conn, conn.Send
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = b.calls(ctx, "",
		"Browser.getVersion", nil,
		"Fetch.enable", obj{"patterns": []obj{{"urlPattern": "*", "requestStage": "Request"}}},
		"Target.setAutoAttach", autoAttach)
	if err != nil {
		b.kill()
		return nil, fmt.Errorf("starting the browser: %w", err)
	}
	return b, nil
}

// commandLine is layer 1's (internal/render/flags.go), and what only a session needs: no window but the tab, no document
// brought back from memory without a request, no page made and run before anybody goes there. A page's speculation rules can
// still have an address of its own origin fetched ahead: this Chromium has no switch for that, and such a request does not pass
// the Fetch domain, nor does a navigation that is served from it. That is why a document is judged once more (document.judged).
func commandLine(cfg *Config, dir string) []string {
	rc := render.Config{NoSandbox: cfg.NoSandbox, TestTrustSPKI: cfg.TestTrustSPKI}
	args := rc.CommandLine(dir, "BackForwardCache", "Prerender2", "Prerender2FallbackPrefetchSpecRules")
	if !cfg.TestAllowWindows {
		args = append(args, "--block-new-web-contents")
	}
	return append(args, cfg.TestArgs...)
}

func (b *browser) kill() {
	render.KillTree(b.conn.Process.Pid)
	select {
	case <-b.conn.Exited():
	case <-time.After(5 * time.Second):
	}
	_ = os.RemoveAll(b.dir)
}

// connect gives the browser its way out: the hop that carries the session's credential.
func (b *browser) connect(hop string, roots *x509.CertPool) {
	b.hop, b.roots, b.robots = hop, roots, b.newRobots(hop, roots)
}

// newRobots is an empty table of robots.txt files. Each site gets its own: a page can fill one with the names of its site.
func (b *browser) newRobots(hop string, roots *x509.CertPool) *robots.Checker {
	return &robots.Checker{Proxy: hop, Roots: roots, Parse: func(raw string) (addr.Address, error) {
		t, err := b.rules.parse(raw)
		return t.Address, err
	}}
}

type obj = map[string]any

var autoAttach = obj{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true}

// calls makes calls to one session, one after the other: method, params, method, params.
func (b *browser) calls(ctx context.Context, session string, mp ...any) error {
	for i := 0; i < len(mp); i += 2 {
		if err := b.conn.Call(ctx, session, mp[i].(string), mp[i+1], nil); err != nil {
			return fmt.Errorf("%s: %w", mp[i], err)
		}
	}
	return nil
}

// The world the pod's own scripts run in: the page cannot see it, nor they the page's.
const world = "idp"

const (
	// countMutations is what the settle wait reads (as layer 1's initScript, but not in the page's world).
	countMutations = `globalThis.__mut = 0; new MutationObserver(r => { globalThis.__mut += r.length; }).observe(document, {subtree: true, childList: true, attributes: true, characterData: true});`
	// noServiceWorkers is the one thing done in the page's own world, before its first script: layer 1's.
	noServiceWorkers = `try { Object.defineProperty(Navigator.prototype, 'serviceWorker', {get: () => undefined, configurable: true}); } catch (e) {}`
)

// fresh ends the tab and its browser context, with their cookies, storage and cache, and makes new ones for s, whose robots.txt
// files are in known.
func (b *browser) fresh(ctx context.Context, s site, known *robots.Checker) error {
	b.goes.Lock()
	defer b.goes.Unlock()
	b.mu.Lock()
	old := b.tab
	b.tab, b.site, b.expect, b.robots = nil, "", "", known
	b.previous, b.shown, b.popups, b.stopped, b.left = nil, page{}, 0, nil, nil
	b.turn()
	if old != nil {
		b.gone[old.target] = true
	}
	b.mu.Unlock()
	if old != nil {
		if err := b.conn.Call(ctx, "", "Target.disposeBrowserContext", obj{"browserContextId": old.context}, nil); err != nil {
			return err
		}
	}
	var bc struct {
		ID string `json:"browserContextId"`
	}
	if err := b.conn.Call(ctx, "", "Target.createBrowserContext", obj{"disposeOnDetach": true, "proxyServer": "http://" + b.hop, "proxyBypassList": "<-loopback>"}, &bc); err != nil {
		return err
	}
	if err := b.calls(ctx, "", "Browser.setDownloadBehavior", obj{"behavior": "deny", "browserContextId": bc.ID}); err != nil {
		return err
	}
	for _, p := range render.DeniedPermissions() { // best effort, as layer 1: a name this Chromium does not know is no reason to stop
		_ = b.calls(ctx, "", "Browser.setPermission", obj{"permission": obj{"name": p}, "setting": "denied", "browserContextId": bc.ID})
	}
	b.mu.Lock()
	b.expect = bc.ID
	b.mu.Unlock()
	if err := b.calls(ctx, "", "Target.createTarget", obj{"url": "about:blank", "browserContextId": bc.ID}); err != nil {
		return err
	}
	var t *tab
	select {
	case t = <-b.arrived:
	case <-ctx.Done():
		return ctx.Err()
	case <-b.conn.Gone():
		return devtools.ErrGone
	}
	err := b.calls(ctx, t.session, append(frameSetup(),
		"Inspector.enable", nil,
		"Network.enable", obj{},
		"Page.setLifecycleEventsEnabled", obj{"enabled": true},
		"Page.setPrerenderingAllowed", obj{"isAllowed": false},
		"Page.addScriptToEvaluateOnNewDocument", obj{"source": countMutations, "worldName": world},
		"Emulation.setDeviceMetricsOverride", obj{"width": 1280, "height": 1024, "deviceScaleFactor": 1, "mobile": false},
		"Runtime.runIfWaitingForDebugger", nil)...)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.tab, b.site = t, s
	b.mu.Unlock()
	return nil
}

// frameSetup is what a page and a frame that is a target of its own are told before they run.
func frameSetup() []any {
	return []any{
		"Page.enable", obj{},
		"Network.setBypassServiceWorker", obj{"bypass": true},
		"Page.addScriptToEvaluateOnNewDocument", obj{"source": noServiceWorkers},
		"Target.setAutoAttach", autoAttach,
	}
}

// turn begins a generation: no ref of the one before is worth anything. mu held.
func (b *browser) turn() {
	b.gen++
	b.refs, b.refOf = nil, map[string]string{}
}

// event is called by the connection, one event at a time and in order. It only records and sends; what has to wait for
// something (hold) does so elsewhere.
func (b *browser) event(session, method string, params json.RawMessage) {
	switch method {
	case "Fetch.requestPaused":
		b.paused(session, params)
	case "Target.attachedToTarget":
		b.attached(params)
	case "Page.javascriptDialogOpening": // it would block the page, and everything asked of it, for ever
		var e struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(params, &e)
		b.send(session, "Page.handleJavaScriptDialog", obj{"accept": e.Type == "beforeunload"})
	case "Page.windowOpen":
		b.mu.Lock()
		b.popups++
		b.mu.Unlock()
	case "Page.frameAttached": // of the tab, or of a frame of it that is a target of its own: nothing else has the Page domain on
		var e struct {
			Frame string `json:"frameId"`
		}
		b.mu.Lock()
		if json.Unmarshal(params, &e) == nil && b.tab != nil && len(b.tab.frames) < maxFrames {
			b.tab.frames[e.Frame] = true
		}
		b.mu.Unlock()
	case "Target.detachedFromTarget":
		var e struct {
			Session string `json:"sessionId"`
		}
		b.mu.Lock()
		mine := json.Unmarshal(params, &e) == nil && b.tab != nil && b.tab.session == e.Session
		b.mu.Unlock()
		if mine { // the tab is gone, and this process did not end it
			go b.crash()
		}
	case "Page.frameNavigated", "Page.navigatedWithinDocument", "Page.lifecycleEvent", "Page.frameStoppedLoading", "Inspector.targetCrashed",
		"Network.requestWillBeSent", "Network.loadingFinished", "Network.loadingFailed":
		b.mu.Lock()
		if t := b.tab; t != nil && t.session == session {
			b.mainEvent(t, method, params)
		}
		b.mu.Unlock()
	}
}

// mainEvent handles the events of the tab's own session. mu held.
func (b *browser) mainEvent(t *tab, method string, params json.RawMessage) {
	switch method {
	case "Page.frameNavigated":
		var e struct {
			Frame struct {
				ID       string `json:"id"`
				Parent   string `json:"parentId"`
				Loader   string `json:"loaderId"`
				URL      string `json:"url"`
				Fragment string `json:"urlFragment"`
				Failed   string `json:"unreachableUrl"`
			} `json:"frame"`
		}
		if json.Unmarshal(params, &e) != nil || e.Frame.Parent != "" {
			return
		}
		t.doc = document{loader: e.Frame.Loader, url: e.Frame.URL + e.Frame.Fragment, at: time.Now(), void: e.Frame.Failed != "",
			judged: t.passed[e.Frame.Loader] == e.Frame.URL, from: t.scheme}
		if s := webScheme(e.Frame.URL); s != "" {
			t.scheme = s
		}
		if t.blanking && e.Frame.URL == "about:blank" {
			t.blanking, t.doc.void = false, true
		}
		clear(t.frames)
		t.begins()
		for id, r := range t.inflight {
			if r.loader != t.doc.loader {
				delete(t.inflight, id)
			}
		}
		if t.pending == t.doc.loader || e.Frame.Failed != "" {
			t.pending = ""
		}
		b.turn()
		t.doc.first, t.doc.forms = b.gen, map[string]*form{}
		if o := b.sending; o != nil {
			o.arrived()
			b.sending, t.doc.answer = nil, true
		}
		if !t.doc.judged && !t.doc.void {
			go b.arrive(t, t.doc)
		}
	case "Page.navigatedWithinDocument":
		var e struct {
			Frame string `json:"frameId"`
		}
		if json.Unmarshal(params, &e) == nil && e.Frame == t.target {
			b.turn()
			t.begins()
		}
	case "Page.lifecycleEvent":
		var e struct {
			Loader string `json:"loaderId"`
			Name   string `json:"name"`
		}
		if json.Unmarshal(params, &e) == nil && e.Loader == t.doc.loader {
			t.doc.dom = t.doc.dom || e.Name == "DOMContentLoaded"
			t.doc.load = t.doc.load || e.Name == "load"
		}
	case "Page.frameStoppedLoading": // a document whose own navigation was stopped while it loaded has no load event
		var e struct {
			Frame string `json:"frameId"`
		}
		if json.Unmarshal(params, &e) == nil && e.Frame == t.target {
			t.doc.load = true
		}
	case "Network.requestWillBeSent":
		var e struct {
			ID     string `json:"requestId"`
			Loader string `json:"loaderId"`
			Frame  string `json:"frameId"`
			Type   string `json:"type"`
		}
		// not counted: what has no end; what the page gets ahead; a worker's script (it has no loader), whose end is told to the
		// worker's session; and a navigation that was stopped, whose end may come before this
		if json.Unmarshal(params, &e) == nil && e.Type != "EventSource" && e.Type != "WebSocket" && e.Type != "Prefetch" && e.Loader != "" && t.stops[e.ID] == nil {
			t.inflight[e.ID], t.lastNet = fetching{e.Loader, e.Frame}, time.Now()
		}
	case "Network.loadingFinished", "Network.loadingFailed":
		var e struct {
			ID string `json:"requestId"`
		}
		if json.Unmarshal(params, &e) == nil {
			delete(t.inflight, e.ID)
			t.lastNet = time.Now()
			if method == "Network.loadingFailed" && e.ID == t.pending {
				t.pending = ""
			}
		}
	case "Inspector.targetCrashed":
		go b.crash()
	}
}

// attached is a target that has begun to exist, held before its first step.
func (b *browser) attached(params json.RawMessage) {
	var e struct {
		Session string `json:"sessionId"`
		Info    struct {
			ID      string `json:"targetId"`
			Type    string `json:"type"`
			Context string `json:"browserContextId"`
		} `json:"targetInfo"`
	}
	if json.Unmarshal(params, &e) != nil {
		return
	}
	switch e.Info.Type {
	case "page":
		b.mu.Lock()
		mine := b.expect != "" && b.expect == e.Info.Context // the first page in a context in which nothing has run yet
		if mine {
			b.expect = ""
		} else {
			if len(b.gone) > 1000 {
				clear(b.gone)
			}
			b.gone[e.Info.ID] = true
		}
		b.mu.Unlock()
		if mine {
			b.arrived <- &tab{context: e.Info.Context, target: e.Info.ID, session: e.Session, inflight: map[string]fetching{}, frames: map[string]bool{}, hops: map[string]string{}, stops: map[string]*refusal{}, passed: map[string]string{}}
			return
		}
		// Another window. --block-new-web-contents means that there is none; should there be one, it is closed first and let go
		// after that, because a window that is closed while it is held keeps the scripts of its opener stopped for good.
		b.send("", "Target.closeTarget", obj{"targetId": e.Info.ID})
		b.send(e.Session, "Runtime.runIfWaitingForDebugger", nil)
	case "iframe":
		b.mu.Lock()
		if t := b.tab; t != nil { // from here on what becomes of its requests is told to its own session
			t.frames[e.Info.ID] = true
			for id, r := range t.inflight {
				if r.frame == e.Info.ID {
					delete(t.inflight, id)
				}
			}
		}
		b.mu.Unlock()
		setup := frameSetup()
		for i := 0; i < len(setup); i += 2 {
			b.send(e.Session, setup[i].(string), setup[i+1])
		}
		b.send(e.Session, "Runtime.runIfWaitingForDebugger", nil)
	case "worker", "shared_worker":
		b.send(e.Session, "Target.setAutoAttach", autoAttach)
		b.send(e.Session, "Runtime.runIfWaitingForDebugger", nil)
	default: // a service worker, or something this pod has no use for: it stays held
		b.send("", "Target.closeTarget", obj{"targetId": e.Info.ID})
	}
}

// request is a request the browser holds.
type request struct {
	ID       string `json:"requestId"`
	Frame    string `json:"frameId"`
	Type     string `json:"resourceType"`
	Loader   string `json:"networkId"` // of a navigation this is its loader
	Previous string `json:"redirectedRequestId"`
	// With one of these it is the answer that is held, not the request (sending.request asks for that, and nothing else does).
	Status  int    `json:"responseStatusCode"`
	Failed  string `json:"responseErrorReason"`
	Request struct {
		URL     string            `json:"url"` // without its fragment
		Method  string            `json:"method"`
		Headers map[string]string `json:"headers"`
	} `json:"request"`
}

// ahead: a request for something nobody has asked for yet (link rel=prefetch). Only the browser can set this header.
func (e *request) ahead() bool {
	for k := range e.Request.Headers {
		if strings.EqualFold(k, "Sec-Purpose") {
			return true
		}
	}
	return false
}

const (
	// maxFrames bounds what is remembered of a page's frames; the documents of the frames after that are refused.
	maxFrames = 10_000
)

// maxRequests is how many requests a page may make while the session's window is open: as many as a render of layer 1. The proxy
// counts tunnels, and over HTTP/2 one tunnel carries any number of requests, to somebody else too.
var maxRequests = proxy.DefaultLimits.MaxRequests

// paused decides about one request: it goes on, it is refused, or, when it is a navigation of the main frame, it waits for the
// rule and for robots.txt.
func (b *browser) paused(session string, params json.RawMessage) {
	var e request
	if json.Unmarshal(params, &e) != nil {
		if e.ID != "" {
			b.fail(session, e.ID, "BlockedByClient")
		}
		return
	}
	if e.Status != 0 || e.Failed != "" {
		b.answered(session, &e)
		return
	}
	b.mu.Lock()
	t := b.tab
	main := t != nil && e.Type == "Document" && e.Frame == t.target
	switch {
	case b.gone[e.Frame]:
		b.mu.Unlock()
		b.fail(session, e.ID, "Aborted")
		return
	case !main && (b.skip[e.Type] || e.ahead()):
		b.mu.Unlock()
		b.fail(session, e.ID, "BlockedByClient")
		return
	}
	over := t != nil && b.count(t)
	if main {
		if over && !t.going { // a page that goes on navigating itself; where this process goes is not for the page to use up
			t.stop(e.Loader, refuse(wire.NoWindow))
			b.mu.Unlock()
			b.fail(session, e.ID, "Aborted")
			return
		}
		var method string
		var params obj
		if b.sending != nil {
			method, params = b.deliver(t, &e)
		}
		b.mu.Unlock()
		if method != "" {
			b.send(session, method, params)
			return
		}
		go b.hold(session, t, e)
		return
	}
	known := e.Type != "Document" || t != nil && t.frames[e.Frame]
	b.mu.Unlock()
	switch {
	case over:
		b.fail(session, e.ID, "BlockedByClient")
	case known:
		b.send(session, "Fetch.continueRequest", obj{"requestId": e.ID})
	default:
		go b.adopt(session, t, e.ID, e.Frame)
	}
}

// count counts one request of the page and says whether it is one too many. Between the actions the proxy lets nothing through,
// and what is asked for then uses nothing up; but a page that has used up its requests gets no more, whenever it asks. mu held.
func (b *browser) count(t *tab) (over bool) {
	if b.counting {
		t.requests++
	}
	over = t.requests > maxRequests
	if over && b.counting {
		t.refused++
	}
	return over
}

// adopt lets the document of a frame go on when the frame is one of the tab's. That a frame has been made and that it asks for
// its document come by different ways, so it is given a moment. What is in nobody's tree is refused: a page that is made ready
// somewhere else is not something the tab shows.
func (b *browser) adopt(session string, t *tab, id, frame string) {
	for i := 0; i < 100; i++ {
		b.mu.Lock()
		known := t != nil && b.tab == t && t.frames[frame]
		b.mu.Unlock()
		if known {
			b.send(session, "Fetch.continueRequest", obj{"requestId": id})
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.fail(session, id, "BlockedByClient")
}

func (b *browser) fail(session, id, reason string) {
	b.send(session, "Fetch.failRequest", obj{"requestId": id, "errorReason": reason})
}

// hold judges one step of a navigation of the main frame before it is sent: the navigation rule, and robots.txt. A step that
// is refused is failed as aborted: the browser then gives the navigation up and the page that was there stays, where any
// other error would put an error page in its place.
func (b *browser) hold(session string, t *tab, e request) {
	b.mu.Lock()
	s, action, from := b.site, b.action, t.comesFrom()
	if e.Previous != "" { // a redirect: from the step before, which was judged here too
		var known bool
		if from, known = t.hops[e.Previous]; !known {
			from = "https" // the strictest
		}
	}
	b.mu.Unlock()
	to, no := b.step(t, e, s, action, from)
	b.mu.Lock()
	if no == nil && (b.tab != t || b.action != action) { // the action has ended while robots.txt was asked for
		no = refuse(wire.NoWindow)
		no.Host = to.Host
	}
	if no == nil {
		if len(t.passed) > 1000 {
			clear(t.passed)
		}
		t.pending, t.passed[e.Loader] = e.Loader, e.Request.URL
		b.mu.Unlock()
		b.send(session, "Fetch.continueRequest", obj{"requestId": e.ID})
		return
	}
	t.stop(e.Loader, no)
	b.note(stop{loader: e.Loader, Stopped: wire.Stopped{Code: no.Code, Host: no.Host}})
	b.mu.Unlock()
	b.fail(session, e.ID, "Aborted")
}

// note keeps what the page tried for the next answer. mu held.
func (b *browser) note(s stop) {
	if len(b.stopped) < 4*wire.MaxLoud && !slices.ContainsFunc(b.stopped, func(x stop) bool { return x.Stopped == s.Stopped }) {
		b.stopped = append(b.stopped, s)
	}
}

// step judges one step from a scheme, in a site, while action is under way.
func (b *browser) step(t *tab, e request, s site, action context.Context, from string) (target, *refusal) {
	to, no := b.rules.judge(s, from, e.Request.URL)
	if no != nil {
		return to, no
	}
	b.mu.Lock()
	if len(t.hops) > 1000 {
		clear(t.hops)
	}
	t.hops[e.ID] = to.Scheme
	b.mu.Unlock()
	if action == nil {
		// Between the actions the session's window at the proxy is closed: the navigation could only end on an error page, in
		// place of the page the model is reading.
		no = refuse(wire.NoWindow)
		no.Host = to.Host
		return to, no
	}
	return to, b.askRobots(action, b.table(), to)
}

// arrive judges a document that was committed without having been held, there and then, and leaves it if it does not pass: it
// is not to run until somebody happens to read it.
func (b *browser) arrive(t *tab, d document) {
	no := b.late(t, d)
	if no == nil {
		return
	}
	b.leave(t, d, no)
}

// late judges a document that was not held: a blank page or a blob, a page the browser had fetched ahead. It asks nobody (it may
// be a reading that asks, and the page is not to notice): the rule, and the robots.txt that is known.
func (b *browser) late(t *tab, d document) *refusal {
	no := b.lateSays(d)
	if no == nil {
		b.mu.Lock()
		if t.doc.loader == d.loader {
			t.doc.judged = true
		}
		b.mu.Unlock()
	}
	return no
}

func (b *browser) lateSays(d document) *refusal {
	b.mu.Lock()
	s := b.site
	b.mu.Unlock()
	to, no := b.rules.judge(s, d.from, d.url)
	if no != nil {
		if no.Code == wire.NotAllowed { // not an address at all, or none that may be read: outside the site in any case
			no.Code = wire.OffSite
		}
		return no
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return b.askRobots(ctx, b.table(), to)
}

// leave puts a blank page in the place of document d, unless it is gone already, and remembers why for the next answer.
func (b *browser) leave(t *tab, d document, no *refusal) {
	b.goes.Lock()
	defer b.goes.Unlock()
	b.mu.Lock()
	if b.tab != t || t.doc.loader != d.loader {
		b.mu.Unlock()
		return
	}
	t.blanking, t.pending = true, "" // and nothing of the page's is to be stopped any more (finish): that would stop this
	b.left = &stop{loader: d.loader, Stopped: wire.Stopped{Code: no.Code, Host: no.Host}}
	b.note(*b.left)
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.blank(ctx, t); err != nil {
		b.crash() // it cannot be left: then nothing of this browser is to be read any more
	}
	b.lost()
}

// whyLeft is the reason the last document was left, once. It is the answer then, and not something the page did besides.
func (b *browser) whyLeft() *refusal {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left == nil {
		return nil
	}
	no := &refusal{wire.Problem{Code: b.left.Code, Host: b.left.Host}}
	b.stopped = slices.DeleteFunc(b.stopped, func(s stop) bool { return s == *b.left })
	b.left = nil
	return no
}

// readable is the document that may be read, or scrolled, or why there is none.
func (b *browser) readable() (*tab, document, *refusal) {
	b.mu.Lock()
	t := b.tab
	var d document
	if t != nil {
		d = t.doc
	}
	b.mu.Unlock()
	if d.loader == "" || d.void {
		b.lost() // also when the page went to nowhere by itself
		if no := b.whyLeft(); no != nil {
			return nil, d, no
		}
		return nil, d, refuse(wire.NoPage)
	}
	if !d.judged {
		if no := b.late(t, d); no != nil {
			b.leave(t, d, no)
			b.whyLeft()
			return nil, d, no
		}
	}
	return t, d, nil
}

// blank goes to a blank page and waits until it is there. goes held.
func (b *browser) blank(ctx context.Context, t *tab) error {
	var r struct {
		Loader string `json:"loaderId"`
		Error  string `json:"errorText"`
	}
	if err := b.conn.Call(ctx, t.session, "Page.navigate", obj{"url": "about:blank"}, &r); err != nil {
		return err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	for {
		b.mu.Lock()
		done := b.tab != t || t.doc.void
		b.mu.Unlock()
		if done {
			return nil
		}
		if !pause(ctx, 5*time.Millisecond) {
			return ctx.Err()
		}
	}
}

func (b *browser) table() *robots.Checker {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.robots
}

// askRobots is robots.txt (4.4), for every step of every navigation of the main frame.
func (b *browser) askRobots(ctx context.Context, known *robots.Checker, to target) *refusal {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := known.Check(ctx, to.Address)
	var refused *robots.Refused
	no := &refusal{wire.Problem{Host: to.Host}}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, robots.ErrDisallowed):
		no.Code = wire.RobotsDisallowed
	case errors.As(err, &refused):
		no.Code, no.Detail = wire.NotAllowed, refused.Reason
	default:
		no.Code = wire.RobotsUnreachable
	}
	return no
}

// goTo has the main frame go to an address that has passed the rule and robots.txt. It returns when the browser has committed
// something, or knows that it will not. referrer is what the website is told of where the tab comes from; empty for nothing.
func (b *browser) goTo(ctx context.Context, to target, referrer string) (same bool, no *refusal) {
	b.goes.Lock()
	defer b.goes.Unlock()
	b.mu.Lock()
	t, gen := b.tab, b.gen
	t.going = true
	b.mu.Unlock()
	defer func() { b.mu.Lock(); t.going = false; b.mu.Unlock() }()
	var r struct {
		Loader string `json:"loaderId"`
		Error  string `json:"errorText"`
	}
	params := obj{"url": to.URL()}
	if referrer != "" {
		params["referrer"] = referrer
	}
	err := b.conn.Call(ctx, t.session, "Page.navigate", params, &r)
	if err != nil {
		if ctx.Err() != nil {
			return false, refuse(wire.LoadTimeout)
		}
		no = refuse(wire.LoadFailed)
		return false, no
	}
	if r.Error == "" {
		if !b.after(ctx, gen) { // the answer comes a moment before the event that says what was committed
			return false, refuse(wire.LoadTimeout)
		}
		return r.Loader == "", nil
	}
	b.mu.Lock()
	no = t.stops[r.Loader]
	if t.pending == r.Loader {
		t.pending = ""
	}
	b.stopped = slices.DeleteFunc(b.stopped, func(s stop) bool { return s.loader == r.Loader }) // it is the answer, not something the page did
	b.mu.Unlock()
	switch {
	case no != nil:
		return false, no
	case r.Error == "net::ERR_ABORTED": // a download, or an answer without a page (204)
		return false, refuse(wire.NotAPage)
	}
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if b.after(wait, gen) { // the browser's error page is there now
		b.lost()
	}
	no = refuse(wire.LoadFailed)
	no.Detail = netError(r.Error)
	return false, no
}

// after waits until something has been committed after generation gen.
func (b *browser) after(ctx context.Context, gen int64) bool {
	for {
		b.mu.Lock()
		now := b.gen
		b.mu.Unlock()
		if now > gen {
			return true
		}
		if !pause(ctx, 5*time.Millisecond) {
			return false
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func netError(s string) string {
	s = strings.TrimPrefix(s, "net::")
	if len(s) > 64 || !strings.HasPrefix(s, "ERR_") || strings.ContainsFunc(s, func(c rune) bool { return !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') }) {
		return ""
	}
	return s
}

// lost: the page the last answer was about is not there any more, and nothing has taken its place. Back returns to it.
func (b *browser) lost() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.shown.loader != "" {
		b.keep(b.shown)
		b.shown = page{}
	}
}

// keep remembers a page for back, which asks for it again: not the answer to a form.
func (b *browser) keep(p page) {
	if p.answer {
		return
	}
	b.previous = append(b.previous, p.at)
	if len(b.previous) > 100 {
		b.previous = b.previous[1:]
	}
}

// finish ends a loading action: from now on nothing navigates. A navigation that is still under way is stopped, or it would
// end on an error page when the window closes.
func (b *browser) finish() {
	b.mu.Lock()
	b.action = nil
	t := b.tab
	stop := t != nil && t.pending != ""
	if stop {
		t.pending = ""
	}
	b.mu.Unlock()
	if stop {
		b.send(t.session, "Page.stopLoading", nil)
	}
}

// settled waits until the document has loaded and it and the network have been quiet, as layer 1 does (render.go): the load
// event, or DOMContentLoaded when load does not come in 60% of the time; then 500 ms without a request and 300 ms without a
// change of the document, for at most b.settle. A page that goes on to another document is waited for again.
func (b *browser) settled(ctx context.Context) bool {
	end, ok := ctx.Deadline()
	if !ok {
		return false
	}
	grace := time.Until(end) * 6 / 10
	var loader string
	var from time.Time // when this document was ready
	last, changed := -1, time.Now()
	for ctx.Err() == nil {
		b.mu.Lock()
		t := b.tab
		d := t.doc
		quiet := len(t.inflight) == 0 && t.pending == "" && time.Since(t.lastNet) >= 500*time.Millisecond
		b.mu.Unlock()
		if d.loader != loader {
			loader, from, last = d.loader, time.Time{}, -1
		}
		if d.void {
			return true
		}
		if d.load || d.dom && time.Since(d.at) > grace {
			if from.IsZero() {
				from = time.Now()
			}
			var n int
			one, cancel := context.WithTimeout(ctx, time.Second)
			err := b.run(one, t, `() => globalThis.__mut || 0`, &n)
			cancel()
			if err != nil || n != last {
				last, changed = n, time.Now()
			}
			if err == nil && quiet && time.Since(changed) >= 300*time.Millisecond {
				return true
			}
			if time.Since(from) > b.settle {
				return false
			}
		}
		pause(ctx, 50*time.Millisecond)
	}
	return false
}

// remote is what the Runtime domain says about a value.
type remote struct {
	Result struct {
		Value json.RawMessage `json:"value"`
		ID    string          `json:"objectId"`
	} `json:"result"`
	Exception *struct {
		Text string `json:"text"`
	} `json:"exceptionDetails"`
}

// call calls a function in the pod's own world of the main frame. Without a group it returns a value, with one the handle of an object in that group.
func (b *browser) call(ctx context.Context, t *tab, group, function string, args []any) (*remote, error) {
	var w struct {
		ID int64 `json:"executionContextId"`
	}
	if err := b.conn.Call(ctx, t.session, "Page.createIsolatedWorld", obj{"frameId": t.target, "worldName": world}, &w); err != nil {
		return nil, err
	}
	list := make([]obj, len(args))
	for i, a := range args {
		list[i] = obj{"value": a}
	}
	params := obj{"functionDeclaration": function, "executionContextId": w.ID, "arguments": list, "returnByValue": group == "", "silent": true}
	if group != "" {
		params["objectGroup"] = group
	}
	r := &remote{}
	if err := b.conn.Call(ctx, t.session, "Runtime.callFunctionOn", params, r); err != nil {
		return nil, err
	}
	if r.Exception != nil {
		return nil, errors.New("the script failed")
	}
	return r, nil
}

// run calls a function in the pod's own world of the main frame, and decodes what it returns.
func (b *browser) run(ctx context.Context, t *tab, function string, result any, args ...any) error {
	r, err := b.call(ctx, t, "", function, args)
	if err != nil || result == nil {
		return err
	}
	return json.Unmarshal(r.Result.Value, result)
}

// runForNodes calls one that returns an array: a string, and nodes, of which it returns the handles. The group is the caller's to release.
func (b *browser) runForNodes(ctx context.Context, t *tab, group, function string, args ...any) (text string, nodes []string, err error) {
	r, err := b.call(ctx, t, group, function, args)
	if err != nil {
		return "", nil, err
	}
	var list struct {
		Result []struct {
			Name  string `json:"name"`
			Value struct {
				Value any    `json:"value"`
				ID    string `json:"objectId"`
			} `json:"value"`
		} `json:"result"`
	}
	if err := b.conn.Call(ctx, t.session, "Runtime.getProperties", obj{"objectId": r.Result.ID, "ownProperties": true}, &list); err != nil {
		return "", nil, err
	}
	for i, p := range list.Result { // in the order of the array, its length last
		switch {
		case p.Name == "length":
			return text, nodes, nil
		case p.Name != strconv.Itoa(i):
			return "", nil, errors.New("not an array")
		case i == 0:
			text, _ = p.Value.Value.(string)
		default:
			nodes = append(nodes, p.Value.ID)
		}
	}
	return "", nil, errors.New("not an array")
}

// committed is the address the browser process has for the main frame: not what the page's process says.
func (b *browser) committed(ctx context.Context, t *tab) (string, error) {
	var h struct {
		Index   int `json:"currentIndex"`
		Entries []struct {
			URL string `json:"url"`
		} `json:"entries"`
	}
	if err := b.conn.Call(ctx, t.session, "Page.getNavigationHistory", nil, &h); err != nil {
		return "", err
	}
	if h.Index < 0 || h.Index >= len(h.Entries) {
		return "", errors.New("no entry")
	}
	return h.Entries[h.Index].URL, nil
}

// schemeNow is the scheme the tab comes from, empty when nothing has been open.
func (b *browser) schemeNow() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tab == nil {
		return ""
	}
	return b.tab.comesFrom()
}
