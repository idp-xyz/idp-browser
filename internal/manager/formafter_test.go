package manager

import (
	"fmt"
	"strings"
	"testing"
	"time"

	wire "idp-browser/internal/sessionwire"
)

const beta = "https://beta.test/b"

func TestAfterAPostNothingIsFollowedAnyMore(t *testing.T) {
	unknown := wire.Problem{Code: wire.LoadTimeout, Sent: wire.SentUnknown}
	for name, c := range map[string]struct {
		form   *wire.Form
		say    *wire.Problem // instead of the page
		closed bool
	}{
		"a POST": {form: anInquiry(), closed: true}, "a POST, perhaps": {form: anInquiry(), say: &unknown, closed: true}, "a POST that was not": {form: anInquiry(), say: &wire.Problem{Code: wire.RobotsDisallowed, Sent: wire.SentNo}},
		"a GET": {form: aSearch()}, "a GET, perhaps": {form: aSearch(), say: &unknown},
	} {
		r, s, arguments := ready(t, c.form)
		if c.say != nil {
			r.fails(wire.PathSubmit, *c.say)
		}
		r.submit(arguments)
		r.did()
		if got := r.call("acme", "ann", "browser_follow", of(s, "ref", "e1")); (got.Code == string(cAfterForm)) != c.closed || got.IsError != (c.closed || c.say != nil) {
			t.Errorf("%s: %s", name, got.Raw) // without a page there are no refs
		}
		again := func(when string) {
			for tool, a := range map[string]map[string]any{"browser_follow": of(s, "ref", "e1"), "browser_scroll": of(s), "browser_back": of(s)} {
				if got := r.call("acme", "ann", tool, a); (got.Code == string(cAfterForm)) != c.closed {
					t.Errorf("%s, %s %s: %s", name, tool, when, got.Raw)
				}
			}
		}
		r.do("browser_snapshot", of(s))
		again("after a snapshot")
		r.do("browser_extract", of(s))
		if c.closed {
			r.m.mu.Lock()
			if n := r.m.sessions[s].actions; n != 0 {
				t.Errorf("%s: %d actions are charged", name, n)
			}
			r.m.mu.Unlock()
		}
		r.do("browser_navigate", of(s, "url", alpha+"other")) // on the same website it is the same session, and the same browser
		again("after going elsewhere")
	}
}

// The one that was sent counts, not the last one.
func TestAFormThatWasNotSentDoesNotLiftWhatAnEarlierOneHasClosed(t *testing.T) {
	r, s, arguments := ready(t, anInquiry())
	r.submit(arguments)
	r.fails(wire.PathSubmit, wire.Problem{Code: wire.RobotsDisallowed, Sent: wire.SentNo})
	if got := r.submit(theArguments(t, r.do("browser_form", of(s, "form", "f1", "values", give("f1.1", "李四"))))); got.Code != string(cRobots) {
		t.Fatalf("%s", got.Raw)
	}
	r.refused("browser_back", of(s), cAfterForm)
}

func TestAFormNeedsASessionThatWasOnOneWebsiteOnly(t *testing.T) {
	r, s := formRig(t, anInquiry())
	r.do("browser_navigate", of(s, "url", "https://www.alpha.test/x")) // the same website
	r.do("browser_form", of(s, "form", "f1"))
	r.do("browser_navigate", of(s, "url", beta))
	r.did()
	r.refused("browser_form", of(s, "form", "f1"), cOwnSession)
	r.do("browser_navigate", of(s, "url", alpha)) // going back does not undo it
	r.did()
	r.refused("browser_form", of(s, "form", "f1"), cOwnSession)
	r.expect("the pod is not asked")
	// nor does it matter that the other one did not load, or that nobody was let through to it
	for name, fail := range map[string]func(*rig){
		"no page":   func(r *rig) { r.fails(wire.PathNavigate, wire.Problem{Code: wire.LoadFailed}) },
		"by robots": func(r *rig) { r.fails(wire.PathNavigate, wire.Problem{Code: wire.RobotsDisallowed}) },
	} {
		r, s, arguments := ready(t, anInquiry())
		fail(r)
		if got := r.call("acme", "ann", "browser_navigate", of(s, "url", beta)); !got.IsError {
			t.Errorf("%s: %s", name, got.Raw)
		}
		r.refused("browser_form", of(s, "form", "f1"), cOwnSession)
		if got := r.submit(arguments); got.Code != string(cOwnSession) {
			t.Errorf("%s: %s", name, got.Raw)
		}
	}
	// an address that is refused here was never gone to
	r, s = formRig(t, anInquiry())
	r.refused("browser_navigate", of(s, "url", "https://127.0.0.1/"), cNotAllowed)
	r.do("browser_form", of(s, "form", "f1"))
}

func TestAnotherWebsiteAfterAFormIsOpenedInAnotherPod(t *testing.T) {
	const once = "tenants: {acme: {enabled: true, forms: true, concurrentSessions: 1, memberConcurrentSessions: %}}"
	for _, member := range []string{"1", "3"} { // whatever the member's limit, and at once
		for _, sent := range []string{wire.SentYes, wire.SentNo, ""} { // the pod has the values, whatever it says
			r := newRig(t, options{tenants: strings.Replace(once, "%", member, 1)})
			s := r.open()
			r.tells(wire.PathForm, anInquiry())
			arguments := theArguments(t, r.do("browser_form", of(s, "form", "f1", "values", give("f1.1", "张三"))))
			r.fails(wire.PathSubmit, wire.Problem{Code: wire.LoadTimeout, Sent: sent})
			r.submit(arguments)
			got := r.do("browser_navigate", of(s, "url", beta))
			r.m.beside.Wait()
			fresh := sessionIn(t, got)
			if fresh == s || !strings.Contains(got, "\nNote: the browser of the earlier session was given a form to send, so another website is not opened in it.") {
				t.Errorf("%s, %q: %s", member, sent, got)
			}
			r.live(1)
			r.refused("browser_snapshot", of(s), cEnded)
			if r.pods[1].claims == nil || r.pods[0].bodies[wire.PathNavigate] != "" {
				t.Errorf("%s, %q: the pod that had the form was asked for the other website", member, sent)
			}
			r.do("browser_follow", of(fresh, "ref", "e1")) // and there it is a session like any other
		}
	}
	// no pod is free: the old session stays as it was
	r, s, arguments := ready(t, anInquiry())
	r.openFor("acme", "bob")
	r.submit(arguments)
	r.refused("browser_navigate", of(s, "url", beta), cCapacity)
	r.do("browser_snapshot", of(s))
	r.live(2)
	// it is in use: that is found out, and no pod is spent
	r, s, arguments = ready(t, anInquiry())
	r.submit(arguments)
	r.m.sessions[s].busy = true
	r.did()
	r.refused("browser_navigate", of(s, "url", beta), cBusy)
	r.expect("nothing")
	r.m.sessions[s].busy = false
	// and somebody else's session is nobody's
	if got := r.call("acme", "bob", "browser_navigate", of(s, "url", beta)); got.IsError || strings.Contains(got.Text, "given a form") {
		t.Errorf("%s", got.Raw)
	}
	r.do("browser_snapshot", of(s))
}

// A model may ask for both in one message: the form is sent while the navigation has not entered the session yet. It has seen that the session is busy, and
// finds a browser that was given a form when it gets in.
func TestTheBrowserThatWasJustGivenAFormIsNotTakenElsewhere(t *testing.T) {
	r, s, arguments := ready(t, anInquiry())
	if got := r.submit(arguments); got.IsError {
		t.Fatalf("%s", got.Raw)
	}
	r.did()
	mine, c := r.m.sessions[s], call{t.Context(), r.now().Add(time.Minute)}
	navigate := func(url string) error {
		to, err := r.m.destination(url, mine.policy)
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.m.goElsewhere(c, mine, to)
		return err
	}
	if err := navigate(beta); err == nil || asFailure(err).code != cBusy || asFailure(err).over {
		t.Errorf("%v", err)
	}
	r.expect("nothing is opened")
	if len(mine.been) != 1 {
		t.Errorf("%v", mine.been)
	}
	if err := navigate(alpha + "other"); err != nil {
		t.Errorf("the same website: %v", err)
	}
	if got := sessionIn(t, r.do("browser_navigate", of(s, "url", beta))); got == s { // and the next call takes another pod
		t.Error("the same session")
	}
}

// Between the look at the session that has to go and the opening of the other one, another call may have taken it. A session in use does not go, and one
// beside it would be counted nowhere.
func TestASessionInUseIsNotReplacedAndNoneIsOpenedBesideIt(t *testing.T) {
	r, s, arguments := ready(t, anInquiry())
	r.submit(arguments)
	r.did()
	mine := r.m.sessions[s]
	to, err := r.m.destination(beta, mine.policy)
	if err != nil {
		t.Fatal(err)
	}
	if r.m.wrote(mine.owner, s, to.site) != mine {
		t.Fatal("it is not to be replaced")
	}
	mine.busy = true
	open := func() error {
		_, err := r.m.open(call{t.Context(), r.now().Add(time.Minute)}, mine.owner, mine.policy, to, &audit{}, mine)
		return err
	}
	if err := open(); err == nil || asFailure(err).code != cBusy {
		t.Errorf("%v", err)
	}
	r.expect("no pod is spent")
	if n := r.m.usage(r.now()).member[mine.owner]; n != 1 {
		t.Errorf("%d sessions are counted", n)
	}
	r.live(1)
	mine.busy = false
	if err := open(); err != nil {
		t.Errorf("%v", err)
	}
	r.m.beside.Wait()
	r.live(1)
}

// After a search the results are there to be followed, and a model that has read otherwise would not.
func TestOnlyAPostIsSaidToEndTheFollowing(t *testing.T) {
	r := newRig(t, options{})
	for _, tool := range r.declared("tools/list")["tools"].([]any) {
		if tool := tool.(map[string]any); tool["name"] == submitTool && !strings.Contains(tool["description"].(string), " After a form with the method POST no more links are followed in the session (after_form); the results of a search (GET) can be followed as always.") {
			t.Errorf("%s", tool["description"])
		}
	}
	if text := said[cAfterForm].text; !strings.HasPrefix(text, "A form was sent in this session with the method POST, so no link is followed here any more") {
		t.Error(text)
	}
}

func TestASessionWaitsForAMemberWhoHasAFormToConfirm(t *testing.T) {
	r, s, _ := ready(t, anInquiry())
	r.later(19 * time.Minute)
	r.m.reap()
	r.live(1)
	r.do("browser_extract", of(s)) // the page is still there, and so is the form
	r.later(19 * time.Minute)
	r.do("browser_snapshot", of(s))
	r.later(20 * time.Minute)
	r.m.reap()
	r.live(0)
	for name, over := range map[string]func(*rig, string, string){
		"the form is sent":                   func(r *rig, s, arguments string) { r.submit(arguments) },
		"the page is left":                   func(r *rig, s, _ string) { r.do("browser_follow", of(s, "ref", "e1")) },
		"the form has something missing now": func(r *rig, s, _ string) { r.do("browser_form", of(s, "form", "f1", "values", give("f1.1", ""))) },
		"the page is not there when asked for": func(r *rig, s, _ string) {
			r.fails(wire.PathForm, wire.Problem{Code: wire.StaleRef})
			r.refused("browser_form", of(s, "form", "f1"), cStale)
		},
	} {
		r, s, arguments := ready(t, anInquiry())
		over(r, s, arguments)
		r.later(10 * time.Minute)
		r.m.reap()
		if r.live(0); t.Failed() {
			t.Fatal(name)
		}
	}
	// the pod is told to wait as long, for a tenant with forms, and nobody else's
	for tenant, want := range map[string]time.Duration{"acme": 22 * time.Minute, "other": 12 * time.Minute} {
		r := newRig(t, options{tenants: formTenants, pods: 1})
		r.openFor(tenant, "ann")
		if got := time.Duration(r.pods[0].claim.IdleMs) * time.Millisecond; got != want {
			t.Errorf("%s: %v, want %v", tenant, got, want)
		}
	}
}

func TestASessionThatEndsSoonGivesNoArguments(t *testing.T) {
	r, s := formRig(t, anInquiry())
	for range 5 {
		r.later(9 * time.Minute)
		if r.do("browser_snapshot", of(s)); r.now().Sub(r.m.sessions[s].born) <= 44*time.Minute {
			r.do("browser_form", of(s, "form", "f1", "values", give("f1.1", "a")))
		}
	}
	r.did()
	r.refused("browser_form", of(s, "form", "f1", "values", give("f1.1", "a")), cEnding) // 45 minutes
	r.expect("the pod is not asked")
}

func TestTheMemberIsToldOfAFormThatWasSentBefore(t *testing.T) {
	r, s, first := ready(t, anInquiry())
	r.submit(first)
	fill := func(member, session, value string) string {
		got := r.call("acme", member, "browser_form", of(session, "form", "f1", "values", give("f1.1", value)))
		if got.IsError {
			t.Fatalf("%s", got.Raw)
		}
		return got.Text
	}
	got := fill("ann", s, "张三")
	again := theArguments(t, got)
	if want := strings.TrimSuffix(first, "}") + `,"repeat":"answered"}`; again != want || !strings.Contains(got, "\nNote: this member has sent the same to this website today, and it has answered.") {
		t.Errorf("%s", got)
	}
	if got := fill("ann", s, "李四"); strings.Contains(got, "repeat") {
		t.Errorf("%s", got)
	}
	// the first arguments are not true any more; the ones with repeat are, and may be sent
	fill("ann", s, "张三")
	if got := r.submit(first); got.Code != string(cMismatch) || !strings.HasSuffix(got.Text, "\n"+again) {
		t.Errorf("%s", got.Raw)
	}
	if got := r.submit(strings.Replace(again, "张三", "李四", 1)); got.Code != string(cMismatch) || strings.Contains(got.Text, "repeat") {
		t.Errorf("a repeat of something that was never sent: %s", got.Raw)
	}
	r.fails(wire.PathSubmit, wire.Problem{Code: wire.LoadTimeout})
	if got := r.submit(strings.Replace(again, `,"repeat":"answered"`, "", 1)); got.Code != string(cMismatch) {
		t.Errorf("%s", got.Raw)
	}
	if got := r.submit(again); got.Code != string(cSentUnknown) {
		t.Errorf("%s", got.Raw)
	}
	r.do("browser_snapshot", of(s))
	if got := fill("ann", s, "张三"); !strings.Contains(got, `"repeat":"unknown"}`) || !strings.Contains(got, "nobody knows whether it has arrived") {
		t.Errorf("%s", got)
	}
	content := r.lastSent()["content"]
	bob := r.openFor("acme", "bob")
	got = fill("bob", bob, "张三")
	if strings.Contains(got, "repeat") {
		t.Errorf("somebody else is told: %s", got)
	}
	r.asUsual(wire.PathSubmit)
	r.submitFor("acme", "bob", theArguments(t, got))
	if other := r.lastSent()["content"]; other == content || other == "" {
		t.Errorf("the log says that two members have sent the same: %v", other)
	}
}

// What is new on the page each time does not make it another submission: a token against forgery, and where the fields stand.
func TestTheSameIsKnownAgainOnAPageThatIsMadeAnew(t *testing.T) {
	r, s, arguments := ready(t, anInquiry())
	r.submit(arguments)
	f := anInquiry()
	f.Added[0].Value = "another-token"
	f.Fields = append([]wire.Field{{Kind: "text", Label: "New", Name: "new"}}, f.Fields...)
	for i := range f.Fields {
		f.Fields[i].Field = fmt.Sprintf("f1.%d", i+1)
	}
	r.tells(wire.PathForm, f)
	if got := r.do("browser_form", of(s, "form", "f1", "values", give("f1.2", "张三"))); !strings.Contains(got, `"repeat":"answered"}`) || !strings.Contains(got, "another-token") {
		t.Errorf("%s", got)
	}
}

// Two conversations of one member, the same form in each, confirmed at the same moment: the second is asked again.
func TestTheSameFormInTwoSessionsIsNotSentTwiceUnnoticed(t *testing.T) {
	r := newRig(t, options{tenants: "tenants: {acme: {enabled: true, forms: true, concurrentSessions: 10, memberConcurrentSessions: 3, siteIntervalMs: 0}}", pods: 3})
	r.tells(wire.PathForm, anInquiry())
	var arguments []string
	for range 2 {
		s := r.open()
		arguments = append(arguments, theArguments(t, r.do("browser_form", of(s, "form", "f1", "values", give("f1.1", "张三")))))
	}
	r.did()
	codes := make(chan string, 2)
	for _, a := range arguments {
		go func() { codes <- r.submit(a).Code }()
	}
	if a, b := <-codes, <-codes; a+b != string(cMismatch) {
		t.Errorf("%q and %q", a, b)
	}
	n := 0
	for _, e := range r.did() {
		if strings.HasSuffix(e, " submit") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("sent %d times", n)
	}
}
