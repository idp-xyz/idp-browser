package manager

import (
	"strings"
	"testing"

	wire "idp-browser/internal/sessionwire"
)

// newWay gives a form and its button another way out.
func newWay(f *wire.Form, change func(*wire.Way)) {
	change(&f.Way)
	change(&f.Buttons[0].Way)
}

func TestWhichFormsMayBeSubmitted(t *testing.T) {
	r := newRig(t, options{tenants: "tenants: {acme: {enabled: true, forms: true, denyHosts: [no.alpha.test]}}"})
	s := &session{sites: []string{"alpha.test"}, policy: r.m.cfg.Tenants.For("acme")}
	raw := func(action, method string) func(*wire.Form) {
		return func(f *wire.Form) {
			newWay(f, func(w *wire.Way) { w.RawAction, w.RawMethod, w.Method = action, method, "get" })
		}
	}
	hears := func(then func(*wire.Form), where ...string) func(*wire.Form) {
		return func(f *wire.Form) { then(f); f.Listeners = where }
	}
	clicked := func(then func(*wire.Form)) func(*wire.Form) {
		return func(f *wire.Form) { then(f); f.Buttons[0].Listens = true }
	}
	bare := func(then func(*wire.Form), fields ...wire.Field) func(*wire.Form) {
		return func(f *wire.Form) { then(f); f.Buttons, f.Fields, f.Unseen = nil, fields, nil }
	}
	to := func(url string) func(*wire.Form) {
		return func(f *wire.Form) { newWay(f, func(w *wire.Way) { w.URL = url }) }
	}
	asIs := func(*wire.Form) {}
	field := func(d wire.Field) func(*wire.Form) { return func(f *wire.Form) { d.Field = "f1.1"; f.Fields[0] = d } }
	text, area := wire.Field{Field: "f1.1", Kind: "search", Name: "q"}, wire.Field{Field: "f1.2", Kind: "textarea", Name: "t"}
	for name, c := range map[string]struct {
		make func(*wire.Form)
		want code // empty: it may
		note bool // and the page usually sends it by a script
	}{
		"as the design has it":                   {make: asIs},
		"POST, a script on the form":             {make: hears(asIs, "form"), note: true},
		"POST, a script on the window":           {make: hears(asIs, "window"), note: true},
		"POST, a script on the button":           {make: clicked(asIs), note: true},
		"GET to a written address, a script":     {make: hears(raw("/search", ""), "document"), note: true},
		"GET to its own page, no script":         {make: raw("", "")},
		"GET to its own page, a script":          {make: hears(raw("", ""), "ancestor"), want: cFormScripted},
		"GET to a fragment, no script":           {make: raw("#contact", "get")},
		"GET to a fragment, a script":            {make: hears(raw(" #contact", "get"), "form"), want: cFormScripted},
		"GET to its own page, a clicked button":  {make: clicked(raw("", "")), want: cFormScripted},
		"POST to javascript":                     {make: func(f *wire.Form) { newWay(f, func(w *wire.Way) { w.RawAction = "JavaScript:void(0)" }) }, want: cFormScripted},
		"POST to an address that is javascript":  {make: to("javascript:void(0)"), want: cFormScripted},
		"the button's way is what counts":        {make: func(f *wire.Form) { f.Way.RawAction, f.Way.URL = "javascript:x()", "javascript:x()" }},
		"the button's way is what counts, again": {make: func(f *wire.Form) { f.Buttons[0].Way.URL = "https://evil.test/" }, want: cOffSite},
		"no button, one text":                    {make: bare(raw("/search", ""), text)},
		"no button, one text and a script":       {make: hears(bare(raw("/search", ""), text), "form"), note: true},
		"no button, two texts":                   {make: bare(raw("/search", ""), text, wire.Field{Field: "f1.2", Kind: "text"}), want: cFormScripted},
		"no button, one of several lines":        {make: bare(raw("/search", ""), area), want: cFormScripted},
		"no button, a text and a ticked box":     {make: bare(raw("/search", ""), text, wire.Field{Field: "f1.2", Kind: "checkbox", Options: times(1, wire.Option{})})},
		"no button, to its own page":             {make: bare(raw("", ""), text), want: cFormScripted},
		"only a button that is off":              {make: func(f *wire.Form) { f.Buttons[0].Disabled = true }, want: cFormScripted},

		"a dialog":                   {make: func(f *wire.Form) { newWay(f, func(w *wire.Way) { w.Method, w.RawMethod = "dialog", "dialog" }) }, want: cFormUnsupported},
		"sent as plain text":         {make: func(f *wire.Form) { newWay(f, func(w *wire.Way) { w.Enctype = "text/plain" }) }, want: cFormUnsupported},
		"GET, whatever the encoding": {make: func(f *wire.Form) { raw("/s", "")(f); newWay(f, func(w *wire.Way) { w.Enctype = "text/plain" }) }},
		"with files in it":           {make: func(f *wire.Form) { newWay(f, func(w *wire.Way) { w.Enctype = "multipart/form-data" }) }},
		"another charset":            {make: func(f *wire.Form) { f.Charset = "gbk" }, want: cFormCharset},
		"a captcha that is empty":    {make: func(f *wire.Form) { f.Captcha = []string{"h-captcha-response"} }, want: cFormCaptcha},

		"another host of the site":        {make: to("https://forms.alpha.test/send")},
		"another website":                 {make: to("https://evil.test/send"), want: cOffSite},
		"another host that is denied":     {make: to("https://no.alpha.test/send"), want: cDenied},
		"a page on a host that is denied": {make: func(f *wire.Form) { f.Page = "https://no.alpha.test/" }, want: cDenied}, // no pod in order is there
		"http":                            {make: to("http://alpha.test/send"), want: cFormInsecure},
		"a page by http":                  {make: func(f *wire.Form) { f.Page = "http://alpha.test/inquiry" }, want: cFormInsecure},
		"a test origin is no exception":   {make: func(f *wire.Form) { f.Page = "http://alpha.test:8080/"; to("http://alpha.test:8080/send")(f) }, want: cFormInsecure},
		"an address that was too long":    {make: to(""), want: cFormTooLong},
		"an address that is none":         {make: to("mailto:a@alpha.test"), want: cFormUnsupported},
		"an address inside":               {make: to("https://127.0.0.1/send"), want: cNotAllowed},

		"a password that need not be":    {make: field(wire.Field{Kind: "password", Label: "Password"})},
		"a password":                     {make: field(wire.Field{Kind: "password", Label: "Password", Required: true}), want: cFormRefused},
		"a file":                         {make: field(wire.Field{Kind: "file", Label: "CV", Required: true}), want: cFormRefused},
		"a card by its autocomplete":     {make: field(wire.Field{Kind: "text", Label: "Number", Autocomplete: "section-a billing CC-Number", Required: true}), want: cFormRefused},
		"a card by its name":             {make: field(wire.Field{Kind: "tel", Label: "Card number *", Required: true}), want: cFormRefused},
		"an unseen text that must be":    {make: func(f *wire.Form) { f.Added[0].Kind, f.Added[0].Required = "text", true }, want: cFormUnsupported},
		"an unseen choice that must be":  {make: func(f *wire.Form) { f.Unseen[0].Required = true }, want: cFormUnsupported},
		"a promo code that must be":      {make: field(wire.Field{Kind: "text", Label: "Promo code", Required: true})},
		"off is no kind of autocomplete": {make: field(wire.Field{Kind: "text", Label: "Name", Autocomplete: "off", Required: true})},
	} {
		f := anInquiry()
		c.make(f)
		var b *wire.Button
		if on := buttonsOf(f); len(on) > 0 {
			b = on[0]
		}
		w, err := r.m.mayGo(s, f, b)
		got := code("")
		if err != nil {
			got = asFailure(err).code
		}
		if got != c.want || w.scripted != c.note {
			t.Errorf("%s: %q, a note: %v; %v", name, got, w.scripted, err)
		}
	}
}

func TestWhatIsNeverFilledIn(t *testing.T) {
	for name, secret := range map[string]bool{
		"Card number": true, "CARD-NUMBER:": true, "credit_card_number": true, "cardNumber": true, "ccnum": true, "卡号": true, "信用卡号：": true, "银行卡号 *": true,
		"CVV": true, "CVC2": true, "cvv/cvc": true, "Card security code": true, "安全码": true, "短信验证码": true, "验证码（必填）": true, "手机验证码": true, "SMS code": true, "One-time code": true, "OTP": true,
		"Verification code (required)": true, "ＣＶＶ": true, "Password": true, "密码": true,
		"Promo code": false, "container code": false, "Postal code": false, "ZIP code": false, "Country code": false, "Code": false, "HS code": false, "Discount card number": false, "Phone number": false,
		"会员卡号": false, "箱号": false, "优惠码": false, "邀请码": false, "邮政编码": false, "卡号类型": false, "公司名称": false, "Is your card number on file?": false, "": false,
	} {
		for _, d := range []wire.Field{{Kind: "text", Label: name}, {Kind: "text", Label: "x", Name: name}} {
			if neverFilled(d) != secret {
				t.Errorf("%q: %v", name, !secret)
			}
		}
	}
	for auto, secret := range map[string]bool{"cc-csc": true, "cc-exp-month": true, "one-time-code": true, "Current-Password": true, "new-password": true, "shipping postal-code": false, "email": false, "on": false, "nickname": false} {
		if neverFilled(wire.Field{Kind: "text", Label: "x", Autocomplete: auto}) != secret {
			t.Errorf("autocomplete %q: %v", auto, !secret)
		}
	}
}

func TestTheButtonsAFormCanGoOutWith(t *testing.T) {
	on := func(all ...wire.Button) (out []string) {
		for _, b := range buttonsOf(&wire.Form{Buttons: all}) {
			out = append(out, b.Button)
		}
		return out
	}
	a, off, unseen := wire.Button{Button: "a"}, wire.Button{Button: "off", Disabled: true}, wire.Button{Button: "unseen", Invisible: true}
	for _, c := range []struct {
		all  []wire.Button
		want string
	}{{nil, ""}, {[]wire.Button{off}, ""}, {[]wire.Button{off, a, unseen}, "a"}, {[]wire.Button{off, unseen, unseen}, "unseen unseen"}} {
		if got := strings.Join(on(c.all...), " "); got != c.want {
			t.Errorf("%v: %q, want %q", c.all, got, c.want)
		}
	}
}
