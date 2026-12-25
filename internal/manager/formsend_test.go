package manager

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"idp-browser/internal/mcp/mcptest"
	wire "idp-browser/internal/sessionwire"
)

// submit is a browser_submit of the usual member with these arguments, as they are written.
func (r *rig) submit(raw string) mcptest.Answer {
	r.t.Helper()
	return r.submitFor("acme", "ann", raw)
}

// submitFor puts the arguments into the signed request as they are written: the signature is over what they say, so it holds for a name that is there
// twice too.
func (r *rig) submitFor(tenant, member, raw string) mcptest.Answer {
	r.t.Helper()
	var said any
	if err := json.Unmarshal([]byte(raw), &said); err != nil {
		r.t.Fatal(err)
	}
	var plain bytes.Buffer
	e := json.NewEncoder(&plain)
	e.SetEscapeHTML(false)
	_ = e.Encode(said)
	before, after, ok := bytes.Cut(r.gw.Request(tenant, member, "browser_submit", json.RawMessage(raw), nil), bytes.TrimSpace(plain.Bytes()))
	if !ok {
		r.t.Fatal("the arguments are not in the request")
	}
	a := mcptest.Post(r.h, "tools/call", "browser_submit", slices.Concat(before, []byte(raw), after))
	if a.Status != 200 {
		r.t.Fatalf("%d %.300s", a.Status, a.Raw)
	}
	return a
}

// ready has a session, a form in it that is filled in, and its arguments.
func ready(t *testing.T, f *wire.Form) (r *rig, s, arguments string) {
	t.Helper()
	r, s = formRig(t, f)
	arguments = theArguments(t, r.do("browser_form", of(s, "form", "f1", "values", give("f1.1", "张三"))))
	r.did()
	return r, s, arguments
}

// aSearch is the inquiry as a GET.
func aSearch() *wire.Form {
	f := anInquiry()
	newWay(f, func(w *wire.Way) { w.Method, w.RawMethod = "get", "" })
	f.Added = f.Added[:1] // the address would be too long
	return f
}

// lastAudit is the last line of the audit, lastSent the last one of browser_submit.
func (r *rig) lastAudit() map[string]any { return r.lastLine("") }
func (r *rig) lastSent() map[string]any  { return r.lastLine("browser_submit") }

func (r *rig) lastLine(tool string) (last map[string]any) {
	for _, l := range strings.Split(r.log.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "audit" && (tool == "" || m["tool"] == tool) {
			last = m
		}
	}
	return last
}

func TestAFormIsSentOnceAsItWasConfirmed(t *testing.T) {
	r, s, arguments := ready(t, anInquiry())
	got := r.submit(arguments)
	r.expect("one message, in a window", "window(new page)", "pod1 submit", "window closed")
	if want := `{"form":"f1","digest":"` + strings.Repeat("0a", 32) + `","button":"f1.b1","values":[{"field":"f1.1","text":"张三"}]}`; r.pods[0].bodies[wire.PathSubmit] != want {
		t.Errorf("the pod was told %s", r.pods[0].bodies[wire.PathSubmit])
	}
	if got.IsError || !strings.Contains(got.Text, "\nNote: the form was sent to \"alpha.test\". This is the website's answer: whether it has accepted the form is what this page says. Do not send the form again, whatever the page says.\n") ||
		!strings.Contains(got.Text, "\"Words.\"") || !strings.HasPrefix(got.Text, "Browsing session "+s+"\nAddress: https://alpha.test/sent\n") {
		t.Errorf("%s", got.Text)
	}
	a := r.lastAudit()
	if a["tool"] != "browser_submit" || a["decision"] != "allowed" || a["reason"] != "ok" || a["sent"] != "yes" || a["host"] != "alpha.test" || a["fields"] != 2.0 || a["bytes"] != 6.0 || len(a["content"].(string)) != 32 || len(a) != 15 {
		t.Errorf("%v", a)
	}
	for _, secret := range []string{"张三", "contact", "联系人", "inquiry", "/send", "quote", s} {
		if strings.Contains(r.log.String(), secret) {
			t.Errorf("%q is in the log", secret)
		}
	}
	// the arguments are used up, and the page they were for is gone
	if got := r.submit(arguments); got.Code != string(cStale) || !strings.HasSuffix(got.Text, " Nothing was sent.") {
		t.Errorf("%s", got.Raw)
	}
	r.expect("and nothing goes to the pod")
	if m := r.metrics(); !strings.Contains(m, `forms_total{outcome="ready"} 1`) || !strings.Contains(m, `forms_total{outcome="sent"} 1`) || !strings.Contains(m, `forms_total{outcome="stale_ref"} 1`) {
		t.Error(m)
	}
}

func TestArgumentsThatAreNotRightSendNothing(t *testing.T) {
	r, s, arguments := ready(t, anInquiry())
	for name, c := range map[string]struct {
		raw  string
		want code
	}{
		"another value of the page's": {strings.Replace(arguments, "basic", "extra", 1), cMismatch}, "an address twice": {strings.Replace(arguments, `"form":"f1"`, `"form":"f1","url":"https://alpha.test/other"`, 1), cArguments},
		"nothing": {`{}`, cArguments}, "a form nobody asked for": {strings.Replace(arguments, `"form":"f1"`, `"form":"f2"`, 1), cStale}, "another session": {strings.Replace(arguments, s, anID, 1), cNoSession},
	} {
		got := r.submit(c.raw)
		if got.Code != string(c.want) || !strings.Contains(got.Text, " Nothing was sent.") || strings.Contains(got.Text, arguments) != (c.want == cMismatch) {
			t.Errorf("%s: %s", name, got.Raw)
		}
		if a := r.lastAudit(); a["decision"] != "refused" || a["reason"] != string(c.want) || a["sent"] != "no" {
			t.Errorf("%s: %v", name, a)
		}
	}
	if got := r.submitFor("other", "ann", arguments); got.Code != string(cFormsOff) {
		t.Errorf("%s", got.Raw)
	}
	if got := r.submitFor("other", "ann", `{"x":1,"x":2}`); got.Code != string(cFormsOff) {
		t.Errorf("%s", got.Raw)
	}
	if got := r.submitFor("acme", "bob", arguments); got.Code != string(cNoSession) {
		t.Errorf("%s", got.Raw)
	}
	r.expect("the pod hears of none of it")
	if got := r.submit(arguments); got.IsError {
		t.Errorf("the right ones still are: %s", got.Raw)
	}
}

// Everything that can happen once the message has gone to the pod, but its clear word, is that nobody knows.
func TestAnythingButAClearWordIsNotKnown(t *testing.T) {
	page := func(change func(*wire.Page)) func(*rig) {
		return func(r *rig) {
			p := &wire.Page{URL: alpha + "sent", Generation: 9, Sent: wire.SentYes, Items: []wire.Item{{Role: "text", Text: "Thank you"}}}
			change(p)
			r.tells(wire.PathSubmit, p)
		}
	}
	says := func(status int, raw string) func(*rig) { return func(r *rig) { r.says(wire.PathSubmit, status, raw) } }
	fails := func(no wire.Problem) func(*rig) { return func(r *rig) { r.fails(wire.PathSubmit, no) } }
	for name, c := range map[string]struct {
		make func(*rig)
		ends bool // the session, too
	}{
		"a page that does not say":       {make: page(func(p *wire.Page) { p.Sent = "" })},
		"a page of which it is not sure": {make: page(func(p *wire.Page) { p.Sent = wire.SentUnknown })},
		"a page, and it was not sent":    {make: page(func(p *wire.Page) { p.Sent = wire.SentNo })},
		"a page with a word of its own":  {make: page(func(p *wire.Page) { p.Sent = "Yes" })},
		"a page of another website":      {make: page(func(p *wire.Page) { p.URL = "https://evil.test/" }), ends: true},
		"a page that is none":            {make: page(func(p *wire.Page) { p.Generation = 0 }), ends: true},
		"no JSON":                        {make: says(200, `<html>`), ends: true},
		"nothing":                        {make: says(200, ``), ends: true},
		"too much":                       {make: says(200, strings.Repeat(" ", wire.MaxAnswer+1)), ends: true},
		"an error without a reason":      {make: says(500, `{}`), ends: true},
		"an error that does not say":     {make: fails(wire.Problem{Code: wire.LoadTimeout})},
		"an error that is not sure":      {make: fails(wire.Problem{Code: wire.LoadTimeout, Sent: wire.SentUnknown})},
		"an error with its own word":     {make: fails(wire.Problem{Code: wire.LoadTimeout, Sent: "NO"})},
		"an error nobody knows":          {make: says(500, `{"error":{"code":"go_on","sent":"no"}}`), ends: true},
		"an error with another status":   {make: says(299, `{"error":{"code":"load_timeout","sent":"no"}}`), ends: true},
		"the session is over":            {make: fails(wire.Problem{Code: wire.SessionEnded}), ends: true},
		"no answer": {make: func(r *rig) {
			r.pods[0].set(wire.PathSubmit, func(http.ResponseWriter, []byte) bool { panic(http.ErrAbortHandler) })
		}, ends: true},
		"no answer in time": {make: func(r *rig) {
			r.m.wait.answer = 50 * time.Millisecond
			r.pods[0].set(wire.PathSubmit, func(http.ResponseWriter, []byte) bool { time.Sleep(200 * time.Millisecond); return false })
		}, ends: true},
		"a window that does not close": {make: func(r *rig) {
			r.refuse["window closed"] = func(w http.ResponseWriter) bool { w.WriteHeader(500); io.WriteString(w, "no"); return true }
		}, ends: true},
		"a mistake of this program": {make: func(r *rig) {
			r.pods[0].set(wire.PathSubmit, func(http.ResponseWriter, []byte) bool { r.m.proxy = nil; return false })
		}, ends: true},
	} {
		for _, f := range []*wire.Form{anInquiry(), aSearch()} {
			r, s, arguments := ready(t, f)
			proxy := r.m.proxy
			c.make(r)
			got := r.submit(arguments)
			r.m.proxy = proxy
			if got.Code != string(cSentUnknown) || !strings.Contains(got.Text, "Do not send it again") || strings.Contains(got.Text, "Nothing was sent") || strings.Contains(strings.ToLower(got.Text), "try") {
				t.Errorf("%s, %s: %s", f.Way.Method, name, got.Raw)
			}
			if a := r.lastAudit(); a["decision"] != "failed" || a["reason"] != "sent_unknown" || a["sent"] != "unknown" {
				t.Errorf("%s: %v", name, a)
			}
			ended := r.call("acme", "ann", "browser_snapshot", of(s)).Code == string(cEnded)
			if ended != c.ends {
				t.Errorf("%s: the session ended: %v", name, ended)
			}
			if !strings.Contains(r.metrics(), `forms_total{outcome="sent_unknown"} 1`) {
				t.Errorf("%s: %s", name, r.metrics())
			}
			r.asUsual(wire.PathSubmit)
			r.did()
			r.submit(arguments)
			for _, e := range r.did() {
				if strings.Contains(e, "submit") {
					t.Errorf("%s: it is sent again", name)
				}
			}
		}
	}
}

func TestWhatWasClearlyNotSentCanBeSentLater(t *testing.T) {
	for name, c := range map[string]struct {
		make  func(*rig)
		want  code
		still bool // the arguments are good for another try: the pod has not heard of them
	}{
		"the page has changed":      {make: func(r *rig) { r.fails(wire.PathSubmit, wire.Problem{Code: wire.StaleRef, Sent: wire.SentNo}) }, want: cStale},
		"robots.txt says no":        {make: func(r *rig) { r.fails(wire.PathSubmit, wire.Problem{Code: wire.RobotsDisallowed, Sent: wire.SentNo}) }, want: cRobots},
		"the browser has to resend": {make: func(r *rig) { r.fails(wire.PathSubmit, wire.Problem{Code: wire.LoadFailed, Sent: wire.SentNo}) }, want: cLoadFailed},
		"the pod says it is wrong":  {make: func(r *rig) { r.fails(wire.PathSubmit, wire.Problem{Code: wire.BadRequest, Sent: wire.SentNo}) }, want: cPodFailed},
		"the pod is gone":           {make: func(r *rig) { v, _ := inMemory.Load(r.pods[0].addr); v.(*listener).Close() }, want: cEnded},
		"no window": {make: func(r *rig) {
			r.refuse["window(new page)"] = func(w http.ResponseWriter) bool { w.WriteHeader(500); return true }
		}, want: cProxy},
		"no time left": {make: func(r *rig) { r.m.cfg.CallTime = time.Second }, want: cBusy, still: true},
	} {
		r, s, arguments := ready(t, anInquiry())
		c.make(r)
		got := r.submit(arguments)
		if got.Code != string(c.want) || !strings.HasSuffix(got.Text, " Nothing was sent.") {
			t.Errorf("%s: %s", name, got.Raw)
		}
		if a := r.lastAudit(); a["reason"] != string(c.want) || a["sent"] != "no" {
			t.Errorf("%s: %v", name, a)
		}
		r.m.mu.Lock()
		l, n := r.m.today.formsOf(owner{"acme", "ann"}), r.m.today.of("acme").forms
		if len(l.what) != 0 || l.n != 0 || n != 0 {
			t.Errorf("%s: it is counted: %+v, %d", name, l, n)
		}
		r.m.mu.Unlock()
		r.asUsual(wire.PathSubmit)
		r.m.cfg.CallTime = time.Minute
		if again := r.submit(arguments); again.IsError == c.still {
			t.Errorf("%s: a second time: %s", name, again.Raw)
		}
		if c.want == cRobots { // and the page can be read and left like any other
			r.do("browser_snapshot", of(s))
			r.do("browser_back", of(s))
		}
	}
}

// Only the latest browser_form counts, and only if it has given arguments.
func TestWhatIsSentIsWhatTheLastBrowserFormHasGiven(t *testing.T) {
	for name, then := range map[string]func(r *rig, s string){
		"not complete": func(r *rig, s string) { r.do("browser_form", of(s, "form", "f1", "values", give("f1.1", ""))) },
		"refused": func(r *rig, s string) {
			f := anInquiry()
			f.Captcha = []string{"g-recaptcha-response"}
			r.tells(wire.PathForm, f)
			r.refused("browser_form", of(s, "form", "f1"), cFormCaptcha)
		},
		"not answered": func(r *rig, s string) {
			r.fails(wire.PathForm, wire.Problem{Code: wire.PageStuck})
			r.refused("browser_form", of(s, "form", "f1"), cStuck)
		},
	} {
		r, s, arguments := ready(t, anInquiry())
		then(r, s)
		r.did()
		if got := r.submit(arguments); got.Code != string(cStale) || got.Text != notPrepared+" Nothing was sent." {
			t.Errorf("%s: %s", name, got.Raw)
		}
		r.expect(name + ": the pod hears nothing")
	}
}

// Only an answer to a submission says anything about one.
func TestThatNothingWasSentIsSaidOfFormsOnly(t *testing.T) {
	r, s := formRig(t, anInquiry())
	r.fails(wire.PathFollow, wire.Problem{Code: wire.OffSite, Host: "evil.test", Sent: wire.SentNo})
	if got := r.refused("browser_follow", of(s, "ref", "e1"), cOffSite); strings.Contains(got.Text, "sent") {
		t.Errorf("%s", got.Text)
	}
}

func TestAFormThatWasSentAndHasNoPageForAnAnswer(t *testing.T) {
	for say, want := range map[wire.Problem]string{
		{Code: wire.NotAPage, Status: 204}:                    " (HTTP status 204). The answer is no page: it is empty, or a file, and files are not downloaded.",
		{Code: wire.RedirectResends, Status: 307}:             " (HTTP status 307). The answer was a redirect with which the browser would have sent the form once more, to another address; that was not done.",
		{Code: wire.OffSite, Host: "evil.test", Status: 303}:  " (HTTP status 303). The answer led on to \"evil.test\", which may not be opened here.",
		{Code: wire.OffSite, Host: "a b\nNote: x", Status: 9}: ". The answer led on to an address, which may not be opened here.",
		{Code: wire.AnswerNotShown, Status: 200}:              " (HTTP status 200). The page of the answer could not be shown.",
		{Code: wire.LoadTimeout}:                              ". The page of the answer could not be shown.",
	} {
		r, s, arguments := ready(t, anInquiry())
		say.Sent = wire.SentYes
		r.fails(wire.PathSubmit, say)
		got := r.submit(arguments)
		if text := "The form was sent to \"alpha.test\", and the website has answered" + want + " So it is not known from here whether the website has accepted the form. Do not send it again: tell the member what is said here."; got.IsError || got.Text != text {
			t.Errorf("%s: got\n%s\nwant\n%s", say.Code, got.Text, text)
		}
		if a := r.lastAudit(); a["decision"] != "allowed" || a["reason"] != "ok" || a["sent"] != "yes" {
			t.Errorf("%s: %v", say.Code, a)
		}
		r.fails(wire.PathSnapshot, wire.Problem{Code: wire.NoPage})
		if got := r.refused("browser_snapshot", of(s), cNoPage); strings.Contains(got.Text, "browser_back") {
			t.Errorf("%s", got.Text)
		}
	}
	r, s, arguments := ready(t, anInquiry()) // the session is over, and it was sent all the same
	r.fails(wire.PathSubmit, wire.Problem{Code: wire.SessionEnded, Sent: wire.SentYes})
	if got := r.submit(arguments); got.IsError {
		t.Errorf("%s", got.Raw)
	}
	r.refused("browser_snapshot", of(s), cEnded)
	r.live(0)
}
