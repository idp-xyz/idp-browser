package manager

import (
	"fmt"

	"idp-browser/internal/mcp"
	wire "idp-browser/internal/sessionwire"
)

// The one call that sends what a member has written (platform design docs/adr/browser-forms-design.md 3.3). Before the message has gone to the pod every
// way out is that nothing was sent. After that only a clear word of the pod is: whatever else happens, nobody knows, and the model is told not to
// try again.

func (m *Manager) browserSubmit(c call, who owner, _ Policy, _ args, au *audit) (mcp.Result, error) {
	res, err := m.submit(c, who, au)
	if err != nil && au.sent == "" { // it has not come to that
		f := asFailure(err)
		f.sent = wire.SentNo
		return res, f
	}
	return res, err
}

const (
	notTheArguments = "The arguments are not those of browser_submit: copy them from the answer of browser_form exactly, every field as it is there and nothing besides."
	notPrepared     = "There is nothing ready to be sent for this form: browser_form has not given arguments for it, or the page has changed since. Take a new snapshot with browser_snapshot, then fill the form in with browser_form."
)

func (m *Manager) submit(c call, who owner, au *audit) (mcp.Result, error) {
	asked, ok := readSubmission(mcp.ArgumentsOf(c.ctx))
	if !ok {
		return mcp.Result{}, &failure{code: cArguments, instead: notTheArguments}
	}
	return m.use(who, asked.Session, false, au, func(s *session) (mcp.Result, error) {
		if len(s.been) > 1 {
			return mcp.Result{}, no(cOwnSession)
		}
		known := s.forms[asked.Form]
		if known == nil || known.given == nil {
			return mcp.Result{}, &failure{code: cStale, instead: notPrepared}
		}
		out, err := m.again(s, known, asked)
		if err != nil {
			return mcp.Result{}, err
		}
		au.fields, au.bytes, au.content = len(out.args.Fields), out.bytes, out.content
		done, err := m.reserve(s, out)
		if err != nil && asFailure(err).code == cMismatch { // the same went out in another session between the two
			if _, err = m.again(s, known, asked); err == nil {
				err = &failure{code: cInternal, why: "a submission that is known and is not"}
			}
		}
		if err != nil {
			return mcp.Result{}, err
		}
		return m.send(c, s, known, out, done, au)
	})
}

// send hands the form over to the pod and says what became of it. done is told, whatever happens.
func (m *Manager) send(c call, s *session, known *read, out *filled, done func(string), au *audit) (mcp.Result, error) {
	after := s.after
	s.after = after || out.args.Method != "GET"
	au.sent = wire.SentUnknown
	var page *wire.Page
	var err error = &failure{code: cInternal, over: true, why: "a panic"}
	m.guard(submitTool, func() {
		page, err = m.load(c, s, wire.PathSubmit, wire.Submit{Form: known.Form.Form, Digest: known.Digest, Button: out.button, Values: out.values}, true, out.to.site, []string{out.to.site})
	})
	f := &failure{}
	if err != nil {
		f = asFailure(err)
		if f.sent != "" {
			au.sent = f.sent
		}
	} else if page.Sent == wire.SentYes {
		au.sent = wire.SentYes
	}
	done(au.sent)
	to := hostOr(out.to.host, "the website")
	switch {
	case au.sent == wire.SentNo:
		s.after = after
		return mcp.Result{}, f
	case au.sent != wire.SentYes:
		return mcp.Result{}, &failure{code: cSentUnknown, over: f.over, why: f.Error()}
	}
	au.outcome = "sent"
	if err == nil {
		return m.show(c, s, page, "the form was sent to "+to+". This is the website's answer: whether it has accepted the form is what this page says. Do not send the form again, whatever the page says."), nil
	}
	if f.over { // the answer is that it was sent, so nobody ends the session because of an error
		m.end(s, string(f.code))
	}
	return answered("The form was sent to " + to + ", and the website has answered" + answerOf(f) + " So it is not known from here whether the website has accepted the form. Do not send it again: tell the member what is said here."), nil
}

// answerOf says what kind of answer it was that there is no page of.
func answerOf(f *failure) string {
	out := "."
	if f.status >= 100 && f.status <= 599 {
		out = fmt.Sprintf(" (HTTP status %d).", f.status)
	}
	switch f.code {
	case cNotAPage:
		return out + " The answer is no page: it is empty, or a file, and files are not downloaded."
	case cResends:
		return out + " The answer was a redirect with which the browser would have sent the form once more, to another address; that was not done."
	case cOffSite, cDowngrade, cNotAllowed, cDenied, cBadAddress, cRobots, cNoRobots:
		return out + " The answer led on to " + hostOr(f.host, "an address") + ", which may not be opened here."
	}
	return out + " The page of the answer could not be shown."
}
