package session

import (
	"strings"
	"testing"

	wire "idp-browser/internal/sessionwire"
)

func mustParse(t *testing.T, raw string) target {
	t.Helper()
	a, err := (&rules{}).parse(raw)
	if err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return a
}

func TestASiteIsARegistrableDomainOrExactlyOneHost(t *testing.T) {
	for _, c := range []struct {
		confirmed, other string
		same             bool
	}{
		{"https://example.com/", "https://example.com/a", true},
		{"https://example.com/", "https://www.example.com/", true},
		{"https://www.example.com/", "https://example.com/", true},
		{"https://a.example.com/", "https://b.example.com/", true},
		{"https://example.com/", "https://example.org/", false},
		{"https://example.com/", "https://notexample.com/", false},
		{"https://example.com/", "https://example.com.evil.net/", false},
		{"https://shop.example.co.uk/", "https://www.example.co.uk/", true},
		{"https://example.co.uk/", "https://other.co.uk/", false},
		// private suffixes: every user is a site
		{"https://alice.github.io/", "https://alice.github.io/x", true},
		{"https://alice.github.io/", "https://bob.github.io/", false},
		{"https://alice.github.io/", "https://github.io/", false},
		{"https://github.io/", "https://alice.github.io/", false},
		// the end of the name is not the site: s3.amazonaws.com is a suffix of its own
		{"https://console.amazonaws.com/", "https://bucket.s3.amazonaws.com/", false},
		// an IP and a name without a registrable domain are exactly themselves
		{"http://93.184.216.34/", "http://93.184.216.34/x", true},
		{"http://93.184.216.34/", "http://93.184.216.35/", false},
		{"http://93.184.216.34/", "http://1.93.184.216.34.example.com/", false},
		{"https://com/", "https://example.com/", false},
	} {
		if got := siteOf(mustParse(t, c.confirmed).Address).has(mustParse(t, c.other).Address); got != c.same {
			t.Errorf("%s then %s: same site %v, want %v", c.confirmed, c.other, got, c.same)
		}
	}
	if site("").has(mustParse(t, "https://example.com/").Address) {
		t.Error("no confirmed site has an address")
	}
}

func TestTheRuleIsTheSiteAndNeverFromHTTPSToHTTP(t *testing.T) {
	r := &rules{}
	s := siteOf(mustParse(t, "https://example.com/").Address)
	for _, c := range []struct {
		from, to string
		want     wire.Code
		host     string
	}{
		{"", "http://example.com/", "", ""},
		{"", "https://www.example.com/a?b#c", "", ""},
		{"http", "https://example.com/", "", ""},
		{"https", "https://example.com/", "", ""},
		{"https", "http://example.com/", wire.Downgrade, "example.com"},
		{"https", "https://evil.net/path?secret=1", wire.OffSite, "evil.net"},
		{"https", "http://evil.net/", wire.OffSite, "evil.net"},
		{"https", "https://example.com:8443/", wire.NotAllowed, "example.com"},
		{"https", "https://u:p@example.com/", wire.NotAllowed, "example.com"},
		{"https", "https://10.0.0.1/x", wire.NotAllowed, "10.0.0.1"},
		{"https", "about:blank", wire.NotAllowed, ""},
		{"https", "blob:https://example.com/0-0", wire.NotAllowed, ""},
		{"https", "data:text/html,x", wire.NotAllowed, ""},
		{"https", "file:///etc/passwd", wire.NotAllowed, ""},
		{"https", "", wire.NotAllowed, ""},
	} {
		_, no := r.judge(s, c.from, c.to)
		var got wire.Problem
		if no != nil {
			got = no.Problem
		}
		if got.Code != c.want || got.Host != c.host {
			t.Errorf("from %q to %q: %+v, want %q %q", c.from, c.to, got, c.want, c.host)
		}
	}
}

func TestTypedAddressesAreNormalisedOrRefusedWithTheFormToAskFor(t *testing.T) {
	r := &rules{}
	for in, want := range map[string]string{
		"https://example.com":              "https://example.com/",
		"HTTPS://Example.COM/Path":         "https://example.com/Path",
		"https://example.com:443/a":        "https://example.com/a",
		"http://example.com:80":            "http://example.com/",
		"https://example.com?q=1":          "https://example.com/?q=1",
		"https://example.com/a?b=c&d#frag": "https://example.com/a?b=c&d#frag",
		"https://xn--bcher-kva.example/":   "https://xn--bcher-kva.example/",
		"https://example.com/%E2%80%8B":    "https://example.com/%E2%80%8B", // the member sees it
	} {
		got, no := r.typed(in)
		if no != nil || got.URL() != want {
			t.Errorf("%q: %q %v, want %q", in, got.URL(), no, want)
		}
	}
	for _, c := range []struct {
		in   string
		code wire.Code
		form string
	}{
		{"https://bücher.example/", wire.BadAddress, "https://xn--bcher-kva.example/"},
		{"https://аpple.com/", wire.BadAddress, "https://xn--pple-43d.com/"}, // the first letter is Cyrillic
		{"https://例子.测试/路径?查=询", wire.BadAddress, "https://xn--fsqu00a.xn--0zwm56d/%E8%B7%AF%E5%BE%84?%E6%9F%A5=%E8%AF%A2"},
		{"https://exam\u200bple.com/", wire.BadAddress, "https://example.com/"},
		{"https://example.com/a\u202egnp.exe", wire.BadAddress, "https://example.com/a%E2%80%AEgnp.exe"},
		{"https://example.com/a b", wire.BadAddress, "https://example.com/a%20b"},
		{" https://example.com/", wire.BadAddress, "https://example.com/"},
		{"https://example.com/\n", wire.BadAddress, "https://example.com/"},
		{"https://exa\nmple.com/", wire.BadAddress, "https://example.com/"},
		{"https://example.com\\@evil.net/", wire.BadAddress, "https://example.com/@evil.net/"},
		{"https:\\\\example.com\\a", wire.BadAddress, "https://example.com/a"},
		{"https://example.com./", wire.BadAddress, "https://example.com/"},
		{"https://%D0%B0pple.com/", wire.BadAddress, "https://xn--pple-43d.com/"},
		{"https://user@example.com/", wire.BadAddress, "https://example.com/"},
		{"https://example.com@evil.net/", wire.BadAddress, "https://evil.net/"},
		{"https://example.com%2F@evil.net/x", wire.BadAddress, "https://evil.net/x"},
		{"https://@evil.net/", wire.BadAddress, "https://evil.net/"},
		{"https://example.com/\x00", wire.BadAddress, "https://example.com/"},
		{"https://example.com/\x7f", wire.BadAddress, "https://example.com/%7F"},
		{"\xff", wire.BadAddress, ""},
		{"", wire.BadAddress, ""},
		{"example.com", wire.BadAddress, ""},
		{"ftp://example.com/", wire.BadAddress, ""},
		{"javascript:alert(1)", wire.BadAddress, ""},
		{"https://" + strings.Repeat("a", 3000), wire.NotAllowed, ""},
		{"https://example.com:8080/", wire.NotAllowed, ""},
		{"http://127.0.0.1/", wire.NotAllowed, ""},
		{"http://2130706433/", wire.NotAllowed, ""},
		{"http://169.254.169.254/latest/", wire.NotAllowed, ""},
		{"https://user@10.0.0.1/", wire.BadAddress, ""}, // no form is offered that would be refused
	} {
		got, no := r.typed(c.in)
		if no == nil || no.Code != c.code || no.Address != c.form {
			t.Errorf("%q: %q %+v, want %s %q", c.in, got.URL(), no, c.code, c.form)
			continue
		}
		if c.form != "" { // the form is one that is accepted, and stays as it is
			if again, no := r.typed(c.form); no != nil || again.URL() != c.form {
				t.Errorf("%q offers %q, which is not taken: %q %v", c.in, c.form, again.URL(), no)
			}
		}
	}
}
