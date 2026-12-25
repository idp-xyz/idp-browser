package session

import (
	"context"
	"regexp"
	"time"

	wire "idp-browser/internal/sessionwire"
)

var refShape = regexp.MustCompile(`^e[1-9][0-9]{0,5}$`)

func decodeRef(body []byte, r *wire.Ref) error {
	if err := wire.DecodeStrictly(body, r); err != nil {
		return err
	}
	if !refShape.MatchString(r.Ref) || r.Generation < 1 {
		return wire.BadRequest
	}
	return nil
}

// The actions. Every one that loads ends in a page that is read (show).

// navigate opens an address the member has confirmed. One outside the confirmed site replaces the site, and with it the
// browser context: the site before keeps no hold on the tab, and its cookies are gone.
func (p *Pod) navigate(ctx context.Context, body []byte) (any, error) {
	var a wire.Address
	if err := wire.DecodeStrictly(body, &a); err != nil {
		return nil, err
	}
	b := p.b
	to, no := b.rules.typed(a.URL)
	if no != nil {
		return nil, no
	}
	s := siteOf(to.Address)
	b.mu.Lock()
	other := b.tab == nil || b.site != s
	b.mu.Unlock()
	if !other {
		if no := b.rules.within(s, b.schemeNow(), to); no != nil {
			return nil, no
		}
	}
	known := b.table()
	if other {
		known = b.newRobots(b.hop, b.roots)
	}
	if no := b.askRobots(ctx, known, to); no != nil {
		return nil, no
	}
	if other {
		if err := b.fresh(ctx, s, known); err != nil {
			p.log.Error("no new browser context", "err", err)
			p.End(wire.EndBrowser)
			return nil, wire.SessionEnded
		}
	}
	return p.load(ctx, to, false)
}

// follow goes to the address that was recorded for a ref: this process navigates, and the page is told of no click.
func (p *Pod) follow(ctx context.Context, body []byte) (any, error) {
	var r wire.Ref
	if err := decodeRef(body, &r); err != nil {
		return nil, err
	}
	to, no := p.b.lookup(r.Ref, r.Generation)
	if no != nil {
		return nil, no
	}
	return p.within(ctx, to, false)
}

// back returns to the page before this one, by the address it was loaded from, not by what it made of its address later and
// not through the browser's history. It asks for the page again.
func (p *Pod) back(ctx context.Context, body []byte) (any, error) {
	if err := wire.DecodeStrictly(body, &wire.Empty{}); err != nil {
		return nil, err
	}
	p.b.mu.Lock()
	n := len(p.b.previous)
	var to target
	if n > 0 {
		to = p.b.previous[n-1]
	}
	p.b.mu.Unlock()
	if n == 0 {
		return nil, wire.NoPrevious
	}
	return p.within(ctx, to, true)
}

// within is navigate within the site: the rule and robots.txt before the page hears anything of it.
func (p *Pod) within(ctx context.Context, to target, back bool) (any, error) {
	p.b.mu.Lock()
	s := p.b.site
	p.b.mu.Unlock()
	if no := p.b.rules.within(s, p.b.schemeNow(), to); no != nil {
		return nil, no
	}
	if no := p.b.askRobots(ctx, p.b.table(), to); no != nil {
		return nil, no
	}
	return p.load(ctx, to, back)
}

func (p *Pod) load(ctx context.Context, to target, back bool) (any, error) {
	early, cancel := context.WithTimeout(ctx, loadTime(ctx))
	defer cancel()
	p.b.mu.Lock()
	p.b.sending = nil
	p.b.mu.Unlock()
	same, no := p.b.goTo(early, to, "")
	if no != nil {
		return nil, no
	}
	return pageOr(p.show(ctx, early, back, same))
}

// loadTime is how much of an action may be spent on loading: the page has still to be read.
func loadTime(ctx context.Context) time.Duration {
	end, _ := ctx.Deadline()
	left := time.Until(end)
	return left - min(4*time.Second, left/3)
}

// scroll goes to the bottom of the page, and nowhere else.
func (p *Pod) scroll(ctx context.Context, body []byte) (any, error) {
	if err := wire.DecodeStrictly(body, &wire.Empty{}); err != nil {
		return nil, err
	}
	t, _, no := p.b.readable()
	if no != nil {
		return nil, no
	}
	early, cancel := context.WithTimeout(ctx, loadTime(ctx))
	defer cancel()
	const bottom = `() => {
  const height = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollHeight').get, d = Object.getOwnPropertyDescriptor(Document.prototype, 'scrollingElement').get.call(document);
  if (d) window.scrollTo(0, height.call(d));
}`
	if err := p.b.run(early, t, bottom, nil); err != nil {
		return nil, wire.PageStuck
	}
	return pageOr(p.show(ctx, early, false, false))
}

// show waits for the page to settle and answers with it.
func (p *Pod) show(ctx, early context.Context, back, same bool) (*wire.Page, *refusal) {
	settled := p.b.settled(early)
	p.b.finish() // before it is read: what is read then is what the model will work with
	pg, no := p.look(ctx, back)
	if no != nil {
		return nil, no
	}
	pg.PageVisible, pg.SameDocument, pg.Settled = true, same, settled
	return pg, nil
}

// pageOr is a page, or why there is none, as an action returns them: a *refusal that is nil would be an error that is not.
func pageOr(pg *wire.Page, no *refusal) (any, error) {
	if no != nil {
		return nil, no
	}
	return pg, nil
}

// look reads the page, and remembers it as the one the answer is about: back returns to those.
func (p *Pod) look(ctx context.Context, back bool) (*wire.Page, *refusal) {
	b := p.b
	var pg *wire.Page
	no := b.read(ctx, "page", func(r *reading, at target) {
		t := b.tab
		if t.doc.loader != b.shown.loader {
			loaded, err := b.rules.parse(t.doc.url)
			if err != nil {
				loaded = at
			}
			if back {
				b.previous = b.previous[:max(0, len(b.previous)-1)]
			} else if b.shown.loader != "" {
				b.keep(b.shown)
			}
			b.shown = page{loader: t.doc.loader, at: loaded, answer: t.doc.answer}
		}
		pg = b.page(r, at)
		pg.PopupsClosed = b.popups
		for _, s := range b.stopped {
			if len(pg.Stopped) < wire.MaxLoud {
				pg.Stopped = append(pg.Stopped, s.Stopped)
			}
		}
		b.popups, b.stopped, b.left = 0, nil, nil
		pg.Settled = t.doc.load
	})
	return pg, no
}

// snapshot reads the page as it is. The page cannot notice it.
func (p *Pod) snapshot(ctx context.Context, body []byte) (any, error) {
	if err := wire.DecodeStrictly(body, &wire.Empty{}); err != nil {
		return nil, err
	}
	return pageOr(p.look(ctx, false))
}

// link says where a ref leads. Nobody is asked: the address was recorded with the snapshot.
func (p *Pod) link(_ context.Context, body []byte) (any, error) {
	var r wire.Ref
	if err := decodeRef(body, &r); err != nil {
		return nil, err
	}
	to, no := p.b.lookup(r.Ref, r.Generation)
	if no != nil {
		return nil, no
	}
	p.b.mu.Lock()
	defer p.b.mu.Unlock()
	return &wire.Link{Ref: r.Ref, URL: to.URL(), OffSite: !p.b.site.has(to.Address)}, nil
}

// extract is the page's main text. A page that says which part that is (one main, or one article) is taken at its word, unless
// it says next to nothing there.
func (p *Pod) extract(ctx context.Context, body []byte) (any, error) {
	if err := wire.DecodeStrictly(body, &wire.Empty{}); err != nil {
		return nil, err
	}
	var out *wire.Text
	for _, mode := range []string{"main", "page"} {
		no := p.b.read(ctx, mode, func(r *reading, at target) {
			s, cut := text(r)
			if out == nil || len(s) > len(out.Text) {
				out = &wire.Text{URL: at.URL(), Title: clean(r.Title, wire.MaxShort), Status: r.Status, Generation: p.b.gen, Text: s, Cut: cut}
			}
		})
		if no != nil {
			return nil, no
		}
		if len(out.Text) >= 400 {
			break
		}
	}
	return out, nil
}
