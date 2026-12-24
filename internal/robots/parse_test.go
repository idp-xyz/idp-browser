package robots

import "testing"

// The table of idp-web internal/fetch/robots_test.go, with the parser it tests.
func TestRobotsRulesFollowRFC9309(t *testing.T) {
	type q struct {
		path string
		want bool
	}
	for _, c := range []struct {
		name, file string
		asks       []q
	}{
		{"no file content allows everything", ``, []q{{"/", true}, {"/a", true}}},
		{"disallow a prefix", "User-agent: *\nDisallow: /private", []q{{"/private", false}, {"/private/x", false}, {"/privateer", false}, {"/public", true}, {"/", true}}},
		{"an empty disallow allows everything", "User-agent: *\nDisallow:", []q{{"/", true}, {"/a", true}}},
		{"disallow everything", "User-agent: *\nDisallow: /", []q{{"/", false}, {"/a/b?c=d", false}}},
		{"the longest match wins: allow inside a disallowed directory", "User-agent: *\nDisallow: /a/\nAllow: /a/b/", []q{{"/a/x", false}, {"/a/b/x", true}, {"/a/b", false}}},
		{"the longest match wins: disallow inside an allowed directory", "User-agent: *\nAllow: /a/\nDisallow: /a/b/", []q{{"/a/x", true}, {"/a/b/x", false}}},
		{"allow wins a tie", "User-agent: *\nDisallow: /page\nAllow: /page", []q{{"/page", true}}},
		{"allow wins a tie whichever line comes first", "User-agent: *\nAllow: /page\nDisallow: /page", []q{{"/page", true}}},
		{"the rule does not depend on the order of the lines", "User-agent: *\nAllow: /a/b/\nDisallow: /a/", []q{{"/a/b/x", true}, {"/a/x", false}}},
		{"a wildcard matches any run of characters", "User-agent: *\nDisallow: /*/secret", []q{{"/x/secret", false}, {"/x/y/secret/z", false}, {"/secret", true}, {"/x/public", true}}},
		{"a wildcard at the end changes nothing", "User-agent: *\nDisallow: /tmp*", []q{{"/tmp", false}, {"/tmpfile", false}, {"/t", true}}},
		{"a dollar anchors the end", "User-agent: *\nDisallow: /*.pdf$", []q{{"/a.pdf", false}, {"/a/b.pdf", false}, {"/a.pdf?x=1", true}, {"/a.pdfx", true}, {"/a.html", true}}},
		{"a dollar without a wildcard", "User-agent: *\nDisallow: /exact$", []q{{"/exact", false}, {"/exact/", true}, {"/exactly", true}}},
		{"a wildcard and a dollar together", "User-agent: *\nDisallow: /a*b*c$", []q{{"/abc", false}, {"/aXbYc", false}, {"/aXbYcZ", true}, {"/ab", true}}},
		{"a more specific allow with a dollar", "User-agent: *\nDisallow: /dir/\nAllow: /dir/$", []q{{"/dir/", true}, {"/dir/x", false}}},
		{"the query is part of the path", "User-agent: *\nDisallow: /search?", []q{{"/search?q=1", false}, {"/search", true}}},
		{"case matters in paths", "User-agent: *\nDisallow: /Private", []q{{"/Private", false}, {"/private", true}}},
		{"keys and the user agent are case-insensitive", "USER-AGENT: *\nDISALLOW: /x", []q{{"/x", false}}},
		{"comments and blank lines are ignored", "# a comment\n\nUser-agent: *  # all\nDisallow: /x # no\n", []q{{"/x", false}, {"/y", true}}},
		{"CRLF line ends", "User-agent: *\r\nDisallow: /x\r\n", []q{{"/x", false}}},
		{"a byte order mark", "\xef\xbb\xbfUser-agent: *\nDisallow: /x", []q{{"/x", false}}},
		{"our group wins over the star group", "User-agent: *\nDisallow: /\n\nUser-agent: idp-web\nDisallow: /secret", []q{{"/", true}, {"/secret", false}}},
		{"our group wins whichever comes first", "User-agent: idp-web\nDisallow: /secret\n\nUser-agent: *\nDisallow: /", []q{{"/", true}, {"/secret", false}}},
		{"the token is matched without regard to case", "User-agent: IDP-Web\nDisallow: /secret\nUser-agent: *\nDisallow: /", []q{{"/", true}, {"/secret", false}}},
		{"an empty group of ours frees us of the star group", "User-agent: idp-web\nDisallow:\n\nUser-agent: *\nDisallow: /", []q{{"/", true}, {"/x", true}}},
		{"several user agents share one group", "User-agent: googlebot\nUser-agent: idp-web\nDisallow: /g\n\nUser-agent: *\nDisallow: /", []q{{"/g", false}, {"/x", true}}},
		{"two groups of ours are merged", "User-agent: idp-web\nDisallow: /a\n\nUser-agent: other\nDisallow: /\n\nUser-agent: idp-web\nDisallow: /b", []q{{"/a", false}, {"/b", false}, {"/c", true}}},
		{"another agent's group does not apply to us", "User-agent: googlebot\nDisallow: /", []q{{"/", true}}},
		{"a longer name is not our token", "User-agent: idp-web-extra\nDisallow: /", []q{{"/", true}}},
		{"unknown lines do not end a group", "User-agent: *\nCrawl-delay: 10\nSitemap: https://x/s.xml\nDisallow: /x", []q{{"/x", false}}},
		{"a rule before any user agent belongs to no group", "Disallow: /x\nUser-agent: *\nDisallow: /y", []q{{"/x", true}, {"/y", false}}},
		{"a user agent line after rules starts a new group", "User-agent: a\nDisallow: /a\nUser-agent: *\nDisallow: /star", []q{{"/a", true}, {"/star", false}}},
		{"percent-encoding is compared in its normal form", "User-agent: *\nDisallow: /a%2fb\nDisallow: /%7euser\nDisallow: /café", []q{{"/a%2Fb", false}, {"/a%2fb", false}, {"/~user", false}, {"/%7Euser", false}, {"/caf%C3%A9", false}, {"/a/b", true}}},
		{"a line without a colon is ignored", "User-agent: *\nthis is nothing\nDisallow: /x", []q{{"/x", false}}},
	} {
		r := parse([]byte(c.file), ProductToken)
		for _, a := range c.asks {
			if got := r.allowed(a.path); got != a.want {
				t.Errorf("%s: %s allowed=%v, want %v", c.name, a.path, got, a.want)
			}
		}
	}
}
