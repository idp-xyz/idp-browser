package confirm

import (
	"strings"
	"testing"

	"idp-browser/internal/addr"
)

// The table of what is taken and what is refused is the pod's (internal/session/rule_test.go). Here is what the two promise besides:
// what is opened is what was read, to the byte.
func TestWhatIsOpenedIsWhatTheMemberRead(t *testing.T) {
	// taken: path, query and fragment stay as they are written
	for _, tail := range []string{"/a%2Fb%7Cc", "/a%2fb;c,d", "/x%2F..%2Fadmin", "/%41%2C%3B", "/a?b=|{}^`&c=%2F", "/a#b|c", "/a//b/?", "/!$&'()*+,;=:@[]~", "/%E2%80%8B"} {
		got, no := Typed("https://example.com"+tail, addr.Options{})
		if no != nil || got.URL() != "https://example.com"+tail {
			t.Errorf("%s: %q %+v", tail, got.URL(), no)
		}
	}
	// a character that has to be encoded in a path: refused, with that one encoded and nothing else touched
	for in, form := range map[string]string{
		"/a%2Fb|c":            "/a%2Fb%7Cc",
		"/x%2F..%2Fadmin|":    "/x%2F..%2Fadmin%7C",
		"/%3B%2C{id}":         "/%3B%2C%7Bid%7D",
		"/a%2Fb^`\"<>":        "/a%2Fb%5E%60%22%3C%3E",
		"/a%2Fb c":            "/a%2Fb%20c",
		"/a%2Fb/中?q=|%2F#%2F": "/a%2Fb/%E4%B8%AD?q=|%2F#%2F",
		"|?q":                 "", // there is no path in it: the host is wrong
	} {
		got, no := Typed("https://example.com"+in, addr.Options{})
		if form != "" {
			form = "https://example.com" + form
		}
		if no == nil || no.Place || no.Form != form {
			t.Errorf("%s: taken as %q, or refused with %+v, want the form %q", in, got.URL(), no, form)
			continue
		}
		if again, no := Typed(form, addr.Options{}); form != "" && (no != nil || again.URL() != form) {
			t.Errorf("%s: its form %s is not taken: %+v", in, form, no)
		}
	}
	// the same of an address that a browser gives: a link, a page
	if got, err := Parse("https://example.com/a%2Fb|c?d|e#f|g", addr.Options{}); err != nil || got.URL() != "https://example.com/a%2Fb%7Cc?d|e#f|g" {
		t.Errorf("%q %v", got.URL(), err)
	}
}

// Who writes an address and who reads it have to agree about how long it may be.
func TestAnAddressIsAsLongAsItWillBeWritten(t *testing.T) {
	const at = "https://example.com/"
	for name, c := range map[string]struct {
		raw  string
		good bool
	}{
		"short enough":                  {at + strings.Repeat("a", addr.MaxURL-len(at)), true},
		"one too long":                  {at + strings.Repeat("a", addr.MaxURL-len(at)+1), false},
		"short, and long when encoded":  {at + strings.Repeat("|", 1000), false},
		"encoded, and still short":      {at + strings.Repeat("|", 600), true},
		"with its fragment too long":    {at + strings.Repeat("a", 1500) + "#" + strings.Repeat("b", 600), false},
		"encoded, with a fragment":      {at + strings.Repeat("|", 500) + "#" + strings.Repeat("b", 600), false},
		"a fragment, and still short":   {at + strings.Repeat("|", 400) + "#" + strings.Repeat("b", 600), true},
		"a query is written as it came": {at + "?" + strings.Repeat("|", 1000), true},
	} {
		got, err := Parse(c.raw, addr.Options{})
		if (err == nil) != c.good {
			t.Errorf("%s: %d characters, written as %d: %v", name, len(c.raw), len(got.URL()), err)
		}
		if err != nil {
			continue
		}
		if again, err := Parse(got.URL(), addr.Options{}); err != nil || again.URL() != got.URL() || len(got.URL()) > addr.MaxURL {
			t.Errorf("%s: what was written is not read again: %v", name, err)
		}
	}
}
