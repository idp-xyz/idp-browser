// Package confirm is about the addresses a member confirms: how one has to be written to be asked for, and which site one covers
// (platform design 4.1 and T10, ADR-0001 D23). The session manager judges with it before a session is spent on an address, the
// session pod again before it goes there; it is one rule, and not two that agree.
package confirm

import (
	"net/url"
	"strconv"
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
		t.Fragment = "#" + inFragment.Replace(frag)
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

// encoded is raw with the characters percent-encoded that a browser does not leave as they are in a path and in a query. In a path net/url
// would do it too, but it decodes the whole path first and encodes it again: a %2F next to one of them would become a slash.
func encoded(raw string) string {
	front, tail := split(raw)
	path, query, has := strings.Cut(tail, "?")
	if has {
		query = "?" + inQuery.Replace(query)
	}
	return front + inPath.Replace(path) + query
}

// The three parts have a list each (WHATWG URL, the percent-encode sets of http and https); tests/browser compares them with Chromium.
var (
	inPath     = strings.NewReplacer(`"`, "%22", "<", "%3C", ">", "%3E", "^", "%5E", "`", "%60", "{", "%7B", "|", "%7C", "}", "%7D")
	inQuery    = strings.NewReplacer(`"`, "%22", "'", "%27", "<", "%3C", ">", "%3E")
	inFragment = strings.NewReplacer(`"`, "%22", "<", "%3C", ">", "%3E", "`", "%60")
)

// Refusal is why Typed did not take an address.
type Refusal struct {
	// Place: it is written as it should be; where it leads is what may not be opened.
	Place bool
	// Form is how the address may be asked for instead, or empty.
	Form string
}

// Typed reads an address that a member has seen and confirmed, or is to see (T10). The differences nobody would see, or care
// about, are normalised: a missing slash, the case of the host, a default port. What could make the address look like another one
// is refused: anything outside ASCII, control characters, spaces, backslashes, userinfo, a percent-encoded host; and an address of which
// anything else would be opened otherwise than it is written: a host with a dot at its end, a query with a quotation mark, the segments
// "." and ".." of a path, which a browser works off by itself. The refusal carries the form that can be asked for instead, with the host
// in punycode, so that the member confirms what will be opened.
func Typed(raw string, o addr.Options) (Target, *Refusal) {
	front, tail := split(raw)
	odd := !utf8.ValidString(raw) || strings.ContainsFunc(raw, func(c rune) bool { return c <= ' ' || c == '\\' || c >= 0x7f }) || strings.Contains(front, "%")
	if !odd {
		t, err := Parse(raw, o)
		if !strings.HasPrefix(tail, "/") {
			tail = "/" + tail
		}
		if err == nil && t.at(front) && t.Path+t.Fragment == tail && undotted(tail) == tail {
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

// at says whether front, the scheme and the host as they were written, are those of t, but for the case and a default port.
func (t Target) at(front string) bool {
	want := strings.TrimSuffix(t.Address.URL(), t.Path)
	front = strings.ToLower(front)
	return front == want || front == want+":"+strconv.Itoa(t.Port)
}

// isAddress: http or https with a host, so what is wrong with it is where it leads and not how it is written.
func isAddress(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.Opaque == ""
}

// plain writes raw as a browser would read it: white space around it and line breaks in it gone, backslashes as slashes,
// userinfo dropped, the percent-encoding of the host undone, everything outside ASCII behind it, spaces and control characters
// percent-encoded, the dot segments worked off. A host outside ASCII is left for internal/addr, which writes it in punycode or refuses it.
// "" when nothing sensible is left.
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
	if strings.Contains(host, "%") {
		name, port, has := strings.Cut(host, ":")
		name, _ = url.PathUnescape(name)                // "" when it is none, which is no host either
		if strings.ContainsAny(name, `/?#@:[]%`+"\\") { // no name of a host has these: a browser opens nothing
			return ""
		}
		if host = name; has {
			host += ":" + port
		}
	}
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
	return strings.ToLower(scheme) + "://" + host + undotted(b.String())
}

// undotted is what stands behind a host, its path as a browser asks for it: the segments "." and ".." are worked off, percent-encoded
// ones too (WHATWG URL, the path state). An encoded slash is no slash there, and "..." is a name.
func undotted(tail string) string {
	end := strings.IndexAny(tail, "?#")
	if end < 0 {
		end = len(tail)
	}
	path, rest := tail[:end], tail[end:]
	if !strings.HasPrefix(path, "/") {
		return tail
	}
	segments := strings.Split(path[1:], "/")
	var out []string
	for i, s := range segments {
		dots := strings.ReplaceAll(strings.ToLower(s), "%2e", ".")
		if dots != "." && dots != ".." {
			out = append(out, s)
			continue
		}
		if dots == ".." && len(out) > 0 {
			out = out[:len(out)-1]
		}
		if i == len(segments)-1 { // what is left is a directory, with its slash
			out = append(out, "")
		}
	}
	return "/" + strings.Join(out, "/") + rest
}
