package manager

import (
	"regexp"
	"slices"
	"strings"

	"idp-browser/internal/confirm"
	wire "idp-browser/internal/sessionwire"
)

// Which forms may be submitted, and what is never filled in (platform design docs/adr/browser-forms-design.md 3.2). The pod says what is there; the
// judgement is all here, and is made before the model is given anything to submit, and once more before it is sent.

// goes is how a form goes out with the button that was chosen.
type goes struct {
	page     string // where the form is
	to       destination
	url      string // as the member is shown it: without a fragment, and of a GET without the query, which the fields make
	get      bool
	scripted bool // the page usually sends the form itself, by a script: what goes out from here may not be what the website waits for
}

// mayGo says how f goes out with b, nil being without a button, or why it may not.
func (m *Manager) mayGo(s *session, f *wire.Form, b *wire.Button) (g goes, err error) {
	w := f.Way
	g.scripted = len(f.Listeners) > 0
	if b != nil {
		w = b.Way
		g.scripted = g.scripted || b.Listens
	}
	g.get = w.Method == "get"
	action := strings.TrimSpace(w.RawAction)
	explicit := strings.EqualFold(strings.TrimSpace(w.RawMethod), "post") || g.get && action != "" && !strings.HasPrefix(action, "#")
	secret := func(d wire.Field) bool { return d.Required && neverFilled(d) }
	hidden := func(a wire.Added) bool { return a.Required && a.Kind != "hidden" }
	switch {
	case slices.ContainsFunc(f.Fields, secret):
		err = no(cFormRefused)
	case isScript(action) || isScript(w.URL), !explicit && g.scripted, b == nil && !(explicit && len(f.Buttons) == 0 && oneText(f)):
		err = no(cFormScripted)
	case !g.get && (w.Method != "post" || w.Enctype != "application/x-www-form-urlencoded" && w.Enctype != "multipart/form-data"):
		err = no(cFormUnsupported)
	case slices.ContainsFunc(f.Added, hidden) || slices.ContainsFunc(f.Unseen, func(d wire.Field) bool { return d.Required }):
		err = no(cFormUnsupported) // the website asks for something that nobody would be told of
	case f.Charset != "utf-8":
		err = no(cFormCharset)
	case len(f.Captcha) > 0:
		err = no(cFormCaptcha) // it would not be taken, and the website would have the values all the same
	case w.URL == "":
		err = no(cFormTooLong)
	}
	if err != nil {
		return goes{}, err
	}
	if g.page, g.to, err = m.formAddress(s, f.Page, w.URL); err != nil {
		return goes{}, err
	}
	if g.url = g.to.url; g.get {
		g.url, _, _ = strings.Cut(g.url, "?")
	}
	return g, nil
}

// formAddress is where a form is and where it goes, if a member's values may go there: to the website of its page, by https as that one is. There is no
// exception for a test origin.
func (m *Manager) formAddress(s *session, page, raw string) (from string, to destination, err error) {
	at, err := m.pageAddress(page)
	if err != nil {
		return "", to, no(cNotAllowed)
	}
	if scheme, _, _ := strings.Cut(strings.ToLower(raw), ":"); scheme != "http" && scheme != "https" {
		return "", to, no(cFormUnsupported)
	}
	goal, err := m.pageAddress(raw)
	switch {
	case err != nil:
		return "", to, no(cNotAllowed)
	case confirm.SiteOf(goal) != confirm.SiteOf(at):
		return "", to, &failure{code: cOffSite, host: goal.Host, instead: formOffSite}
	case at.Scheme != "https" || goal.Scheme != "https":
		return "", to, no(cFormInsecure)
	}
	if _, err = m.destination(at.URL(), s.policy); err == nil {
		to, err = m.destination(goal.URL(), s.policy)
	}
	return at.URL(), to, err
}

func isScript(address string) bool {
	return strings.HasPrefix(strings.ToLower(address), "javascript:")
}

// oneText: the Enter key would send it, which is the pod's rule too.
func oneText(f *wire.Form) bool {
	n, kind := 0, ""
	for _, d := range f.Fields {
		if !chosen[d.Kind] && d.Kind != "file" {
			n, kind = n+1, d.Kind
		}
	}
	return n == 1 && kind != "textarea"
}

// buttonsOf is the buttons a member could press. One that cannot be seen is among them only when none can.
func buttonsOf(f *wire.Form) (out []*wire.Button) {
	for _, unseen := range []bool{false, true} {
		for i := range f.Buttons {
			if b := &f.Buttons[i]; !b.Disabled && b.Invisible == unseen {
				out = append(out, b)
			}
		}
		if len(out) > 0 {
			break
		}
	}
	return out
}

// secrets are the names, in full and without what stands between their letters, of what no agent asks a member for. The whole name has to be one of
// them: a promo code, a container code or the number of a discount card is a field like any other.
var secrets = func() map[string]bool {
	out := map[string]bool{}
	for _, n := range strings.Fields(`cardnumber cardno creditcard creditcardnumber creditcardno debitcardnumber bankcardnumber ccnumber ccnum ccno
		cvv cvc cvv2 cvc2 cvvcvc cvccvv csc cardcode cardsecuritycode cardverificationcode cardcvv cardcvc
		smscode smsverificationcode verificationcode onetimecode onetimepassword onetimepasscode otp otpcode
		password passwd passcode
		卡号 信用卡号 信用卡号码 银行卡号 银行卡号码 借记卡号 安全码 信用卡安全码 卡片安全码
		验证码 短信验证码 手机验证码 短信校验码 手机校验码 校验码 动态码 动态密码 短信动态码 一次性密码 密码 口令`) {
		out[n] = true
	}
	return out
}()

var (
	asides  = regexp.MustCompile(`\((?:required|optional|必填|选填|可选)\)`)
	between = regexp.MustCompile(`[^\pL\pN]+`)
)

// narrow is a letter of full width as the ASCII one.
func narrow(c rune) rune {
	if c >= '！' && c <= '～' {
		return c - '！' + '!'
	}
	return c
}

// neverFilled says whether a field is one that nothing is put into. It goes out empty.
func neverFilled(d wire.Field) bool {
	if d.Kind == "password" || d.Kind == "file" {
		return true
	}
	for _, t := range strings.Fields(strings.ToLower(d.Autocomplete)) {
		if strings.HasPrefix(t, "cc-") || t == "one-time-code" || t == "current-password" || t == "new-password" {
			return true
		}
	}
	return slices.ContainsFunc([]string{d.Label, d.Name}, func(n string) bool {
		n = strings.ToLower(strings.Map(narrow, n))
		return secrets[between.ReplaceAllString(asides.ReplaceAllString(n, ""), "")]
	})
}
