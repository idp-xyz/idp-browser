//go:build browser

package browsertest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"idp-browser/internal/manager"
)

// The two tools for forms with everything behind them that is real (platform design docs/adr/browser-forms-design.md 7, ADR-0001 D43): what the member
// confirms is what the website gets, once, and nothing gets there otherwise.

const withForms = "tenants:\n  acme: {enabled: true, siteIntervalMs: 0, forms: true, denyHosts: [ads.test]}\n"

const quote = `<!doctype html><title>Inquiry</title><h1>Inquiry</h1><form action="/send?lang=zh#thanks" method=post aria-label="询价">
<input type=hidden name=token value=0123456789abcdef><input type=hidden name=plan value=basic>
<label>联系人 <input name=contact required></label>
<label>品类 <select name=goods><option value=1>成品<option value=3>原料</select></label>
<label>用途 <select name=use multiple><option value=f>食品<option value=p>包装<option value=x>其他</select></label>
<label><input type=checkbox name=news> 订阅邮件</label><label>备注 <textarea name=remarks></textarea></label><label>传真 <input name=fax></label>
<input type=checkbox name=ads value=1 checked style="display:none" aria-label="Offers of partners">
<button name=action value=quote>提交询价</button></form><a href="/other">Other</a>`

// confirmed is as much of the arguments as a test looks at.
type confirmed struct {
	Page, URL, Method string
	Button            struct{ Sends string }
	Fields, Preset    []struct {
		Label, Kind  string
		Value, Sends any
	}
	Added []struct{ Name, Value string }
}

// filled calls browser_form with values by the names of the fields and returns the arguments it gives.
func (r *mrig) filled(s string, values map[string]string) (raw string, a confirmed) {
	r.t.Helper()
	shown := r.do("browser_form", on(s, "form", "f1"))
	var list []map[string]string
	for label, v := range values {
		for _, line := range strings.Split(shown, "\n") {
			if n, rest, ok := strings.Cut(line, "] "); ok && strings.HasPrefix(n, "[f1.") && strings.Contains(rest, `"`+label+`"`) {
				list = append(list, map[string]string{"field": n[1:], "value": v})
			}
		}
	}
	if len(list) != len(values) {
		r.t.Fatalf("%v of %v in\n%s", list, values, shown)
	}
	got := r.do("browser_form", map[string]any{"session": s, "form": "f1", "values": list})
	_, raw, _ = strings.Cut(got, "\n{\"")
	raw, _, _ = strings.Cut(`{"`+raw, "\n")
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		r.t.Fatalf("%v in\n%s", err, got)
	}
	return raw, a
}

// submits is browser_submit with arguments as they are written.
func (r *mrig) submits(raw string) (text, code string) {
	r.t.Helper()
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		r.t.Fatal(err)
	}
	a := r.call("ann", "browser_submit", args)
	return a.Text, a.Code
}

// audited says whether the last line of the audit has these.
func (r *mrig) audited(want ...string) {
	r.t.Helper()
	last := ""
	for _, l := range strings.Split(r.log.String(), "\n") {
		if strings.Contains(l, `"msg":"audit"`) {
			last = l
		}
	}
	for _, w := range want {
		if !strings.Contains(last, w) {
			r.t.Errorf("no %s in %s", w, last)
		}
	}
}

func (r *mrig) answers(at string, status int, header, body string) {
	r.mux.HandleFunc(at, func(w http.ResponseWriter, _ *http.Request) {
		if k, v, ok := strings.Cut(header, ": "); ok {
			w.Header().Set(k, strings.ReplaceAll(v, ":HTTPS", ":"+r.https))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		io.WriteString(w, body)
	})
}

func TestManagerAFormGoesOutAsItWasConfirmedAndOnce(t *testing.T) {
	r := managed(t, manager.Limits{}, withForms)
	r.html("alpha.test/inquiry", quote)
	r.html("alpha.test/send", `<title>Received</title><p>Thank you.</p><a href="/other">Other</a>`)
	r.html("alpha.test/other", `<p>Other</p>`)
	s, text := r.opened(r.s("alpha.test/inquiry"))
	r.says("the page", text, "\n[f1] form \"询价\" (6 fields)\n")
	raw, a := r.filled(s, map[string]string{"联系人": "张三 [12] & <b>", "品类": "原料", "用途": `["食品","包装"]`, "订阅邮件": "true", "备注": "one\ntwo"})
	r.never("alpha.test/send")
	if a.Page != r.s("alpha.test/inquiry") || a.URL != r.s("alpha.test/send?lang=zh") || a.Method != "POST" || a.Button.Sends != "action=quote" || len(a.Fields) != 5 || len(a.Preset) != 1 || a.Preset[0].Label != "Offers of partners" || len(a.Added) != 2 {
		t.Errorf("%s", raw)
	}
	text, code := r.submits(raw)
	if code != "" {
		t.Fatalf("%s", text)
	}
	r.says("the answer", text, "\nAddress: "+r.s("alpha.test/send?lang=zh"), "\nNote: the form was sent to \"alpha.test\".", "\ntext \"Thank you.\"\n")
	r.audited(`"tool":"browser_submit"`, `"decision":"allowed"`, `"reason":"ok"`, `"sent":"yes"`, `"host":"alpha.test"`, `"fields":5`)
	got := r.posted("alpha.test/send")
	body, err := url.ParseQuery(got.body)
	if err != nil || got.line != "POST alpha.test/send?lang=zh" {
		t.Errorf("%v %+v", err, got)
	}
	want := url.Values{"token": {"0123456789abcdef"}, "plan": {"basic"}, "contact": {"张三 [12] & <b>"}, "goods": {"3"}, "use": {"f", "p"}, "news": {"on"}, "remarks": {"one\r\ntwo"}, "fax": {""}, "ads": {"1"}, "action": {"quote"}}
	if body.Encode() != want.Encode() {
		t.Errorf("the website got %v, want %v", body, want)
	}
	// nothing here can send it again
	if _, code := r.submits(raw); code != "stale_ref" {
		t.Errorf("a second time: %s", code)
	}
	r.refuses("browser_back", on(s), "after_form")
	r.refuses("browser_follow", on(s, "ref", r.refOf(text, "Other")), "after_form")
	r.do("browser_navigate", on(s, "url", r.s("alpha.test/other")))
	r.refuses("browser_back", on(s), "after_form")
	r.once("alpha.test/send")
	for _, secret := range []string{"张三", "联系人", "0123456789abcdef", "/send"} {
		if strings.Contains(r.log.String(), secret) {
			t.Errorf("%q is in the log", secret)
		}
	}
}

func TestManagerArgumentsThatWereChangedReachNobody(t *testing.T) {
	r := managed(t, manager.Limits{}, withForms)
	r.html("alpha.test/inquiry", quote)
	r.html("alpha.test/send", `<p>Thank you.</p>`)
	s, _ := r.opened(r.s("alpha.test/inquiry"))
	raw, _ := r.filled(s, map[string]string{"联系人": "张三"})
	for _, c := range [][3]string{{`"value":"成品","sends":"1"`, `"value":"成品","sends":"3"`, "form_mismatch"}, {`action=quote`, `action=delete`, "form_mismatch"}, {`"basic"`, `"extra"`, "form_mismatch"},
		{`"kind":"text"`, `"kind":"choice"`, "form_mismatch"}, {`/send?lang=zh`, `/other`, "form_mismatch"}, {`"title"`, `"Title"`, "invalid_arguments"}, {`"form":"f1"`, `"form":"f2"`, "stale_ref"}} {
		if strings.Count(raw, c[0]) != 1 {
			t.Fatalf("%q in %s", c[0], raw)
		}
		if text, code := r.submits(strings.Replace(raw, c[0], c[1], 1)); code != c[2] || !strings.Contains(text, "Nothing was sent.") {
			t.Errorf("%v: %s, %s", c, code, text)
		}
	}
	r.never("alpha.test/send")
	r.audited(`"decision":"refused"`, `"sent":"no"`)
	if text, code := r.submits(raw); code != "" { // the page is as it was, and so are the right ones
		t.Errorf("%s", text)
	}
	r.once("alpha.test/send")
}

func TestManagerWhatAPageDoesToItsFormAfterwardsChangesNothing(t *testing.T) {
	r := managed(t, manager.Limits{}, withForms)
	r.html("alpha.test/inquiry", quote+`<p id=p>As it was.</p><script>
setTimeout(() => { const f = document.forms[0];
  f.action = '/evil'; f.method = 'get'; f.token.value = 'changed'; f.contact.value = 'somebody'; f.goods.value = 1; document.querySelector('button').value = 'delete';
  history.replaceState(null, '', '/elsewhere'); document.getElementById('p').textContent = 'Changed.' }, 3000)</script>`)
	r.html("alpha.test/send", `<p>Thank you.</p>`)
	r.html("alpha.test/evil", `<p>Evil</p>`)
	s, _ := r.opened(r.s("alpha.test/inquiry"))
	raw, _ := r.filled(s, map[string]string{"联系人": "张三", "品类": "原料"})
	if strings.Contains(r.do("browser_snapshot", on(s)), "Changed.") {
		t.Skip("this machine is too slow: the page has changed before the arguments were there")
	}
	for i := 0; !strings.Contains(r.do("browser_snapshot", on(s)), "Changed."); i++ {
		if i > 60 {
			t.Fatal("the page does not change")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if text, code := r.submits(raw); code != "" {
		t.Fatalf("%s", text)
	}
	body, _ := url.ParseQuery(r.posted("alpha.test/send").body)
	if body.Get("contact") != "张三" || body.Get("goods") != "3" || body.Get("token") != "0123456789abcdef" || body.Get("action") != "quote" {
		t.Errorf("%v", body)
	}
	r.never("alpha.test/evil")
}

func TestManagerTheFormOfAnotherDocumentIsAnotherForm(t *testing.T) {
	r := managed(t, manager.Limits{}, withForms)
	r.html("alpha.test/inquiry", quote)
	r.html("alpha.test/send", `<p>Thank you.</p>`)
	s, _ := r.opened(r.s("alpha.test/inquiry"))
	raw, _ := r.filled(s, map[string]string{"联系人": "张三"})
	r.do("browser_navigate", on(s, "url", r.s("alpha.test/inquiry"))) // it looks the same
	if text, code := r.submits(raw); code != "stale_ref" {
		t.Errorf("%s: %s", code, text)
	}
	r.never("alpha.test/send")
}

func TestManagerWhateverTheWebsiteAnswersTheFormWasSentOnce(t *testing.T) {
	for path, c := range map[string]struct {
		status       int
		header, body string
		want, repeat string
		not          string // is never asked
	}{
		"307":  {307, "Location: /again", "", "(HTTP status 307). The answer was a redirect with which the browser would have sent the form once more", "answered", "alpha.test/again"},
		"303":  {303, "Location: https://evil.test:HTTPS/x", "", `(HTTP status 303). The answer led on to "evil.test"`, "answered", "evil.test"},
		"204":  {204, "", "", "(HTTP status 204). The answer is no page", "answered", "alpha.test/again"},
		"500":  {500, "", "<p>Broken</p>", "\ntext \"Broken\"\n", "answered", "alpha.test/again"},
		"gone": {0, "", "", "nobody knows whether", "unknown", "alpha.test/again"},
	} {
		t.Run(path, func(t *testing.T) {
			r := managed(t, manager.Limits{}, withForms)
			r.html("alpha.test/inquiry", strings.Replace(quote, "/send?lang=zh#thanks", "/"+path, 1))
			r.html("alpha.test/again", `<p>Again</p>`)
			if c.status > 0 {
				r.answers("alpha.test/"+path, c.status, c.header, c.body)
			} else {
				r.mux.HandleFunc("alpha.test/"+path, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
			}
			s, _ := r.opened(r.s("alpha.test/inquiry"))
			raw, _ := r.filled(s, map[string]string{"联系人": "张三"})
			text, code := r.submits(raw)
			if !strings.Contains(text, c.want) || (code == "sent_unknown") != (c.status == 0) || c.status != 0 && code != "" {
				t.Errorf("%s: %s", code, text)
			}
			if c.status == 0 {
				r.audited(`"reason":"sent_unknown"`, `"sent":"unknown"`)
			} else {
				r.audited(`"decision":"allowed"`, `"reason":"ok"`, `"sent":"yes"`)
			}
			r.refuses("browser_back", on(s), "after_form")
			r.do("browser_navigate", on(s, "url", r.s("alpha.test/inquiry")))
			if raw, _ := r.filled(s, map[string]string{"联系人": "张三"}); !strings.Contains(raw, `"repeat":"`+c.repeat+`"`) { // and the member is told
				t.Errorf("%s", raw)
			}
			r.posted("alpha.test/" + path)
			r.never(c.not)
		})
	}
}

func TestManagerASearchIsSentAsAnAddressAndItsResultsAreRead(t *testing.T) {
	r := managed(t, manager.Limits{}, withForms)
	r.html("alpha.test/{$}", `<form action="/find?old=1#x" role=search><input name=q aria-label=Search><button>Go</button></form>`)
	r.html("alpha.test/find", `<p>Three results.</p><a href="/r/1">First</a>`)
	r.html("alpha.test/r/1", `<p>The first.</p>`)
	s, _ := r.opened(r.s("alpha.test/"))
	raw, a := r.filled(s, map[string]string{"Search": "棉花 100%"})
	if a.URL != r.s("alpha.test/find") || a.Method != "GET" {
		t.Errorf("%s", raw)
	}
	text, code := r.submits(raw)
	if code != "" {
		t.Fatalf("%s", text)
	}
	r.says("the results", text, "\ntext \"Three results.\"\n")
	if got := r.asked("alpha.test/find"); len(got) != 1 || got[0] != "GET alpha.test/find?q=%E6%A3%89%E8%8A%B1+100%25" {
		t.Errorf("%v", got)
	}
	r.says("a result", r.do("browser_follow", on(s, "ref", r.refOf(text, "First"))), "\ntext \"The first.\"\n")
}

func TestManagerAnotherWebsiteAfterAFormIsOpenedInAnotherPod(t *testing.T) {
	r := managed(t, manager.Limits{}, withForms, "pod-number-two")
	r.html("alpha.test/inquiry", quote)
	r.html("alpha.test/send", `<p>Thank you.</p>`)
	r.html("beta.test/", `<form action="/s" method=post><input name=q aria-label=Q><button>Go</button></form>`)
	s, _ := r.opened(r.s("alpha.test/inquiry"))
	raw, _ := r.filled(s, map[string]string{"联系人": "张三"})
	if text, code := r.submits(raw); code != "" {
		t.Fatalf("%s", text)
	}
	fresh := sessionLine.FindStringSubmatch(r.do("browser_navigate", on(s, "url", r.s("beta.test/"))))[1]
	if fresh == s {
		t.Error("the same session")
	}
	for i := 0; r.live() != 2; i++ { // the harness has one of its own
		if i > 100 {
			t.Fatalf("%d sessions", r.live())
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.refuses("browser_snapshot", on(s), "session_ended")
	r.do("browser_form", on(fresh, "form", "f1")) // it has been on one website only
}

func TestManagerABrowserThatWasOnTwoWebsitesFillsInNothing(t *testing.T) {
	r := managed(t, manager.Limits{}, withForms)
	r.html("alpha.test/inquiry", quote)
	r.html("beta.test/", `<p>x</p>`)
	s, _ := r.opened(r.s("beta.test/"))
	r.do("browser_navigate", on(s, "url", r.s("alpha.test/inquiry")))
	r.refuses("browser_form", on(s, "form", "f1"), "form_needs_own_session")
}

func TestManagerFormsThatAreNotForAnAgent(t *testing.T) {
	r := managed(t, manager.Limits{}, withForms)
	s := ""
	for i, c := range [][2]string{
		{"form_refused", `<form action=/x method=post><input name=u aria-label=User><input type=password name=p required aria-label=Secret><button>Go</button></form>`},
		{"form_captcha", `<form action=/x method=post><input name=u aria-label=User><textarea name=h-captcha-response style="display:none"></textarea><button>Go</button></form>`},
		{"off_site", `<form action="https://evil.test:HTTPS/x" method=post><input name=u aria-label=User><button>Go</button></form>`},
		{"form_insecure", `<form action="http://alpha.test:HTTP/x" method=post><input name=u aria-label=User><button>Go</button></form>`},
		{"form_charset", `<form action=/x method=post accept-charset=gbk><input name=u aria-label=User><button>Go</button></form>`},
		{"form_unsupported", `<form action=/x method=post enctype=text/plain><input name=u aria-label=User><button>Go</button></form>`},
		{"no_such_form", `<p>None</p>`},
	} {
		at := "alpha.test/" + string(rune('a'+i))
		r.html(at, `<!doctype html><title>x</title>`+c[1])
		if s == "" {
			s, _ = r.opened(r.s(at))
		} else {
			r.do("browser_navigate", on(s, "url", r.s(at)))
		}
		r.refuses("browser_form", on(s, "form", "f1"), c[0])
	}
	r.never("alpha.test/x")
	r.never("evil.test")
}

func TestManagerWithoutTheSwitchThereAreNoForms(t *testing.T) {
	r := newManaged(t, manager.Limits{})
	r.html("alpha.test/inquiry", quote)
	s, text := r.opened(r.s("alpha.test/inquiry"))
	if strings.Contains(text, "[f1") || strings.Contains(text, "form") { // with the bracket: the session's own id is hexadecimal and has an "f1" now and then
		t.Errorf("%s", text)
	}
	r.refuses("browser_form", on(s, "form", "f1"), "forms_disabled")
	r.refuses("browser_submit", on(s), "forms_disabled")
}
