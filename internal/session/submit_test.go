package session

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-browser/internal/devtools"
	wire "idp-browser/internal/sessionwire"
)

// aForm is a page at https://example.com/ with one form, f1, as it was read.
func aForm(method string) *form {
	return &form{number: "f1", digest: "d", Charset: "utf-8", Way: way{URL: "https://example.com/send?old=1#top", Method: method, Enctype: "application/x-www-form-urlencoded"},
		Buttons: []*button{{id: "f1.b1", Kind: "submit", Name: "go", Value: "1", At: 9, Way: way{URL: "https://example.com/send?old=1#top", Method: method, Enctype: "application/x-www-form-urlencoded"}}},
		Fields:  []*field{{id: "f1.1", Kind: "text", Name: "a", Seen: true}}}
}

func TestTheTwoEncodingsOfAForm(t *testing.T) {
	list := []entry{{name: "a b", value: "ü*-._~!'()"}, {name: "x\ny", value: "1\r\n2\r3\n4"}, {name: `"q"`, value: ""}, {name: "f", file: true}}
	if got, want := urlencoded(list), "a+b=%C3%BC*-._%7E%21%27%28%29&x%0D%0Ay=1%0D%0A2%0D%0A3%0D%0A4&%22q%22=&f="; got != want {
		t.Errorf("%s, want\n%s", got, want)
	}
	body, _ := multipart(list, func() string { return "BB" })
	if want := "--BB\r\nContent-Disposition: form-data; name=\"a b\"\r\n\r\nü*-._~!'()\r\n--BB\r\nContent-Disposition: form-data; name=\"x%0D%0Ay\"\r\n\r\n1\r\n2\r\n3\r\n4\r\n" +
		"--BB\r\nContent-Disposition: form-data; name=\"%22q%22\"\r\n\r\n\r\n--BB\r\nContent-Disposition: form-data; name=\"f\"; filename=\"\"\r\nContent-Type: application/octet-stream\r\n\r\n\r\n--BB--\r\n"; body != want {
		t.Errorf("%q, want\n%q", body, want)
	}
	if body, _ := multipart(nil, func() string { return "BB" }); body != "--BB--\r\n" || urlencoded(nil) != "" {
		t.Errorf("%q", body)
	}
	if a, b := drawBoundary(), drawBoundary(); a == b || len(a) != len("----WebKitFormBoundary")+16 {
		t.Errorf("%s %s", a, b)
	}
}

// A value that ended its part would write the parts after it.
func TestABoundaryIsNotInAnyValue(t *testing.T) {
	for _, list := range [][]entry{{{name: "a", value: "--B1\r\nContent-Disposition: form-data; name=\"admin\"\r\n\r\n1"}, {name: "b", value: "B2"}}, {{name: "B1", value: ""}, {name: "xB2x", value: "1"}}} {
		draws := 0
		body, boundary := multipart(list, func() string { draws++; return fmt.Sprintf("B%d", draws) })
		if boundary != "B3" || strings.Count(body, "--B3\r\n") != 2 {
			t.Errorf("%s: %q", boundary, body)
		}
	}
}

func TestAFormIsWrittenFromWhatWasReadAndTheValuesOnly(t *testing.T) {
	f := aForm("post")
	f.Buttons = append(f.Buttons, &button{id: "f1.b2", Kind: "submit", Name: "off", Off: true, Way: f.Way}, &button{id: "f1.b3", Kind: "image", At: 0, Way: f.Way})
	f.Fields = []*field{
		{id: "f1.1", Kind: "text", Name: "a", Value: "was", Seen: true, At: 1}, {Kind: "text", Name: "trap", Value: "t", At: 2}, {id: "f1.2", Kind: "textarea", Name: "b", Seen: true, At: 3},
		{id: "f1.3", Kind: "select", Name: "s", Seen: true, Options: []opt{{Value: "x", At: 4}, {Value: "y", Chosen: true, At: 4}}, At: 4}, {id: "f1.4", Kind: "select", Name: "m", Multiple: true, Seen: true, Options: []opt{{Value: "1", At: 5}, {Value: "2", At: 5}}, At: 5},
		{id: "f1.5", Kind: "checkbox", Name: "k", Seen: true, Options: []opt{{Value: "on", Chosen: true, At: 6}}, At: 6}, {id: "f1.6", Kind: "text", Name: "ro", Value: "r", ReadOnly: true, Seen: true, At: 7}, {id: "f1.7", Kind: "password", Name: "p", Seen: true, At: 8},
		{id: "f1.8", Kind: "file", Name: "f", Seen: true, At: 8}, {Kind: "checkbox", Name: "hid", Options: []opt{{Value: "h", Chosen: true, At: 8}}, At: 8},
	}
	text := func(id, s string) wire.Value { return wire.Value{Field: id, Text: s} }
	pick := func(id string, n ...int) wire.Value { return wire.Value{Field: id, Chosen: append([]int{}, n...)} }
	for _, c := range []struct {
		button string
		values []wire.Value
		want   string // empty: refused
	}{
		{"f1.b1", nil, "a=was&trap=t&b=&s=y&k=on&ro=r&p=&f=&hid=h&go=1"},
		{"f1.b3", nil, "x=0&y=0&a=was&trap=t&b=&s=y&k=on&ro=r&p=&f=&hid=h"},
		{"f1.b1", []wire.Value{text("f1.1", ""), text("f1.2", "1\n2"), pick("f1.3", 0), pick("f1.4", 0, 1), pick("f1.5")}, "a=&trap=t&b=1%0D%0A2&s=x&m=1&m=2&ro=r&p=&f=&hid=h&go=1"},
		{"f1.b1", []wire.Value{text("f1.1", strings.Repeat("ü", 2000))}, "a=" + strings.Repeat("%C3%BC", 2000) + "&trap=t&b=&s=y&k=on&ro=r&p=&f=&hid=h&go=1"},
		{"", nil, ""},
		{"f1.b2", nil, ""},
		{"f1.b9", nil, ""},
		{"f1.b1", []wire.Value{text("f1.9", "x")}, ""},
		{"f1.b1", []wire.Value{text("", "x")}, ""}, // nor one that cannot be seen
		{"f1.b1", []wire.Value{text("f1.1", "x"), text("f1.1", "y")}, ""},
		{"f1.b1", []wire.Value{text("f1.1", "1\n2")}, ""},
		{"f1.b1", []wire.Value{text("f1.1", "1\r2")}, ""},
		{"f1.b1", []wire.Value{text("f1.1", strings.Repeat("x", 2001))}, ""},
		{"f1.b1", []wire.Value{text("f1.1", strings.Repeat("ü", 1500)), text("f1.2", strings.Repeat("ü", 1500))}, ""},
		{"f1.b1", []wire.Value{text("f1.6", "x")}, ""},
		{"f1.b1", []wire.Value{text("f1.7", "x")}, ""},
		{"f1.b1", []wire.Value{text("f1.8", "x")}, ""},
		{"f1.b1", []wire.Value{pick("f1.1", 0)}, ""},
		{"f1.b1", []wire.Value{text("f1.3", "x")}, ""},
		{"f1.b1", []wire.Value{pick("f1.3")}, ""},
		{"f1.b1", []wire.Value{pick("f1.3", 0, 1)}, ""},
		{"f1.b1", []wire.Value{pick("f1.3", 2)}, ""},
		{"f1.b1", []wire.Value{pick("f1.3", -1)}, ""},
		{"f1.b1", []wire.Value{pick("f1.4", 1, 0)}, ""},
		{"f1.b1", []wire.Value{pick("f1.4", 0, 0)}, ""},
	} {
		_, list, err := f.entries(c.button, c.values)
		if (err != nil) != (c.want == "") || err == nil && urlencoded(list) != c.want {
			t.Errorf("%s %.200v: %s %v, want\n%s", c.button, c.values, urlencoded(list), err, c.want)
		}
	}
}

// Without any button a form is sent by the Enter key, or not at all.
func TestAFormWithoutAButtonGoesOutFromItsOnlyTextField(t *testing.T) {
	one := &field{id: "f1.1", Kind: "search", Name: "q", Seen: true}
	other := func(kind string, seen bool) *field { return &field{id: "f1.2", Kind: kind, Name: "o", Seen: seen} }
	for _, c := range []struct {
		name    string
		fields  []*field
		buttons []*button
		ok      bool
	}{
		{"one field", []*field{one}, nil, true},
		{"and others that nobody writes in", []*field{one, other("hidden", false), other("select", true), other("checkbox", true), other("text", false)}, nil, true},
		{"two", []*field{one, other("email", true)}, nil, false},
		{"none", []*field{other("select", true)}, nil, false},
		{"of more than one line", []*field{other("textarea", true)}, nil, false},
		{"a button all the same", []*field{one}, []*button{{id: "f1.b1", Kind: "submit"}}, false},
		{"one that is disabled", []*field{one}, []*button{{id: "f1.b1", Kind: "submit", Off: true}}, false},
	} {
		if _, _, err := (&form{Fields: c.fields, Buttons: c.buttons}).entries("", nil); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// on is a form on its way, in a tab that is blank.
func (s *sent) on(t *testing.T, method string) *sending {
	t.Helper()
	o := &sending{}
	f := aForm(method)
	f.page = mustParse(t, "https://example.com/contact")
	if _, no := f.write(o, wire.Submit{Button: "f1.b1", Values: []wire.Value{{Field: "f1.1", Text: "secret"}}}, s.rules, s.site); no != nil {
		t.Fatal(no)
	}
	s.sending = o
	return o
}

// ask is a request of the main frame, held; before is the one it is a redirect of.
func (s *sent) ask(id, method, url, before string) {
	e := obj{"requestId": id, "resourceType": "Document", "frameId": "T", "networkId": "L" + id, "request": obj{"url": url, "method": method, "headers": obj{"accept": "text/html", "origin": "null"}}}
	if before != "" {
		e["redirectedRequestId"] = before
	}
	b, _ := json.Marshal(e)
	s.event("S", "Fetch.requestPaused", b)
}

func (s *sent) answer(id string, status int) {
	b, _ := json.Marshal(obj{"requestId": id, "resourceType": "Document", "frameId": "T", "networkId": "L" + id, "responseStatusCode": status, "request": obj{"url": "https://example.com/send?old=1", "method": "POST"}})
	s.event("S", "Fetch.requestPaused", b)
}

// stopOf is why a request of the main frame was stopped.
func (s *sent) stopOf(loader string) *refusal {
	s.browser.mu.Lock()
	defer s.browser.mu.Unlock()
	return s.tab.stops[loader]
}

// listen keeps the whole of what the browser is told, in order.
func (s *sent) listen() func() []string {
	var mu sync.Mutex
	var all []string
	send := s.send
	s.send = func(session, method string, params any) {
		b, _ := json.Marshal(params)
		mu.Lock()
		all = append(all, method+" "+string(b))
		mu.Unlock()
		send(session, method, params)
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(all)
	}
}

const sendsTo = "https://example.com/send?old=1"

// The one request that is let go is the one that was expected, once, and it is what makes it "may have been sent".
func TestOneRequestCarriesTheForm(t *testing.T) {
	s := pretend(t)
	told := s.listen()
	o := s.on(t, "post")
	if o.url != sendsTo {
		t.Fatalf("%+v", o) // the fragment is not in what the browser asks for
	}
	s.ask("1", "GET", sendsTo, "")
	if s.became(t, "1") != goesOn || o.sent != wire.SentUnknown {
		t.Errorf("%s %+v", s.became(t, "1"), o)
	}
	first := told()[0]
	if body := base64.StdEncoding.EncodeToString([]byte("a=secret&go=1")); !strings.Contains(first, `"postData":"`+body+`"`) || !strings.Contains(first, `"method":"POST"`) || !strings.Contains(first, `"interceptResponse":true`) ||
		!strings.Contains(first, `{"name":"Origin","value":"https://example.com"}`) || !strings.Contains(first, `{"name":"accept","value":"text/html"}`) || strings.Contains(first, `"null"`) {
		t.Errorf("%s", first)
	}
	s.answer("1", 200) // the same request, and no second one
	if s.became(t, "1") != goesOn || o.sent != wire.SentYes || o.status != 200 {
		t.Errorf("%s %+v", s.became(t, "1"), o)
	}
	s.ask("2", "GET", sendsTo, "") // asked again by the browser itself
	if s.became(t, "2") != isStopped || s.tab.stops["L2"].Code != wire.AnswerNotShown {
		t.Errorf("%s %+v", s.became(t, "2"), s.tab.stops)
	}
	s.ask("3", "POST", "https://www.example.com/again", "1")
	if s.became(t, "3") != isStopped || s.tab.stops["L3"].Code != wire.RedirectResends || s.tab.stops["L3"].Host != "www.example.com" {
		t.Errorf("%s %+v", s.became(t, "3"), s.tab.stops)
	}
	if n := strings.Count(strings.Join(told(), "\n"), "postData"); n != 1 {
		t.Errorf("the form was given to %d requests", n)
	}

	s = pretend(t) // of a GET the browser's own request is what goes out
	told, o = s.listen(), s.on(t, "get")
	if o.url != "https://example.com/send?a=secret&go=1" {
		t.Fatalf("%+v", o)
	}
	s.ask("1", "GET", o.url, "")
	if s.became(t, "1") != goesOn || told()[0] != `Fetch.continueRequest {"interceptResponse":true,"requestId":"1"}` {
		t.Errorf("%s", told())
	}
}

func TestAnotherRequestThanTheFormsIsStopped(t *testing.T) {
	for name, ask := range map[string]func(*sent){
		"another address": func(s *sent) { s.ask("1", "GET", "https://example.com/send", "") },
		"with a fragment": func(s *sent) { s.ask("1", "GET", sendsTo+"#top", "") },
		"another method":  func(s *sent) { s.ask("1", "POST", sendsTo, "") },
		"a redirect":      func(s *sent) { s.ask("1", "GET", sendsTo, "0") },
	} {
		s := pretend(t)
		told, o := s.listen(), s.on(t, "post")
		ask(s)
		if s.became(t, "1") != isStopped || o.sent != wire.SentNo || s.tab.stops["L1"].Code != wire.LoadFailed {
			t.Errorf("%s: %s %+v", name, s.became(t, "1"), o)
		}
		s.ask("2", "GET", sendsTo, "") // it is over: nothing goes out after "no"
		if s.became(t, "2") != isStopped || strings.Contains(strings.Join(told(), "\n"), "postData") {
			t.Errorf("%s: %q", name, told())
		}
	}
}

// Whoever comes first decides: the request that is let go, or the action that gives it up.
func TestAFormThatWasGivenUpDoesNotGoOut(t *testing.T) {
	s := pretend(t)
	told, o := s.listen(), s.on(t, "post")
	if sent, _ := s.browser.became(o, true); sent != wire.SentNo {
		t.Errorf("%s", sent)
	}
	if got := told(); len(got) != 1 || !strings.HasPrefix(got[0], "Page.stopLoading") {
		t.Errorf("%q", got) // before it was decided
	}
	s.ask("1", "GET", sendsTo, "")
	if s.became(t, "1") != isStopped || o.sent != wire.SentNo {
		t.Errorf("a request was let go after it was said that there was none: %s", s.became(t, "1"))
	}
	if no := s.stopOf("L1"); no == nil || no.Detail != "another_request" { // as the form's, and not by what else there is to say against it
		t.Errorf("%+v", no)
	}

	s = pretend(t)
	o = s.on(t, "post")
	s.ask("1", "GET", sendsTo, "")
	if sent, status := s.browser.became(o, true); sent != wire.SentUnknown || status != 0 {
		t.Errorf("%s %d", sent, status)
	}
	s.answer("1", 500)
	s.ask("2", "POST", "https://example.com/again", "1") // and what comes after it was given up is stopped as before
	if no := s.stopOf("L2"); s.became(t, "2") != isStopped || no == nil || no.Code != wire.RedirectResends {
		t.Errorf("%s %+v", s.became(t, "2"), no)
	}

	for i := range 200 { // both at once
		s := pretend(t)
		o := s.on(t, "post")
		var wg sync.WaitGroup
		wg.Go(func() { s.ask("1", "GET", sendsTo, "") })
		sent, _ := s.browser.became(o, true)
		wg.Wait()
		if out := s.became(t, "1") == goesOn; out != (sent == wire.SentUnknown) {
			t.Fatalf("%d: let go %v, and the answer says %s", i, out, sent)
		}
	}
}

// A page that came without a request is not the answer. Of a POST nobody has heard then; the address of a GET has the values in it.
func TestAPageNobodyWasAskedForIsNotTheAnswer(t *testing.T) {
	for method, want := range map[string]string{"post": wire.SentNo, "get": wire.SentUnknown} {
		s := pretend(t)
		o := s.on(t, method)
		s.commit("L9", o.url)
		if sent, _ := s.browser.became(o, false); !o.unasked || sent != want {
			t.Errorf("%s: %+v", method, o)
		}
		s = pretend(t)
		o = s.on(t, method)
		s.ask("1", "GET", o.url, "")
		s.commit("L1", o.url)
		if o.unasked || o.sent != wire.SentUnknown || s.sending != nil || !s.tab.doc.answer {
			t.Errorf("%s: %+v", method, o)
		}
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("FAKE_BROWSER") != "" {
		fakeBrowser()
		return
	}
	os.Exit(m.Run())
}

// fakeBrowser goes wherever it is told to and asks nobody for it, as with a page it has already.
func fakeBrowser() {
	in, out := bufio.NewReader(os.NewFile(3, "in")), os.NewFile(4, "out")
	for {
		b, err := in.ReadBytes(0)
		if err != nil {
			return
		}
		var m struct {
			ID     int64
			Method string
			Params struct{ URL string }
		}
		_ = json.Unmarshal(b[:len(b)-1], &m)
		if m.Method != "Page.navigate" {
			fmt.Fprintf(out, `{"id":%d,"result":{}}`+"\x00", m.ID)
			continue
		}
		fmt.Fprintf(out, `{"method":"Page.frameNavigated","sessionId":"S","params":{"frame":{"id":"T","loaderId":"N%d","url":%q}}}`+"\x00", m.ID, m.Params.URL)
		fmt.Fprintf(out, `{"id":%d,"result":{"frameId":"T","loaderId":"N%d"}}`+"\x00", m.ID, m.ID)
	}
}

func TestAPageNobodyWasAskedForIsLeft(t *testing.T) {
	s := pretend(t)
	conn, err := devtools.Start(os.Args[0], nil, []string{"FAKE_BROWSER=1"}, s.event)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Process.Kill(); <-conn.Exited() })
	s.conn, s.send = conn, conn.Send
	at := mustParse(t, "https://example.com/contact")
	s.tab.doc = document{loader: "L0", judged: true}
	s.shown = page{loader: "L0", at: at}
	o := s.on(t, "post")
	s.sending = nil
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	no := s.carry(ctx, mustParse(t, o.url), o)
	if no == nil || no.Code != wire.LoadFailed || no.Detail != "not_asked_for" || o.sent != wire.SentNo || !s.tab.doc.void {
		t.Errorf("%+v %+v, the tab has %+v", no, o, s.tab.doc)
	}
	if len(s.previous) != 1 || s.previous[0].URL() != at.URL() { // the page of the form, and nothing that came after it
		t.Errorf("%+v", s.previous)
	}
}

func TestBackDoesNotReturnToTheAnswerOfAForm(t *testing.T) {
	s := pretend(t)
	at := mustParse(t, "https://example.com/")
	s.keep(page{at: at})
	s.keep(page{at: at, answer: true})
	if len(s.previous) != 1 {
		t.Errorf("%d pages", len(s.previous))
	}
}

// Every answer to a submit says what became of the request, and only "no" says that there was none.
func TestEveryAnswerToASubmitSaysWhatBecameOfIt(t *testing.T) {
	const body = `{"form":"f1","digest":"d","button":"f1.b1","values":[]}`
	p, s := stub(t)
	is := func(name, body string, code wire.Code, sent string) {
		t.Helper()
		if _, no, raw := p.say(s, wire.PathSubmit, body); no.Code != code || no.Sent != sent || !no.PageVisible && code != wire.BadRequest {
			t.Errorf("%s: %s, want %s and %q", name, raw, code, sent)
		}
	}
	is("before a claim", body, wire.NotClaimed, wire.SentNo)
	if code, _, raw := p.say(s, wire.PathClaim, goodClaim); code != 200 {
		t.Fatalf("%s", raw)
	}
	is("nonsense", `{"form":1}`, wire.BadRequest, wire.SentNo)
	is("no page", body, wire.StaleRef, wire.SentNo)
	is("more than a message may have", `{"form":"`+strings.Repeat("x", wire.MaxSubmitBody)+`"}`, wire.BadRequest, wire.SentNo)
	is("as much as only a submit may have", `{"form":"`+strings.Repeat("x", wire.MaxSubmitBody-100)+`"}`, wire.StaleRef, wire.SentNo)
	if _, no, raw := p.say(s, wire.PathOpen, `{"url":"`+strings.Repeat("x", wire.MaxBody)+`"}`); no.Code != wire.BadRequest || strings.Contains(string(raw), "sent") {
		t.Errorf("%s", raw)
	}
	p.act.Store(true)
	is("busy", body, wire.Busy, wire.SentNo)
	p.act.Store(false)

	submit := messages[wire.PathSubmit]
	defer func() { messages[wire.PathSubmit] = submit }()
	long := func(sent string) message {
		return message{true, func(*Pod, wire.Claims, []byte) (any, error) {
			return &wire.Page{Title: strings.Repeat("x", wire.MaxAnswer), Sent: sent}, nil
		}}
	}
	messages[wire.PathSubmit] = long(wire.SentYes)
	is("an answer that is too large", body, wire.TooLarge, wire.SentYes)
	messages[wire.PathSubmit] = long("")
	is("one that does not say", body, wire.TooLarge, wire.SentUnknown)
	messages[wire.PathSubmit] = message{true, action(true, func(*Pod, context.Context, []byte) (any, error) { panic("a mistake") })}
	is("a mistake", body, wire.SessionEnded, wire.SentUnknown)
	messages[wire.PathSubmit] = submit
	is("after the end", body, wire.SessionEnded, wire.SentNo)

	no := refuse(wire.LoadFailed) // what is known is kept when the session has ended meanwhile
	no.Sent, no.Status = wire.SentYes, 303
	if got := p.problem(no); got.Code != wire.SessionEnded || got.Sent != wire.SentYes || got.Status != 303 {
		t.Errorf("%+v", got)
	}
}
