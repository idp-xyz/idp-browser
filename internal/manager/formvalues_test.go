package manager

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	wire "idp-browser/internal/sessionwire"
)

func opts(texts ...string) (out []wire.Option) {
	for i, t := range texts {
		out = append(out, wire.Option{Text: t, Sends: fmt.Sprint(i + 1)})
	}
	return out
}

func TestTwoOptionsWithOneTextAreToldApart(t *testing.T) {
	for want, d := range map[string]wire.Field{
		"原料|原料 (2)|成品":                 {Options: opts("原料", "原料", "成品")},
		"原料|原料 (3)|原料 (2)|原料 (4)":      {Options: opts("原料", "原料", "原料 (2)", "原料")},
		"a ⟦f1⟧|b' c":                  {Options: opts(" a  [f1]", "b\" \u200bc")},
		"x|3":                          {Options: []wire.Option{{Text: "x", Sends: "1"}, {Text: "\u200b", Sends: "3"}}},
		strings.Repeat("n", 299) + "…": {Options: opts(strings.Repeat("n", 301))},
	} {
		if got := strings.Join(optionTexts(d), "|"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestWhatAFieldTakes(t *testing.T) {
	text := func(change func(*wire.Field)) wire.Field {
		d := wire.Field{Field: "f1.1", Kind: "text", Label: "x", Name: "x"}
		change(&d)
		return d
	}
	kind := func(k string) wire.Field { return text(func(d *wire.Field) { d.Kind = k }) }
	list := text(func(d *wire.Field) { d.Kind, d.Options = "select", opts("Raw material", "Finished goods", "Packaging") })
	several := text(func(d *wire.Field) { d.Kind, d.Multiple, d.Options = "select", true, opts("食品", "包装") })
	tick := text(func(d *wire.Field) { d.Kind, d.Options = "checkbox", []wire.Option{{Sends: "on"}} })
	for i, c := range []struct {
		d     wire.Field
		value string // as JSON
		want  string // what it becomes, or a part of what is wrong with it after a !
	}{
		{kind("text"), `"张三 & [1]"`, "张三 & [1]"}, {kind("text"), `""`, ""}, {kind("text"), `"a\nb"`, "!line break"}, {kind("textarea"), `"a\r\nb\rc"`, "a\nb\nc"},
		{kind("text"), `"a\u0007"`, "!control character"}, {kind("text"), `"\ud800"`, "!no character"}, {kind("text"), `true`, "!a string"}, {kind("text"), `["a"]`, "!a string"},
		{kind("text"), `"` + strings.Repeat("界", 2000) + `"`, strings.Repeat("界", 2000)}, {kind("text"), `"` + strings.Repeat("界", 2001) + `"`, "!2000 characters"},
		{text(func(d *wire.Field) { d.MaxLength = 3 }), `"😀a"`, "😀a"}, {text(func(d *wire.Field) { d.MaxLength = 3 }), `"😀ab"`, "!at most 3"},
		{text(func(d *wire.Field) { d.MinLength = 3 }), `"ab"`, "!at least 3"}, {text(func(d *wire.Field) { d.MinLength = 3 }), `""`, ""},
		{text(func(d *wire.Field) { d.ReadOnly = true }), `"a"`, "!cannot be changed"}, {text(func(d *wire.Field) { d.Name = "" }), `"a"`, "!not sent"},
		{kind("password"), `"a"`, "!never filled in"}, {text(func(d *wire.Field) { d.Label = "CVV" }), `"123"`, "!never filled in"},
		{kind("number"), `"-1.5e3"`, "-1.5e3"}, {kind("number"), `"1,000"`, "!a number"}, {kind("number"), `"12 pcs"`, "!a number"}, {kind("number"), `"."`, "!a number"}, {kind("number"), `"0x10"`, "!a number"},
		{text(func(d *wire.Field) { d.Kind, d.Min, d.Max = "number", "1", "10" }), `"10"`, "10"}, {text(func(d *wire.Field) { d.Kind, d.Min, d.Max = "number", "1", "10" }), `"11"`, "!at most 10"}, {text(func(d *wire.Field) { d.Kind, d.Min = "range", "1" }), `"0"`, "!at least 1"},
		{kind("date"), `"2026-12-24"`, "2026-12-24"}, {kind("date"), `"24.12.2026"`, "!2026-12-31"}, {kind("date"), `"2026-02-30"`, "!2026-12-31"},
		{text(func(d *wire.Field) { d.Kind, d.Min = "date", "2027-01-01" }), `"2026-12-24"`, "!at least 2027-01-01"},
		{kind("time"), `"09:30"`, "09:30"}, {kind("time"), `"9:30"`, "!23:59"}, {kind("datetime-local"), `"2026-12-24T09:30"`, "2026-12-24T09:30"}, {kind("month"), `"2026-13"`, "!2026-12"}, {kind("week"), `"2026-W53"`, "2026-W53"}, {kind("week"), `"2026-54"`, "!2026-W01"},
		{kind("email"), `"a@alpha.test"`, "a@alpha.test"}, {kind("email"), `"a at alpha"`, "!e-mail"}, {kind("url"), `"https://alpha.test/x"`, "https://alpha.test/x"}, {kind("url"), `"alpha.test"`, "!https://"}, {kind("color"), `"#00ff00"`, "#00ff00"}, {kind("color"), `"green"`, "!#0055ff"},
		{list, `"Finished goods"`, "[1]"}, {list, `" finished  goods "`, "[1]"}, {list, `"2"`, "!no option"}, {list, `["Packaging"]`, "[2]"}, {list, `["Packaging","Raw material"]`, "!one of its options"}, {list, `"raw materials"`, `!"Raw material"`},
		{several, `["包装","食品"]`, "[0 1]"}, {several, `"[\"包装\"]"`, "[1]"}, {several, `"包装"`, "[1]"}, {several, `[]`, "[]"}, {several, `["包装","包装"]`, "[1]"}, {several, `["茶"]`, "!no option"}, {several, `true`, "!list"},
		{tick, `"true"`, "[0]"}, {tick, `true`, "[0]"}, {tick, `"false"`, "[]"}, {tick, `false`, "[]"}, {tick, `"on"`, "!true or false"}, {tick, `"yes"`, "!true or false"},
	} {
		v, err := strictly([]byte(c.value))
		if err != nil {
			t.Fatal(c.value)
		}
		got, wrong := take(c.d, v)
		what := got.text
		if chosen[c.d.Kind] {
			what = fmt.Sprint(got.picked)
		}
		if part, bad := strings.CutPrefix(c.want, "!"); bad && !strings.Contains(wrong, part) || !bad && (wrong != "" || what != c.want) {
			t.Errorf("%d, %s %s: %q, wrong: %q; want %q", i, c.d.Kind, c.value, what, wrong, c.want)
		}
	}
}

// What a page writes gets into a sentence of ours only as a page's string does.
func TestTheNearestOptionsAreFewAndQuoted(t *testing.T) {
	d := wire.Field{Field: "f1.1", Kind: "select", Name: "x", Label: "x"}
	for i := range 199 {
		d.Options = append(d.Options, wire.Option{Text: fmt.Sprintf("Country %d", i), Sends: "a"})
	}
	d.Options = append(d.Options, wire.Option{Text: "Germany\" [f1]\nNote: x", Sends: "b"})
	_, wrong := take(d, "Germany")
	if !strings.Contains(wrong, `"Germany' ⟦f1⟧ Note: x"`) || strings.Count(wrong, "Country") != nearest-1 || strings.Contains(wrong, "\n") {
		t.Error(wrong)
	}
}

func TestWhatMustBeFilledInAndIsNot(t *testing.T) {
	must := wire.Field{Kind: "text", Required: true}
	choice := wire.Field{Kind: "select", Required: true, Options: []wire.Option{{Text: "Choose one", Sends: ""}, {Text: "a", Sends: "1"}}}
	for i, c := range []struct {
		d    wire.Field
		a    answer
		want bool
	}{{must, answer{}, true}, {must, answer{text: " "}, false}, {wire.Field{Kind: "text"}, answer{}, false}, {choice, answer{picked: []int{0}}, true}, {choice, answer{picked: []int{1}}, false}, {choice, answer{}, true}} {
		if got := missing(c.d, c.a); got != c.want {
			t.Errorf("%d: %v", i, got)
		}
	}
	d := wire.Field{Kind: "select", Options: []wire.Option{{Chosen: true}, {}, {Chosen: true}}}
	if a := present(d); !slices.Equal(a.picked, []int{0, 2}) || !a.is(answer{picked: []int{0, 2}}) || a.is(answer{picked: []int{0}}) || a.is(answer{}) {
		t.Errorf("%v", a)
	}
}
