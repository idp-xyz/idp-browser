package proxy

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Sessions are the registrations of browsing sessions (layer 2, ADR-0001 D15 to D19). A render uses the network from its
// registration to its end and lives five minutes at most; a session lives up to an hour, in which its page is mostly just
// there, so it has two clocks: a LIFE, in which the registration exists, and a WINDOW of at most 30 seconds, which the
// session manager opens for one action that loads something and closes when the action is done. Outside its window a session
// reaches nothing, and what it had open is cut.
//
// The ceilings are constants: no setting and no registration raises them.
const (
	MaxSessionLife = 60 * time.Minute
	MaxWindow      = 30 * time.Second
	// MaxSessionConns are the requests one session may have under way at once (tunnels and plain requests, the same
	// count as MaxConns), MaxAllSessionConns those of all sessions together; the rest of the proxy's MaxConns is for renders.
	MaxSessionConns    = 32
	MaxAllSessionConns = 128

	maxSessionRequests = 5000      // tunnels and plain requests, all pages together: the proxy does not see the requests inside TLS
	maxSessionBytes    = 300 << 20 // both directions
	// sessionKept is how long a session that is over stays in memory: for whoever comes for its usage, and so that late
	// requests are counted on it instead of being logged one by one.
	sessionKept = 10 * time.Minute
)

// SessionError is a refusal of the session admin: one of a fixed set of codes, and the whole answer (admin.go).
type SessionError string

func (e SessionError) Error() string { return string(e) }

// SessionSpec is what a session is registered with.
type SessionSpec struct {
	Token string // 32 to 256 bytes
	Life  time.Duration
	// Session and Tenant are the tags of its audit lines: 16 to 64 lower-case hex digits, which the caller made by hashing.
	Session, Tenant string
	// Page is the budget of one page, the totals are of all of them; zero means the ceiling, and more than it is lowered.
	Page        Limits
	MaxRequests int
	MaxBytes    int64
	DenyHosts   []string // hosts it may not reach (ParseHosts), besides Sessions.Deny
}

// SessionUsage is what a session used, returned when it is ended. Limit is the first budget of a page that was hit.
type SessionUsage struct {
	Usage
	RefusedWhileClosed int64  `json:"refusedWhileClosed"`     // of Blocked: asked for outside a window
	SessionLimit       string `json:"sessionLimit,omitempty"` // the session's ceiling that ended it: requests or bytes
	Ended              string `json:"ended,omitempty"`        // why it was over before it was ended: expired, limit_session_requests, limit_session_bytes
}

type sessionBudget struct {
	page        Limits
	maxRequests int
	maxBytes    int64
}

// session is a registration. Everything after ctx is guarded by Sessions.mu.
type session struct {
	id, tag, tenant string
	tokenSum        [sha256.Size]byte
	deadline        time.Time
	budget          sessionBudget
	deny            *HostList
	ctx             context.Context // done when the session is over
	cancel          context.CancelCauseFunc
	stop            context.CancelFunc

	usage   SessionUsage
	endedAt time.Time // when usage.Ended was set
	taken   bool      // the usage was handed out: for the admin port the session is gone
	page    *page
	win     *window
	conns   int
	// the refusals that are not logged one by one: seen has the reasons that have had their line, held the count since
	seen map[string]bool
	held map[string]int64
}

// page is what the current page used. It outlives a window: only an opening that says "new page" starts another.
type page struct {
	requests int
	bytes    int64
	over     string // limit_page_requests or limit_page_bytes: no more requests until the next page
}

// window is one opening. Its context is done at its end, when it is closed, when its page is over its bytes and when the
// session is over: every tunnel, dial and lookup made in it hangs on that context and ends with it.
type window struct {
	end    time.Time
	ctx    context.Context
	cancel context.CancelCauseFunc
	stop   context.CancelFunc
	page   *page
}

// cut is the reason a window's context ended, as the audit has it.
type cut string

func (c cut) Error() string { return string(c) }

// Sessions holds the session registrations. All methods are safe for concurrent use.
type Sessions struct {
	Page  Limits    // the most one page may use (default DefaultLimits: what a render may)
	Deny  *HostList // hosts no session may reach
	Max   int       // live sessions (default 64)
	Audit Auditor   // receives the summaries; the lines of requests are the proxy's

	now  func() time.Time
	mu   sync.Mutex
	byID map[string]*session
	out  []Entry // summaries to write once mu is released
	// all sessions together
	conns                                   int
	opened, refusedClosed, ceilReq, ceilByt int64
}

// lock takes mu and applies the clocks; the function it returns releases mu and writes what there is to write.
func (g *Sessions) lock() (unlock func()) {
	g.mu.Lock()
	if g.byID == nil {
		g.byID = map[string]*session{}
		g.Page = g.Page.orDefault(DefaultLimits)
		if g.now == nil {
			g.now = time.Now
		}
		if g.Max == 0 {
			g.Max = 64
		}
		if g.Audit == nil {
			g.Audit = SlogAuditor{slog.Default()}
		}
	}
	g.sweep()
	return func() {
		out := g.out
		g.out = nil
		g.mu.Unlock()
		for _, e := range out {
			g.Audit.Audit(e)
		}
	}
}

// sweep applies the clocks: a life that is over ends its session, a window that is over is closed, and a session that has
// been over for sessionKept is forgotten. A session within its life stays, however long it has done nothing. mu held.
func (g *Sessions) sweep() {
	now := g.now()
	for id, s := range g.byID {
		if !now.Before(s.deadline) {
			g.end(s, "expired", s.deadline)
		}
		if s.win != nil && !now.Before(s.win.end) {
			s.shut("window_closed")
		}
		if s.usage.Ended != "" && now.Sub(s.endedAt) > sessionKept {
			g.flush(s)
			delete(g.byID, id)
		}
	}
}

// end makes s serve no more, for good; the first reason stays. mu held.
func (g *Sessions) end(s *session, why string, at time.Time) {
	if s.usage.Ended != "" {
		return
	}
	s.usage.Ended, s.endedAt = why, at
	s.shut(why)
	s.cancel(cut(why))
	s.stop()
	g.flush(s)
}

// shut closes the window, if one is open: its context ends, and with it what was made in it. mu held.
func (s *session) shut(why string) {
	if s.win != nil {
		s.win.cancel(cut(why))
		s.win.stop()
		s.win = nil
	}
}

// flush turns the counted refusals into one line per reason. mu held.
func (g *Sessions) flush(s *session) {
	var reasons []string
	for r := range s.held {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		g.out = append(g.out, Entry{Render: s.id, Session: s.tag, Tenant: s.tenant, Decision: "deny", Reason: r, Count: s.held[r]})
	}
	clear(s.held)
	clear(s.seen)
}

var (
	sessionIDShape = regexp.MustCompile(`^[0-9a-f]{32,64}$`)
	tagShape       = regexp.MustCompile(`^[0-9a-f]{16,64}$`)
)

// Register makes a session live for spec.Life, with its window closed. An id is used once: a session that is there cannot be
// registered again, so its life cannot be made longer than it was given.
func (g *Sessions) Register(id string, spec SessionSpec) error {
	switch p := spec.Page; {
	case !sessionIDShape.MatchString(id):
		return SessionError("bad_id")
	case len(spec.Token) < 32 || len(spec.Token) > 256:
		return SessionError("bad_token")
	case spec.Life <= 0 || spec.Life > MaxSessionLife:
		return SessionError("bad_lifetime")
	case p.MaxRequests < 0 || p.MaxBytes < 0 || p.MaxResponseBytes < 0 || spec.MaxRequests < 0 || spec.MaxBytes < 0:
		return SessionError("bad_limit")
	case !tagShape.MatchString(spec.Session) || !tagShape.MatchString(spec.Tenant):
		return SessionError("bad_tag")
	case len(spec.DenyHosts) > MaxDenyHosts:
		return SessionError("too_many_deny_hosts")
	}
	deny, err := ParseHosts(spec.DenyHosts)
	if err != nil {
		return SessionError("bad_deny_host")
	}
	b := sessionBudget{maxRequests: maxSessionRequests, maxBytes: maxSessionBytes}
	if spec.MaxRequests > 0 {
		b.maxRequests = min(spec.MaxRequests, b.maxRequests)
	}
	if spec.MaxBytes > 0 {
		b.maxBytes = min(spec.MaxBytes, b.maxBytes)
	}
	defer g.lock()()
	if g.byID[id] != nil {
		return SessionError("id_in_use")
	}
	if g.live() >= g.Max {
		return SessionError("too_many_sessions")
	}
	b.page = spec.Page.clamp(g.Page)
	s := &session{id: id, tag: spec.Session, tenant: spec.Tenant, tokenSum: sha256.Sum256([]byte(spec.Token)), deadline: g.now().Add(spec.Life),
		budget: b, deny: deny, page: &page{}, seen: map[string]bool{}, held: map[string]int64{}}
	base, cancel := context.WithCancelCause(context.Background())
	s.cancel = cancel
	s.ctx, s.stop = context.WithDeadlineCause(base, s.deadline, cut("expired"))
	context.AfterFunc(s.ctx, func() { g.lock()() }) // the end of the life is applied when it comes, not when somebody next calls
	g.byID[id] = s
	return nil
}

// find is the session for the admin port. mu held.
func (g *Sessions) find(id string) (*session, error) {
	if s := g.byID[id]; s != nil && !s.taken {
		return s, nil
	}
	return nil, SessionError("no_such_session")
}

// OpenWindow lets the session use the network for d, at most MaxWindow and never past its life. A window that is still open
// is closed first, with its tunnels: none goes from one window into the next. newPage starts the page budget afresh; without
// it the session goes on with what is left of the page's.
func (g *Sessions) OpenWindow(id string, d time.Duration, newPage bool) error {
	if d <= 0 || d > MaxWindow { // refused, not shortened: the caller would believe in a window that is no longer there
		return SessionError("bad_duration")
	}
	defer g.lock()()
	s, err := g.find(id)
	if err != nil {
		return err
	}
	if s.usage.Ended != "" {
		return SessionError(s.usage.Ended)
	}
	s.shut("window_closed")
	g.flush(s)
	if newPage {
		s.page = &page{}
	}
	w := &window{end: g.now().Add(d), page: s.page}
	base, cancel := context.WithCancelCause(s.ctx)
	w.cancel = cancel
	w.ctx, w.stop = context.WithDeadlineCause(base, w.end, cut("window_closed"))
	s.win = w
	g.opened++
	return nil
}

// CloseWindow ends the window now, with everything under way in it. A window that is closed already is closed.
func (g *Sessions) CloseWindow(id string) error {
	defer g.lock()()
	s, err := g.find(id)
	if err == nil {
		s.shut("window_closed")
	}
	return err
}

// Finish ends the session and returns what it used, once.
func (g *Sessions) Finish(id string) (SessionUsage, error) {
	defer g.lock()()
	s, err := g.find(id)
	if err != nil {
		return SessionUsage{}, err
	}
	u := s.usage // Ended as it was: this call is not a reason
	g.end(s, "expired", g.now())
	g.flush(s)
	s.taken = true
	return u, nil
}

// live is the number of sessions that are not over. mu held.
func (g *Sessions) live() (n int) {
	for _, s := range g.byID {
		if s.usage.Ended == "" {
			n++
		}
	}
	return n
}

// Live is the number of live sessions.
func (g *Sessions) Live() int {
	defer g.lock()()
	return g.live()
}

// lookup finds the session a credential names, one that is over too: its late requests are its own, and are counted on it.
// known says that the id is a session's, whatever the token.
func (g *Sessions) lookup(id string, token []byte) (s *session, known bool) {
	sum := sha256.Sum256(token)
	defer g.lock()()
	if s = g.byID[id]; s == nil {
		return nil, false
	}
	if subtle.ConstantTimeCompare(sum[:], s.tokenSum[:]) != 1 {
		return nil, true
	}
	return s, true
}

// admit lets one request of s through, or says why not. all is the most connections the sessions may have together. A
// request that is admitted holds a connection until release. One that is not costs the page nothing, so the page can go on
// asking for ever: such a refusal is counted, and logged (line) only when it is the first of its reason since the window
// opened. The refusals outside a window have no line of their own at all, only the summary.
func (g *Sessions) admit(s *session, all int) (v *visit, reason string, line bool) {
	defer g.lock()()
	b := s.budget
	switch {
	case s.usage.Ended != "":
		reason = s.usage.Ended
	case s.win == nil:
		reason = "window_closed"
	case s.page.over != "":
		reason = s.page.over
	case s.page.requests >= b.page.MaxRequests:
		s.pageOver("requests")
		reason = s.page.over
	case s.conns >= MaxSessionConns:
		reason = "limit_connections"
	case g.conns >= all:
		reason = "limit_all_connections"
	case s.usage.Requests >= b.maxRequests:
		g.ceiling(s, "requests")
		reason = s.usage.Ended
	default:
		s.page.requests++
		s.usage.Requests++
		s.conns++
		g.conns++
		return &visit{g: g, s: s, w: s.win}, "", false
	}
	s.usage.Blocked++
	if reason == "window_closed" {
		s.usage.RefusedWhileClosed++
		g.refusedClosed++
	} else if !s.seen[reason] {
		s.seen[reason] = true
		return nil, reason, true
	}
	s.held[reason]++
	return nil, reason, false
}

// pageOver marks the current page: it gets no more requests, and the session goes on. mu held.
func (s *session) pageOver(limit string) {
	s.page.over = "limit_page_" + limit
	s.limit(limit)
}

func (s *session) limit(l string) {
	if s.usage.Limit == "" {
		s.usage.Limit = l
	}
}

// ceiling ends the session: its total is used up. mu held.
func (g *Sessions) ceiling(s *session, limit string) {
	if s.usage.Ended != "" {
		return
	}
	s.usage.SessionLimit = limit
	if limit == "bytes" {
		g.ceilByt++
	} else {
		g.ceilReq++
	}
	g.end(s, "limit_session_"+limit, g.now())
}

// visit is one admitted request of a session: it belongs to the window it was made in and counts against that window's page.
type visit struct {
	g *Sessions
	s *session
	w *window
}

func (v *visit) context() context.Context { return v.w.ctx }
func (v *visit) maxResponse() int64       { return v.s.budget.page.MaxResponseBytes }
func (v *visit) mark(e *Entry)            { e.Render, e.Session, e.Tenant = v.s.id, v.s.tag, v.s.tenant }
func (v *visit) denies(host string) bool  { return v.g.Deny.Match(host) || v.s.deny.Match(host) }

// release gives the connection back.
func (v *visit) release() {
	defer v.g.lock()()
	v.s.conns--
	v.g.conns--
}

// addBytes counts n bytes and reports false when they are more than the session or the page may have: the first ends the
// session, the second the page, whose tunnels are cut.
func (v *visit) addBytes(n int, in bool) bool {
	defer v.g.lock()()
	s, p := v.s, v.w.page
	if in {
		s.usage.BytesIn += int64(n)
	} else {
		s.usage.BytesOut += int64(n)
	}
	p.bytes += int64(n)
	switch {
	case s.usage.BytesIn+s.usage.BytesOut > s.budget.maxBytes:
		v.g.ceiling(s, "bytes")
	case p.bytes > s.budget.page.MaxBytes:
		p.over = "limit_page_bytes"
		s.limit("bytes")
		v.w.cancel(cut(p.over))
	default:
		return true
	}
	return false
}

func (v *visit) setLimit(l string) {
	defer v.g.lock()()
	v.s.limit(l)
}

// cut is why the request was ended before it was done, "" when nothing ended it.
func (v *visit) cut() string {
	var c cut
	if errors.As(context.Cause(v.w.ctx), &c) {
		return string(c)
	}
	if !v.g.now().Before(v.w.end) { // a connection's own deadline can be a moment before the context's
		return "window_closed"
	}
	return ""
}

func (v *visit) refuse(host string, port int, reason string) {
	defer v.g.lock()()
	u := &v.s.usage
	u.Blocked++
	f := Refusal{Host: host, Port: port, Reason: reason}
	for _, x := range u.Refused {
		if x == f {
			return
		}
	}
	if len(u.Refused) < maxRefusals {
		u.Refused = append(u.Refused, f)
	}
}
