package session

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"

	wire "idp-browser/internal/sessionwire"
)

// Reading a form (platform design docs/adr/browser-forms-design.md 3.2 and 4.1, ADR-0001 D41). forms.js says what is there; here it is kept, for
// a submit, and shown, for the manager. What this file must not do is let the page notice: that a form is read, and which, is the model's doing.

//go:embed forms.js
var formsScript string

// pageScript is read.js with the functions it numbers the forms with, and formScript the reading of one form.
var (
	pageScript = "(mode, caps) => (" + readScript + ")(mode, caps, (" + formsScript + ")(caps))"
	formScript = "(n, caps) => (" + formsScript + ")(caps).read(n)"
)

var formShape = regexp.MustCompile(`^f([1-9]|1[0-9]|20)$`) // wire.MaxForms

// form is what was read of one. A submit is written from it and from nothing else.
type form struct {
	// why it is not here
	Gone bool   `json:"gone,omitempty"`
	Odd  string `json:"odd,omitempty"`
	Long bool   `json:"long,omitempty"`

	URL     string    `json:"url,omitempty"` // of the document, as the page's process has it
	Title   string    `json:"t"`
	Charset string    `json:"cs"`
	Way     way       `json:"w"`
	Fields  []*field  `json:"f"`
	Buttons []*button `json:"b"`
	Path    []place   `json:"p,omitempty"`   // the nodes its submission passes, the window aside
	Window  bool      `json:"win,omitempty"` // that one is not to be asked for its listeners

	number    string
	digest    string
	page      target
	listeners []string
}

type way struct {
	URL     string `json:"u"`
	Method  string `json:"m"`
	Enctype string `json:"e"`
	Action  string `json:"a"` // as written
	As      string `json:"r"`
}

// field is a control, or the radio buttons of one name.
type field struct {
	id       string // of one that can be seen: f1.1
	Kind     string `json:"k"`
	Name     string `json:"n"`
	Label    string `json:"l"`
	Seen     bool   `json:"s"`
	At       int    `json:"at"` // its place among the form's controls: what goes out does so in this order
	Value    string `json:"v"`
	Options  []opt  `json:"o"`
	Multiple bool   `json:"m"`
	Required bool   `json:"q"`
	ReadOnly bool   `json:"ro"`
	Auto     string `json:"ac"`
	High     int    `json:"hi"`
	Low      int    `json:"lo"`
	Min      string `json:"min"`
	Max      string `json:"max"`
	Step     string `json:"step"`
	Pattern  string `json:"re"`
}

type opt struct {
	Text   string `json:"t"`
	Value  string `json:"v"`
	Chosen bool   `json:"c"`
	At     int    `json:"at"`
}

type button struct {
	id      string // f1.b1
	Kind    string `json:"k"`
	Name    string `json:"n"`
	Value   string `json:"v"`
	Label   string `json:"l"`
	Seen    bool   `json:"s"`
	At      int    `json:"at"`
	Off     bool   `json:"off"`
	Way     way    `json:"w"`
	Told    bool   `json:"on"` // it has a listener as an attribute, and is not to be asked
	listens bool
}

// place is a node on the way of a submit event.
type place struct {
	What string `json:"w"` // form, ancestor, document
	Told bool   `json:"on"`
}

// chooses: a field one chooses in; in the others one writes.
func (f *field) chooses() bool {
	return f.Kind == "checkbox" || f.Kind == "radio" || f.Kind == "select"
}

// enters: the Enter key sends it, which is how a form without a submit button goes out: from the one field to write in that can be seen, on one line.
func (f *form) enters() bool {
	var in []*field
	for _, d := range f.Fields {
		if d.Seen && !d.chooses() && d.Kind != "file" {
			in = append(in, d)
		}
	}
	return len(in) == 1 && in[0].Kind != "textarea"
}

// readForm reads a form anew and keeps it in the place of what was read of it before.
func (p *Pod) readForm(ctx context.Context, body []byte) (any, error) {
	var r wire.FormRef
	if err := wire.DecodeStrictly(body, &r); err != nil {
		return nil, err
	}
	if !formShape.MatchString(r.Form) || r.Generation < 1 {
		return nil, wire.BadRequest
	}
	b := p.b
	b.mu.Lock()
	if b.tab == nil || r.Generation < b.tab.doc.first || r.Generation > b.gen || b.tab.doc.forms == nil {
		b.mu.Unlock()
		return nil, wire.StaleRef
	}
	d := b.tab.doc
	delete(d.forms, r.Form)
	b.mu.Unlock()

	var f *form
	var out *wire.Form
	no := b.steady(ctx, func(t *tab) (string, error) {
		var err error
		f, err = b.askForm(ctx, t, r.Form)
		if err != nil {
			return "", err
		}
		return f.URL, nil
	}, func(at target) {
		if b.tab.doc.loader != d.loader {
			f = nil
			return
		}
		if f.refusal() == nil {
			f.page = at
			d.forms[r.Form] = f
			out = f.wire(b.gen)
		}
	})
	switch {
	case no != nil:
		return nil, no
	case f == nil:
		return nil, wire.StaleRef
	case out == nil:
		return nil, f.refusal()
	}
	return out, nil
}

// refusal is why a form cannot be kept, or nil.
func (f *form) refusal() *refusal {
	switch {
	case f.Gone:
		return refuse(wire.NoSuchRef)
	case f.Odd != "":
		no := refuse(wire.FormUnsupported)
		no.Detail = "page"
		if slices.Contains([]string{"frame", "custom_element", "controls"}, f.Odd) {
			no.Detail = f.Odd
		}
		return no
	case f.Long || f.long():
		return refuse(wire.FormTooLong)
	}
	return nil
}

// long: the script has seen to it roughly; it runs in the page's process.
func (f *form) long() bool {
	n := len(f.Title)
	add := func(s ...string) {
		n += 16
		for _, x := range s {
			n += len(x)
		}
	}
	for _, d := range f.Fields {
		add(d.Name, d.Label, d.Value)
		for _, o := range d.Options {
			add(o.Text, o.Value)
			if len(o.Value) > wire.MaxWritten { // it has to be on the card as it is
				return true
			}
		}
	}
	for _, x := range f.Buttons {
		add(x.Name, x.Label, x.Value)
	}
	return n > wire.MaxForm
}

// askForm reads a form once.
func (b *browser) askForm(ctx context.Context, t *tab, number string) (*form, error) {
	const group = "form"
	defer b.send(t.session, "Runtime.releaseObjectGroup", obj{"objectGroup": group}) // the page's own memory of its nodes is not to change by this
	n, _ := strconv.Atoi(number[1:])
	text, nodes, err := b.runForNodes(ctx, t, group, formScript, n, caps)
	if err != nil {
		return nil, err
	}
	f := &form{}
	if err := json.Unmarshal([]byte(text), f); err != nil {
		return nil, err
	}
	if f.Gone || f.Odd != "" || f.Long {
		return f, nil
	}
	if len(nodes) != len(f.Path)+len(f.Buttons) || len(f.Path) == 0 {
		return nil, errors.New("not the nodes that were asked for")
	}
	seen := 0
	for _, d := range f.Fields {
		if d.Seen {
			seen++
			d.id = fmt.Sprintf("%s.%d", number, seen)
		}
	}
	for i, x := range f.Buttons {
		x.id = fmt.Sprintf("%s.b%d", number, i+1)
	}
	if err := b.askListeners(ctx, t, group, f, nodes); err != nil {
		return nil, err
	}
	f.number = number
	kept, err := json.Marshal(obj{"title": f.Title, "charset": f.Charset, "way": f.Way, "fields": f.Fields, "buttons": f.Buttons})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(kept)
	f.digest = hex.EncodeToString(sum[:])
	return f, nil
}

// askListeners finds out where the page listens for the form being submitted. The browser tells it to a debugger only (getEventListeners of the
// command line; ADR-0001 D41 has why not DOMDebugger.getEventListeners), and about the listeners of the page's own world only when it is asked there. So
// it is asked there, with everything forbidden that a script of the page could notice: a listener that has a getter for its function would run it.
// What cannot be answered that way is taken for a listener.
func (b *browser) askListeners(ctx context.Context, t *tab, group string, f *form, nodes []string) error {
	quiet := func(more obj) obj {
		more["silent"], more["throwOnSideEffect"], more["objectGroup"] = true, true, group
		return more
	}
	var fn, window struct {
		Result struct {
			ID          string `json:"objectId"`
			Type        string `json:"type"`
			Description string `json:"description"`
		} `json:"result"`
	}
	if err := b.conn.Call(ctx, t.session, "Runtime.evaluate", quiet(obj{"expression": "getEventListeners", "includeCommandLineAPI": true}), &fn); err != nil {
		return err
	}
	if err := b.conn.Call(ctx, t.session, "Runtime.evaluate", quiet(obj{"expression": "this"}), &window); err != nil {
		return err
	}
	// A page can put a function of its own under this name. This is what the browser's own says of itself, and no other can: "[native code]" is no
	// JavaScript, and of the browser's functions a page gets only ones with other names, or none.
	genuine := fn.Result.Type == "function" && fn.Result.Description == "function getEventListeners() { [native code] }"
	ask := func(id string, kinds ...string) (bool, error) {
		if !genuine || id == "" {
			return true, nil
		}
		args := []obj{{"objectId": fn.Result.ID}, {"objectId": id}}
		for _, k := range kinds {
			args = append(args, obj{"value": k})
		}
		var r struct {
			Result struct {
				Value any `json:"value"`
			} `json:"result"`
			Exception any `json:"exceptionDetails"`
		}
		const listens = `function(of, node, ...kinds) { const all = of(node); for (let i = 0; i < kinds.length; i++) if (kinds[i] in all) return true; return false }`
		err := b.conn.Call(ctx, t.session, "Runtime.callFunctionOn", quiet(obj{"functionDeclaration": listens, "objectId": fn.Result.ID, "arguments": args, "returnByValue": true}), &r)
		return r.Exception != nil || r.Result.Value != false, err
	}
	// theirs is a node of the pod's world as the page's world has it, and whether it has a closed shadow root.
	theirs := func(id string) (theirs string, closed bool, err error) {
		var d struct {
			Node struct {
				ID    int64 `json:"backendNodeId"`
				Roots []struct {
					Type string `json:"shadowRootType"`
				} `json:"shadowRoots"`
			} `json:"node"`
		}
		if err := b.conn.Call(ctx, t.session, "DOM.describeNode", obj{"objectId": id, "depth": 0}, &d); err != nil {
			return "", false, err
		}
		for _, r := range d.Node.Roots {
			closed = closed || r.Type == "closed"
		}
		var r struct {
			Object struct {
				ID string `json:"objectId"`
			} `json:"object"`
		}
		err = b.conn.Call(ctx, t.session, "DOM.resolveNode", obj{"backendNodeId": d.Node.ID, "objectGroup": group}, &r)
		return r.Object.ID, closed, err
	}
	node := func(i int, told bool, kinds ...string) (bool, error) {
		if told {
			return true, nil
		}
		// What is in an element with a closed shadow root may be passed on into that, and who listens there cannot be seen from outside.
		id, closed, err := theirs(nodes[i])
		if err != nil || closed {
			return closed, err
		}
		return ask(id, kinds...)
	}
	hears := func(what string) {
		if !slices.Contains(f.listeners, what) {
			f.listeners = append(f.listeners, what)
		}
	}
	for i, at := range f.Path {
		if slices.Contains(f.listeners, at.What) {
			continue
		}
		on, err := node(i, at.Told, "submit", "formdata")
		if err != nil {
			return err
		}
		if on {
			hears(at.What)
		}
	}
	on, err := f.Window, error(nil)
	if !on {
		on, err = ask(window.Result.ID, "submit", "formdata")
	}
	if err != nil {
		return err
	}
	if on {
		hears("window")
	}
	for i, x := range f.Buttons {
		if x.listens, err = node(len(f.Path)+i, x.Told, "click"); err != nil {
			return err
		}
	}
	return nil
}

var captchas = []string{"g-recaptcha-response", "h-captcha-response", "cf-turnstile-response"}

// wire is the form as the manager gets it: hidden values by their length, but for the short ones, and a password never.
func (f *form) wire(gen int64) *wire.Form {
	out := &wire.Form{Form: f.number, Digest: f.digest, Page: f.page.URL(), Generation: gen, Name: clean(f.Title, wire.MaxShort), Charset: clean(f.Charset, 40), Way: f.Way.wire(), Listeners: f.listeners}
	name := func(s string) string { return clean(s, wire.MaxShort) }
	upTo := func(s string, most int) (string, int) {
		if n := utf8.RuneCountInString(s); n > most {
			return "", n
		}
		return s, 0
	}
	for _, d := range f.Fields {
		if slices.Contains(captchas, d.Name) && d.Value == "" && !d.chooses() {
			out.Captcha = append(out.Captcha, d.Name)
		}
		if !d.Seen && !d.chooses() {
			if d.Name != "" { // it is not sent
				a := wire.Added{Name: name(d.Name), Kind: clean(d.Kind, 20), Required: d.Required}
				a.Value, a.Length = upTo(d.Value, wire.MaxShown)
				out.Added = append(out.Added, a)
			}
			continue
		}
		x := wire.Field{Field: d.id, Kind: clean(d.Kind, 20), Label: name(d.Label), Name: name(d.Name), Multiple: d.Multiple, Required: d.Required, ReadOnly: d.ReadOnly, Autocomplete: name(d.Auto),
			MaxLength: d.High, MinLength: d.Low, Min: name(d.Min), Max: name(d.Max), Step: name(d.Step), Pattern: name(d.Pattern)}
		x.Value, x.Length = upTo(d.Value, wire.MaxWritten)
		for _, o := range d.Options {
			x.Options = append(x.Options, wire.Option{Text: name(o.Text), Sends: o.Value, Chosen: o.Chosen})
		}
		if d.Seen {
			out.Fields = append(out.Fields, x)
		} else {
			out.Unseen = append(out.Unseen, x)
		}
	}
	for _, x := range f.Buttons {
		out.Buttons = append(out.Buttons, wire.Button{Button: x.id, Kind: clean(x.Kind, 20), Label: name(x.Label), Name: cut(x.Name), Value: cut(x.Value), Way: x.Way.wire(), Listens: x.listens, Disabled: x.Off, Invisible: !x.Seen})
	}
	return out
}

// cut is s as it is, but no longer than a name may be.
func cut(s string) string {
	if r := []rune(s); len(r) > wire.MaxShort {
		return string(r[:wire.MaxShort])
	}
	return s
}

func (w way) wire() wire.Way {
	return wire.Way{URL: w.URL, Method: clean(w.Method, 20), Enctype: clean(w.Enctype, 60), RawAction: clean(w.Action, wire.MaxShort), RawMethod: clean(w.As, 40)}
}
