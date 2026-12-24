package session

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"

	"idp-browser/internal/addr"
	wire "idp-browser/internal/sessionwire"
)

// The navigation rule (platform design 4.1, ADR-0001 D23): every navigation of the main frame, whatever caused it, stays
// inside the site the member confirmed, is http or https, and does not go from https to http. This file is the rule and the
// form of addresses; tab.go is where every navigation meets it.

// site is what one confirmation covers: the registrable domain, private suffixes included (every user of github.io is a site
// of their own); of an address without one (an IP, a single label, a public suffix itself) exactly that host.
type site string

func siteOf(a addr.Address) site {
	if !a.IP.IsValid() {
		if d, err := publicsuffix.EffectiveTLDPlusOne(a.Host); err == nil {
			return site(d)
		}
	}
	return site(a.Host)
}

// has reports whether a is in the site. The registrable domains are compared, not the ends of the names: x.s3.amazonaws.com
// ends in amazonaws.com and is another site.
func (s site) has(a addr.Address) bool { return s != "" && siteOf(a) == s }

// target is an address the main frame may be asked to go to: what internal/addr read, and the fragment, which it drops.
type target struct {
	addr.Address
	Fragment string // with its #, or empty
}

func (t target) URL() string { return t.Address.URL() + t.Fragment }

// refusal is why a navigation or a message was refused.
type refusal struct{ wire.Problem }

func (r *refusal) Error() string { return string(r.Code) }

func refuse(c wire.Code) *refusal { return &refusal{wire.Problem{Code: c}} }

// parse reads an address the browser gave: a link, a redirect, what it has committed. It goes through internal/addr as every
// address does. The browser has normalised it already, so the forms that confirmed refuses do not occur.
func (r *rules) parse(raw string) (target, error) {
	raw, frag, has := strings.Cut(raw, "#")
	a, err := addr.TargetWith(raw, addr.Options{TestOrigins: r.testOrigins, Ports: r.ports})
	if err != nil {
		return target{}, err
	}
	t := target{Address: a}
	if has {
		if len(raw)+len(frag) > addr.MaxURL {
			return target{}, addr.ErrRefused
		}
		t.Fragment = "#" + frag
	}
	return t, nil
}

type rules struct {
	testOrigins map[string]bool
	ports       []int
}

// typed reads an address that a member has seen and confirmed (T10). The differences nobody would see, or care about, are
// normalised: a missing slash, the case of the host, a default port. What could make the address look like another one is
// refused: anything outside ASCII, control characters, spaces, backslashes, userinfo. The refusal carries the form that can be
// asked for instead, with the host in punycode, so that the member confirms what will be opened.
func (r *rules) typed(raw string) (target, *refusal) {
	odd := !utf8.ValidString(raw) || strings.ContainsFunc(raw, func(c rune) bool { return c <= ' ' || c == '\\' || c >= 0x7f })
	if !odd {
		t, err := r.parse(raw)
		if err == nil {
			return t, nil
		}
		if u, perr := url.Parse(raw); perr != nil || u.User == nil {
			if isAddress(raw) {
				return target{}, refuse(wire.NotAllowed)
			}
			return target{}, refuse(wire.BadAddress)
		}
	}
	no := refuse(wire.BadAddress)
	if t, err := r.parse(plain(raw)); err == nil {
		no.Address = t.URL()
	}
	return target{}, no
}

// isAddress: http or https with a host, so what is wrong with it is where it leads and not how it is written.
func isAddress(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.Opaque == ""
}

// plain writes raw as a browser would read it: white space around it and line breaks in it gone, backslashes as slashes,
// userinfo dropped, everything outside ASCII, spaces and control characters percent-encoded. A host outside ASCII is left for
// internal/addr, which writes it in punycode or refuses it. "" when nothing sensible is left.
func plain(raw string) string {
	if len(raw) > addr.MaxURL || !utf8.ValidString(raw) {
		return ""
	}
	raw = strings.Map(func(c rune) rune {
		if c == '\t' || c == '\n' || c == '\r' {
			return -1
		}
		return c
	}, strings.TrimFunc(raw, func(c rune) bool { return c <= ' ' || unicode.IsSpace(c) || unicode.Is(unicode.Cf, c) }))
	scheme, rest, ok := strings.Cut(strings.ReplaceAll(raw, `\`, "/"), "://")
	if !ok {
		return ""
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	host, tail := rest[:end], rest[end:]
	host = host[strings.LastIndexByte(host, '@')+1:]
	host = strings.Map(func(c rune) rune { // invisible characters: a browser's IDNA mapping drops them too
		if unicode.Is(unicode.Cf, c) {
			return -1
		}
		return c
	}, host)
	var b strings.Builder
	for i := 0; i < len(tail); i++ {
		if c := tail[i]; c <= ' ' || c >= 0x7f {
			const hexd = "0123456789ABCDEF"
			b.WriteString("%" + string(hexd[c>>4]) + string(hexd[c&15]))
		} else {
			b.WriteByte(c)
		}
	}
	return strings.ToLower(scheme) + "://" + host + b.String()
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
