package manager

import (
	"errors"
	"strings"

	"idp-browser/internal/mcp"
	wire "idp-browser/internal/sessionwire"
)

// code is what a refused or failed call is called: structuredContent.errorCode, the reason of its audit line, a label of the metrics.
type code string

const (
	// what may be over in a moment: idp-host's loop guard knows these and does not count them as the model's mistake
	cBusy     code = "busy"
	cCapacity code = "capacity"

	cArguments  code = "invalid_arguments"
	cNoCaller   code = "no_caller"
	cTenantOff  code = "tenant_disabled"
	cQuota      code = "quota_exceeded"
	cNoSession  code = "no_such_session"
	cEnded      code = "session_ended"
	cCalls      code = "session_calls_used"
	cBudget     code = "follow_budget"
	cNoPart     code = "no_such_part"
	cOffSite    code = "off_site"
	cDowngrade  code = "downgrade"
	cBadAddress code = "bad_address"
	cNotAllowed code = "not_allowed"
	cDenied     code = "denied_host"
	cRobots     code = "robots_disallowed"
	cNoRobots   code = "robots_unreachable"
	cStale      code = "stale_ref"
	cNoRef      code = "no_such_ref"
	cNoPage     code = "no_page"
	cNoPrevious code = "no_previous"
	cNotAPage   code = "not_a_page"
	cLoadFailed code = "load_failed"
	cTimeout    code = "load_timeout"
	cStuck      code = "page_stuck"
	cPodFailed  code = "pod_failed"
	cProxy      code = "unavailable"
	cInternal   code = "internal"

	// of the two tools for forms (platform design browser-forms-design.md 3)
	cFormsOff        code = "forms_disabled"
	cNoForm          code = "no_such_form"
	cFormRefused     code = "form_refused"
	cFormCaptcha     code = "form_captcha"
	cFormUnsupported code = "form_unsupported"
	cFormCharset     code = "form_charset"
	cFormInsecure    code = "form_insecure"
	cFormScripted    code = "form_scripted"
	cFormTooLong     code = "form_too_long"
	cMismatch        code = "form_mismatch"
	cOwnSession      code = "form_needs_own_session"
	cEnding          code = "session_ending"
	cSentUnknown     code = "sent_unknown"
	cAfterForm       code = "after_form"
	cResends         code = "redirect_resends"
	cNotShown        code = "answer_not_shown"
)

// said is what the model reads for a code: one fixed sentence, which says what to do. %HOST% and %ADDRESS% are the only places
// where something else gets in, and only what has passed hostName and showAddress. failed: something did not work, where the
// others are a rule that said no.
var said = map[code]struct {
	text   string
	failed bool
}{
	cBusy:       {text: "The browser is busy: another action of this session is under way, this member has another browsing session that was used in the last two minutes, or the website was visited so often just now that there was no time left to wait. Do one browser action per step, and go on with the session there is; browser_close ends it."},
	cCapacity:   {text: "No browser is free just now. Try again in a little while, or answer with what you have.", failed: true},
	cArguments:  {text: "The arguments are not valid: give exactly the fields of the tool's schema, the session as browser_open returned it, and a ref like e12."},
	cNoCaller:   {text: "The call does not say for which member it is made, so nothing was done."},
	cTenantOff:  {text: "Browsing is not enabled for this organisation. Tell the member, and do not try again."},
	cQuota:      {text: "The browsing sessions or the data that this member or this organisation may use in a day are used up; the count starts again at 00:00 UTC. Do not try again today: answer with what you have."},
	cNoSession:  {text: "There is no such browsing session. Use the session that browser_open returned, or open one with browser_open."},
	cEnded:      {text: "This browsing session has ended. To go on, open the address with browser_open; the member confirms it."},
	cCalls:      {text: "This browsing session has used up its tool calls and has ended. To go on, open the address with browser_open; the member confirms it."},
	cBudget:     {text: "The page actions that one confirmation covers (browser_follow, browser_scroll, browser_back) are used up. Get the address of the link with browser_link and ask for it with browser_navigate: the member confirms it, and the count starts again. Reading with browser_snapshot, browser_link and browser_extract is still possible."},
	cNoPart:     {text: "The snapshot has no such part: its last line says how many there are."},
	cOffSite:    {text: "This leads to %HOST%, outside the website the member confirmed, and was not opened. To go there, ask with browser_navigate (browser_link gives the address of a link); the member confirms it."},
	cDowngrade:  {text: "This leads from an https page to an http page and was not opened. If the member needs that page, ask for its address with browser_open in a session of its own."},
	cBadAddress: {text: "The address is not in a form that can be confirmed: write it as http:// or https://, a host name in ASCII (punycode, never percent-encoded) and a path, with everything behind the host that is not plain ASCII percent-encoded, and without spaces, backslashes or a user name.%ADDRESS%"},
	cNotAllowed: {text: "This address may not be opened: only public http and https addresses on the usual ports can be. Use another address."},
	cDenied:     {text: "This organisation, or the platform, does not allow this website. Do not try to reach it another way: use another source."},
	cRobots:     {text: "The website's robots.txt does not allow this page to be read by an automated reader, so it was not opened. Use another page or another source."},
	cNoRobots:   {text: "The website's robots.txt could not be read, which counts as a no, so the page was not opened. Try once more later, or use another source."},
	cStale:      {text: "The page has changed since the snapshot this ref comes from. Take a new one with browser_snapshot and use its refs."},
	cNoRef:      {text: "The latest snapshot has no link with this ref. Use a ref that it lists, or take a new one with browser_snapshot."},
	cNoPage:     {text: "No page is open in this session: the last one could not be opened, or was left. Ask for an address with browser_navigate, or go back with browser_back."},
	cNoPrevious: {text: "There is no earlier page of this website in this session to go back to."},
	cNotAPage:   {text: "The address did not lead to a page: it is a file, or the answer was empty, and files are not downloaded. Use another source.", failed: true},
	cLoadFailed: {text: "The page could not be loaded. Try once more, or use another source.", failed: true},
	cTimeout:    {text: "The page did not answer in time. Try once more, or use another source.", failed: true},
	cStuck:      {text: "The page does not respond or does not hold still, so it could not be read. Go to another page.", failed: true},
	cPodFailed:  {text: "The browser of this session failed, and the session has ended. To go on, open the address with browser_open; the member confirms it.", failed: true},
	cProxy:      {text: "Browsing is not available just now. Try again later, or answer with what you have.", failed: true},
	cInternal:   {text: "The browser tool failed to complete the request.", failed: true},

	cFormsOff:        {text: "Filling in forms is not enabled for this organisation. Reading is: tell the member what the page says, and give them its address if they want to fill in the form themselves."},
	cNoForm:          {text: "The page has no form with this number. Take a new snapshot with browser_snapshot: it lists the forms as [f1], [f2], ..., and only those can be filled in."},
	cFormRefused:     {text: "This form cannot be sent without something that is never filled in here: a password, the number or code of a payment card, a code sent by message, or a file. Do not ask the member for it: give them the address of the page, so that they can fill in the form themselves."},
	cFormCaptcha:     {text: "This form asks for a captcha to be solved, so the website would not accept it from here. Give the member the address of the page, so that they can fill in the form themselves."},
	cFormUnsupported: {text: "This form is made in a way that cannot be sent from here. Give the member the address of the page, so that they can fill in the form themselves."},
	cFormCharset:     {text: "This form is sent in another character encoding than UTF-8, which cannot be done from here. Give the member the address of the page, so that they can fill in the form themselves."},
	cFormInsecure:    {text: "This form is on an http page, or goes to an http address, where others could read what is sent, so it is not sent from here. Look for an https page of the website with the same form, or tell the member."},
	cFormScripted:    {text: "This form is not sent by the browser but by a script of the page, which cannot be done from here. If it is a search, look for the same thing by links; otherwise give the member the address of the page, so that they can fill in the form themselves."},
	cMismatch:        {text: "These are not the arguments that belong to the form and its values. Do not write or change them yourself: to change a value call browser_form again."},
	cOwnSession:      {text: "This session has been to more than one website, and a form is only filled in where no other website was open before it. Close the session with browser_close, and open the page with the form in a new one with browser_open."},
	cEnding:          {text: "This session ends too soon for the member to look at a form and confirm it. Close it with browser_close, open the page with the form in a new one with browser_open, and fill the form in there."},
	cSentUnknown:     {text: "The form was on its way, and nobody knows whether the website got it. Do not send it again: tell the member that the result is not known, and that they can ask the website whether it has arrived.", failed: true},
	cAfterForm:       {text: "A form was sent in this session with the method POST, so no link is followed here any more, and there is no scrolling and no going back. Read the page that is open with browser_snapshot or browser_extract. To go on reading elsewhere, close the session with browser_close and open the address with browser_open."},
	cResends:         {text: "The website wanted the form to be sent once more, to another address, which was not done.", failed: true},
	cNotShown:        {text: "The website's answer could not be shown.", failed: true},
	cFormTooLong:     {text: "This form, or what would be sent with it, is longer than a member can be shown for confirmation. If the values you gave are long, make them shorter; otherwise give the member the address of the page, so that they can fill in the form themselves."},
}

// failure is a call that did not do what was asked.
type failure struct {
	code    code
	host    string // shown only if it is the name of a host
	address string // only what passed showAddress
	over    bool   // the session is of no more use, and ends
	taken   bool   // the pod says that somebody has claimed it before
	why     string // for the log: never a string of a page or of a pod
	instead string // a sentence of this program in the place of the code's own
	right   string // the arguments browser_submit should have had

	// sent is what is known of the form that was to be sent: wire.SentNo, wire.SentYes, or empty, which is that nobody knows. status is the website's.
	sent   string
	status int
}

func (f *failure) Error() string { return string(f.code) + ": " + f.why }

func no(c code) *failure { return &failure{code: c} }

// asFailure is the failure in err; what is none is a mistake of this program, after which the state of a session is not known.
func asFailure(err error) *failure {
	var f *failure
	if errors.As(err, &f) {
		return f
	}
	return &failure{code: cInternal, over: true, why: err.Error()}
}

func (f *failure) result() mcp.Result {
	host, address, text := hostOr(f.host, "another website"), "", said[f.code].text
	if f.instead != "" {
		text = f.instead
	}
	if f.address != "" {
		address = " Ask for this form instead:\n" + f.address
	}
	text = strings.NewReplacer("%HOST%", host, "%ADDRESS%", address).Replace(text)
	if f.sent == wire.SentNo {
		text += " Nothing was sent."
	}
	if f.right != "" { // the page's words are in it: nothing is replaced there
		text += " The right ones are these; if the member still wants the form sent, call browser_submit with exactly these arguments:\n" + f.right
	}
	return mcp.Result{Text: text, IsError: true,
		Structured: map[string]any{"errorCode": string(f.code)}}
}

// ofForm is what a refusal of the two messages about forms is, where it is not what ofPod says, or not there.
var ofForm = map[wire.Code]code{
	wire.NoSuchRef: cNoForm, wire.FormUnsupported: cFormUnsupported, wire.FormCharset: cFormCharset, wire.FormInsecure: cFormInsecure, wire.FormTooLong: cFormTooLong,
}

// ofAnswer is the same for the message that sends one: what became of the website's answer.
var ofAnswer = map[wire.Code]code{wire.RedirectResends: cResends, wire.AnswerNotShown: cNotShown}

// ofPod is what a refusal of a pod is for the model. Every code of a page or an address is here; whatever else a pod says to a
// message that this manager signed means that the pod is broken, or not the one it was, and is not in the table.
var ofPod = map[wire.Code]code{
	wire.BadAddress: cBadAddress, wire.NotAllowed: cNotAllowed, wire.OffSite: cOffSite, wire.Downgrade: cDowngrade,
	wire.RobotsDisallowed: cRobots, wire.RobotsUnreachable: cNoRobots,
	wire.StaleRef: cStale, wire.NoSuchRef: cNoRef, wire.NoPage: cNoPage, wire.NoPrevious: cNoPrevious,
	wire.NotAPage: cNotAPage, wire.LoadFailed: cLoadFailed, wire.LoadTimeout: cTimeout, wire.PageStuck: cStuck, wire.TooLarge: cStuck,
	wire.Busy: cBusy,
	// the session is over there: the pod ended it, or another pod has the address now
	wire.SessionEnded: cEnded, wire.NotClaimed: cEnded, wire.WrongPod: cEnded,
}
