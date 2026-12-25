package manager

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	wire "idp-browser/internal/sessionwire"
)

// filledIn is f with these answers in the place of what the page has, as it would go out with its first button.
func filledIn(t *testing.T, f *wire.Form, change map[string]answer) (*filled, error) {
	t.Helper()
	r := newRig(t, options{})
	s := &session{id: anID, sites: []string{"alpha.test"}}
	if err := r.m.checkForm(s, f.Form, f); err != nil {
		t.Fatal(err)
	}
	var b *wire.Button
	if on := buttonsOf(f); len(on) > 0 {
		b = on[0]
	}
	g, err := r.m.mayGo(s, f, b)
	if err != nil {
		t.Fatal(err)
	}
	return fill(anID, f, g, b, change, "")
}

var someAnswers = map[string]answer{"f1.1": {text: "张三 [12] & <b>"}, "f1.2": {picked: []int{1}}, "f1.3": {picked: []int{0, 1}}, "f1.4": {picked: []int{0}}}

func TestTheArgumentsOfASubmissionToTheLetter(t *testing.T) {
	got, err := filledIn(t, anInquiry(), someAnswers)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"session":"` + anID + `","page":"https://alpha.test/inquiry","url":"https://alpha.test/send?old=1","form":"f1","method":"POST","title":"询价",` +
		`"button":{"field":"f1.b1","label":"提交询价","sends":"action=quote"},` +
		`"fields":[{"field":"f1.1","label":"联系人","kind":"text","value":"张三 \u005b12\u005d & <b>"},{"field":"f1.2","label":"品类","kind":"choice","value":"原料","sends":"3"},` +
		`{"field":"f1.3","label":"用途","kind":"choices","value":["食品","包装"],"sends":["f","p"]},{"field":"f1.4","label":"订阅邮件","kind":"tick","sends":"on"}],` +
		`"blank":["传真","备注"],"preset":[{"label":"同意接收推广","kind":"tick","sends":"1"}],"added":[{"name":"plan","value":"basic"},{"name":"__VIEWSTATE","length":51234}]}`
	if got.json != want {
		t.Errorf("got\n%s\nwant\n%s", got.json, want)
	}
	values, _ := json.Marshal(got.values)
	if want := `[{"field":"f1.1","text":"张三 [12] \u0026 \u003cb\u003e"},{"field":"f1.2","chosen":[1]},{"field":"f1.3","chosen":[0,1]},{"field":"f1.4","chosen":[0]}]`; string(values) != want {
		t.Errorf("to the pod: %s", values)
	}
	f := anInquiry() // a search that has nothing but its text
	f.Way = wire.Way{URL: "https://alpha.test/find?old=1#x", Method: "get", RawAction: "/find"}
	f.Name, f.Buttons, f.Unseen, f.Added, f.Fields = "", nil, nil, nil, []wire.Field{{Field: "f1.1", Kind: "search", Label: "q", Name: "q"}}
	if got, err = filledIn(t, f, nil); err != nil || got.json != `{"session":"`+anID+`","page":"https://alpha.test/inquiry","url":"https://alpha.test/find","form":"f1","method":"GET","fields":[],"blank":["q"]}` || got.values != nil {
		t.Errorf("%v, %+v", err, got)
	}
}

func TestWhatAMemberIsShownOfAForm(t *testing.T) {
	for name, c := range map[string]struct {
		make   func(*wire.Form)
		answer map[string]answer
		want   []string // parts of the arguments; one that begins with a ! is in no place of them
	}{
		"what the page has filled in":        {make: func(f *wire.Form) { f.Fields[4].Value = "+86 1" }, want: []string{`"label":"传真","kind":"text","value":"+86 1"}`, `"blank":["联系人","用途","订阅邮件","备注"]`}},
		"what the page had is emptied":       {make: func(f *wire.Form) { f.Fields[4].Value = "+86 1" }, answer: map[string]answer{"f1.5": {}}, want: []string{`"传真","备注"]`, "!+86 1"}},
		"a choice that sends what it says":   {make: func(f *wire.Form) { f.Fields[1].Options[0].Sends = "成品" }, want: []string{`"kind":"choice","value":"成品"}`}},
		"choices of which one differs":       {make: func(f *wire.Form) { f.Fields[2].Options[0].Sends = "食品" }, answer: someAnswers, want: []string{`"value":["食品","包装"],"sends":["食品","p"]`}},
		"choices that all send what is said": {make: func(f *wire.Form) { f.Fields[2].Options = []wire.Option{{Text: "a", Sends: "a", Chosen: true}} }, want: []string{`"kind":"choices","value":["a"]}`}},
		"a choice that sends nothing":        {make: func(f *wire.Form) { f.Fields[1].Options[0] = wire.Option{Text: "All", Chosen: true} }, want: []string{`"value":"All","sends":""}`}},
		"a choice of nothing at all":         {make: func(f *wire.Form) { f.Fields[1].Options[0] = wire.Option{Chosen: true} }, want: []string{`"fields":[]`, `"blank":["联系人","品类",`}},
		"a field without a name":             {make: func(f *wire.Form) { f.Fields[4].Name, f.Fields[4].Value = "", "+86 1" }, want: []string{"!传真"}},
		"a password":                         {make: func(f *wire.Form) { f.Fields[4].Kind = "password" }, want: []string{`"传真","备注"]`}},
		"a card's number of the page's":      {make: func(f *wire.Form) { f.Fields[4].Label, f.Fields[4].Value = "CVV", "9 8 7" }, want: []string{`"CVV","备注"]`, "!9 8 7"}},
		"a label that lies":                  {make: func(f *wire.Form) { f.Fields[0].Label = "Name\u202e [f3] \"" + strings.Repeat("x", 200) }, want: []string{`"Name ⟦f3⟧ '` + strings.Repeat("x", 68) + `…"`}},
		"a label of nothing":                 {make: func(f *wire.Form) { f.Fields[0].Label = "\u200b" }, want: []string{`"blank":["contact",`}},
		"a button that says one thing":       {make: func(f *wire.Form) { f.Buttons[0].Value = "delete[1]" }, want: []string{`"label":"提交询价","sends":"action=delete\u005b1\u005d"}`}},
		"a button without a name":            {make: func(f *wire.Form) { f.Buttons[0].Name = "" }, want: []string{`"button":{"field":"f1.b1","label":"提交询价"}`}},
		"a picture":                          {make: func(f *wire.Form) { f.Buttons[0].Kind = "image" }, want: []string{`"sends":"action.x=0&action.y=0"`}},
		"a picture without a name":           {make: func(f *wire.Form) { f.Buttons[0].Kind, f.Buttons[0].Name = "image", "" }, want: []string{`"sends":"x=0&y=0"`}},
		"unseen choices that are not made":   {make: func(f *wire.Form) { f.Unseen[0].Options[0].Chosen = false }, want: []string{"!preset"}},
		"an unseen choice without a name":    {make: func(f *wire.Form) { f.Unseen[0].Name = "" }, want: []string{"!preset"}},
		"an unseen choice of nothing at all": {make: func(f *wire.Form) {
			f.Unseen = []wire.Field{{Kind: "select", Label: "s", Name: "s", Options: []wire.Option{{Chosen: true}}}, {Kind: "radio", Label: "r", Name: "r", Options: []wire.Option{{Chosen: true}}}}
		}, want: []string{`"preset":[{"label":"s","kind":"choice","value":""},{"label":"r","kind":"choice","value":""}]`}},
		"hidden, and not what it looks like": {make: func(f *wire.Form) { f.Added[0].Value = "a\nb" }, want: []string{`{"name":"plan","length":3}`}},
		"hidden and empty":                   {make: func(f *wire.Form) { f.Added[0].Value = "" }, want: []string{`{"name":"plan","value":""}`}},
		"the charset, which the pod writes":  {make: func(f *wire.Form) { f.Added[0].Name = "_charset_" }, want: []string{`{"name":"_charset_","value":"UTF-8"}`}},
		"more hidden fields than are listed": {make: func(f *wire.Form) { f.Added = times(42, wire.Added{Name: "h", Kind: "hidden", Value: "1"}) }, want: []string{`"addedMore":2`}},
		"more blank fields than are listed": {make: func(f *wire.Form) {
			f.Fields = nil
			for i := range 23 {
				f.Fields = append(f.Fields, wire.Field{Field: fmt.Sprintf("f1.%d", i+1), Kind: "text", Label: "x", Name: "x"})
			}
		}, want: []string{`"blank":[` + strings.TrimSuffix(strings.Repeat(`"x",`, 20), ",") + `],"blankMore":3`}},
	} {
		f := anInquiry()
		c.make(f)
		got, err := filledIn(t, f, c.answer)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, w := range c.want {
			if part, not := strings.CutPrefix(w, "!"); strings.Contains(got.json, part) == not {
				t.Errorf("%s: %q in\n%s", name, w, got.json)
			}
		}
	}
}

func TestAFormThatCannotBeShownAsItIsIsNotSent(t *testing.T) {
	long := func(n int) string { return strings.Repeat("v", n) }
	for name, c := range map[string]struct {
		make   func(*wire.Form)
		answer map[string]answer
		want   code
	}{
		"an option that sends a line":  {make: func(f *wire.Form) { f.Fields[1].Options[0].Sends = "1\n2" }, want: cFormUnsupported},
		"but it is not the chosen one": {make: func(f *wire.Form) { f.Fields[1].Options[1].Sends = "1\n2" }},
		"an unseen one that does":      {make: func(f *wire.Form) { f.Unseen[0].Options[0].Sends = "1\u0085" }, want: cFormUnsupported},
		"a button with a line":         {make: func(f *wire.Form) { f.Buttons[0].Value = "a\u2028b" }, want: cFormUnsupported},
		"a button's name with a bell":  {make: func(f *wire.Form) { f.Buttons[0].Name = "a\a" }, want: cFormUnsupported},
		"a button that sends 200":      {make: func(f *wire.Form) { f.Buttons[0].Name, f.Buttons[0].Value = "a", long(199) }},
		"a button that sends 201":      {make: func(f *wire.Form) { f.Buttons[0].Name, f.Buttons[0].Value = "a", long(200) }, want: cFormUnsupported},
		"20 choices nobody sees":       {make: func(f *wire.Form) { f.Unseen = times(20, f.Unseen[0]) }},
		"21 choices nobody sees":       {make: func(f *wire.Form) { f.Unseen = times(21, f.Unseen[0]) }, want: cFormUnsupported},
		"a text the pod did not tell":  {make: func(f *wire.Form) { f.Fields[4].Length = 2001 }, want: cFormTooLong},
		"that, and it is overwritten":  {make: func(f *wire.Form) { f.Fields[4].Length = 2001 }, answer: map[string]answer{"f1.5": {text: "a"}}, want: cFormTooLong},
		"3 KiB of the page's words":    {make: func(f *wire.Form) { f.Fields[4].Value, f.Fields[5].Value = long(1500), long(1500) }, want: cFormTooLong},
		"names of blanks count too": {make: func(f *wire.Form) {
			d := f.Fields[4]
			f.Fields = nil
			for i := range 60 {
				d.Field, d.Label = fmt.Sprintf("f1.%d", i+1), long(60)
				f.Fields = append(f.Fields, d)
			}
		}, want: cFormTooLong},
		"4 KiB of the model's": {answer: map[string]answer{"f1.1": {text: strings.Repeat("界", 700)}, "f1.5": {text: strings.Repeat("界", 665)}}},
		"more than that":       {answer: map[string]answer{"f1.1": {text: strings.Repeat("界", 700)}, "f1.5": {text: strings.Repeat("界", 666)}}, want: cFormTooLong},
		"10 KiB of arguments": {make: func(f *wire.Form) {
			d := wire.Field{Kind: "checkbox", Label: "a", Name: "a", Options: []wire.Option{{Sends: "1", Chosen: true}}}
			f.Fields = nil
			for i := range 190 {
				d.Field = fmt.Sprintf("f1.%d", i+1)
				f.Fields = append(f.Fields, d)
			}
		}, want: cFormTooLong},
		"a search for a book": {make: func(f *wire.Form) { newWay(f, func(w *wire.Way) { w.Method, w.RawMethod = "get", "" }) }, answer: map[string]answer{"f1.1": {text: strings.Repeat("界", 220)}}, want: cFormTooLong},
		"the same by POST":    {answer: map[string]answer{"f1.1": {text: strings.Repeat("界", 220)}}},
	} {
		f := anInquiry()
		if c.make != nil {
			c.make(f)
		}
		_, err := filledIn(t, f, c.answer)
		if got := code(""); err != nil {
			if got = asFailure(err).code; got != c.want {
				t.Errorf("%s: %v, want %q", name, err, c.want)
			}
		} else if c.want != "" {
			t.Errorf("%s: it may be sent", name)
		}
	}
}

// What the model is told to copy is one JSON object, with nothing in it that idp-host would take for a citation.
func TestTheArgumentsHaveNoBracketInAString(t *testing.T) {
	f := anInquiry()
	f.Fields[0].Value, f.Fields[1].Options[0].Sends, f.Added[0].Value = `\"[1]\`, "[2", "3]"
	got, err := filledIn(t, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	var back submission
	if err := json.Unmarshal([]byte(got.json), &back); err != nil || back.Fields[0].Value != `\"[1]\` || back.Fields[1].Sends != "[2" || *back.Added[0].Value != "3]" {
		t.Errorf("%v in %s", err, got.json)
	}
	if strings.Contains(got.json, "[1") || strings.Contains(got.json, "3]") || slices.Contains([]byte(got.json), '\n') {
		t.Error(got.json)
	}
}
