// Package manager is the session manager of layer 2 (batch L2-3a; platform design docs/adr/browser-layer2-design.md 8a, ADR-0001 D27
// to D33): the MCP server through which an agent browses. It has the table of sessions, the quotas and budgets, the key of the
// egress proxy's session admin and the key that signs the messages to the session pods, and it writes the text the model reads.
//
// It runs nothing that comes from outside, and it is the most trusted of the three pieces. So whatever reaches it is taken as
// hostile: the arguments of a tool, which a model wrote that has read a page, and the answers of a pod, whose browser may have
// been taken over. A mistake in here must end one session at most: if this process goes down, the quotas are forgotten.
package manager

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"idp-browser/internal/addr"
	"idp-browser/internal/confirm"
	"idp-browser/internal/mcp"
	wire "idp-browser/internal/sessionwire"
)

// Limits are what one session may do. The defaults are the platform design's (sections 2 and 8a).
type Limits struct {
	Life, Idle time.Duration
	// Actions are the page-visible ones (follow, scroll, back) that one confirmation of the member covers, Bits what they may tell the page
	// together: a follow says which of the links it was, the other two that they happened (T3).
	Actions, Bits int
	Calls         int // of tools, in the whole session
}

// DefaultLimits: the member's confirmation covers about 29 bytes.
var DefaultLimits = Limits{Life: 60 * time.Minute, Idle: 10 * time.Minute, Actions: 30, Bits: 240, Calls: 200}

// idle is how long a session is left alone before it ends. A member who has a form to confirm reads it, and may ask somebody.
func (l Limits) idle(form bool) time.Duration {
	if form {
		return max(l.Idle, formIdle)
	}
	return l.Idle
}

const (
	// formIdle is Limits.Idle of a session in which a form waits for the member.
	formIdle = 20 * time.Minute
	// formTakes is how much of its life a session has to have left for that.
	formTakes = 16 * time.Minute

	// actionTime is what a pod may spend on one action: less than the window (proxy.MaxWindow), which is open longer than that.
	actionTime = 25 * time.Second
	// heldFor is how long after its last use a session is not given up for another one of the same member: a second conversation
	// does not push out the first.
	heldFor = 2 * time.Minute
	// maxClaims is how many pods one browser_open tries.
	maxClaims = 3
	// goneFor is how long an ended session is remembered, so that its owner is told that it ended.
	goneFor = 2 * time.Hour
)

// Config is what the manager is started with.
type Config struct {
	Log     *slog.Logger
	Tenants *Tenants // nil enables nobody
	Pods    Pods
	Signer  *wire.Signer // of the messages to the pods

	ProxyAdmin    string // the URL of the proxy's admin port, http://host:3129
	ProxyAdminKey []byte // the SESSION admin key, which only this process has
	Proxy         string // the proxy's host:port as the pods reach it

	TagKey []byte // of the hashes that stand for sessions, tenants and members in the logs
	Limits Limits // zero fields: DefaultLimits
	// CallTime is how long after its start a call may still begin something. The gateway and the caller wait for a minute.
	CallTime time.Duration

	Ports       []int           // the ports an address may name (default 80, 443): the list of the proxy and of the pods
	TestOrigins map[string]bool // for tests only, as in the other binaries
}

// owner is whose a session is: two fields, compared as two.
type owner struct{ tenant, member string }

// session is one browsing session. Who has set busy owns it: only that goroutine uses what is below the line. What is above is
// guarded by Manager.mu.
type session struct {
	id         string // what the model has. Nothing else outside this process is told it
	tag        string // what stands for it in the logs, here and at the proxy
	owner      owner
	born, used time.Time
	busy, over bool // over: it is being ended, and nothing is relayed any more
	calls      int
	sent       int    // forms
	waits      bool   // for the member, who has a form to confirm
	handed     bool   // the pod was given what a member has written
	pod        Pod    // of its lease, for those who do not own the session
	lost       string // why it cannot go on with that pod (podGone, Stranger): it ends as soon as nobody uses it

	policy Policy
	lease  *lease // nil: it has no pod
	// sites are where the pod may be: the site the member confirmed last, and after a navigation that failed the one before too,
	// which the member confirmed as well. at and host are of the page the pod showed last.
	sites         []string
	at, host      string
	actions, bits int // used up since the member's last confirmation
	shown         *snapshot
	forms         map[string]*read // of the page that is open, by their numbers
	been          map[string]bool  // the sites it was ever told to go to, whatever came of that: nothing is taken out
	after         bool             // a form was sent with a POST, or may have been
}

// lease is one pod for one session: the pod, the registration at the proxy that was made for it, and what the session is called
// between this process and the pod. Every attempt to claim a pod has a lease of its own, because a pod that was sent a claim has
// read the credential in it, whatever it answers.
type lease struct {
	pod                          Pod
	session, registration, token string
	registered                   bool // the proxy has the registration
	told                         bool // the pod was sent the claim
	taken                        bool // and said that somebody had claimed it before
	loaded                       bool // a window was open, or may have been
}

// drop forgets the pod of s. Manager.mu held.
func (s *session) drop() { s.lease, s.pod, s.lost = nil, Pod{}, "" }

// Manager holds the sessions. Its state is in memory: a restart ends every session and forgets the quotas (platform design 8.3).
type Manager struct {
	cfg     Config
	log     *slog.Logger
	proxy   *egress
	cluster *Cluster // cfg.Pods, when they are on Kubernetes
	count   counters
	now     func() time.Time                                                      // the clock, for tests
	sleep   func(ctx context.Context, d time.Duration) error                      // waits, for tests
	resolve func(ctx context.Context, network, host string) ([]netip.Addr, error) // names, for tests
	wait    patience

	mu       sync.Mutex
	closing  bool
	sessions map[string]*session
	gone     map[string]departed
	used     map[string]fate // the pods that were chosen, by identity, for good
	next     map[place]time.Time
	today    day
	// submissions is how many forms were sent since the start: a clock that does not stand still and does not go back.
	submissions uint64
	beside      sync.WaitGroup // replaced sessions that are being ended; added to under mu, and not once closing is set
}

// MinCallTime is the least Config.CallTime: all that opening an address can wait for.
var MinCallTime = usual.forOpen()

type departed struct {
	owner owner
	at    time.Time
}

// place is one site as one tenant visits it. Another tenant's visits are not in it: the wait would tell of them.
type place struct{ tenant, site string }

// day is what was used in one UTC day.
type day struct {
	date   string
	member map[owner]int
	tenant map[string]*tally
	forms  map[owner]*ledger
}

type tally struct {
	sessions int
	bytes    int64
	forms    int
}

// New checks the configuration. Run has to be called too, or nothing ends the sessions that are left alone.
func New(cfg Config) (*Manager, error) {
	l, d := &cfg.Limits, DefaultLimits
	if l.Life == 0 {
		l.Life = d.Life
	}
	if l.Idle == 0 {
		l.Idle = d.Idle
	}
	if l.Actions == 0 {
		l.Actions = d.Actions
	}
	if l.Bits == 0 {
		l.Bits = d.Bits
	}
	if l.Calls == 0 {
		l.Calls = d.Calls
	}
	if cfg.CallTime == 0 {
		cfg.CallTime = 50 * time.Second
	}
	_, _, perr := net.SplitHostPort(cfg.Proxy)
	admin, aerr := url.Parse(cfg.ProxyAdmin)
	switch {
	case cfg.Pods == nil:
		return nil, errors.New("no session pods")
	case cfg.Signer == nil:
		return nil, errors.New("no key to sign the messages to the session pods")
	case perr != nil:
		return nil, fmt.Errorf("the proxy %q is not host:port", cfg.Proxy)
	case aerr != nil || admin.Scheme != "http" || admin.Host == "" || strings.Trim(admin.Path, "/") != "":
		return nil, fmt.Errorf("the proxy's admin %q is not http://host:port", cfg.ProxyAdmin)
	case len(cfg.ProxyAdminKey) < 32:
		return nil, errors.New("the proxy's session admin key must hold at least 32 bytes")
	case len(cfg.TagKey) < 32:
		return nil, errors.New("the key of the hashes must hold at least 32 bytes")
	case l.Life < time.Second || l.Life > time.Hour || l.Idle < time.Second || l.Idle > time.Hour:
		return nil, errors.New("the life and the idle time of a session are from one second to one hour")
	case cfg.CallTime < MinCallTime:
		return nil, fmt.Errorf("a call needs %s to open an address, not %s", MinCallTime, cfg.CallTime)
	case l.Actions < 0 || l.Actions > d.Actions || l.Bits < 0 || l.Bits > d.Bits || l.Calls < 0:
		return nil, errors.New("the budget of a confirmation can be made smaller, not larger")
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	cluster, _ := cfg.Pods.(*Cluster)
	return &Manager{cfg: cfg, log: cfg.Log, cluster: cluster, resolve: net.DefaultResolver.LookupNetIP, proxy: &egress{base: "http://" + admin.Host, key: string(cfg.ProxyAdminKey), time: usual.proxy}, now: time.Now, sleep: sleep, wait: usual,
		sessions: map[string]*session{}, gone: map[string]departed{}, used: map[string]fate{}, next: map[place]time.Time{}}, nil
}

// sleep waits for d, or until the caller has gone; that it has gone counts also when there is nothing to wait for.
func sleep(ctx context.Context, d time.Duration) error {
	if d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

// call is one tools/call under way: who waits for it, and when it has to be over. What it has begun is always finished, the window
// closed and a session that did not come to be ended; but nothing new begins when nobody waits any more, or when there is not
// the time for it: an address the member confirmed would be loaded for no one, and a link that works once would be spent.
type call struct {
	ctx context.Context
	end time.Time
}

// begins says whether c may still begin something that takes d. late is what the caller is told when the time is too short.
func (m *Manager) begins(c call, d time.Duration, late code) error {
	switch {
	case c.ctx.Err() != nil:
		return &failure{code: cInternal, why: "the caller has gone"}
	case c.end.Sub(m.now()) < d:
		return &failure{code: late, why: "too little is left of the time of the call"}
	}
	return nil
}

// Handler is the MCP endpoint. There is none without a verifier: an unsigned caller is nobody.
func (m *Manager) Handler(callers *mcp.CallerVerifier, version string) (http.Handler, error) {
	s, err := mcp.New("idp-browser-sessions", version, instructions, m.tools(), callers)
	if err != nil {
		return nil, err
	}
	s.Log = m.log
	return s, nil
}

// tag is what stands for something in a log line: a keyed hash, of parts that cannot run into each other.
func (m *Manager) tag(kind string, parts ...string) string {
	h := hmac.New(sha256.New, m.cfg.TagKey)
	for _, p := range append([]string{kind}, parts...) {
		_ = binary.Write(h, binary.BigEndian, uint64(len(p)))
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// random is n random bytes in hex.
func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // it does not fail: the program ends instead
	return hex.EncodeToString(b)
}

// destination is an address that a tool was given and the member has confirmed.
type destination struct{ url, host, site string }

// destination judges an address before a session is spent on it: its form (the rule is the pod's too, internal/confirm), whether it
// is one that may be opened at all, and the tenant's list. What is sent to the pod is what was judged.
func (m *Manager) destination(raw string, p Policy) (destination, error) {
	t, not := confirm.Typed(raw, m.addresses())
	switch {
	case not != nil && not.Place:
		return destination{}, no(cNotAllowed)
	case not != nil:
		return destination{}, &failure{code: cBadAddress, address: showAddress(not.Form)}
	}
	d := destination{url: t.URL(), host: t.Host, site: confirm.SiteOf(t.Address)}
	key := t.Host
	if t.IP.IsValid() {
		key = t.IP.Unmap().String() // as the proxy's lists have it
	}
	if p.deny.Match(key) {
		return d, no(cDenied)
	}
	return d, nil
}

func (m *Manager) addresses() addr.Options {
	return addr.Options{TestOrigins: m.cfg.TestOrigins, Ports: m.cfg.Ports}
}

// pods lists the pods, asks each what state it is in, and keeps the gauge. A pod is who the list says it is: one that calls itself
// something else is not used, nor is an identity that is in the list twice, because one of the two is a lie.
func (m *Manager) pods(ctx context.Context) []Pod {
	asked, done := context.WithTimeout(ctx, m.wait.list)
	defer done()
	list, err := m.cfg.Pods.List(asked)
	if errors.Is(err, errBefore) {
		m.log.Info("no session pod is given out yet", "why", err)
	} else if err != nil {
		m.apiFailed("the session pods cannot be listed", err)
	}
	if err != nil {
		m.count.pods(nil)
		return nil
	}
	list = slices.Clone(list)
	times := map[string]int{}
	for _, p := range list {
		times[p.ID]++
	}
	ctx, cancel := context.WithTimeout(ctx, m.wait.identity)
	defer cancel()
	together(len(list), func(i int) {
		p := &list[i]
		switch {
		case p.ID == "":
			p.State = Silent
		case times[p.ID] > 1:
			p.State = Twice
		default:
			says := Identify(ctx, p.Addr)
			if p.State = says.State; says.State != Silent && says.ID != p.ID {
				p.State = Stranger
			}
		}
	})
	for _, p := range list {
		if p.State == Twice || p.State == Stranger {
			m.count.add("pods_refused_total", "reason", p.State)
			m.log.Error("a session pod is not used", "pod", p.ID, "addr", p.Addr, "reason", p.State)
		}
		if p.State == Stranger && m.cluster != nil {
			m.distrust(p.ID)
		}
	}
	m.count.pods(list)
	return list
}

// distrust is about a pod that says it is another than the API says: the pod is what is wrong, and it is deleted (tidy). A session that
// has it ends before that, in order: its registration at the proxy would outlive it.
func (m *Manager) distrust(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.pod.ID == id {
			s.lost = Stranger
			return
		}
	}
	m.used[id] = stranger
}

// pick gives s a pod that says it is fresh and that was never chosen before, and marks it as used: its word that it is fresh again
// counts for nothing. mu held.
func (m *Manager) pick(s *session, pods []Pod) bool {
	for _, p := range pods {
		if p.State == wire.Fresh && p.ID != "" && m.used[p.ID] == "" && !m.closing && m.vacate(p.Addr) {
			m.used[p.ID] = inUse
			s.lease, s.pod = &lease{pod: p, session: random(16), registration: random(16), token: random(32)}, p
			return true
		}
	}
	return false
}

// vacate makes sure that an address belongs to one session, before another one gets the pod that is there now: the pod that a session had
// there before is gone, whether a list has said so yet or not. That session ends, and nothing is sent there for it from here on. While a
// call of it is under way something may be, and the address is not free. mu held.
func (m *Manager) vacate(addr string) bool {
	var there []*session
	for _, s := range m.sessions {
		if s.pod.Addr == addr {
			if s.busy {
				return false
			}
			there = append(there, s)
		}
	}
	for _, s := range there {
		s.lost = podGone
		m.endBeside(s, podGone)
	}
	return true
}

// room says what stands in the way of a session of who, as far as that is known without asking a pod. victim is a session of the
// same member that nobody uses any more and that would have to go; others are the tenant's sessions besides that one. instead, if it is still
// there, is the one that goes, whatever the member's limit and whenever it was used. mu held.
func (m *Manager) room(who owner, p Policy, instead *session) (victim *session, others int, err error) {
	now := m.now()
	d := m.usage(now)
	t := d.of(who.tenant)
	switch {
	case m.closing:
		return nil, 0, no(cProxy)
	case d.member[who] >= p.MemberDaily, t.sessions >= p.Daily, t.bytes >= p.DailyBytes:
		return nil, 0, no(cQuota)
	}
	mine := 0
	for _, x := range m.sessions {
		if x.owner.tenant == who.tenant {
			others++
		}
		if x.owner == who && !x.over {
			mine++
			if victim == nil || x.used.Before(victim.used) {
				victim = x
			}
		}
	}
	if instead != nil && m.sessions[instead.id] == instead && !instead.over {
		if instead.busy {
			return nil, 0, no(cBusy)
		}
		return instead, others - 1, nil
	}
	if mine < p.MemberConcurrent {
		victim = nil
	} else if victim.busy || now.Sub(victim.used) < heldFor {
		return nil, 0, no(cBusy)
	} else {
		others--
	}
	return victim, others, nil
}

// admit makes room for a session of who, or says why there is none. The session is counted, and busy until leave.
func (m *Manager) admit(who owner, p Policy, pods []Pod, instead *session) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	victim, others, err := m.room(who, p, instead)
	if err != nil {
		return nil, err
	}
	most := p.Concurrent
	if most < 0 {
		most = max(1, len(pods)-1) // one tenant does not take them all
	}
	if others >= most {
		return nil, &failure{code: cCapacity, why: "the tenant has as many sessions as it may"}
	}
	now, id := m.now(), random(16)
	s := &session{id: id, tag: m.tag("session", id), owner: who, policy: p, born: now, used: now, busy: true, calls: 1}
	if !m.pick(s, pods) {
		return nil, &failure{code: cCapacity, why: "no fresh pod"}
	}
	if victim != nil && !victim.busy { // or it ends already, because its pod is gone (vacate)
		m.endBeside(victim, "replaced")
	}
	d := m.usage(now)
	d.member[who]++
	d.of(who.tenant).sessions++
	m.sessions[id] = s
	return s, nil
}

// usage is the count of the day of now. mu held.
func (m *Manager) usage(now time.Time) *day {
	if date := now.UTC().Format(time.DateOnly); m.today.date != date {
		m.today = day{date: date, member: map[owner]int{}, tenant: map[string]*tally{}, forms: map[owner]*ledger{}}
	}
	return &m.today
}

func (d *day) of(tenant string) *tally {
	t := d.tenant[tenant]
	if t == nil {
		t = &tally{}
		d.tenant[tenant] = t
	}
	return t
}

// uncount takes back the count of a session that never came to be.
func (m *Manager) uncount(s *session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.usage(m.now()); d.member[s.owner] > 0 && d.of(s.owner.tenant).sessions > 0 { // not across midnight
		d.member[s.owner]--
		d.of(s.owner.tenant).sessions--
	}
}

// claim gets s its pod: the registration at the proxy, then the claim. A pod that does not take it is not asked again, and the next
// one gets a registration of its own.
func (m *Manager) claim(c call, s *session, pods []Pod) error {
	for try := 1; ; try++ {
		l := s.lease
		var proxy string
		err := m.begins(c, m.wait.forClaim(), cCapacity)
		if err == nil {
			if proxy, err = m.proxyAddress(c.ctx); err != nil {
				err = &failure{code: cProxy, over: true, why: "where the proxy is: " + err.Error()}
			}
		}
		if err == nil {
			if err = m.proxy.register(c.ctx, l, m.cfg.Limits.Life, s.tag, m.tag("tenant", s.owner.tenant), s.policy.DenyHosts); err != nil {
				_, _ = m.proxy.finish(c.ctx, l) // it may be there all the same
				err = &failure{code: cProxy, over: true, why: "no registration: " + err.Error()}
			}
		}
		if err != nil {
			m.mu.Lock()
			s.drop()
			delete(m.used, l.pod.ID) // it knows of nothing
			m.mu.Unlock()
			return err
		}
		l.registered, l.told = true, true
		idle := min(m.cfg.Limits.idle(s.policy.Forms)+2*time.Minute, time.Hour) // this process ends an idle session; the pod does when there is no such process any more
		var st wire.Status
		err = m.tell(c.ctx, l, wire.PathClaim, wire.Claim{Proxy: proxy, Registration: l.registration, Token: l.token,
			LifeMs: m.cfg.Limits.Life.Milliseconds(), IdleMs: idle.Milliseconds(), ActionMs: actionTime.Milliseconds()}, &st, m.wait.claim)
		if err == nil && st.Pod == l.pod.ID && st.State == wire.Claimed {
			m.count.add("claims_total", "outcome", "ok")
			return nil
		}
		outcome := "failed"
		if err != nil && asFailure(err).taken { // there is a second manager, or the pod lies: an alert looks at the count
			outcome, l.taken = string(wire.AlreadyClaimed), true
			m.count.add("already_claimed_total")
		}
		m.count.add("claims_total", "outcome", outcome)
		m.log.Error("a session pod was not claimed", "pod", l.pod.ID, "addr", l.pod.Addr, "outcome", outcome, "err", err)
		m.release(s)
		m.mu.Lock()
		s.drop()
		ok := try < maxClaims && m.pick(s, pods)
		m.mu.Unlock()
		if !ok {
			return &failure{code: cCapacity, over: true, why: "no pod took the claim"}
		}
	}
}

// release gives the lease of s back and returns the bytes that were used with it. The order: the proxy first, so that whatever the pod does
// from then on reaches nobody; then the pod is told to close; then it is taken away. Each step is made whatever became of the one
// before it, a mistake of this program included. When the pod is gone there is nobody to tell and nothing to take away.
func (m *Manager) release(s *session) (bytes int64) {
	l := s.lease
	if l == nil {
		return 0
	}
	m.mu.Lock()
	lost := s.lost
	m.mu.Unlock()
	ctx := context.Background()
	if l.loaded {
		bytes = sessionBytes // the most it can have been, unless the proxy says what it was
	}
	if l.registered {
		m.guard("finish", func() {
			u, err := m.proxy.finish(ctx, l)
			var known refusedByProxy
			if err != nil && !errors.As(err, &known) {
				u, err = m.proxy.finish(ctx, l)
			}
			if err != nil {
				m.log.Error("the proxy does not say what a session used", "registration", l.registration, "err", err)
				return
			}
			bytes = u.BytesIn + u.BytesOut
		})
	}
	if l.told && !l.taken && lost != podGone { // a pod that is somebody else's does not listen to this session
		m.guard("close", func() {
			var st wire.Status
			if err := m.tell(ctx, l, wire.PathClose, wire.Empty{}, &st, m.wait.close); err != nil {
				m.log.Info("a session pod did not close", "pod", l.pod.ID, "err", err)
			}
		})
	}
	became := usedUp
	if lost == Stranger {
		became = stranger
	}
	if l.told && lost != podGone {
		m.guard("retire", func() {
			late, done := context.WithTimeout(ctx, m.wait.retire)
			defer done()
			if err := m.cfg.Pods.Retire(late, l.pod); err != nil {
				m.apiFailed("a session pod was not taken away", err, "pod", l.pod.ID)
			} else if m.cluster != nil {
				m.deleted(l.pod, string(became))
			}
		})
	}
	m.mu.Lock()
	m.used[l.pod.ID] = became // from here on tidy deletes it, if it is still there
	m.mu.Unlock()
	return bytes
}

// end ends a session, once: nothing is relayed any more, its lease is given back, and it is forgotten. The caller has set busy.
func (m *Manager) end(s *session, why string) {
	m.mu.Lock()
	if s.over {
		m.mu.Unlock()
		return
	}
	s.over = true
	m.mu.Unlock()
	bytes := m.release(s)
	m.mu.Lock()
	now := m.now()
	m.usage(now).of(s.owner.tenant).bytes += bytes
	delete(m.sessions, s.id)
	m.gone[s.id] = departed{s.owner, now}
	calls, lived := s.calls, now.Sub(s.born)
	m.mu.Unlock()
	m.count.add("ended_total", "why", why)
	m.log.Info("session ended", "session", s.tag, "tenant", s.owner.tenant, "why", why, "calls", calls, "seconds", int(lived.Seconds()), "bytes", bytes)
}

// endBeside ends a session that nobody uses beside the call that needs its place or its address. The new session does not use its pod, and
// a pod that is slow to close is not to take the time from the claim: the member's confirmation would be spent, and both sessions gone. mu
// held, and closing not set.
func (m *Manager) endBeside(s *session, why string) {
	s.busy = true
	m.beside.Add(1)
	go func() {
		defer m.beside.Done()
		m.guard("end", func() { m.end(s, why) })
	}()
}

// enter gives the session id to a call of who. over says why a session that is there has to be ended instead: the caller does that.
// Of a session that is somebody else's nothing is said but that there is none. last: the call ends the session anyway.
func (m *Manager) enter(who owner, id string, last bool) (s *session, over string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s = m.sessions[id]
	if s == nil || s.owner != who {
		if g, ok := m.gone[id]; ok && g.owner == who {
			return nil, "", no(cEnded)
		}
		return nil, "", no(cNoSession)
	}
	switch {
	case s.over:
		return nil, "", no(cEnded)
	case s.busy:
		return nil, "", no(cBusy)
	}
	s.busy = true
	if over = m.expired(s, m.now()); over != "" {
		return s, over, no(cEnded)
	}
	if s.calls >= m.cfg.Limits.Calls && !last {
		return s, "calls", no(cCalls)
	}
	s.calls++
	return s, "", nil
}

// expired says why s has to end: its pod is lost, or one of its clocks has run out. mu held.
func (m *Manager) expired(s *session, now time.Time) string {
	switch {
	case s.lost != "":
		return s.lost
	case now.Sub(s.born) >= m.cfg.Limits.Life:
		return "life"
	case now.Sub(s.used) >= m.cfg.Limits.idle(s.waits):
		return "idle"
	}
	return ""
}

func (m *Manager) leave(s *session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.busy, s.used, s.waits = false, m.now(), false
	for _, f := range s.forms {
		s.waits = s.waits || f.given != nil
	}
}

// pace waits until the tenant may load from a site again. Who comes meanwhile waits behind. A wait after which the call would have no
// time for its action is not begun.
func (m *Manager) pace(c call, s *session, site string, late code) error {
	k := place{s.owner.tenant, site}
	m.mu.Lock()
	now := m.now()
	for p, at := range m.next {
		if !at.After(now) {
			delete(m.next, p)
		}
	}
	at := now
	if n, ok := m.next[k]; ok {
		at = n
	}
	err := m.begins(c, at.Sub(now)+m.wait.forAction(), late)
	if err == nil {
		m.next[k] = at.Add(s.policy.Interval)
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if m.sleep(c.ctx, at.Sub(now)) != nil {
		return &failure{code: cInternal, why: "the caller has gone"}
	}
	return m.begins(c, m.wait.forAction(), late)
}

// overAtProxy are the codes of the proxy that are about the session: its life or its data are used up, or the proxy has been started
// again and does not know it. Any other is a mistake, of this program or of who has set the two up.
var overAtProxy = map[refusedByProxy]bool{"expired": true, "limit_session_requests": true, "limit_session_bytes": true, "no_such_session": true}

// load sends the pod a message that loads something from site, with the session's window at the proxy open for as long as that
// takes. The window is closed when the pod has answered and when it has not, whatever comes in between. The page has to be on one
// of the sites of ok.
func (m *Manager) load(c call, s *session, path string, in any, newPage bool, site string, ok []string) (p *wire.Page, err error) {
	told := false
	defer func() {
		if err != nil && !told { // the pod has not heard of it
			f := *asFailure(err)
			f.sent = onlyFor(path, wire.SentNo)
			err = &f
		}
	}()
	late := cBusy
	if path == wire.PathOpen {
		late = cCapacity
	}
	if err := m.pace(c, s, site, late); err != nil {
		return nil, err
	}
	l := s.lease
	if s.been == nil {
		s.been = map[string]bool{}
	}
	s.been[site] = true
	if err := m.proxy.openWindow(c.ctx, l, newPage); err != nil {
		var known refusedByProxy
		switch {
		case !errors.As(err, &known): // it may be open all the same
			l.loaded = true
			_ = m.proxy.closeWindow(c.ctx, l)
		case overAtProxy[known]:
			return nil, &failure{code: cEnded, over: true, why: "no window: " + string(known)}
		}
		return nil, &failure{code: cProxy, over: true, why: "no window: " + err.Error()}
	}
	l.loaded = true
	m.count.add("windows_opened_total")
	defer func() {
		if cerr := m.proxy.closeWindow(c.ctx, l); cerr != nil {
			p, err = nil, &failure{code: cProxy, over: true, why: "the window was not closed: " + cerr.Error()}
		}
	}()
	if told = true; newPage {
		s.forms = nil // their page is left
	}
	if path == wire.PathSubmit {
		s.shown = nil
		m.mu.Lock()
		s.handed = true
		m.mu.Unlock()
	}
	p = &wire.Page{}
	if err := m.tell(c.ctx, l, path, in, p, m.wait.answer); err != nil {
		return nil, err
	}
	return p, m.checkPage(s, p, ok)
}

var roles = map[string]bool{"heading": true, "text": true, "link": true, "button": true, "input": true, "image": true, "frame": true}

// checkPage says whether a pod's page is one that a pod in order can have sent, from one of the sites in ok: the model reads it, and
// the member a citation, under the address it gives. What is not strings is believed after this; what is a string of the page never
// is (text.go).
func (m *Manager) checkPage(s *session, p *wire.Page, ok []string) error {
	bad := func(what string) error { return &failure{code: cPodFailed, over: true, why: "a page with " + what} }
	at, err := m.pageAddress(p.URL)
	switch {
	case err != nil:
		return bad("an address that is none")
	case !slices.Contains(ok, confirm.SiteOf(at)):
		return bad("an address outside the confirmed site")
	case p.Generation < 1:
		return bad("no generation")
	case p.Refs < 0 || p.Refs > wire.MaxRefs:
		return bad("too many refs")
	}
	forms := 0
	for _, it := range p.Items {
		if it.Role == "form" { // beside the others; only a tenant with forms is told of it (writing)
			if !formShape.MatchString(it.Ref) || it.Fields < 0 {
				return bad("a form that is none")
			}
			forms++
			continue
		}
		if !roles[it.Role] {
			return bad("an item of no known kind")
		}
		if it.Ref != "" && (it.Role != "link" || refNumber(it.Ref) < 1 || refNumber(it.Ref) > p.Refs) {
			return bad("a ref that is none")
		}
	}
	if forms > wire.MaxForms || len(p.Items)-forms > wire.MaxItems {
		return bad("too many items")
	}
	s.host, s.at = at.Host, confirm.SiteOf(at)
	return nil
}

// pageAddress reads an address a pod gives, if it is one that a page can have.
func (m *Manager) pageAddress(raw string) (addr.Address, error) {
	t, err := confirm.Parse(raw, m.addresses())
	if err == nil && !printable(raw) {
		err = addr.ErrRefused
	}
	return t.Address, err
}

// guard runs f and keeps a panic in it from ending the process.
func (m *Manager) guard(what string, f func()) {
	defer func() {
		if r := recover(); r != nil {
			m.panicked(what, r)
		}
	}()
	f()
}

// panicked logs a mistake of this program: where, and what only if the runtime says it, because the value of another panic could
// hold words of a page.
func (m *Manager) panicked(what string, r any) {
	m.count.add("panics_total")
	stack := debug.Stack()
	for other, ok := r.(*relayed); ok; other, ok = r.(*relayed) {
		r, stack = other.value, other.stack
	}
	say := fmt.Sprintf("%T", r)
	if e, ok := r.(runtime.Error); ok {
		say = e.Error()
	}
	m.log.Error("a panic", "in", what, "panic", say, "stack", string(stack))
}

// Run ends the sessions whose time is over, and takes away the pods that no session may use, until ctx is done.
func (m *Manager) Run(ctx context.Context) {
	if m.cluster != nil {
		go m.keep(ctx) // on its own: an API that does not answer does not keep a session alive
	}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for n := 0; ; n++ {
		if n%3 == 0 {
			m.guard("pods", func() { m.pods(ctx) })
		}
		m.guard("reap", m.reap)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// reap ends every session that nobody uses and whose life or idle time is over, or whose pod is lost.
func (m *Manager) reap() {
	m.endAll(m.expired)
}

// Close ends every session. A call that is still under way keeps its own: the pod notices that nobody speaks to it any more.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	m.mu.Unlock()
	m.endAll(func(*session, time.Time) string { return "stopped" })
	m.beside.Wait()
}

// endAll ends the sessions that nobody uses and for which why gives a reason, side by side, because a pod may take its time to close.
func (m *Manager) endAll(why func(*session, time.Time) string) {
	m.mu.Lock()
	now := m.now()
	ends := map[*session]string{}
	for _, s := range m.sessions {
		if s.busy {
			continue
		}
		if w := why(s, now); w != "" {
			s.busy = true
			ends[s] = w
		}
	}
	for id, g := range m.gone {
		if now.Sub(g.at) > goneFor {
			delete(m.gone, id)
		}
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for s, w := range ends {
		wg.Go(func() { m.guard("end", func() { m.end(s, w) }) })
	}
	wg.Wait()
}

// Ready says why no session can be opened, in words that can be shown: the pods of before are still there, the cluster API does not answer,
// or the proxy's admin port does not. That there is no pod just now is no reason, and is said to who asks for one.
func (m *Manager) Ready(ctx context.Context) error {
	if m.cluster != nil {
		if err := m.cluster.ready(); err != nil {
			return err
		}
	}
	if m.proxy.healthy(ctx) != nil {
		return errors.New("the egress proxy's admin port does not answer")
	}
	return nil
}
