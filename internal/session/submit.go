package session

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"idp-browser/internal/addr"
	wire "idp-browser/internal/sessionwire"
)

// Sending a form (platform design docs/adr/browser-forms-design.md 4.3, ADR-0001 D41). The page that has the form is left first, for a blank one. Then
// this process navigates to where the form goes, and gives the browser's request the form's method and body while it is held. So no script of the
// page is there when the member's values are, no event tells anybody of them, and the one request that carries them is let go here, once.

// sending is a form on its way, and what is known of its request.
type sending struct {
	method string // GET or POST
	url    string // what the browser has to ask for first, without the fragment
	kind   string // the Content-Type of a POST, and its body
	body   string
	origin string // of the form's page

	// sent is wire.SentNo, SentUnknown or SentYes, and empty for as long as nobody has decided. To let the request go is to take it, and so is
	// to say that it was not let go: whoever comes first has decided it for the other. mu held.
	sent    string
	id      string // the request that was let go
	status  int    // of the website's answer
	unasked bool   // a page came of it, and nobody had been asked for the request
}

// submit sends a form as it was read. Whatever comes of it, the answer says what became of the request.
func (p *Pod) submit(ctx context.Context, body []byte) (any, error) {
	o := &sending{}
	pg, no := p.sendForm(ctx, body, o)
	sent, status := p.b.became(o, no != nil)
	if no != nil {
		out := *no
		out.Sent, out.Status = sent, status
		return nil, &out
	}
	pg.Sent = sent
	return pg, nil
}

func (p *Pod) sendForm(ctx context.Context, body []byte, o *sending) (*wire.Page, *refusal) {
	var m wire.Submit
	if wire.DecodeStrictly(body, &m) != nil {
		return nil, refuse(wire.BadRequest)
	}
	b := p.b
	var f *form
	b.mu.Lock()
	if b.tab != nil {
		f = b.tab.doc.forms[m.Form]
	}
	s := b.site
	b.mu.Unlock()
	if f == nil || f.digest != m.Digest { // another document, or read again since
		return nil, refuse(wire.StaleRef)
	}
	to, no := f.write(o, m, b.rules, s)
	if no != nil {
		return nil, no
	}
	if no := b.askRobots(ctx, b.table(), to); no != nil {
		return nil, no
	}
	early, cancel := context.WithTimeout(ctx, loadTime(ctx))
	defer cancel()
	if no := b.carry(early, to, o); no != nil {
		return nil, no
	}
	return p.show(ctx, early, false, false)
}

// carry goes to where the form goes, from a blank page, and has deliver make the request of that navigation the form's.
func (b *browser) carry(ctx context.Context, to target, o *sending) *refusal {
	if no := b.depart(ctx); no != nil {
		return no
	}
	b.mu.Lock()
	b.sending = o
	b.mu.Unlock()
	if _, no := b.goTo(ctx, to, o.origin+"/"); no != nil {
		return no
	}
	b.mu.Lock()
	t, d, unasked := b.tab, b.tab.doc, o.unasked
	b.mu.Unlock()
	if !unasked {
		return nil
	}
	no := refuse(wire.LoadFailed) // whatever this page is, it is not the answer
	no.Detail = "not_asked_for"
	b.leave(t, d, no)
	b.whyLeft()
	return no
}

// write makes the request of a form (steps 2 and 3), and says where it goes. Nothing of it is anybody's but the pod's yet.
func (f *form) write(o *sending, m wire.Submit, r *rules, s site) (target, *refusal) {
	how, entries, err := f.entries(m.Button, m.Values)
	if err != nil {
		return target{}, refuse(wire.BadRequest)
	}
	cannot := func(what string) (target, *refusal) {
		no := refuse(wire.FormUnsupported)
		no.Detail = what
		return target{}, no
	}
	switch {
	case f.Charset != "utf-8":
		return target{}, refuse(wire.FormCharset)
	case how.Method != "get" && how.Method != "post":
		return cannot("method")
	case how.Method == "post" && how.Enctype != "application/x-www-form-urlencoded" && how.Enctype != "multipart/form-data":
		return cannot("enctype")
	}
	raw := how.URL
	if how.Method == "get" { // which is always urlencoded, and takes the place of the query there was
		rest, fragment, has := strings.Cut(raw, "#")
		rest, _, _ = strings.Cut(rest, "?")
		if raw = rest + "?" + urlencoded(entries); has {
			raw += "#" + fragment
		}
		if how.URL != "" && len(raw) > addr.MaxURL {
			return target{}, refuse(wire.FormTooLong)
		}
	}
	to, no := r.judge(s, "", raw)
	if no != nil {
		return target{}, no
	}
	if to.Scheme != "https" || f.page.Scheme != "https" {
		no := refuse(wire.FormInsecure)
		no.Host = to.Host
		return target{}, no
	}
	o.method, o.url, o.origin = strings.ToUpper(how.Method), to.Address.URL(), strings.TrimSuffix(f.page.Address.URL(), f.page.Path)
	switch {
	case how.Method == "get":
	case how.Enctype == "multipart/form-data":
		var boundary string
		o.body, boundary = multipart(entries, drawBoundary)
		o.kind = "multipart/form-data; boundary=" + boundary
	default:
		o.body, o.kind = urlencoded(entries), "application/x-www-form-urlencoded"
	}
	return to, nil
}

// depart leaves the page that is open for a blank one. None of its scripts runs after this. Back returns to it.
func (b *browser) depart(ctx context.Context) *refusal {
	b.goes.Lock()
	defer b.goes.Unlock()
	b.mu.Lock()
	t := b.tab
	t.blanking, t.pending = true, "" // as in leave
	b.mu.Unlock()
	if err := b.blank(ctx, t); err != nil {
		b.mu.Lock()
		t.blanking = false
		b.mu.Unlock()
		return refuse(wire.PageStuck)
	}
	b.lost()
	return nil
}

// deliver decides about a request of the main frame while a form is on its way (steps 6 and 7) and returns what to tell the browser; nothing for the step
// that hold judges like any other, a redirect that is a GET. The first request has to be the one this process navigates to, to the letter; it gets
// the form's method and body, and no other ever does. mu held.
func (b *browser) deliver(t *tab, e *request) (method string, params obj) {
	o := b.sending
	var no *refusal
	switch {
	case o.sent == "" && e.Previous == "" && e.Request.Method == http.MethodGet && e.Request.URL == o.url:
		o.sent, o.id = wire.SentUnknown, e.ID
		t.pending, t.passed[e.Loader], t.hops[e.ID] = e.Loader, e.Request.URL, "https"
		return "Fetch.continueRequest", o.request(e)
	case o.sent == "" || o.sent == wire.SentNo:
		o.sent = wire.SentNo
		no = refuse(wire.LoadFailed)
		no.Detail = "another_request"
	case e.Previous == "": // the browser asks again, of itself (Critical-CH)
		no = refuse(wire.AnswerNotShown)
	case e.Request.Method != http.MethodGet: // 307 and 308: the same body to another address
		no = refuse(wire.RedirectResends)
		if u, err := url.Parse(e.Request.URL); err == nil {
			no.Host = shortHost(u.Hostname())
		}
	default:
		return "", nil
	}
	t.stop(e.Loader, no)
	return "Fetch.failRequest", obj{"requestId": e.ID, "errorReason": "Aborted"}
}

// request is what the browser's request is turned into. The answer to it is held once more, so that it is known that there is one.
func (o *sending) request(e *request) obj {
	p := obj{"requestId": e.ID, "interceptResponse": true}
	if o.method == http.MethodGet {
		return p
	}
	headers := []obj{{"name": "Content-Type", "value": o.kind}, {"name": "Origin", "value": o.origin}}
	for k, v := range e.Request.Headers {
		if !slices.Contains([]string{"content-type", "origin"}, strings.ToLower(k)) {
			headers = append(headers, obj{"name": k, "value": v})
		}
	}
	p["method"], p["headers"], p["postData"] = o.method, headers, base64.StdEncoding.EncodeToString([]byte(o.body))
	return p
}

// answered is the answer to a request that was let go here, held before the browser does anything with it. It has the request's own ID.
func (b *browser) answered(session string, e *request) {
	b.mu.Lock()
	if o := b.sending; o != nil && o.id == e.ID && e.Status != 0 {
		o.sent, o.status = wire.SentYes, e.Status
	}
	b.mu.Unlock()
	b.send(session, "Fetch.continueRequest", obj{"requestId": e.ID})
}

// arrived is the first document after the blank page. If nobody was asked for the request, it came from somewhere else, as a page fetched ahead does,
// and is not the answer. mu held.
func (o *sending) arrived() {
	if o.sent == "" || o.sent == wire.SentNo {
		o.unasked, o.sent = true, o.unreleased()
	}
}

// unreleased is what is known of a request that was never let go, once the browser has been told to make it. A POST was not sent. The address of a GET
// has the values in it, and a page that came of it without a request can read them there: nobody knows whom it tells.
func (o *sending) unreleased() string {
	if o.method == http.MethodGet {
		return wire.SentUnknown
	}
	return wire.SentNo
}

// became says what became of the request. When the action gives it up, the load is stopped before that is decided: a request that is held even now can
// then not be let go any more, by anybody. b.sending stays, for deliver to stop what is still to come, until there is another document or the next load.
func (b *browser) became(o *sending, gaveUp bool) (sent string, status int) {
	b.mu.Lock()
	t, begun := b.tab, b.sending == o
	b.mu.Unlock()
	if gaveUp && begun {
		b.send(t.session, "Page.stopLoading", nil)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case o.sent != "":
	case begun:
		o.sent = o.unreleased()
	default:
		o.sent = wire.SentNo
	}
	return o.sent, o.status
}

// unsaid is what an answer to a submit says about the request when submit did not come to say it: before it was begun nothing was let go. After that
// (a panic) nobody knows.
func unsaid(begun bool, c wire.Code) string {
	if !begun || c == wire.Busy {
		return wire.SentNo
	}
	return wire.SentUnknown
}
