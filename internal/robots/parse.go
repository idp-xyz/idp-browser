// Package robots reads robots.txt for the browsing sessions and says whether an address may be opened (platform design
// docs/adr/browser-layer2-design.md, 4.4; ADR-0001 D25).
//
// parse.go is the parser of idp-web, copied from idp-web internal/fetch/robots.go (its ADR-0001 D11) with its table of tests:
// the two repositories share no code, so a change to one has to be made in the other by hand. The rule for a robots.txt that
// cannot be had is idp-web's too: a missing one (4xx) allows everything, one that cannot be reached (5xx, no answer, a
// broken answer) allows nothing.
package robots

import "strings"

// ProductToken is the name robots.txt groups address (RFC 9309 2.2.1). It is idp-web's: to a site, the platform is one reader.
const ProductToken = "idp-web"

// Rules hold what applies to this reader: the merged groups of the most specific user agent that matched.
type Rules struct {
	rules []rule
	// denyAll is the answer for an unreachable robots.txt.
	denyAll bool
}

type rule struct {
	allow   bool
	pattern string // normalized, as written: with * and a final $
}

// parse reads a robots.txt for the product token (matched case-insensitively against the user-agent lines
// that name it exactly). Groups of the token are merged and the "*" groups ignored when any group names the token;
// otherwise the "*" groups apply (RFC 9309 2.2.1). Lines other than user-agent, allow and disallow (sitemap,
// crawl-delay, anything unknown) are ignored and do not end a group.
func parse(body []byte, token string) *Rules {
	text := strings.TrimPrefix(string(body), "\xef\xbb\xbf")
	token = strings.ToLower(token)
	var specific, star []rule
	var specificSeen bool
	var agents []string
	inRules := false // a rule line was seen since the last user-agent line: the next user-agent starts a new group
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		switch key {
		case "user-agent":
			if inRules {
				agents, inRules = nil, false
			}
			agents = append(agents, strings.ToLower(value))
			for _, a := range agents {
				if a == token {
					specificSeen = true
				}
			}
		case "allow", "disallow":
			inRules = true
			if len(agents) == 0 {
				continue // a rule before any user-agent line belongs to no group
			}
			ru := rule{allow: key == "allow", pattern: normalizePath(value)}
			if ru.pattern == "" {
				continue // an empty Disallow allows everything and an empty Allow says nothing
			}
			for _, a := range agents {
				if a == token {
					specific = append(specific, ru)
					break
				}
			}
			for _, a := range agents {
				if a == "*" {
					star = append(star, ru)
					break
				}
			}
		}
	}
	if specificSeen {
		return &Rules{rules: specific}
	}
	return &Rules{rules: star}
}

// allowed reports whether the path (with its query) may be fetched. The longest matching pattern decides, and Allow
// wins a tie (RFC 9309 2.2.2); no matching rule means allowed.
func (r *Rules) allowed(path string) bool {
	if r.denyAll {
		return false
	}
	path = normalizePath(path)
	best, allow := -1, true
	for _, ru := range r.rules {
		if len(ru.pattern) < best || !matches(ru.pattern, path) {
			continue
		}
		if len(ru.pattern) > best || ru.allow {
			best, allow = len(ru.pattern), ru.allow
		}
	}
	return allow
}

// matches reports whether path starts with pattern, where * matches any run of characters and a final $ anchors the
// pattern at the end of the path.
func matches(pattern, path string) bool {
	anchored := strings.HasSuffix(pattern, "$")
	pattern = strings.TrimSuffix(pattern, "$")
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(path, parts[0]) {
		return false
	}
	if len(parts) == 1 { // no wildcard
		return !anchored || path == pattern
	}
	pos := len(parts[0])
	for _, part := range parts[1 : len(parts)-1] {
		j := strings.Index(path[pos:], part) // the first occurrence leaves the most path for the pieces that follow
		if j < 0 {
			return false
		}
		pos += j + len(part)
	}
	last := parts[len(parts)-1]
	if anchored {
		return len(path)-pos >= len(last) && strings.HasSuffix(path, last)
	}
	return strings.Contains(path[pos:], last)
}

// normalizePath puts a path or a pattern into the one form both are compared in (RFC 9309 2.2.2): bytes outside ASCII
// are percent-encoded, escapes of unreserved characters are decoded and the hex digits of the others are upper case.
func normalizePath(s string) string {
	var b strings.Builder
	const hexd = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			v := unhex(s[i+1])<<4 | unhex(s[i+2])
			if isUnreserved(v) {
				b.WriteByte(v)
			} else {
				b.WriteByte('%')
				b.WriteByte(hexd[v>>4])
				b.WriteByte(hexd[v&15])
			}
			i += 2
		case c >= 0x80 || c <= 0x20 || c == 0x7f:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}
	return c - '0'
}

func isUnreserved(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~'
}
