package session

import (
	"crypto/rand"
	"slices"
	"strings"
	"unicode/utf8"

	wire "idp-browser/internal/sessionwire"
)

// What a form sends (platform design docs/adr/browser-forms-design.md 4.2, ADR-0001 D41): the entry list of the HTML standard and its two
// encodings, written as this Chromium writes them; tests/browser compares the two byte for byte. Two things a browser does are left out: the
// direction of a text (dirname), and the line breaks it puts into a text area with wrap=hard. What is not here is not on the member's card either.

// entry is one name and its value. A file is always the empty one: none is ever chosen.
type entry struct {
	name, value string
	file        bool
	at          int
}

// entries is what goes out with this button and these values in the place of the ones that were read. An error is BadRequest: the manager has
// asked for something that the form it was told about does not have.
func (f *form) entries(pressed string, values []wire.Value) (way, []entry, error) {
	var out []entry
	put := func(at int, name, value string) {
		if name != "" {
			out = append(out, entry{name: name, value: value, at: at})
		}
	}
	how := f.Way
	if pressed == "" {
		if len(f.Buttons) > 0 || !f.enters() {
			return how, nil, wire.BadRequest
		}
	} else {
		i := slices.IndexFunc(f.Buttons, func(x *button) bool { return x.id == pressed && !x.Off })
		if i < 0 {
			return how, nil, wire.BadRequest
		}
		x := f.Buttons[i]
		how = x.Way
		switch {
		case x.Kind != "image":
			put(x.At, x.Name, x.Value)
		case x.Name == "":
			put(x.At, "x", "0")
			put(x.At, "y", "0")
		default:
			put(x.At, x.Name+".x", "0")
			put(x.At, x.Name+".y", "0")
		}
	}
	given := map[string]wire.Value{}
	size := 0
	for _, v := range values {
		i := slices.IndexFunc(f.Fields, func(d *field) bool { return d.Seen && d.id == v.Field })
		if _, twice := given[v.Field]; twice || i < 0 || !f.Fields[i].takes(v) {
			return how, nil, wire.BadRequest
		}
		given[v.Field] = v
		if size += len(v.Text); size > wire.MaxValues {
			return how, nil, wire.BadRequest
		}
	}
	for _, d := range f.Fields {
		v, has := given[d.id] // never one that cannot be seen: it has no id
		switch {
		case d.chooses():
			for i, o := range d.Options {
				if has && slices.Contains(v.Chosen, i) || !has && o.Chosen {
					put(o.At, d.Name, o.Value)
				}
			}
		case d.Kind == "file":
			if d.Name != "" {
				out = append(out, entry{name: d.Name, file: true, at: d.At})
			}
		case d.Kind == "password":
			put(d.At, d.Name, "")
		case d.Kind == "hidden" && strings.EqualFold(d.Name, "_charset_"):
			put(d.At, d.Name, "UTF-8")
		case has:
			put(d.At, d.Name, v.Text)
		default:
			put(d.At, d.Name, d.Value)
		}
	}
	slices.SortStableFunc(out, func(a, b entry) int { return a.at - b.at })
	return how, out, nil
}

// takes: a value that can be this field's. What the website asks of a value (a pattern, a longest length) is for the manager to see to, and for the
// website: here it is what a control of this kind can hold at all.
func (d *field) takes(v wire.Value) bool {
	if d.chooses() {
		last, one := -1, !d.Multiple && len(v.Chosen) > 1
		for _, i := range v.Chosen {
			if i <= last || i >= len(d.Options) {
				return false
			}
			last = i
		}
		return v.Text == "" && !one && (d.Kind != "select" || d.Multiple || len(v.Chosen) == 1)
	}
	return v.Chosen == nil && !d.ReadOnly && d.Kind != "password" && d.Kind != "file" && utf8.RuneCountInString(v.Text) <= wire.MaxWritten && (d.Kind == "textarea" || !strings.ContainsAny(v.Text, "\r\n"))
}

// crlf has every line break as both encodings write it.
func crlf(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n"), "\n", "\r\n")
}

// urlencoded is application/x-www-form-urlencoded (WHATWG URL). url.QueryEscape is not: it leaves ~ as it is, and * not.
func urlencoded(entries []entry) string {
	var b strings.Builder
	escape := func(s string) {
		for _, c := range []byte(crlf(s)) {
			switch {
			case c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || strings.IndexByte("*-._", c) >= 0:
				b.WriteByte(c)
			case c == ' ':
				b.WriteByte('+')
			default:
				const digits = "0123456789ABCDEF"
				b.Write([]byte{'%', digits[c>>4], digits[c&15]})
			}
		}
	}
	for i, e := range entries {
		if i > 0 {
			b.WriteByte('&')
		}
		escape(e.name)
		b.WriteByte('=')
		escape(e.value)
	}
	return b.String()
}

// multipart is multipart/form-data, and its boundary, which draw makes: a new one as long as it is somewhere in the entries, where it would end one.
func multipart(entries []entry, draw func() string) (body, boundary string) {
	inName := strings.NewReplacer("\r", "%0D", "\n", "%0A", `"`, "%22")
	for boundary = draw(); slices.ContainsFunc(entries, func(e entry) bool { return strings.Contains(e.name+"\n"+e.value, boundary) }); {
		boundary = draw()
	}
	var b strings.Builder
	for _, e := range entries {
		b.WriteString("--" + boundary + "\r\nContent-Disposition: form-data; name=\"" + inName.Replace(crlf(e.name)) + `"`)
		if e.file {
			b.WriteString("; filename=\"\"\r\nContent-Type: application/octet-stream")
		}
		b.WriteString("\r\n\r\n" + crlf(e.value) + "\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
	return b.String(), boundary
}

// drawBoundary makes one that looks like the browser's.
func drawBoundary() string { return "----WebKitFormBoundary" + rand.Text()[:16] }
