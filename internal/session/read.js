// Reads the document for a snapshot or an extract. It runs in an isolated world (ADR-0001 D24): its functions and getters are
// the browser's own whatever the page has put in their place, and the page is told of nothing: it is not scrolled, focused,
// changed or asked for anything. The document itself is shared, and a page can hide a node's properties behind the names of
// its form fields and images (DOM clobbering), so every property is read through the getter of its prototype, never as
// node.name. The caps are kept here, in the page's own process: what is over them never leaves it.
(mode, caps, forms) => {
  const getter = (proto, name) => { const g = Object.getOwnPropertyDescriptor(proto, name).get; return (o) => g.call(o); };
  const nodeType = getter(Node.prototype, 'nodeType'), firstChild = getter(Node.prototype, 'firstChild');
  const nextSibling = getter(Node.prototype, 'nextSibling'), data = getter(CharacterData.prototype, 'data');
  const localName = getter(Element.prototype, 'localName'), space = getter(Element.prototype, 'namespaceURI');
  const shadowRoot = getter(Element.prototype, 'shadowRoot'), root = getter(Document.prototype, 'documentElement');
  const anchorHref = getter(HTMLAnchorElement.prototype, 'href'), areaHref = getter(HTMLAreaElement.prototype, 'href');
  const frameDoc = getter(HTMLIFrameElement.prototype, 'contentDocument'), frameSrc = getter(HTMLIFrameElement.prototype, 'src');
  const oldFrameDoc = getter(HTMLFrameElement.prototype, 'contentDocument'), oldFrameSrc = getter(HTMLFrameElement.prototype, 'src');
  const attr = (e, n) => Element.prototype.getAttribute.call(e, n);
  const assigned = (e) => HTMLSlotElement.prototype.assignedNodes.call(e, {flatten: true});
  const styleOf = window.getComputedStyle.bind(window);
  const HTML = 'http://www.w3.org/1999/xhtml';
  const NONE = new Set(['script', 'style', 'noscript', 'template', 'head', 'title', 'svg', 'math', 'canvas', 'video', 'audio', 'object', 'embed', 'datalist', 'param', 'source', 'track']);
  // what is beside the main part of a page; a header and a footer are, unless they are the header and the footer OF the main part
  const ASIDE = new Set(['nav', 'aside']), ASIDE_ROLE = new Set(['navigation', 'banner', 'contentinfo', 'complementary', 'search']);

  const utf8 = new TextEncoder();
  // an address that could be followed; what is longer than any that is accepted, or no web address, stays here
  const web = (u) => /^https?:/i.test(u) && u.length <= caps.url ? u : '';

  const begun = performance.now(), cut = new Set(), items = [];
  let nodes = 0, bytes = 0, chars = 0, full = false;
  let line = true, row = false, cell = false; // what the next item begins

  const emit = (it) => {
    if (full) return;
    if (items.length >= caps.items) { cut.add('items'); full = true; return; }
    bytes += utf8.encode((it.t || '') + (it.h || '')).length;
    if (bytes > caps.bytes) { cut.add('text'); full = true; return; }
    if (line) it.l = 1;
    if (row) it.w = 1;
    if (cell) it.c = 1;
    line = row = cell = false;
    items.push(it);
  };
  const tidy = (s) => s.replace(/[\t\n\f\r ]+/g, ' ');

  // text: collected into buf, and from there into items; inside a link or a button into that one's name
  let buf = '', named = null, heading = 0;
  const found = []; // the forms, and before which item each begins; they are no items while the page is walked, so nothing else changes by them
  const flush = () => {
    let s = tidy(buf).trim();
    buf = '';
    while (s) {
      let part = s;
      if (s.length > caps.long) {
        let at = s.lastIndexOf(' ', caps.long);
        if (at < caps.long / 2) at = caps.long;
        part = s.slice(0, at);
      }
      s = s.slice(part.length).trim();
      emit(heading ? {r: 'heading', t: part, v: heading} : {r: 'text', t: part});
      if (full) break;
    }
  };
  const say = (s) => {
    chars += s.length;
    if (named) { if (named.t.length <= 2 * caps.short) named.t += s; return; }
    buf += s;
    if (buf.length > 4 * caps.long) flush();
  };
  const breakLine = () => { if (named) named.t += ' '; else { flush(); line = true; } };
  const short = (s) => { s = tidy(s || '').trim(); return s.length > caps.short ? [s.slice(0, caps.short), 1] : [s, 0]; };
  const label = (e, ...names) => { for (const n of names) { const v = attr(e, n); if (v && v.trim()) return v; } return ''; };
  const put = (it, text) => { const [t, c] = short(text); it.t = t; if (c) it.x = 1; if (heading) it.v = heading; emit(it); };

  const hostOf = (u) => { try { return new URL(u).host; } catch (e) { return ''; } };

  const stack = [];
  const down = (first, after, vis, pre, list) => stack.push({n: first, list, i: 0, after, vis, pre});
  const visit = (n, f) => {
    const type = nodeType(n);
    if (type === 3) {
      if (!f.vis) return;
      let s = data(n);
      if (s.length > 2 * caps.bytes) { s = s.slice(0, 2 * caps.bytes); cut.add('text'); }
      if (!f.pre) { say(s); return; }
      s.split('\n').forEach((p, i) => { if (i) breakLine(); say(p); });
      return;
    }
    if (type !== 1) return;
    const name = localName(n), html = space(n) === HTML;
    if (NONE.has(name)) return;
    if (html && name === 'br') { breakLine(); return; }
    if (html && name === 'area') { if (attr(n, 'href') !== null) { flush(); put({r: 'link', u: web(areaHref(n))}, label(n, 'alt', 'aria-label', 'title')); } return; }
    const st = styleOf(n);
    // The parser leaves a form between the parts of a table empty, and the browser does not show it; its fields are in the cells.
    if (html && name === 'form' && mode === 'page' && found.length < 200 && (st.display !== 'none' || Element.prototype.matches.call(n, ':is(table, thead, tbody, tfoot, tr) > form'))) found.push([n, items.length]);
    if (st.display === 'none') return;
    const vis = st.visibility === 'visible', pre = st.whiteSpaceCollapse === 'preserve' || st.whiteSpaceCollapse === 'preserve-breaks';
    if (mode === 'main' && (ASIDE.has(name) || ASIDE_ROLE.has(attr(n, 'role')))) return;
    const inner = () => {
      if (html && name === 'slot') { const a = assigned(n); if (a.length) return [null, a]; }
      const s = shadowRoot(n);
      return [firstChild(s || n), null];
    };
    if (html) {
      switch (name) {
        case 'iframe': case 'frame': {
          if (!vis) return;
          breakLine();
          let doc = null, src = '';
          try { doc = name === 'iframe' ? frameDoc(n) : oldFrameDoc(n); src = name === 'iframe' ? frameSrc(n) : oldFrameSrc(n); } catch (e) {}
          if (doc && stack.filter((x) => x.frame).length < 3) {
            down(root(doc), breakLine, true, false, null);
            stack[stack.length - 1].frame = true;
          } else {
            emit({r: 'frame', h: hostOf(src)});
            breakLine();
          }
          return;
        }
        case 'img':
          if (!vis) return;
          if (named) named.t += ' ' + label(n, 'alt', 'aria-label') + ' ';
          else if (label(n, 'alt', 'aria-label')) { flush(); put({r: 'image'}, label(n, 'alt', 'aria-label')); }
          return;
        case 'input': case 'select': case 'textarea': {
          if (!vis || named) return;
          const kind = name === 'input' ? (attr(n, 'type') || 'text').toLowerCase().slice(0, 20) : name;
          if (kind === 'hidden') return;
          flush();
          if (['submit', 'button', 'reset', 'image'].includes(kind)) put({r: 'button'}, label(n, 'aria-label', 'value', 'alt', 'title') || kind);
          else put({r: 'input', k: kind}, label(n, 'aria-label', 'placeholder', 'title', 'name'));
          return;
        }
      }
    }
    const link = name === 'a' && (html ? attr(n, 'href') !== null : false), button = html && name === 'button' || attr(n, 'role') === 'button';
    if (!named && (link || button)) {
      flush();
      const mine = named = {t: ''};
      const [c, l] = inner();
      down(c, () => {
        named = null;
        const t = mine.t.trim() ? mine.t : label(n, 'aria-label', 'title');
        put(link ? {r: 'link', u: web(anchorHref(n))} : {r: 'button'}, t);
      }, vis, pre, l);
      return;
    }
    const block = !(st.display.startsWith('inline') || st.display === 'contents' || st.display.startsWith('ruby'));
    if (block) breakLine();
    let after = block ? breakLine : null;
    const level = html && /^h[1-6]$/.test(name) ? +name[1] : 0;
    if (level && !named) {
      const outer = heading;
      heading = level;
      after = () => { breakLine(); heading = outer; };
    } else if (html && !named && (name === 'tr' || name === 'td' || name === 'th')) {
      flush();
      if (name === 'tr') row = true; else { cell = true; line = false; }
      if (name !== 'tr') after = () => { flush(); line = false; };
    }
    const [c, l] = inner();
    down(c, after, vis, pre, l);
  };

  const walk = (top) => {
    down(top, null, true, false, null);
    stack[0].only = true; // the top itself, not what stands beside it
    while (stack.length) {
      const f = stack[stack.length - 1];
      const n = f.list ? f.list[f.i++] : f.n;
      if (!n || full) { stack.pop(); if (f.after) f.after(); continue; }
      if (!f.list) f.n = f.only ? null : nextSibling(n);
      nodes++;
      if (nodes > caps.nodes) { cut.add('nodes'); break; }
      if ((nodes & 127) === 0 && performance.now() - begun > caps.ms) { cut.add('time'); break; }
      visit(n, f);
    }
    while (stack.length) { const f = stack.pop(); if (f.after) f.after(); } // stopped halfway: what was collected is kept
    flush();
  };

  let top = root(document);
  if (mode === 'main') {
    ASIDE.add('header').add('footer');
    // the page's own statement of what its main part is, if it makes exactly one
    for (const sel of ['main, [role=main]', 'article']) {
      const found = Document.prototype.querySelectorAll.call(document, sel);
      if (found.length === 1) { top = found[0]; ASIDE.delete('header'); ASIDE.delete('footer'); break; }
    }
  }
  if (top) walk(top);
  const numbered = found.map(([e, at]) => [forms.number(e), at]);
  for (const [form, at] of numbered.reverse()) if (form) items.splice(at, 0, form); else cut.add('forms');
  const nav = performance.getEntriesByType('navigation')[0];
  const out = {url: getter(Document.prototype, 'URL')(document), title: short(getter(Document.prototype, 'title')(document))[0],
    status: nav ? nav.responseStatus || 0 : 0, items, cut: [...cut]};
  if (mode === 'page' && chars <= 1000 && !cut.size && top) out.html = getter(Element.prototype, 'outerHTML')(top).slice(0, caps.html);
  return JSON.stringify(out);
}
