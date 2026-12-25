package session

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	wire "idp-browser/internal/sessionwire"
)

func reader(t *testing.T) *browser {
	b := &browser{rules: &rules{}, site: siteOf(mustParse(t, "https://example.com/").Address), refOf: map[string]string{}, gen: 7, tab: &tab{}}
	return b
}

// Whatever the script in the page's process returns, the answer keeps to the bounds of the wire.
func TestAnAnswerIsBoundedWhateverThePageReturns(t *testing.T) {
	at := mustParse(t, "https://example.com/")
	encode := func(v any) int {
		var sb strings.Builder
		e := json.NewEncoder(&sb)
		e.SetEscapeHTML(false)
		if err := e.Encode(v); err != nil {
			t.Fatal(err)
		}
		return sb.Len()
	}
	for name, x := range map[string]piece{
		"long strings": {Role: "text", Text: strings.Repeat(`"`, 100_000)},
		"many short":   {Role: "link", Text: strings.Repeat(`\`, 60), URL: "https://" + strings.Repeat("a", 60) + ".test/"},
		"empty":        {Role: "button"},
		"wide runes":   {Role: "heading", Text: strings.Repeat("字", 9000), Level: 3},
		"escapes":      {Role: "input", Text: strings.Repeat("\u2028\x01\x1f\u0085", 9000), Kind: strings.Repeat("k", 9000)},
		"hosts":        {Role: "frame", Host: strings.Repeat("h", 5000)},
	} {
		r := &reading{Title: strings.Repeat(`"`, 100_000), Cut: []string{"text", "a word of the page"}}
		for i := 0; i < 3*wire.MaxItems; i++ {
			r.Items = append(r.Items, x)
		}
		p := reader(t).page(r, at)
		if n := encode(p); n > wire.MaxAnswer || len(p.Items) > wire.MaxItems || len(p.Cut) != 1 {
			t.Errorf("%s: %d bytes, %d items, cut %v", name, n, len(p.Items), p.Cut)
		}
		s, cut := text(r)
		if n := encode(wire.Text{Text: s}); n > wire.MaxAnswer || len(s) > wire.MaxText || len(cut) != 1 {
			t.Errorf("%s: extract of %d bytes, cut %v", name, n, cut)
		}
	}
}

// The forms are said beside the other items: a page is cut where it was before there were any, and no more of them are said than get a number.
func TestTheFormsOfAPageTakeNoItemsRoom(t *testing.T) {
	r := &reading{}
	for i := range wire.MaxItems + 5 {
		if i%100 == 0 {
			r.Items = append(r.Items, piece{Role: "form", Form: i/100 + 1, Text: strings.Repeat("n", 9000), Fields: 2})
		}
		r.Items = append(r.Items, piece{Role: "button"})
	}
	r.Items = append([]piece{{Role: "form"}, {Role: "form", Form: 21}, {Role: "form", Form: -1}}, r.Items...)
	p := reader(t).page(r, mustParse(t, "https://example.com/"))
	forms := 0
	for _, it := range p.Items {
		if it.Role == "form" {
			if forms++; it.Ref != fmt.Sprintf("f%d", forms) || it.Fields != 2 || len(it.Text) != wire.MaxShort {
				t.Errorf("%+v", it)
			}
		}
	}
	if forms != wire.MaxForms || len(p.Items)-forms != wire.MaxItems || p.Refs != 0 {
		t.Errorf("%d forms, %d items, %d refs", forms, len(p.Items), p.Refs)
	}
}

func TestARefIsOneAddressUntilTheGenerationEnds(t *testing.T) {
	b := reader(t)
	at := mustParse(t, "https://example.com/")
	link := func(u string) piece { return piece{Role: "link", Text: u, URL: u} }
	one := b.page(&reading{Items: []piece{link("https://example.com/a"), link("https://example.com/b"), link("https://example.com/a"), link("javascript:x"), link("https://evil.net/")}}, at)
	refs := func(p *wire.Page) (out []string) {
		for _, it := range p.Items {
			out = append(out, it.Ref)
		}
		return out
	}
	if got := strings.Join(refs(one), ","); got != "e1,e2,e1,,e3" || one.Items[4].Host != "evil.net" || one.Items[0].Host != "" {
		t.Errorf("%s %+v", got, one.Items)
	}
	two := b.page(&reading{Items: []piece{link("https://example.com/new"), link("https://example.com/b")}}, at) // the page has changed its links
	if got := strings.Join(refs(two), ","); got != "e4,e2" {
		t.Errorf("%s", got)
	}
	if to, no := b.lookup("e1", 7); no != nil || to.URL() != "https://example.com/a" {
		t.Errorf("%v %v", to.URL(), no)
	}
	b.turn()
	for _, gen := range []int64{7, 8, 9} {
		if _, no := b.lookup("e1", gen); no == nil || (gen != 8) != (no.Code == wire.StaleRef) {
			t.Errorf("generation %d: %v", gen, no)
		}
	}
}

func TestStringsOfThePageCanBeCarried(t *testing.T) {
	for in, want := range map[string]string{
		"a\x00b\x1b[31mc": "ab[31mc", "tab\tand\nline\u2028end": "tab and line end", "bad\xffbyte": "badbyte", "\u0085\u009fx\x7f": "x",
		"[e1] link \u202e": "[e1] link \u202e", // what it says is not this process's to change
		"字字字字字":            "字字字",
	} {
		max := 100
		if strings.HasPrefix(in, "字") {
			max = 3
		}
		if got := clean(in, max); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestTheBrowserIsStartedWithoutOtherWindowsOrPagesAhead(t *testing.T) {
	line := strings.Join(commandLine(&Config{NoSandbox: true}, "/p"), " ") + " "
	for _, want := range []string{"--block-new-web-contents ", "--user-data-dir=/p ", "--proxy-server=http://127.0.0.1:9 ", "--proxy-bypass-list=<-loopback> ", "--no-sandbox ", "--disable-quic ", "--headless "} {
		if !strings.Contains(line, want) {
			t.Errorf("%s is not in %s", want, line)
		}
	}
	i := strings.Index(line, "--disable-features=")
	features, _, _ := strings.Cut(line[i:], " ")
	for _, want := range []string{"Prerender2", "Prerender2FallbackPrefetchSpecRules", "BackForwardCache", "HttpsUpgrades"} {
		if !strings.Contains(features+",", ","+want+",") {
			t.Errorf("%s is not off: %s", want, features)
		}
	}
	if strings.Count(line, "--disable-features") != 1 {
		t.Error("the browser takes only the last of two lists")
	}
}
