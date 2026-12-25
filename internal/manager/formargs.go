package manager

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"idp-browser/internal/addr"
	wire "idp-browser/internal/sessionwire"
)

// The arguments of browser_submit, which are what the member is asked (platform design docs/adr/browser-forms-design.md 3.3). They are made here and
// nowhere else: once for the model to copy, and again of what it gives back, which has to be the same as a whole. So every line of the card is
// true, or nothing is sent.

const (
	partOfPage  = 3 << 10  // bytes of the page's own words among them
	partOfArgs  = 10 << 10 // and of all of them: idp-host gives the model 16 KiB of a result
	mostBlank   = 20       // names of fields that stay empty; of the others the number is told
	mostAdded   = 40
	mostPreset  = 20
	mostPressed = 200 // characters of what a button sends
	mostName    = 80  // of a name on the card
)

type submission struct {
	Session   string   `json:"session"`
	Page      string   `json:"page"`
	URL       string   `json:"url"`
	Form      string   `json:"form"`
	Method    string   `json:"method"`
	Title     string   `json:"title,omitempty"`
	Button    *press   `json:"button,omitempty"`
	Fields    []shown  `json:"fields"`
	Blank     []string `json:"blank,omitempty"`
	BlankMore int      `json:"blankMore,omitempty"`
	Preset    []shown  `json:"preset,omitempty"`
	Added     []extra  `json:"added,omitempty"`
	AddedMore int      `json:"addedMore,omitempty"`
	Repeat    string   `json:"repeat,omitempty"`
}

type press struct {
	Field string `json:"field"`
	Label string `json:"label"`
	Sends string `json:"sends,omitempty"`
}

// shown is a field that goes out with a value; Value and Sends are a string, of several choices a list, and nil where the member is told nothing.
type shown struct {
	Field string `json:"field,omitempty"`
	Label string `json:"label"`
	Kind  string `json:"kind"` // text, choice, choices or tick
	Value any    `json:"value,omitempty"`
	Sends any    `json:"sends,omitempty"`
}

// extra is what the page sends besides: its value, or how long that is.
type extra struct {
	Name   string  `json:"name"`
	Value  *string `json:"value,omitempty"`
	Length int     `json:"length,omitempty"`
}

// filled is a form with everything in it.
type filled struct {
	args   submission
	json   string // of args, as the model is to copy it
	button string
	values []wire.Value // what is not as the page has it
	bytes  int          // of the values that are sent for the member
	to     destination

	content string // what stands for what it says (formledger.go)
	asOf    uint64 // when it was looked up whether the same was sent before
}

// fill puts the answers into a form, where they are given, and leaves in the other fields what the page has there.
func fill(session string, f *wire.Form, g goes, b *wire.Button, given map[string]answer, repeat string) (*filled, error) {
	out := &filled{to: g.to, args: submission{Session: session, Page: g.page, URL: g.url, Form: f.Form, Method: "POST", Title: oneLine(f.Name, mostName), Fields: []shown{}, Repeat: repeat}}
	a, unlisted, length := &out.args, 0, len(g.url) // length is what the address of a GET comes to
	goesOut := func(name string, values ...string) {
		for _, v := range values {
			length += len(url.QueryEscape(name)) + len(url.QueryEscape(v)) + 2
		}
	}
	if g.get {
		a.Method = "GET"
	}
	if b != nil {
		p, ok := pressed(b)
		if !ok {
			return nil, no(cFormUnsupported)
		}
		out.button, a.Button, length = b.Button, p, length+len(url.QueryEscape(p.Sends))
	}
	for _, d := range f.Fields {
		if d.Length > 0 {
			return nil, no(cFormTooLong) // the pod has not said what is in it, so nobody can be asked about it
		}
		if d.Name == "" {
			continue // it is not sent
		}
		has := present(d)
		v, ok := given[d.Field]
		if !ok && neverFilled(d) && !chosen[d.Kind] && !d.ReadOnly {
			v, ok = answer{}, true
		}
		if ok && !v.is(has) {
			has = v
			out.values = append(out.values, wire.Value{Field: d.Field, Text: has.text, Chosen: has.picked})
			out.bytes += len(has.text)
		}
		goesOut(d.Name, sentBy(d, has)...)
		s, ok := show(d, has)
		switch {
		case !ok:
			return nil, no(cFormUnsupported)
		case s.Value != nil || s.Sends != nil:
			s.Field = d.Field
			a.Fields = append(a.Fields, s)
		case len(a.Blank) < mostBlank:
			a.Blank = append(a.Blank, s.Label)
		default:
			a.BlankMore++
			unlisted += len(s.Label)
		}
	}
	for _, d := range f.Unseen {
		has := present(d)
		if d.Name == "" || len(has.picked) == 0 {
			continue
		}
		goesOut(d.Name, sentBy(d, has)...)
		s, ok := show(d, has)
		if !ok || len(a.Preset) == mostPreset {
			return nil, no(cFormUnsupported) // each of them says something for the member, so none is left out
		}
		if s.Value == nil && s.Sends == nil {
			s.Value = "" // it is sent all the same, and there is no list of blanks for what nobody sees
		}
		a.Preset = append(a.Preset, s)
	}
	for _, x := range f.Added {
		if x.Kind == "hidden" && strings.EqualFold(x.Name, "_charset_") {
			x.Value, x.Length = "UTF-8", 0 // which is what the pod sends in it
		}
		goesOut(x.Name, x.Value)
		length += x.Length
		if len(a.Added) == mostAdded {
			a.AddedMore++
			continue
		}
		e := extra{Name: called(x.Name, x.Kind), Length: x.Length}
		if x.Length == 0 && asItLooks(x.Value) {
			e.Value = &x.Value
		} else if x.Length == 0 {
			e.Length = utf8.RuneCountInString(x.Value)
		}
		a.Added = append(a.Added, e)
	}
	out.json = argumentsOf(a)
	if a.words()+unlisted-out.bytes > partOfPage || out.bytes > wire.MaxValues || len(out.json) > partOfArgs || g.get && length > addr.MaxURL {
		return nil, no(cFormTooLong)
	}
	return out, nil
}

// pressed is a button as the member is told of it, if that is possible: it can say one thing and send another.
func pressed(b *wire.Button) (*press, bool) {
	p := &press{Field: b.Button, Label: called(b.Label, b.Name)}
	switch {
	case b.Kind == "image" && b.Name == "":
		p.Sends = "x=0&y=0"
	case b.Kind == "image":
		p.Sends = b.Name + ".x=0&" + b.Name + ".y=0"
	case b.Name != "":
		p.Sends = b.Name + "=" + b.Value
	}
	return p, asItLooks(p.Sends) && utf8.RuneCountInString(b.Name+b.Value) <= mostPressed
}

// show is a field as the member is told of it, without Value and Sends when it is blank; not ok when what it sends cannot be shown.
func show(d wire.Field, has answer) (s shown, ok bool) {
	s = shown{Label: called(d.Label, d.Name), Kind: "text"}
	if !chosen[d.Kind] {
		if has.text != "" {
			s.Value = has.text
		}
		return s, true
	}
	texts, all := optionTexts(d), sentBy(d, has)
	said, differ := []string{}, false
	for n, i := range has.picked {
		said = append(said, texts[i])
		differ = differ || texts[i] != all[n]
		if !asItLooks(all[n]) {
			return s, false
		}
	}
	many := d.Kind == "select" && d.Multiple
	switch {
	case d.Kind == "checkbox":
		if s.Kind = "tick"; len(all) > 0 {
			s.Sends = all[0]
		}
	case many:
		if s.Kind = "choices"; len(all) > 0 {
			s.Value = said
		}
		if differ {
			s.Sends = all
		}
	default:
		if s.Kind = "choice"; len(all) > 0 && said[0]+all[0] != "" {
			s.Value = said[0]
		}
		if differ {
			s.Sends = all[0]
		}
	}
	return s, true
}

// sentBy is what the website gets of a field.
func sentBy(d wire.Field, has answer) (out []string) {
	if !chosen[d.Kind] {
		return []string{has.text}
	}
	for _, i := range has.picked {
		out = append(out, d.Options[i].Sends)
	}
	return out
}

// called is a name of the page's for the card, or the next best one when nothing of it can be seen.
func called(name, instead string) string {
	if n := oneLine(name, mostName); n != "" {
		return n
	}
	return oneLine(instead, mostName)
}

// asItLooks: every character of s gets as far as the card. What cannot be seen there otherwise the card makes visible.
func asItLooks(s string) bool {
	return !strings.ContainsFunc(s, func(c rune) bool {
		return unicode.IsControl(c) || c == '\u2028' || c == '\u2029' || c == utf8.RuneError
	})
}

// words is how much of what the member reads is written by others: the page, and the model in its values.
func (a *submission) words() (n int) {
	count := func(v any) {
		switch v := v.(type) {
		case string:
			n += len(v)
		case []string:
			for _, s := range v {
				n += len(s)
			}
		}
	}
	count(a.Title)
	count(a.Blank)
	if a.Button != nil {
		count(a.Button.Label + a.Button.Sends)
	}
	for _, s := range append(a.Fields[:len(a.Fields):len(a.Fields)], a.Preset...) {
		count(s.Label)
		count(s.Value)
		count(s.Sends)
	}
	for _, x := range a.Added {
		if count(x.Name); x.Value != nil {
			count(*x.Value)
		}
	}
	return n
}

// argumentsOf writes them as one line of JSON. idp-host makes a [12] in the text of a tool to a ⟦12⟧, and compares the address with those the model
// has read: so the brackets inside the strings are escaped, and & is not.
func argumentsOf(a *submission) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(a); err != nil {
		panic(err) // strings and numbers
	}
	var out strings.Builder
	inside, escaped := false, false
	for _, c := range bytes.TrimSuffix(b.Bytes(), []byte("\n")) {
		switch {
		case inside && c == '[':
			out.WriteString(`\u005b`)
		case inside && c == ']':
			out.WriteString(`\u005d`)
		default:
			out.WriteByte(c)
		}
		if c == '"' && !escaped {
			inside = !inside
		}
		escaped = c == '\\' && !escaped
	}
	return out.String()
}
