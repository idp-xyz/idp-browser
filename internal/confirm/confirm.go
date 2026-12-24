// Package confirm is about the addresses a member confirms: how one has to be written to be asked for, and which site one covers
// (platform design 4.1 and T10, ADR-0001 D23). The session manager judges with it before a session is spent on an address, the
// session pod again before it goes there; it is one rule, and not two that agree.
package confirm

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"

	"idp-browser/internal/addr"
)

// Target is an address a session may be asked to go to: what internal/addr read, and the fragment, which it drops.
type Target struct {
	addr.Address
	Fragment string // with its #, or empty
}

func (t Target) URL() string { return t.Address.URL() + t.Fragment }

// SiteOf is what one confirmation covers: the registrable domain, private suffixes included (every user of github.io is a site
// of their own); of an address without one (an IP, a single label, a public suffix itself) exactly that host.
func SiteOf(a addr.Address) string {
	if !a.IP.IsValid() {
		if d, err := publicsuffix.EffectiveTLDPlusOne(a.Host); err == nil {
			return d
		}
	}
	return a.Host
}

// Parse reads an address in any form that a browser gives: a link, a redirect, what it has committed. What it returns is not longer
// than addr.MaxURL as it will be written (URL), whatever it was before: whoever reads it next takes it too.
func Parse(raw string, o addr.Options) (Target, error) {
	raw, frag, has := strings.Cut(raw, "#")
	a, err := addr.TargetWith(encoded(raw), o)
	if err != nil {
		return Target{}, err
	}
	t := Target{Address: a}
	if has {
		t.Fragment = "#" + frag
	}
	if len(t.URL()) > addr.MaxURL {
		return Target{}, addr.ErrRefused
	}
	return t, nil
}

// split cuts an address before its path, or what stands in the place of one.
func split(raw string) (front, tail string) {
	i := strings.Index(raw, "://")
	if i < 0 {
		return raw, ""
	}
	if j := strings.IndexAny(raw[i+3:], "/?#"); j >= 0 {
		return raw[:i+3+j], raw[i+3+j:]
	}
	return raw, ""
}

// encoded is raw with the characters percent-encoded that a path may not hold as they are. net/url would do it too, but it decodes
// the whole path first and encodes it again: a %2F next to one of them would become a slash.
func encoded(raw string) string {
	front, tail := split(raw)
	path, query, has := strings.Cut(tail, "?")
	if has {
		query = "?" + query
	}
	return front + inPath.Replace(path) + query
}

var inPath = strings.NewReplacer(`"`, "%22", "<", "%3C", ">", "%3E", "^", "%5E", "`", "%60", "{", "%7B", "|", "%7C", "}", "%7D")

// Refusal is why Typed did not take an address.
type Refusal struct {
	// Place: it is written as it should be; where it leads is what may not be opened.
	Place bool
	// Form is how the address may be asked for instead, or empty.
	Form string
}

// Typed reads an address that a member has seen and confirmed, or is to see (T10). The differences nobody would see, or care
// about, are normalised: a missing slash, the case of the host, a default port. What could make the address look like another one
// is refused: anything outside ASCII, control characters, spaces, backslashes, userinfo; and an address of which anything behind the
// host would be opened otherwise than it is written, a missing first slash aside. The refusal carries the form that can be asked
// for instead, with the host in punycode, so that the member confirms what will be opened.
func Typed(raw string, o addr.Options) (Target, *Refusal) {
	odd := !utf8.ValidString(raw) || strings.ContainsFunc(raw, func(c rune) bool { return c <= ' ' || c == '\\' || c >= 0x7f })
	if !odd {
		t, err := Parse(raw, o)
		_, tail := split(raw)
		if !strings.HasPrefix(tail, "/") {
			tail = "/" + tail
		}
		if err == nil && t.Path+t.Fragment == tail {
			return t, nil
		}
		if u, perr := url.Parse(raw); err != nil && (perr != nil || u.User == nil) {
			return Target{}, &Refusal{Place: isAddress(raw)}
		}
	}
	no := &Refusal{}
	if t, err := Parse(plain(raw), o); err == nil {
		no.Form = t.URL()
	}
	return Target{}, no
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
