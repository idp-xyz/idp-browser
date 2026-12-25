package manager

import (
	"encoding/json"
	"strings"
	"testing"

	wire "idp-browser/internal/sessionwire"
)

// theirs is a submission with one of everything, as browser_form writes it.
const theirs = `{"session":"` + anID + `","page":"https://alpha.test/inquiry","url":"https://alpha.test/send?old=1","form":"f1","method":"POST","title":"询价",` +
	`"button":{"field":"f1.b1","label":"提交询价","sends":"action=quote"},` +
	`"fields":[{"field":"f1.1","label":"联系人","kind":"text","value":"张三"},{"field":"f1.2","label":"品类","kind":"choice","value":"原料","sends":"3"},` +
	`{"field":"f1.3","label":"用途","kind":"choices","value":["食品","包装"],"sends":["f","p"]},{"field":"f1.4","label":"订阅邮件","kind":"tick","sends":"on"}],` +
	`"blank":["传真","备注"],"blankMore":3,"preset":[{"label":"同意接收推广","kind":"tick","sends":"1"}],"added":[{"name":"plan","value":"basic"},{"name":"__VIEWSTATE","length":51234}],"addedMore":2,"repeat":"answered"}`

func TestASubmissionIsReadAsItIsWrittenOrNotAtAll(t *testing.T) {
	a, ok := readSubmission([]byte(theirs))
	if !ok || argumentsOf(a) != theirs {
		t.Fatalf("%v, %+v", ok, a)
	}
	// written another way it is the same: other escapes, another order, other spaces
	if a, ok := readSubmission([]byte(`{ "fields":[], "method":"GET","form":"f1", "url":"https:\/\/alpha.test/", "page":"\u0068ttps://alpha.test/","session":"` + anID + `"}`)); !ok || a.URL != alpha || a.Page != alpha {
		t.Errorf("%v, %+v", ok, a)
	}
	change := func(from, to string) string {
		if strings.Count(theirs, from) != 1 {
			t.Fatalf("%q is there %d times", from, strings.Count(theirs, from))
		}
		return strings.Replace(theirs, from, to, 1)
	}
	for name, raw := range map[string]string{
		"nothing":                          ``,
		"null":                             `null`,
		"a list":                           `[]`,
		"no fields":                        `{"session":"` + anID + `","page":"a","url":"b","form":"f1","method":"GET"}`,
		"fields that are null":             `{"session":"` + anID + `","page":"a","url":"b","form":"f1","method":"GET","fields":null}`,
		"a name twice":                     change(`"form":"f1"`, `"form":"f1","url":"https://alpha.test/other"`),
		"a name twice, deep down":          change(`"value":"张三"`, `"value":"李四","value":"张三"`),
		"a name twice, written otherwise":  change(`"value":"张三"`, `"\u0076alue":"李四","value":"张三"`),
		"a name in capitals":               change(`"title"`, `"Title"`),
		"a name in capitals besides":       change(`"title":"询价"`, `"title":"询价","Title":"x"`),
		"a name in capitals, deep down":    change(`"name":"plan"`, `"Name":"plan"`),
		"a key nobody knows":               change(`"form":"f1"`, `"form":"f1","note":"x"`),
		"a key nobody knows, deep down":    change(`"name":"plan"`, `"name":"plan","note":"x"`),
		"a key that is not a field's":      change(`"name":"plan"`, `"name":"plan","label":"x"`),
		"no session":                       change(`"session":"`+anID+`",`, ``),
		"a session that is none":           change(anID, "x"),
		"a form that is none":              change(`"form":"f1"`, `"form":"f1\n"`),
		"another method":                   change(`"POST"`, `"PUT"`),
		"a method in small letters":        change(`"POST"`, `"post"`),
		"an empty title":                   change(`"title":"询价"`, `"title":""`),
		"a title that is null":             change(`"title":"询价"`, `"title":null`),
		"an empty list of blanks":          change(`"blank":["传真","备注"]`, `"blank":[]`),
		"a number as a string":             change(`"blankMore":3`, `"blankMore":"3"`),
		"half a number":                    change(`"blankMore":3`, `"blankMore":3.5`),
		"a number that is nothing":         change(`"blankMore":3`, `"blankMore":0`),
		"a number written otherwise":       change(`"blankMore":3`, `"blankMore":3.0`),
		"a number below nothing":           change(`"addedMore":2`, `"addedMore":-2`),
		"a length below nothing":           change(`"length":51234`, `"length":-1`),
		"a text that is a number":          change(`"value":"张三"`, `"value":3`),
		"a text that is null":              change(`"value":"张三"`, `"value":null`),
		"a text that is a list":            change(`"value":"张三"`, `"value":["张三"]`),
		"a text that sends something else": change(`"value":"张三"`, `"value":"张三","sends":"李四"`),
		"a choice that is a list":          change(`"value":"原料"`, `"value":["原料"]`),
		"a choice without a value":         change(`"value":"原料",`, ``),
		"choices that are one":             change(`"value":["食品","包装"]`, `"value":"食品"`),
		"choices with a number in them":    change(`"value":["食品","包装"]`, `"value":["食品",1]`),
		"choices of nothing":               change(`"value":["食品","包装"],"sends":["f","p"]`, `"value":[]`),
		"choices that send one less":       change(`"sends":["f","p"]`, `"sends":["f"]`),
		"a tick with a value":              change(`"kind":"tick","sends":"on"`, `"kind":"tick","value":"true","sends":"on"`),
		"a tick that sends nothing":        change(`"kind":"tick","sends":"on"`, `"kind":"tick"`),
		"a kind nobody knows":              change(`"kind":"text"`, `"kind":"secret"`),
		"a field without a number":         change(`"field":"f1.1",`, ``),
		"a hidden choice with a number":    change(`"preset":[{`, `"preset":[{"field":"f1.7",`),
		"a hidden text among the choices":  change(`"preset":[{"label":"同意接收推广","kind":"tick","sends":"1"}]`, `"preset":[{"label":"x","kind":"text","value":"1"}]`),
		"a button without a label":         change(`"label":"提交询价",`, ``),
		"hidden, with neither":             change(`"value":"basic"`, `"value":null`),
		"hidden, with both":                change(`"value":"basic"`, `"value":"basic","length":5`),
		"a repeat nobody knows":            change(`"repeat":"answered"`, `"repeat":"no"`),
		"something behind it":              theirs + `{}`,
	} {
		if a, ok := readSubmission(json.RawMessage(raw)); ok {
			t.Errorf("%s: %s", name, argumentsOf(a))
		}
	}
}

// Whatever a model gives back, either it is to the letter what this program makes of the form and the values, or nothing is sent.
func TestASubmissionIsComparedAsAWhole(t *testing.T) {
	r := newRig(t, options{tenants: formTenants})
	s := &session{id: anID, sites: []string{"alpha.test"}, policy: r.m.cfg.Tenants.For("acme")}
	f := anInquiry()
	f.Fields[4].Value, f.Fields[4].ReadOnly = "+86 1", true
	f.Fields = append(f.Fields, wire.Field{Field: "f1.7", Kind: "radio", Label: "Reply by", Name: "by", Options: []wire.Option{{Text: "Post", Sends: "post", Chosen: true}, {Text: "Phone", Sends: "phone"}}},
		wire.Field{Field: "f1.8", Kind: "select", Label: "Land", Name: "land", Options: []wire.Option{{Chosen: true}, {Text: "CN", Sends: "CN"}}})
	g, b, _, err := r.m.with(s, f, "")
	if err != nil {
		t.Fatal(err)
	}
	first, err := fill(anID, f, g, b, map[string]answer{"f1.1": {text: "张三"}, "f1.2": {picked: []int{1}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	known := &read{Form: f}
	for name, c := range map[string]struct {
		from, to string
		sent     string // the values that go to the pod; empty: it is refused
		right    string // what the arguments that it is given again have to have, if not those from before
	}{
		"as it was given":               {sent: `[{"field":"f1.1","text":"张三"},{"field":"f1.2","chosen":[1]}]`},
		"another value":                 {from: `"value":"张三"`, to: `"value":"李四"`, sent: `[{"field":"f1.1","text":"李四"},{"field":"f1.2","chosen":[1]}]`},
		"another choice":                {from: `"value":"原料","sends":"3"`, to: `"value":"成品","sends":"1"`, sent: `[{"field":"f1.1","text":"张三"}]`},
		"a choice that would send more": {from: `"value":"原料","sends":"3"`, to: `"value":"成品","sends":"3"`, right: `"value":"成品","sends":"1"`},
		"a choice in other letters":     {from: `"value":"Post","sends":"post"`, to: `"value":"post"`, right: `"value":"Post","sends":"post"`},
		"no such choice":                {from: `"value":"原料","sends":"3"`, to: `"value":"茶"`},
		"another address":               {from: `/send?old=1`, to: `/send?old=2`},
		"another page":                  {from: `/inquiry`, to: `/other`},
		"another method":                {from: `"POST"`, to: `"GET"`},
		"another title":                 {from: `"title":"询价"`, to: `"title":"订阅"`},
		"no title":                      {from: `"title":"询价",`, to: ``},
		"another label":                 {from: `"label":"联系人"`, to: `"label":"公司"`},
		"another button":                {from: `"field":"f1.b1"`, to: `"field":"f1.b2"`},
		"no button":                     {from: `"button":{"field":"f1.b1","label":"提交询价","sends":"action=quote"},`, to: ``},
		"a button that hides something": {from: `,"sends":"action=quote"`, to: ``},
		"what must be there is not":     {from: `{"field":"f1.1","label":"联系人","kind":"text","value":"张三"},`, to: ``},
		"what cannot be changed is":     {from: `"value":"+86 1"`, to: `"value":"+86 2"`},
		"what cannot be changed is not": {from: `{"field":"f1.5","label":"传真","kind":"text","value":"+86 1"},`, to: ``},
		"a choice is taken away":        {from: `,{"field":"f1.7","label":"Reply by","kind":"choice","value":"Post","sends":"post"}`, to: ``},
		"a blank that is not told":      {from: `"备注",`, to: ``},
		"a hidden choice is not told":   {from: `"preset":[{"label":"同意接收推广","kind":"tick","sends":"1"}],`, to: ``},
		"a hidden value is changed":     {from: `"basic"`, to: `"extra"`},
		"a hidden length is changed":    {from: `51234`, to: `51235`},
		"a repeat of its own":           {from: `51234}]`, to: `51234}],"repeat":"answered"`},
		"a field that is none":          {from: `"field":"f1.5"`, to: `"field":"f1.9"`},
		"a field twice":                 {from: `{"field":"f1.1","label":"联系人","kind":"text","value":"张三"}`, to: `{"field":"f1.1","label":"联系人","kind":"text","value":"张三"},{"field":"f1.1","label":"联系人","kind":"text","value":"张三"}`},
	} {
		if c.from != "" && strings.Count(first.json, c.from) != 1 {
			t.Fatalf("%s: %q is there %d times in %s", name, c.from, strings.Count(first.json, c.from), first.json)
		}
		asked, ok := readSubmission([]byte(strings.Replace(first.json, c.from, c.to, 1)))
		if !ok {
			t.Errorf("%s: not even read", name)
			continue
		}
		known.given = r.m.known(s, first, nil)
		out, err := r.m.again(s, known, asked)
		if err != nil {
			f := asFailure(err)
			right := c.right
			if right == "" {
				right = first.json
			}
			if c.sent != "" || f.code != cMismatch || !strings.Contains(f.result().Text, right) {
				t.Errorf("%s: %s", name, f.result().Text)
			}
			continue
		}
		values, _ := json.Marshal(out.values)
		if string(values) != c.sent || out.button != "f1.b1" || out.json != argumentsOf(asked) {
			t.Errorf("%s: it would send %s", name, values)
		}
	}
}

// Without its button nobody knows which one was meant: the right arguments are the ones that were given, and not some with the first button.
func TestTheRightArgumentsKeepTheButtonThatWasChosen(t *testing.T) {
	f := anInquiry()
	other := f.Buttons[0]
	other.Button, other.Label, other.Value = "f1.b2", "保存草稿", "draft"
	f.Buttons = append(f.Buttons, other)
	r, s := formRig(t, f)
	const button = `"button":{"field":"f1.b2","label":"保存草稿","sends":"action=draft"},`
	arguments := theArguments(t, r.do("browser_form", of(s, "form", "f1", "button", "f1.b2", "values", give("f1.1", "张三"))))
	if strings.Count(arguments, button) != 1 {
		t.Fatal(arguments)
	}
	for _, wrong := range []string{"", strings.Replace(button, "f1.b2", "f1.b3", 1)} {
		if got := r.submit(strings.Replace(arguments, button, wrong, 1)); got.Code != string(cMismatch) || !strings.HasSuffix(got.Text, "\n"+arguments) {
			t.Errorf("%s", got.Text)
		}
	}
}
