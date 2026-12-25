package manager

import (
	"encoding/json"
	"strings"
	"testing"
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
