package session

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"idp-browser/internal/addr"
	"idp-browser/internal/render"
	wire "idp-browser/internal/sessionwire"
)

//go:embed read.js
var readScript string

// caps are what read.js keeps to; build applies the ones of the wire once more, because the script runs in the page's process.
var caps = obj{"items": wire.MaxItems, "bytes": wire.MaxText, "nodes": wire.MaxNodes, "long": wire.MaxLong, "short": wire.MaxShort,
	"url": addr.MaxURL, "ms": 1500, "html": 256 << 10, "forms": wire.MaxForms, "controls": wire.MaxControls, "form": wire.MaxForm, "deep": 100}

// reading is what read.js returns.
type reading struct {
	URL    string   `json:"url"`
	Title  string   `json:"title"`
	Status int      `json:"status"`
	Items  []piece  `json:"items"`
	Cut    []string `json:"cut"`
	HTML   string   `json:"html"` // only of a page with little text: for the signs of a challenge
}

type piece struct {
	Role  string `json:"r"`
	Text  string `json:"t"`
	Level int    `json:"v"`
	Kind  string `json:"k"`
	URL   string `json:"u"`
	Host  string `json:"h"`
	Cut   int    `json:"x"`
	Line  int    `json:"l"` // it begins a line, a row, a cell
	Row   int    `json:"w"`
	Cell  int    `json:"c"`
	// of a form: its number, and how many of its fields can be seen
	Form   int `json:"f"`
	Fields int `json:"n"`
}

const attempts = 6

// read reads the document that the main frame has committed and hands it to take, as steady does.
func (b *browser) read(ctx context.Context, mode string, take func(*reading, target)) *refusal {
	var r *reading
	return b.steady(ctx, func(t *tab) (string, error) {
		r = &reading{}
		var text string
		if err := b.run(ctx, t, pageScript, &text, mode, caps); err != nil {
			return "", err
		}
		err := json.Unmarshal([]byte(text), r)
		return r.URL, err
	}, func(at target) { take(r, at) })
}

// steady asks something of the document that the main frame has committed, and calls take when it was that document all the while, with mu held and the
// generation it belongs to as the current one. ask returns the address the document says it has. The browser process is asked for it before and after,
// and it has to be in the confirmed site both times; what is outside is replaced by a blank page.
func (b *browser) steady(ctx context.Context, ask func(*tab) (string, error), take func(target)) *refusal {
	for try := 1; ; try++ {
		t, d, no := b.readable()
		if no != nil {
			return no
		}
		if at, err := b.committed(ctx, t); err == nil {
			if _, no := b.inside(at); no != nil {
				b.leave(t, d, no)
				b.whyLeft()
				return no
			}
		}
		says, err := ask(t)
		var at string
		if err == nil {
			at, err = b.committed(ctx, t)
		}
		if err == nil {
			to, no := b.inside(at)
			if no != nil {
				b.leave(t, d, no)
				b.whyLeft()
				return no
			}
			b.mu.Lock()
			if t.doc.loader == d.loader && (says == at || try == attempts) { // a page may go on changing its address; the document is the same
				take(to)
				b.mu.Unlock()
				return nil
			}
			b.mu.Unlock()
		}
		if ctx.Err() != nil || try >= attempts || !pause(ctx, 50*time.Millisecond) {
			return refuse(wire.PageStuck)
		}
	}
}

// inside judges the address that is committed. Whatever is wrong with it, it is outside the site.
func (b *browser) inside(at string) (target, *refusal) {
	b.mu.Lock()
	s := b.site
	b.mu.Unlock()
	to, no := b.rules.judge(s, "", at)
	if no != nil {
		no.Code = wire.OffSite
	}
	return to, no
}

// page builds the answer of a snapshot. mu held.
func (b *browser) page(r *reading, at target) *wire.Page {
	p := &wire.Page{URL: at.URL(), Title: clean(r.Title, wire.MaxShort), Status: r.Status, Generation: b.gen, Items: []wire.Item{}}
	w := newWriter(r.Cut)
	size, forms := 0, 0
	for _, x := range r.Items {
		if x.Role == "form" { // beside the others: the page is cut where it was cut before there were any
			if x.Form >= 1 && x.Form <= wire.MaxForms && forms < wire.MaxForms {
				forms++
				p.Items = append(p.Items, wire.Item{Role: x.Role, Text: clean(x.Text, wire.MaxShort), Ref: fmt.Sprintf("f%d", x.Form), Fields: max(0, x.Fields)})
			}
			continue
		}
		it := wire.Item{Role: x.Role, Cut: x.Cut != 0}
		long := wire.MaxShort
		switch x.Role {
		case "text", "heading":
			long = wire.MaxLong
		case "link", "button", "input", "image", "frame":
		default:
			continue
		}
		it.Text = clean(x.Text, long)
		if x.Level >= 1 && x.Level <= 6 {
			it.Level = x.Level
		}
		switch x.Role {
		case "input":
			it.Kind = clean(x.Kind, 20)
		case "frame":
			it.Host = shortHost(x.Host)
		case "link":
			if to, err := b.rules.parse(x.URL); err == nil {
				if it.Ref = b.ref(to); it.Ref == "" {
					w.mark("refs")
				}
				if !b.site.has(to.Address) {
					it.Host = to.Host
				}
			}
		case "text", "heading":
			if it.Text == "" {
				continue
			}
		}
		if size += len(it.Text) + len(it.Host); size > wire.MaxText || len(p.Items)-forms >= wire.MaxItems {
			w.mark("text")
			break
		}
		p.Items = append(p.Items, it)
	}
	p.Cut, p.Refs, p.RequestsRefused = w.cut, len(b.refs), b.tab.refused
	p.Challenge = challenge(r)
	return p
}

// ref is the number of an address in this generation. An address keeps its number until the generation ends, whatever the page
// does with its links in between: what a ref means never changes while it means anything. mu held.
func (b *browser) ref(to target) string {
	u := to.URL()
	if r, ok := b.refOf[u]; ok {
		return r
	}
	if len(b.refs) >= wire.MaxRefs {
		return ""
	}
	b.refs = append(b.refs, to)
	r := fmt.Sprintf("e%d", len(b.refs))
	b.refOf[u] = r
	return r
}

// lookup finds the address of a ref of the current generation.
func (b *browser) lookup(ref string, gen int64) (target, *refusal) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tab == nil || b.gen != gen {
		return target{}, refuse(wire.StaleRef)
	}
	var n int
	if _, err := fmt.Sscanf(ref, "e%d", &n); err != nil || n < 1 || n > len(b.refs) {
		return target{}, refuse(wire.NoSuchRef)
	}
	return b.refs[n-1], nil
}

type writer struct{ cut []string }

func newWriter(from []string) *writer {
	w := &writer{}
	for _, c := range from {
		if slices.Contains([]string{"items", "text", "nodes", "time", "forms"}, c) {
			w.mark(c)
		}
	}
	return w
}

func (w *writer) mark(c string) {
	if !slices.Contains(w.cut, c) {
		w.cut = append(w.cut, c)
	}
}

// text joins the pieces of an extract.
func text(r *reading) (string, []string) {
	w := newWriter(r.Cut)
	var sb strings.Builder
	line, cell := false, false // what has begun since the last piece that was written
	for _, x := range r.Items {
		line = line || x.Row != 0 || x.Line != 0 && x.Cell == 0
		cell = cell || x.Cell != 0
		if x.Role != "text" && x.Role != "heading" && x.Role != "link" {
			continue
		}
		s := clean(x.Text, wire.MaxLong)
		if s == "" {
			continue
		}
		sep := " "
		switch {
		case sb.Len() == 0:
			sep = ""
		case line:
			sep = "\n"
		case cell:
			sep = "\t"
		}
		line, cell = false, false
		if sb.Len()+len(sep)+len(s) > wire.MaxText {
			w.mark("text")
			break
		}
		sb.WriteString(sep + s)
	}
	return sb.String(), w.cut
}

// challenge is layer 1's judgement of a page that is a captcha or a refusal.
func challenge(r *reading) string {
	if r.HTML == "" {
		return ""
	}
	all, _ := text(r)
	signal, _ := render.Detect(r.Status, r.Title, r.HTML, all)
	return signal
}

// clean makes a string of the page one that can be carried: valid UTF-8, no control characters, at most max characters. What it
// says is not touched: that is the manager's (T11).
func clean(s string, max int) string {
	s = strings.Map(func(c rune) rune {
		switch {
		case c == '\t' || c == '\n' || c == '\r' || c == '\u2028' || c == '\u2029':
			return ' '
		case c < 0x20 || c >= 0x7f && c < 0xa0 || c == utf8.RuneError:
			return -1
		}
		return c
	}, s)
	if len(s) > max { // more bytes than that; maybe more characters
		n := 0
		for i := range s {
			if n++; n > max {
				return s[:i]
			}
		}
	}
	return s
}
