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

// A browser works off the segments "." and ".." before it asks, percent-encoded ones too: who confirms /a/../b opens /b. Such a
// path is refused, with the path that will be opened as the form to ask for.
func TestAPathWithDotSegmentsIsAskedForAsItWillBeOpened(t *testing.T) {
	const at = "https://example.com"
	for in, form := range map[string]string{
		"/a/../b":                "/b",
		"/c/%2e%2e/d":            "/d",
		"/c/%2E./d":              "/d",
		"/c/.%2e/d":              "/d",
		"/a/./b":                 "/a/b",
		"/a/%2e/b":               "/a/b",
		"/a/..":                  "/",
		"/a/b/..":                "/a/",
		"/a/.":                   "/a/",
		"/.":                     "/",
		"/../../x":               "/x",
		"/a//../b":               "/a/b",
		"/a/../../b/./c/":        "/b/c/",
		"/docs/../admin?x=/../y": "/admin?x=/../y",
		"/docs/../admin#/../y":   "/admin#/../y",
		"/a%2Fb/../c|d":          "/c%7Cd",
		"/中/../b":                "/b",
		"/a/..\\b":               "/b",
	} {
		got, no := Typed(at+in, addr.Options{})
		if no == nil || no.Place || no.Form != at+form {
			t.Errorf("%s: taken as %q, or refused with %+v, want the form %q", in, got.URL(), no, at+form)
			continue
		}
		if again, no := Typed(no.Form, addr.Options{}); no != nil || again.URL() != at+form {
			t.Errorf("%s: its form is not taken: %+v", in, no)
		}
	}
	// not segments of dots alone, or not in the path
	for _, tail := range []string{"/a/...", "/a/..b/", "/.well-known/x", "/a.", "/x%2F..%2Fadmin", "/%252e%252e/a", "/?p=/../a", "/#/../a", "/a/%2e%2e%2e"} {
		if got, no := Typed(at+tail, addr.Options{}); no != nil || got.URL() != at+tail {
			t.Errorf("%s: %q %+v", tail, got.URL(), no)
		}
	}
	// where it leads is judged first: no form is offered for what may not be opened
	if _, no := Typed("http://10.0.0.1/a/../b", addr.Options{}); no == nil || no.Form != "" {
		t.Errorf("%+v", no)
	}
}

// The host that is written is the one that is opened. A browser undoes the percent-encoding of a host before it looks at it, so a name could
// be written in which nobody sees that it is another one.
func TestAHostIsWrittenAsItWillBeOpened(t *testing.T) {
	for in, form := range map[string]string{
		"https://%D0%B0pple.com/":              "https://xn--pple-43d.com/", // the first letter is Cyrillic
		"https://%EF%BC%A1pple.com/":           "https://apple.com/",        // and full-width
		"https://ex%C2%ADample.com/":           "https://example.com/",      // a soft hyphen
		"https://%61pple.com/a%2Fb":            "https://apple.com/a%2Fb",
		"https://%d0%b0pple.com:443/a?q=%41":   "https://xn--pple-43d.com/a?q=%41",
		"http://%61pple.com:443/":              "http://apple.com:443/",
		"https://example%2Ecom":                "https://example.com/",
		"https://example.com./":                "https://example.com/",
		"https://example.com.:443/a":           "https://example.com/a",
		"https://xn--bcher-kva.example./":      "https://xn--bcher-kva.example/",
		"http://93.184.216.34./":               "http://93.184.216.34/",
		"https://a%40b@example.com/":           "https://example.com/",
		"https://example.com%2F.evil.test/":    "", // no browser opens these
		"https://example.com%40evil.test/":     "",
		"https://example.com%3A443/":           "",
		"https://example.com%23.evil.test/":    "",
		"https://example.com%5C.evil.test/":    "",
		"https://exa%mple.com/":                "",
		"https://example.com%25.evil.test/":    "",
		"https://a%3Cb.com/":                   "",
		"https://a%7Cb.com/":                   "",
		"https://a%20b.com/":                   "",
		"https://a%0Ab.com/":                   "",
		"https://a%00b.com/":                   "",
		"https://a%FFb.com/":                   "",
		"https://%5B2606:4700::1111%5D/":       "",
		"https://%31%30.0.0.1/":                "", // nor may this one be
		"https://%31%32%37.0.0.1/a?b=%2F#%2F/": "",
	} {
		got, no := Typed(in, addr.Options{})
		if no == nil || no.Place || no.Form != form {
			t.Errorf("%s: taken as %q, or refused with %+v, want the form %q", in, got.URL(), no, form)
			continue
		}
		if again, no := Typed(form, addr.Options{}); form != "" && (no != nil || again.URL() != form) {
			t.Errorf("%s: its form %s is not taken: %+v", in, form, no)
		}
	}
	// what nobody would see, or care about
	for in, want := range map[string]string{
		"HTTPS://Example.COM:443": "https://example.com/", "http://EXAMPLE.com:80/a": "http://example.com/a", "https://XN--bcher-kva.example/": "https://xn--bcher-kva.example/",
		"http://93.184.216.34": "http://93.184.216.34/", "https://[2606:4700::1111]:443/": "https://[2606:4700::1111]/", "http://example.com:443/": "http://example.com:443/",
	} {
		if got, no := Typed(in, addr.Options{}); no != nil || got.URL() != want {
			t.Errorf("%s: %q %+v", in, got.URL(), no)
		}
	}
	if got, no := Typed("https://Alpha.test:8443/", addr.Options{TestOrigins: map[string]bool{"alpha.test:8443": true}}); no != nil || got.URL() != "https://alpha.test:8443/" {
		t.Errorf("another port: %q %+v", got.URL(), no)
	}
}

// A browser encodes these behind the path too (WHATWG URL, the query and the fragment percent-encode sets).
func TestAQueryAndAFragmentAreWrittenAsTheyWillBeOpened(t *testing.T) {
	const at = "https://example.com/a"
	for in, form := range map[string]string{
		`?q="x"`:          "?q=%22x%22",
		"?q='x'":          "?q=%27x%27",
		"?a<b>c":          "?a%3Cb%3Ec",
		"?q=%22'%2F":      "?q=%22%27%2F",
		`#"x"`:            "#%22x%22",
		"#a<b>`":          "#a%3Cb%3E%60",
		"?a='b'#'c'":      "?a=%27b%27#'c'",
		"?`#`":            "?`#%60",
		"|?q='|'#`|`":     "%7C?q=%27|%27#%60|%60",
		"?a?'b'#c#?\"d\"": "?a?%27b%27#c#?%22d%22",
	} {
		got, no := Typed(at+in, addr.Options{})
		if no == nil || no.Place || no.Form != at+form {
			t.Errorf("%s: taken as %q, or refused with %+v, want the form %q", in, got.URL(), no, at+form)
			continue
		}
		if again, no := Typed(no.Form, addr.Options{}); no != nil || again.URL() != at+form {
			t.Errorf("%s: its form is not taken: %+v", in, no)
		}
	}
	for _, tail := range []string{"?a=b&c=!$()*+,-./:;=?@[]^_`{|}~", "#!$%&'()*+,-./:;=?@[]^_{|}~#", "?%22%27%3C%3E#%22%3C%3E%60", "/it's"} {
		if got, no := Typed(at+tail, addr.Options{}); no != nil || got.URL() != at+tail {
			t.Errorf("%s: %q %+v", tail, got.URL(), no)
		}
	}
}
