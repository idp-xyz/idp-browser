// What there is to know about the forms of the document: for a snapshot their numbers (number), for the reading of one everything that would go
// out with it (read). It runs where read.js runs and by the same rules, which a form needs more than anything: whatever it has can be hidden
// behind the name of one of its fields.
(caps) => {
  const own = (proto, name) => Object.getOwnPropertyDescriptor(proto, name);
  const getter = (proto, name) => { const g = own(proto, name).get; return (o) => g.call(o); };
  const method = (proto, name) => { const f = own(proto, name).value; return (o, ...a) => f.call(o, ...a); };
  const nodeType = getter(Node.prototype, 'nodeType'), firstChild = getter(Node.prototype, 'firstChild'), nextSibling = getter(Node.prototype, 'nextSibling');
  const parentNode = getter(Node.prototype, 'parentNode'), connected = getter(Node.prototype, 'isConnected'), documentOf = getter(Node.prototype, 'ownerDocument');
  const rootOf = method(Node.prototype, 'getRootNode'), compare = method(Node.prototype, 'compareDocumentPosition'), data = getter(CharacterData.prototype, 'data');
  const slotOf = getter(Element.prototype, 'assignedSlot'); // of an open shadow root; whether there is a closed one, form.go finds out
  const localName = getter(Element.prototype, 'localName'), space = getter(Element.prototype, 'namespaceURI'), hostOf = getter(ShadowRoot.prototype, 'host');
  const attr = method(Element.prototype, 'getAttribute'), attributes = method(Element.prototype, 'getAttributeNames');
  const matches = method(Element.prototype, 'matches'), closest = method(Element.prototype, 'closest'), within = method(Element.prototype, 'querySelectorAll');
  const box = method(Element.prototype, 'getBoundingClientRect'), rendered = method(Element.prototype, 'checkVisibility');
  const all = (root, selector) => [...(nodeType(root) === 9 ? Document : DocumentFragment).prototype.querySelectorAll.call(root, selector)];
  const styleOf = window.getComputedStyle.bind(window);
  const HTML = 'http://www.w3.org/1999/xhtml';
  const PROTO = {input: HTMLInputElement.prototype, select: HTMLSelectElement.prototype, textarea: HTMLTextAreaElement.prototype, button: HTMLButtonElement.prototype};
  const of = (e, name) => own(PROTO[localName(e)], name).get.call(e);
  const has = (e, name) => attr(e, name) !== null;
  // The numbers of the forms, kept in this world for as long as the document is there, and weakly: a form that is gone is gone. Its own property, since
  // the names a page gives its elements are properties of the window in this world too.
  if (!Object.hasOwn(globalThis, '__forms')) Object.defineProperty(globalThis, '__forms', {value: {numbers: new WeakMap(), all: []}});
  const known = own(globalThis, '__forms').value;

  const tidy = (s) => (s || '').replace(/[\t\n\f\r ]+/g, ' ').trim();
  const first = (...from) => { for (const f of from) { const t = tidy(f()); if (t) return t.slice(0, caps.short); } return ''; };

  // seen: somebody who scrolls through the whole page could find it. Smaller than two pixels is how a thing is hidden from the eye and not from a
  // screen reader; left of the document or above it nobody can scroll.
  const seen = (e) => {
    if (!rendered(e, {visibilityProperty: true})) return false;
    const r = box(e);
    return r.width >= 2 && r.height >= 2 && r.right + scrollX > 0 && r.bottom + scrollY > 0;
  };
  // textOf is what is to be read in an element, but for what stands in its controls
  const SILENT = new Set(['script', 'style', 'noscript', 'template', 'select', 'textarea', 'datalist']);
  const textOf = (e) => {
    let s = '', nodes = 0;
    const go = (x) => {
      const visible = styleOf(x).visibility === 'visible';
      for (let c = firstChild(x); c && s.length < 2 * caps.short && nodes++ < 1000; c = nextSibling(c)) {
        if (nodeType(c) === 3 && visible) s += data(c).slice(0, 4 * caps.short).replace(/\s+/g, ' ');
        if (nodeType(c) !== 1 || SILENT.has(localName(c))) continue;
        const display = styleOf(c).display, gap = display.startsWith('inline') || display === 'contents' ? '' : ' ';
        if (display === 'none') continue;
        s += gap;
        if (localName(c) === 'img') s += ` ${attr(c, 'alt') || ''} `; else go(c);
        s += gap;
      }
    };
    go(e);
    return s;
  };
  const labels = (e) => [...(of(e, 'labels') || [])].slice(0, 20);
  const labelled = (e) => tidy(attr(e, 'aria-labelledby')).split(' ').slice(0, 20).map((id) => id ? all(rootOf(e), '#' + CSS.escape(id)).slice(0, 1).map(textOf).join('') : '').join(' ');
  const attrs = (e, ...names) => names.map((n) => () => attr(e, n));
  const named = (e, ...names) => first(() => labels(e).filter(seen).map(textOf).join(' '), () => labelled(e), ...attrs(e, 'aria-label', ...names));

  // survey is what a form has in it, in the order of the document and wherever it stands there. A control that somebody has hidden to put a prettier
  // one in its place still has a label to be seen.
  const LISTED = new Set(['input', 'select', 'textarea', 'button', 'fieldset', 'output', 'object']);
  const survey = (form) => {
    const list = getter(HTMLFormElement.prototype, 'elements')(form), n = getter(HTMLCollection.prototype, 'length')(list), item = method(HTMLCollection.prototype, 'item');
    let controls = [], odd = n > 4 * caps.controls ? 'controls' : '';
    for (let i = 0; i < n && !odd; i++) controls.push(item(list, i));
    const images = all(rootOf(form), 'input[type=image i]').filter((e) => of(e, 'form') === form); // which the browser's list leaves out
    if (images.length) controls = controls.concat(images).sort((a, b) => compare(a, b) & Node.DOCUMENT_POSITION_FOLLOWING ? -1 : 1);
    const fields = [], buttons = [], groups = new Map();
    controls.forEach((e, at) => {
      const tag = space(e) === HTML ? localName(e) : '';
      if (!LISTED.has(tag)) { odd = 'custom_element'; return; }
      if (!PROTO[tag] || closest(e, 'datalist')) return;
      const kind = tag === 'select' ? tag : of(e, 'type'), off = matches(e, ':disabled'), name = attr(e, 'name') || '';
      if (kind === 'submit' || kind === 'image') { buttons.push({e, at, kind, name, off}); return; }
      if (off || kind === 'button' || kind === 'reset') return;
      const same = kind === 'radio' && name && groups.get(name);
      if (same) { same.all.push([e, at]); return; }
      const f = {e, at, kind, name, all: [[e, at]]};
      if (kind === 'radio') groups.set(name, f);
      fields.push(f);
    });
    if (fields.reduce((n, f) => n + f.all.length, buttons.length) > caps.controls) odd = odd || 'controls';
    for (const f of fields) f.seen = f.kind !== 'hidden' && f.all.some(([e]) => seen(e) || labels(e).some(seen));
    return {fields, buttons, odd};
  };

  const title = (form) => first(() => labelled(form), ...attrs(form, 'aria-label', 'title'),
    () => [...within(form, 'h1, h2, h3, h4, h5, h6, legend')].slice(0, 20).filter(seen).map(textOf).find((t) => tidy(t)), ...attrs(form, 'name'));

  // number is null for a form that comes after the last that gets one
  const number = (form) => {
    let n = known.numbers.get(form);
    if (!n) {
      if (known.all.length >= caps.forms) return null;
      n = known.all.push(new WeakRef(form));
      known.numbers.set(form, n);
    }
    return {r: 'form', f: n, t: title(form), n: survey(form).fields.filter((f) => f.seen).length};
  };

  // the name of a group of radio buttons is that of the box around them, if there is nothing else in it
  const group = (f) => {
    const around = f.name && closest(f.e, 'fieldset, [role=radiogroup]');
    if (!f.name || !around || ![...within(around, 'input, select, textarea')].every((e) => f.all.some(([x]) => x === e))) return f.name || named(f.e, 'title');
    return first(() => labelled(around), ...attrs(around, 'aria-label'), () => [...within(around, 'legend')].slice(0, 1).filter(seen).map(textOf).join(''), () => f.name);
  };
  const short = (s) => s && s.length <= caps.short ? s : ''; // a rule that is cut would be another rule
  const describe = (f) => {
    const e = f.e, d = {k: f.kind, n: f.name, s: f.seen, at: f.at, q: f.kind !== 'hidden' && f.all.some(([x]) => has(x, 'required')), ac: short(attr(e, 'autocomplete'))};
    d.l = f.kind === 'radio' ? group(f) : named(e, 'placeholder', 'title', 'name');
    switch (f.kind) {
      case 'radio': case 'checkbox':
        d.o = f.all.map(([x, at]) => ({t: f.kind === 'radio' ? named(x, 'title', 'value') : '', v: of(x, 'value'), c: of(x, 'checked'), at}));
        break;
      case 'select':
        d.m = of(e, 'multiple');
        d.o = [...of(e, 'options')].slice(0, caps.form / 16).filter((o) => !matches(o, ':disabled')).map((o) => ({t: tidy(own(HTMLOptionElement.prototype, 'label').get.call(o)).slice(0, caps.short), v: own(HTMLOptionElement.prototype, 'value').get.call(o), c: own(HTMLOptionElement.prototype, 'selected').get.call(o), at: f.at}));
        break;
      case 'password': case 'file': // nobody asks what is in them
        break;
      default:
        Object.assign(d, {v: of(e, 'value'), ro: has(e, 'readonly'), min: short(attr(e, 'min')), max: short(attr(e, 'max')), step: short(attr(e, 'step')), re: short(attr(e, 'pattern'))});
        for (const [k, n] of [['hi', 'maxLength'], ['lo', 'minLength']]) if (f.kind !== 'hidden') d[k] = Math.max(0, of(e, n));
    }
    return d;
  };

  // the attributes as an address and a method begin to be read: without the white space around them, and without line breaks
  const written = (s) => (s || '').replace(/[\t\n\r]/g, '').replace(/^[\0-\x20]+|[\0-\x20]+$/g, '').slice(0, caps.short);
  const way = (form, b) => {
    const mine = (name) => b && has(b, name);
    const url = mine('formaction') ? of(b, 'formAction') : getter(HTMLFormElement.prototype, 'action')(form);
    return {
      u: url.length <= caps.url ? url : '',
      m: mine('formmethod') ? of(b, 'formMethod') : getter(HTMLFormElement.prototype, 'method')(form),
      e: mine('formenctype') ? of(b, 'formEnctype') : getter(HTMLFormElement.prototype, 'enctype')(form),
      a: written(mine('formaction') ? attr(b, 'formaction') : attr(form, 'action')),
      r: written(mine('formmethod') ? attr(b, 'formmethod') : attr(form, 'method')),
    };
  };
  const button = (form, b) => {
    const input = localName(b.e) === 'input', value = attr(b.e, 'value');
    const v = b.kind === 'image' ? '' : input && value === null ? 'Submit' : value || ''; // the browser's own word, which it sends too
    const label = b.kind === 'image' ? first(...attrs(b.e, 'alt', 'aria-label', 'title', 'name')) : first(() => input ? v : textOf(b.e), () => labelled(b.e), ...attrs(b.e, 'aria-label', 'title', 'name'));
    return {k: b.kind, n: b.name, v, l: label, at: b.at, off: b.off, s: seen(b.e) || labels(b.e).some(seen), w: way(form, b.e), on: told(b.e)};
  };

  // The first encoding of accept-charset that there is, or else the page's. What is in UTF-16 goes out in UTF-8.
  const charset = (form) => {
    const canonical = (label) => { try { return new TextDecoder(label).encoding.replace(/^utf-16.*/, 'utf-8'); } catch (e) { return ''; } };
    for (const l of (attr(form, 'accept-charset') || '').split(/[\s,]+/)) { const c = l && canonical(l); if (c) return c; }
    return canonical(getter(Document.prototype, 'characterSet')(document));
  };

  // told: it has an attribute that is a listener. What is in one is not compiled before somebody asks for it; when it is broken the page is told so then,
  // and not a second time. So an element that has any is not asked about, and counts as listening.
  const told = (e) => e && nodeType(e) === 1 && attributes(e).some((a) => /^on/i.test(a)) || false;

  // read returns what there is to say, as a string, and then the nodes that are to be asked for their listeners: the ones the form's submission passes,
  // the document last, and the form's buttons.
  const read = (n) => {
    const form = known.all[n - 1] && known.all[n - 1].deref();
    if (!form || !connected(form)) return [JSON.stringify({gone: true})];
    if (documentOf(form) !== document) return [JSON.stringify({odd: 'frame'})];
    const {fields, buttons, odd} = survey(form);
    if (odd) return [JSON.stringify({odd})];
    const path = [];
    for (let x = form; x; x = nodeType(x) === 1 && slotOf(x) || parentNode(x) || (nodeType(x) === 11 ? hostOf(x) : null)) path.push(x);
    const far = path.length > caps.deep;
    if (far) path.splice(caps.deep - 1, path.length - caps.deep);
    const s = JSON.stringify({
      url: getter(Document.prototype, 'URL')(document), t: title(form), cs: charset(form), w: way(form), f: fields.map(describe), b: buttons.map((b) => button(form, b)),
      p: path.map((x, i) => ({w: i === 0 ? 'form' : nodeType(x) === 9 ? 'document' : 'ancestor', on: told(x) || far && i === 1})), win: told(getter(Document.prototype, 'body')(document)),
    });
    return s.length > 4 * caps.form ? [JSON.stringify({long: true})] : [s, ...path, ...buttons.map((b) => b.e)];
  };
  return {number, read};
}
