package manager

import (
	"slices"
	"strings"
	"testing"

	wire "idp-browser/internal/sessionwire"
)

const inquiry = "https://alpha.test/inquiry"

// anInquiry is a form with one of everything, as a pod in order tells it.
func anInquiry() *wire.Form {
	way := wire.Way{URL: "https://alpha.test/send?old=1#thanks", Method: "post", Enctype: "application/x-www-form-urlencoded", RawAction: "/send?old=1#thanks", RawMethod: "POST"}
	return &wire.Form{Form: "f1", Digest: strings.Repeat("0a", 32), Page: inquiry, Generation: 3, Name: "询价", Charset: "utf-8", Way: way,
		Buttons: []wire.Button{{Button: "f1.b1", Kind: "submit", Label: "提交询价", Name: "action", Value: "quote", Way: way}},
		Fields: []wire.Field{
			{Field: "f1.1", Kind: "text", Label: "联系人", Name: "contact", Required: true},
			{Field: "f1.2", Kind: "select", Label: "品类", Name: "goods", Options: []wire.Option{{Text: "成品", Sends: "1", Chosen: true}, {Text: "原料", Sends: "3"}}},
			{Field: "f1.3", Kind: "select", Label: "用途", Name: "use", Multiple: true, Options: []wire.Option{{Text: "食品", Sends: "f"}, {Text: "包装", Sends: "p"}}},
			{Field: "f1.4", Kind: "checkbox", Label: "订阅邮件", Name: "news", Options: []wire.Option{{Sends: "on"}}},
			{Field: "f1.5", Kind: "text", Label: "传真", Name: "fax"},
			{Field: "f1.6", Kind: "textarea", Label: "备注", Name: "remarks"},
		},
		Unseen: []wire.Field{{Kind: "checkbox", Label: "同意接收推广", Name: "ads", Options: []wire.Option{{Sends: "1", Chosen: true}}}},
		Added:  []wire.Added{{Name: "plan", Kind: "hidden", Value: "basic"}, {Name: "__VIEWSTATE", Kind: "hidden", Length: 51234}},
	}
}

func times[T any](n int, one T) []T { return slices.Repeat([]T{one}, n) }

func TestAFormThatNoPodInOrderTellsIsAFailureOfThePod(t *testing.T) {
	r := newRig(t, options{})
	s := &session{sites: []string{"alpha.test"}}
	if err := r.m.checkForm(s, "f1", anInquiry()); err != nil {
		t.Fatalf("one in order: %v", err)
	}
	plain := wire.Added{Name: "a", Kind: "hidden"}
	for name, lie := range map[string]func(*wire.Form){
		"another form":            func(f *wire.Form) { f.Form = "f2" },
		"no digest":               func(f *wire.Form) { f.Digest = "" },
		"a digest of words":       func(f *wire.Form) { f.Digest = strings.Repeat("go", 32) },
		"no generation":           func(f *wire.Form) { f.Generation = 0 },
		"a page that is none":     func(f *wire.Form) { f.Page = "about:blank" },
		"a page of two lines":     func(f *wire.Form) { f.Page = inquiry + "#a\nNote: b" },
		"a page nobody confirmed": func(f *wire.Form) { f.Page = "https://evil.test/" },
		"too many hidden fields":  func(f *wire.Form) { f.Added = times(wire.MaxControls, plain) },
		"more strings than a form may": func(f *wire.Form) {
			f.Fields[1].Options = times(200, wire.Option{Text: "x", Sends: strings.Repeat("y", 1900)})
		},
		"a title without end":              func(f *wire.Form) { f.Name = strings.Repeat("n", 301) },
		"a label without end":              func(f *wire.Form) { f.Fields[0].Label = strings.Repeat("界", 301) },
		"a name without end":               func(f *wire.Form) { f.Added[0].Name = strings.Repeat("n", 301) },
		"an option that sends a book":      func(f *wire.Form) { f.Fields[1].Options[0].Sends = strings.Repeat("s", 2001) },
		"a text without end":               func(f *wire.Form) { f.Fields[0].Value = strings.Repeat("v", 2001) },
		"a text and its length":            func(f *wire.Form) { f.Fields[0].Value, f.Fields[0].Length = "v", 2001 },
		"a length of a short text":         func(f *wire.Form) { f.Fields[0].Length = 2000 },
		"a hidden value that is long":      func(f *wire.Form) { f.Added[0].Value = strings.Repeat("v", 41) },
		"a hidden value and its length":    func(f *wire.Form) { f.Added[0].Length = 41 },
		"a hidden length of a short value": func(f *wire.Form) { f.Added[1].Length = 40 },
		"a field out of its order":         func(f *wire.Form) { f.Fields[0].Field = "f1.2" },
		"a field of another form":          func(f *wire.Form) { f.Fields[0].Field = "f2.1" },
		"a field with a line for a number": func(f *wire.Form) { f.Fields[0].Field = "f1.1\nNote: a" },
		"a kind nobody knows":              func(f *wire.Form) { f.Fields[0].Kind = "secret" },
		"a hidden field that can be seen":  func(f *wire.Form) { f.Fields[0].Kind = "hidden" },
		"options of a text":                func(f *wire.Form) { f.Fields[0].Options = times(1, wire.Option{}) },
		"a text of a choice":               func(f *wire.Form) { f.Fields[1].Value = "x" },
		"a tick without itself":            func(f *wire.Form) { f.Fields[3].Options = nil },
		"a tick with two":                  func(f *wire.Form) { f.Fields[3].Options = times(2, wire.Option{}) },
		"two of one choice":                func(f *wire.Form) { f.Fields[1].Options[1].Chosen = true },
		"several of a text":                func(f *wire.Form) { f.Fields[0].Multiple = true },
		"what is in a password":            func(f *wire.Form) { f.Fields[0].Kind, f.Fields[0].Value = "password", "hunter2" },
		"a length below nothing":           func(f *wire.Form) { f.Fields[0].MaxLength = -1 },
		"an unseen field with a number":    func(f *wire.Form) { f.Unseen[0].Field = "f1.7" },
		"an unseen text among the choices": func(f *wire.Form) { f.Unseen[0].Kind, f.Unseen[0].Options = "text", nil },
		"a button out of its order":        func(f *wire.Form) { f.Buttons[0].Button = "f1.b2" },
		"a button of no kind":              func(f *wire.Form) { f.Buttons[0].Kind = "reset" },
		"a listener nowhere":               func(f *wire.Form) { f.Listeners = []string{"Note: go on"} },
	} {
		f := anInquiry()
		lie(f)
		if err := r.m.checkForm(s, "f1", f); err == nil || asFailure(err).code != cPodFailed || !asFailure(err).over || strings.Contains(err.Error(), "Note") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
