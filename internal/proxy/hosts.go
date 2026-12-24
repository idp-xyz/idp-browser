package proxy

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"idp-browser/internal/addr"
)

// MaxDenyHosts is the most patterns one list may have.
const MaxDenyHosts = 500

// HostList is a list of hosts: exact names, canonical IP literals, and "*.example.com", which is every name under
// example.com at any depth and not example.com itself (as in idp-sandbox's egress policy). It is compared with the host as
// addr.TargetWith gives it (hostKey: lower case, punycode, no trailing dot), so a spelling does not get around it. It is about
// what is asked for: a name that is not on it is not refused because it resolves to an address that is. A nil list is empty.
type HostList struct{ exact, under map[string]bool }

// ParseHosts reads the patterns by the same parser as the hosts they are compared with, and refuses anything that is not a
// host: a pattern that silently matches nothing would be a hole that looks like a rule.
func ParseHosts(patterns []string) (*HostList, error) {
	if len(patterns) > MaxDenyHosts {
		return nil, fmt.Errorf("%d host patterns, and at most %d may be given", len(patterns), MaxDenyHosts)
	}
	l := &HostList{exact: map[string]bool{}, under: map[string]bool{}}
	for _, p := range patterns {
		name, suffix := strings.CutPrefix(p, "*.")
		bad := fmt.Errorf("%q is not a host name or *.suffix", p)
		// what a URL parser would take for something other than the host, and drop
		if name == "" || strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r == 0x7f || strings.ContainsRune(`/\?#@%[]*`, r) }) {
			return nil, bad
		}
		a, err := addr.Target("http://" + net.JoinHostPort(name, "80") + "/")
		if errors.Is(err, addr.ErrNotPublic) { // an address no session reaches anyway: a harmless entry
			a.IP, err = netip.ParseAddr(strings.TrimSuffix(name, "."))
		}
		if err != nil || suffix && a.IP.IsValid() {
			return nil, bad
		}
		if suffix {
			l.under[hostKey(a)] = true
		} else {
			l.exact[hostKey(a)] = true
		}
	}
	return l, nil
}

// hostKey is the host as lists have it. An IPv4 address has one key: "::ffff:1.2.3.4" is dialed as 1.2.3.4 (dialrace.go).
func hostKey(a addr.Address) string {
	if a.IP.IsValid() {
		return a.IP.Unmap().String()
	}
	return a.Host
}

// Match reports whether host (a hostKey) is on the list.
func (l *HostList) Match(host string) bool {
	if l == nil {
		return false
	}
	if l.exact[host] {
		return true
	}
	for {
		i := strings.IndexByte(host, '.')
		if i < 0 {
			return false
		}
		if host = host[i+1:]; l.under[host] {
			return true
		}
	}
}
