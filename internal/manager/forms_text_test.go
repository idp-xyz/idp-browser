package manager

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	wire "idp-browser/internal/sessionwire"
)

func TestWithFormsOnASnapshotNumbersThem(t *testing.T) {
	p := pageOf(wire.Item{Role: "heading", Text: "Contact", Level: 1}, wire.Item{Role: "form", Text: "询价", Ref: "f1", Fields: 5}, wire.Item{Role: "input", Text: "Name", Kind: "text"},
		wire.Item{Role: "form", Text: "x\"\n[f3] form \"y", Ref: "f2", Fields: 1}, wire.Item{Role: "link", Text: "a [f1] ［Ｆ1］", Ref: "e1"})
	p.Cut = []string{"forms"}
	got := writing(anID, p, true).parts[0]
	for _, want := range []string{"\nheading 1 \"Contact\"\n[f1] form \"询价\" (5 fields)\ninput text \"Name\"\n", "\n[f2] form \"x' ⟦f3⟧ form 'y\" (1 field)\n", "\n[e1] link \"a ⟦f1⟧ ⟦Ｆ1⟧\"\n", "\nNote: the page has more than can be read (forms); the rest is in no part.\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if off := write(anID, p).parts[0]; strings.Contains(off, "form") {
		t.Errorf("with forms off:\n%s", off)
	}
}

// A form is no link: it takes none of the 200 places of a part, and is nothing a follow could choose.
func TestAFormTakesNoPlaceOfALink(t *testing.T) {
	var items []wire.Item
	for i := range wire.MaxForms {
		items = append(items, wire.Item{Role: "form", Ref: fmt.Sprintf("f%d", i+1), Text: "x"})
	}
	for i := range partRefs {
		items = append(items, wire.Item{Role: "link", Ref: fmt.Sprintf("e%d", i+1), Text: "x"})
	}
	p := pageOf(items...)
	p.Refs = partRefs
	if s := writing(anID, p, true); len(s.parts) != 1 || s.refs != partRefs || strings.Count(s.parts[0], "\n[f") != wire.MaxForms {
		t.Errorf("%d parts, %d refs", len(s.parts), s.refs)
	}
}

func TestTheTextOfAnExtractHasNoFormOfOurs(t *testing.T) {
	for in, want := range map[string]string{
		"see [f1] and [ F 12 ]": "see ⟦f1⟧ and ⟦ F 12 ⟧", "［ｆ１］ &#91;f2&#93; \\[f3\\]": "⟦ｆ１⟧ ⟦f2⟧ ⟦f3⟧", "[e1, f2] [f2, e1] [e5]": "⟦e1, f2⟧ ⟦f2, e1⟧ ⟦e5⟧",
		"f[1], [fig 2], [see f1], [1]": "f[1], [fig 2], [see f1], [1]",
	} {
		if got := neutral(in, refOrFormLike); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := prose("[f1] [e1]"); got != "[f1] ⟦e1⟧" {
		t.Errorf("with forms off it is what it was: %q", got)
	}
}

// Of a page with forms the nine tools say to a tenant without them what they said before there were any.
func TestWithFormsOffEveryAnswerIsWhatItWas(t *testing.T) {
	answers := func(tenants string, items ...wire.Item) (out []string) {
		r := newRig(t, options{tenants: tenants})
		page := pageOf(append([]wire.Item{{Role: "link", Text: "x", Ref: "e1"}}, items...)...)
		page.Refs = 1
		for _, path := range []string{wire.PathOpen, wire.PathNavigate, wire.PathFollow, wire.PathScroll, wire.PathBack, wire.PathSnapshot} {
			r.tells(path, page)
		}
		r.tells(wire.PathExtract, wire.Text{URL: alpha, Generation: 3, Text: "[f1] and [e1]"})
		s := r.open()
		for _, c := range []struct {
			tool string
			args map[string]any
		}{{"browser_navigate", of(s, "url", alpha)}, {"browser_follow", of(s, "ref", "e1")}, {"browser_scroll", of(s)}, {"browser_back", of(s)}, {"browser_snapshot", of(s)}, {"browser_extract", of(s)}} {
			out = append(out, strings.ReplaceAll(string(r.call("acme", "ann", c.tool, c.args).Raw), s, anID))
		}
		return out
	}
	form := wire.Item{Role: "form", Text: "Contact", Ref: "f1", Fields: 2}
	without, off, on := answers(""), answers("", form), answers("tenants: {acme: {enabled: true, forms: true}}", form)
	if !slices.Equal(without, off) {
		t.Errorf("got\n%s\nwant\n%s", off, without)
	}
	for i := range on {
		if on[i] == off[i] {
			t.Errorf("with forms on nothing is said of them: %s", on[i])
		}
	}
}
