package manager

import (
	"sync"
	"testing"
	"time"

	wire "idp-browser/internal/sessionwire"
)

func ledgerRig(t *testing.T) (*rig, func(member string) *session) {
	r := newRig(t, options{tenants: "tenants: {acme: {enabled: true, forms: true, sessionSubmissions: 2, memberDailySubmissions: 3, dailySubmissions: 4}}"})
	return r, func(member string) *session {
		return &session{owner: owner{"acme", member}, policy: r.m.cfg.Tenants.For("acme")}
	}
}

func TestWhatWasSentIsKnownUntilTheDayIsOver(t *testing.T) {
	r, member := ledgerRig(t)
	ann, again, bob := member("ann"), member("ann"), member("bob")
	content := func(s *session, what string) *filled {
		return r.m.known(s, &filled{json: what, args: submission{URL: what}}, nil)
	}
	x := content(ann, "x")
	if x.args.Repeat != "" {
		t.Fatalf("%+v", x)
	}
	done, err := r.m.reserve(ann, x)
	if err != nil {
		t.Fatal(err)
	}
	if got := content(again, "x"); got.args.Repeat != wasUnknown { // before anybody has answered, and in another session
		t.Errorf("on its way: %q", got.args.Repeat)
	}
	done(wire.SentYes)
	if got := content(again, "x"); got.args.Repeat != wasAnswered {
		t.Errorf("answered: %q", got.args.Repeat)
	}
	if got := content(bob, "x"); got.args.Repeat != "" || content(again, "y").args.Repeat != "" {
		t.Error("of somebody else, or of something else")
	}
	if done, err = r.m.reserve(ann, content(ann, "x")); err != nil {
		t.Fatal(err)
	}
	done(wire.SentNo) // which leaves it as it was before
	if got := content(again, "x"); got.args.Repeat != wasAnswered || ann.sent != 1 {
		t.Errorf("not sent: %q, %d sent", got.args.Repeat, ann.sent)
	}
	if done, err = r.m.reserve(ann, content(ann, "z")); err != nil {
		t.Fatal(err)
	}
	done("nobody knows")
	if got := content(again, "z"); got.args.Repeat != wasUnknown {
		t.Errorf("unknown: %q", got.args.Repeat)
	}
	r.later(14 * time.Hour) // 2026-12-25, 00:00 UTC
	if got := content(again, "x"); got.args.Repeat != "" {
		t.Errorf("the day after: %q", got.args.Repeat)
	}
}

// The member confirms what was true when the arguments were made. If the same was sent since, it is not true any more.
func TestWhatWasSentSinceTheArgumentsWereGivenIsNotConfirmed(t *testing.T) {
	r, member := ledgerRig(t)
	a, b := member("ann"), member("ann")
	content := func(s *session, given *filled) *filled {
		return r.m.known(s, &filled{args: submission{URL: "x"}}, given)
	}
	forA, forB := content(a, nil), content(b, nil)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, f := range []func() error{func() error { _, err := r.m.reserve(a, forA); return err }, func() error { _, err := r.m.reserve(b, forB); return err }} {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = f() }()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("two at once: %v", errs)
	}
	if got := content(b, forB); got.args.Repeat != wasUnknown {
		t.Errorf("made again it says so: %+v", got.args)
	}
	// midnight takes the record away, and not the confirmation
	r, member = ledgerRig(t)
	a = member("ann")
	done, _ := r.m.reserve(a, content(a, nil))
	done(wire.SentYes)
	given := content(a, nil)
	r.later(14 * time.Hour)
	if got := content(a, given); got.args.Repeat != wasAnswered {
		t.Errorf("over midnight: %+v", got.args)
	}
	if _, err := r.m.reserve(a, content(a, given)); err != nil {
		t.Error(err)
	}
	// another content than the one the arguments were for has a record of its own
	if got := r.m.known(a, &filled{args: submission{URL: "y"}}, given); got.args.Repeat != "" {
		t.Errorf("%+v", got.args)
	}
}

// Two of one content on their way, the second confirmed as a repeat of the first: what becomes of the first says nothing about the second.
func TestTheOutcomeOfOneSubmissionIsNotThatOfTheNext(t *testing.T) {
	for _, sent := range []string{wire.SentNo, wire.SentYes, ""} {
		r, member := ledgerRig(t)
		a, b := member("ann"), member("ann")
		first, err := r.m.reserve(a, r.m.known(a, &filled{}, nil))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.m.reserve(b, r.m.known(b, &filled{}, nil)); err != nil {
			t.Fatal(err)
		}
		first(sent)
		if got := r.m.known(a, &filled{}, nil); got.args.Repeat != wasUnknown {
			t.Errorf("the first was sent: %q, and the second is said to be %q", sent, got.args.Repeat)
		}
	}
}

// Nobody is to fill in a form that then cannot be sent.
func TestNoFormIsFilledInWhenNoneMayBeSent(t *testing.T) {
	r := newRig(t, options{tenants: "tenants: {acme: {enabled: true, forms: true, sessionSubmissions: 1}}"})
	r.tells(wire.PathForm, anInquiry())
	s := r.open()
	r.submit(theArguments(t, r.do("browser_form", of(s, "form", "f1", "values", give("f1.1", "张三")))))
	r.did()
	if got := r.refused("browser_form", of(s, "form", "f1"), cQuota); got.Text != noMoreForms {
		t.Errorf("%s", got.Text)
	}
	r.expect("the pod is not asked")
}

func TestHowManyFormsMayBeSent(t *testing.T) {
	r, member := ledgerRig(t)
	send := func(s *session, sent string) code {
		done, err := r.m.reserve(s, r.m.known(s, &filled{args: submission{URL: random(4)}}, nil))
		if err != nil {
			return asFailure(err).code
		}
		done(sent)
		return ""
	}
	one, two, three, bob := member("ann"), member("ann"), member("ann"), member("bob")
	for i, c := range []struct {
		s    *session
		sent string
		want code
	}{{one, wire.SentYes, ""}, {one, wire.SentNo, ""}, {one, "", ""}, {one, wire.SentYes, cQuota}, {two, wire.SentYes, ""}, {two, wire.SentYes, cQuota}, {three, wire.SentYes, cQuota}, {bob, wire.SentYes, ""}, {bob, wire.SentYes, cQuota}} {
		if got := send(c.s, c.sent); got != c.want {
			t.Errorf("%d: %q, want %q", i, got, c.want)
		}
	}
	r.later(14 * time.Hour)
	if got := send(two, wire.SentYes); got != "" {
		t.Errorf("the day after: %q", got)
	}
	if got := send(one, wire.SentYes); got != cQuota {
		t.Errorf("a session has its own number, whatever the day: %q", got)
	}
}
