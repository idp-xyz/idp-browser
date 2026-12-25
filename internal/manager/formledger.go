package manager

import (
	"encoding/json"

	wire "idp-browser/internal/sessionwire"
)

// What members have sent today (platform design docs/adr/browser-forms-design.md 3.4 and 6): in memory, so a restart forgets it, as it forgets the quotas.
// The same content again is not refused, because looking up one number twice is nothing unusual; but the member is told.

// ledger is of one member and one day. Its quota bounds it.
type ledger struct {
	n    int
	what map[string]sentOnce // by content
}

type sentOnce struct {
	as string // wasAnswered or wasUnknown
	at uint64 // its place among all submissions there were
}

// content is what makes two submissions the same: where it goes, how, and what the member has seen of the fields. What the page adds is not in it: a
// token against forgery is another one each time.
func (m *Manager) content(who owner, a *submission) string {
	same := *a
	same.Session, same.Page, same.Form, same.Title, same.Preset, same.Added, same.AddedMore, same.Repeat = "", "", "", "", nil, nil, 0, ""
	same.Blank, same.BlankMore = nil, 0
	same.Fields = nil
	for _, f := range a.Fields {
		f.Field = "" // the page may count otherwise the next time
		same.Fields = append(same.Fields, f)
	}
	if a.Button != nil {
		same.Button = &press{Label: a.Button.Label, Sends: a.Button.Sends}
	}
	raw, _ := json.Marshal(same)
	return m.tag("form", who.tenant, who.member, string(raw))
}

// known writes into out whether this member has sent the same today. given is what the model has arguments for already, or nil: for the same content
// they stay true over midnight, but not when it was sent once more since.
func (m *Manager) known(s *session, out, given *filled) *filled {
	out.content = m.content(s.owner, &out.args)
	m.mu.Lock()
	last, was := m.usage(m.now()).formsOf(s.owner).what[out.content]
	out.asOf = m.submissions
	m.mu.Unlock()
	if out.args.Repeat = last.as; given != nil && given.content == out.content && !(was && last.at > given.asOf) {
		out.args.Repeat, out.asOf = given.args.Repeat, given.asOf
	}
	out.json = argumentsOf(&out.args)
	return out
}

// mayStill says whether s may send one more form today. mu held.
func (m *Manager) mayStill(s *session) error {
	if d := m.usage(m.now()); s.sent >= s.policy.SessionSubmissions || d.formsOf(s.owner).n >= s.policy.MemberDailySubmissions || d.of(s.owner.tenant).forms >= s.policy.DailySubmissions {
		return &failure{code: cQuota, instead: noMoreForms}
	}
	return nil
}

const noMoreForms = "As many forms as may be sent in this session, or by this member or this organisation in a day, have been sent; the count of the day starts again at 00:00 UTC. Nothing was sent. Tell the member, and do not try again today."

// reserve counts a submission and writes it down as unknown, before the pod hears of it: whatever happens then, nobody forgets that it may have been
// sent. The caller has to say what became of it, once. An error of cMismatch is that the same was sent since out was made.
func (m *Manager) reserve(s *session, out *filled) (done func(sent string), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.mayStill(s); err != nil {
		return nil, err
	}
	d := m.usage(m.now())
	mine, all := d.formsOf(s.owner), d.of(s.owner.tenant)
	before, was := mine.what[out.content]
	if was && before.at > out.asOf {
		return nil, no(cMismatch)
	}
	m.submissions++
	s.sent, mine.n, all.forms = s.sent+1, mine.n+1, all.forms+1
	mine.what[out.content] = sentOnce{wasUnknown, m.submissions}
	at := m.submissions
	return func(sent string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		last := mine.what[out.content].at == at // or the same was sent once more meanwhile, and it is written down for that one
		switch {
		case sent == wire.SentYes && last:
			mine.what[out.content] = sentOnce{wasAnswered, at}
		case sent == wire.SentNo:
			s.sent, mine.n, all.forms = s.sent-1, mine.n-1, all.forms-1
			if last && was {
				mine.what[out.content] = before
			} else if last {
				delete(mine.what, out.content)
			}
		}
	}, nil
}

func (d *day) formsOf(who owner) *ledger {
	l := d.forms[who]
	if l == nil {
		l = &ledger{what: map[string]sentOnce{}}
		d.forms[who] = l
	}
	return l
}
