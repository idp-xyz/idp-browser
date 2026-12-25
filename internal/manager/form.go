package manager

import (
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"

	"idp-browser/internal/confirm"
	wire "idp-browser/internal/sessionwire"
)

// What a pod says of a form (platform design docs/adr/browser-forms-design.md 3 and 4.1, ADR-0001 D43). It is believed as little as a page of
// one: here is seen to it that it can be a form at all. Whether that one may be submitted is another question (formrules.go), and what the member is
// told of it a third (formargs.go).

var (
	digestShape = regexp.MustCompile(`^[0-9a-f]{64}$`)
	written     = map[string]bool{"textarea": true, "text": true, "search": true, "tel": true, "url": true, "email": true, "number": true, "date": true, "datetime-local": true,
		"month": true, "week": true, "time": true, "color": true, "range": true, "password": true, "file": true}
	chosen    = map[string]bool{"checkbox": true, "radio": true, "select": true}
	listening = []string{"form", "ancestor", "document", "window"}
)

// checkForm says whether f is one that a pod in order can have sent for the form with this number.
func (m *Manager) checkForm(s *session, number string, f *wire.Form) error {
	bad := func(what string) error { return &failure{code: cPodFailed, over: true, why: "a form with " + what} }
	at, err := m.pageAddress(f.Page)
	switch {
	case f.Form != number:
		return bad("another number")
	case err != nil:
		return bad("an address that is none")
	case !slices.Contains(s.sites, confirm.SiteOf(at)):
		return bad("an address outside the confirmed site")
	case f.Generation < 1 || !digestShape.MatchString(f.Digest):
		return bad("no generation or no digest")
	case len(f.Fields)+len(f.Unseen)+len(f.Added)+len(f.Buttons) > wire.MaxControls:
		return bad("too many controls")
	case slices.ContainsFunc(f.Listeners, func(l string) bool { return !slices.Contains(listening, l) }):
		return bad("a listener nowhere")
	}
	size := 0
	long := func(most int, all ...string) bool { // more than a pod sends of a string, or of all together
		for _, x := range all {
			if size += len(x); utf8.RuneCountInString(x) > most {
				return true
			}
		}
		return size > wire.MaxForm
	}
	if long(wire.MaxShort, f.Name) {
		return bad("a title that is too long")
	}
	for i, b := range f.Buttons {
		if b.Button != fmt.Sprintf("%s.b%d", number, i+1) || b.Kind != "submit" && b.Kind != "image" || long(wire.MaxShort, b.Label, b.Name, b.Value) {
			return bad("a button that is none")
		}
	}
	for i, d := range f.Fields {
		if d.Field != fmt.Sprintf("%s.%d", number, i+1) || !written[d.Kind] && !chosen[d.Kind] || !inOrder(d) || long(wire.MaxShort, d.Label, d.Name) {
			return bad("a field that is none")
		}
	}
	for _, d := range f.Unseen {
		if d.Field != "" || !chosen[d.Kind] || !inOrder(d) || long(wire.MaxShort, d.Label, d.Name) {
			return bad("an unseen choice that is none")
		}
	}
	for _, d := range append(slices.Clone(f.Fields), f.Unseen...) {
		for _, o := range d.Options {
			if long(wire.MaxShort, o.Text) || long(wire.MaxWritten, o.Sends) {
				return bad("an option that is too long")
			}
		}
		if long(wire.MaxWritten, d.Value) {
			return bad("a value that is too long")
		}
	}
	for _, a := range f.Added {
		if long(wire.MaxShort, a.Name) || long(wire.MaxShown, a.Value) || a.Length != 0 && (a.Length <= wire.MaxShown || a.Value != "") {
			return bad("a hidden value that is too long")
		}
	}
	return nil
}

// inOrder says whether the parts of a field go together.
func inOrder(d wire.Field) bool {
	picked := 0
	for _, o := range d.Options {
		if o.Chosen {
			picked++
		}
	}
	many := d.Kind == "select" && d.Multiple
	if chosen[d.Kind] {
		return d.Value == "" && d.Length == 0 && (d.Kind != "checkbox" || len(d.Options) == 1) && (many || picked <= 1 && !d.Multiple)
	}
	secret := d.Kind == "password" || d.Kind == "file"
	return d.Options == nil && !d.Multiple && d.MaxLength >= 0 && d.MinLength >= 0 && (d.Length == 0 || d.Length > wire.MaxWritten && d.Value == "") && !(secret && (d.Value != "" || d.Length != 0))
}
