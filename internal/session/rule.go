package session

import (
	"net/url"
	"strings"

	"idp-browser/internal/addr"
	"idp-browser/internal/confirm"
	wire "idp-browser/internal/sessionwire"
)

// The navigation rule (platform design 4.1, ADR-0001 D23): every navigation of the main frame, whatever caused it, stays
// inside the site the member confirmed, is http or https, and does not go from https to http. This file is the rule; the form
// of addresses and what a site is are in internal/confirm, and browser.go is where every navigation meets the rule.

// site is what one confirmation covers (confirm.SiteOf).
type site string

func siteOf(a addr.Address) site { return site(confirm.SiteOf(a)) }

// has reports whether a is in the site. The registrable domains are compared, not the ends of the names: x.s3.amazonaws.com
// ends in amazonaws.com and is another site.
func (s site) has(a addr.Address) bool { return s != "" && siteOf(a) == s }

// target is an address the main frame may be asked to go to.
type target = confirm.Target

// refusal is why a navigation or a message was refused.
type refusal struct{ wire.Problem }

func (r *refusal) Error() string { return string(r.Code) }

func refuse(c wire.Code) *refusal { return &refusal{wire.Problem{Code: c}} }

// parse reads an address the browser gave: a link, a redirect, what it has committed. It goes through internal/addr as every
// address does. The browser has normalised it already, so the forms that confirmed refuses do not occur.
func (r *rules) parse(raw string) (target, error) { return confirm.Parse(raw, r.options()) }

func (r *rules) options() addr.Options {
	return addr.Options{TestOrigins: r.testOrigins, Ports: r.ports}
}

type rules struct {
	testOrigins map[string]bool
	ports       []int
}

// typed reads an address that a member has seen and confirmed: the manager has judged it by the same rule (confirm.Typed), and
// this process does not take its word for it.
func (r *rules) typed(raw string) (target, *refusal) {
	t, not := confirm.Typed(raw, r.options())
	switch {
	case not == nil:
		return t, nil
	case not.Place:
		return target{}, refuse(wire.NotAllowed)
	}
	no := refuse(wire.BadAddress)
	no.Address = not.Form
	return target{}, no
}

// judge is the rule. from is the scheme of what the navigation comes from: the hop before it, or the page that is open; empty
// when nothing is. raw is what the browser is about to ask for, or what it has committed.
func (r *rules) judge(s site, from, raw string) (target, *refusal) {
	t, err := r.parse(raw)
	if err != nil {
		no := refuse(wire.NotAllowed)
		if u, perr := url.Parse(raw); perr == nil && (u.Scheme == "http" || u.Scheme == "https") {
			no.Host = shortHost(u.Hostname())
		}
		return target{}, no
	}
	return t, r.within(s, from, t)
}

func (r *rules) within(s site, from string, t target) *refusal {
	no := &refusal{wire.Problem{Host: t.Host}}
	switch {
	case !s.has(t.Address):
		no.Code = wire.OffSite
	case from == "https" && t.Scheme == "http":
		no.Code = wire.Downgrade
	default:
		return nil
	}
	return no
}

// shortHost is a host of an address that did not parse, for the answer: only if it looks like one.
func shortHost(h string) string {
	h = strings.ToLower(h)
	if len(h) > 253 || strings.ContainsFunc(h, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune(".-_:", c))
	}) {
		return ""
	}
	return h
}
