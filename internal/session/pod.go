// Package session is a session pod: one process with one headless Chromium for one browsing session, which does what the
// session manager tells it, step by step (layer 2, batch L2-2; platform design docs/adr/browser-layer2-design.md, ADR-0001 D20
// to D26). It reads pages: it opens an address a member has confirmed, says what is there, follows the links that were really
// there, goes back. It reads a form, and sends one that a member has filled in and agreed to (batch Wb-1, docs/adr/browser-forms-design.md there,
// D41): by a request of its own, not in the page. It does not click or type.
//
// The page is hostile, and so may be the model that has read it. What holds is that the browser goes to no address the model
// wrote unless the member confirmed it, and that everything else stays in the site the member confirmed (rule.go). What this
// process cannot hold is itself, once its browser has been taken over: that is what the pod, its network policy and the egress
// proxy are for.
package session

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"idp-browser/internal/authhop"
	"idp-browser/internal/render"
	wire "idp-browser/internal/sessionwire"
)

// Config is what a pod is started with. What belongs to a session comes with the claim.
type Config struct {
	PodID string // its identity: the UID of the Kubernetes pod, or a random one made at the start
	Key   ed25519.PublicKey

	// WritableDirs are all the directories that can be written to, ProfileDir among them. They have to be empty at the start.
	WritableDirs []string

	ChromePath string
	ProfileDir string // a tmpfs; it gets the mark of the claim (clean.go)
	NoSandbox  bool   // as layer 1: only where IsolatedBy says that the pod is the sandbox (render.Config.Validate)
	IsolatedBy string

	// MemoryMB is the most the browser's process tree may grow over what it had when the session was claimed (internal/render/mem.go).
	MemoryMB int
	Settle   time.Duration // the longest wait for a loaded page to go quiet
	Ports    []int         // the ports an address may name (default 80, 443): the proxy's list

	Log *slog.Logger

	// Acceptance and tests only. TestOrigins is the setting of the other binaries, and TestTrustSPKI has one of its own here; the others have none.
	TestOrigins      map[string]bool
	TestTrustSPKI    []string       // render.Config.TestTrustSPKI
	TestRoots        *x509.CertPool // for the fetch of robots.txt
	TestAllowWindows bool           // without --block-new-web-contents, so that the second line can be seen to hold
	TestArgs         []string       // more arguments for Chromium
}

// Pod is the one session. Its states follow each other and none comes back: fresh, claimed, ended.
type Pod struct {
	cfg    Config
	log    *slog.Logger
	verify *wire.Verifier
	b      *browser
	memory func(pid int) int64 // of the browser's process tree: render.TreeMemory

	act  atomic.Bool // an action is under way
	ctx  context.Context
	stop context.CancelFunc
	done chan struct{}

	mu      sync.Mutex
	state   string
	session string
	ended   string
	hop     *authhop.Hop
	idle    *time.Timer
	idleFor time.Duration
	limit   time.Duration // of one action
}

// Start starts the browser; the pod is fresh when it returns.
func Start(cfg Config) (*Pod, error) {
	switch {
	case cfg.PodID == "":
		return nil, errors.New("the pod has no identity")
	case len(cfg.Key) != ed25519.PublicKeySize:
		return nil, errors.New("no public key of the session manager")
	case cfg.ProfileDir == "":
		return nil, errors.New("no profile directory")
	case cfg.ChromePath == "":
		return nil, errors.New("no Chromium executable")
	case len(cfg.WritableDirs) == 0:
		return nil, errors.New("the writable directories are not named")
	}
	if err := CheckEmpty(append([]string{cfg.ProfileDir}, cfg.WritableDirs...)); err != nil { // the profile in any case: the mark is there
		return nil, fmt.Errorf("the pod is not clean and will not take a session: %w", err)
	}
	if err := render.CheckIsolation(cfg.NoSandbox, cfg.IsolatedBy); err != nil {
		return nil, err
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.MemoryMB == 0 {
		cfg.MemoryMB = 1536
	}
	if cfg.Settle == 0 {
		cfg.Settle = 5 * time.Second
	}
	p := &Pod{cfg: cfg, log: cfg.Log, verify: &wire.Verifier{Key: cfg.Key, Pod: cfg.PodID}, memory: render.TreeMemory, state: wire.Fresh, done: make(chan struct{})}
	p.ctx, p.stop = context.WithCancel(context.Background())
	b, err := startBrowser(&p.cfg, func() { p.End(wire.EndBrowser) })
	if err != nil {
		return nil, err
	}
	p.b = b
	go func() {
		select {
		case <-b.conn.Gone():
			p.End(wire.EndBrowser)
		case <-p.done:
		}
	}()
	return p, nil
}

// Done is closed when the session has ended and its browser is dead: the process has nothing left to do.
func (p *Pod) Done() <-chan struct{} { return p.done }

// Reason is why the session ended, empty while it has not.
func (p *Pod) Reason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ended
}

// End ends the session, once: the browser is killed and its files are gone when it returns.
func (p *Pod) End(why string) {
	p.mu.Lock()
	if p.state == wire.Ended {
		p.mu.Unlock()
		<-p.done
		return
	}
	p.state, p.ended = wire.Ended, why
	hop, idle := p.hop, p.idle
	p.mu.Unlock()
	p.log.Info("session ended", "why", why)
	p.stop()
	if idle != nil {
		idle.Stop()
	}
	p.b.kill()
	if hop != nil {
		hop.Close()
	}
	close(p.done)
}

// ServeHTTP is the pod's one port.
func (p *Pod) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == wire.PathIdentity && r.Method == http.MethodGet { // neither its name nor its state is a secret
		p.mu.Lock()
		id := wire.Identity{Pod: p.cfg.PodID, State: p.state}
		p.mu.Unlock()
		p.answer(w, http.StatusOK, id)
		return
	}
	start := time.Now()
	v, visible, begun, err := p.serve(r)
	code := wire.Code("ok")
	if err != nil {
		no := p.problem(err)
		no.PageVisible = visible
		if r.URL.Path == wire.PathSubmit && no.Sent == "" {
			no.Sent = unsaid(begun, no.Code)
		}
		code = no.Code
		p.answer(w, wire.HTTPStatus(no.Code), wire.Failure{Error: no})
	} else if !p.answer(w, http.StatusOK, v) {
		code = wire.TooLarge
		no := wire.Problem{Code: code, PageVisible: visible}
		if pg, ok := v.(*wire.Page); ok {
			no.Sent = pg.Sent
		}
		if r.URL.Path == wire.PathSubmit && no.Sent == "" {
			no.Sent = wire.SentUnknown
		}
		p.answer(w, wire.HTTPStatus(code), wire.Failure{Error: no})
	}
	path := r.URL.Path
	if _, known := messages[path]; !known {
		path = "other"
	}
	p.log.Info("message", "path", path, "code", code, "ms", time.Since(start).Milliseconds()) // never an address or a word of a page
}

// problem is what an error is on the wire.
func (p *Pod) problem(err error) wire.Problem {
	out := wire.Problem{Code: wire.PageStuck}
	var no *refusal
	var c wire.Code
	switch {
	case errors.As(err, &no):
		out = no.Problem
	case errors.As(err, &c):
		out.Code = c
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == wire.Ended && out.Code != wire.ClaimFailed && wire.HTTPStatus(out.Code) != http.StatusUnauthorized { // whatever it was doing, that is why it failed
		out = wire.Problem{Code: wire.SessionEnded, Ended: p.ended, Sent: out.Sent, Status: out.Status}
	}
	return out
}

// answer writes v, unless it is longer than any answer may be: then nothing is written.
func (p *Pod) answer(w http.ResponseWriter, status int, v any) bool {
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil || out.Len() > wire.MaxAnswer {
		p.log.Error("an answer that cannot be sent", "bytes", out.Len(), "err", err)
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(out.Bytes())
	return true
}

// message is how a message is read and done. The ones that load have the session's window at the proxy open, and the manager
// opens it before it sends them: a page that keeps trying to reach somebody has seen that, whatever becomes of the message.
type message struct {
	loads bool
	do    func(*Pod, wire.Claims, []byte) (any, error)
}

var messages = map[string]message{
	wire.PathClaim: {do: (*Pod).claim},
	wire.PathStatus: {do: func(p *Pod, _ wire.Claims, body []byte) (any, error) {
		return p.status(), wire.DecodeStrictly(body, &wire.Empty{})
	}},
	wire.PathClose: {do: func(p *Pod, _ wire.Claims, body []byte) (any, error) {
		if err := wire.DecodeStrictly(body, &wire.Empty{}); err != nil {
			return nil, err
		}
		p.End(wire.EndClosed)
		return p.status(), nil
	}},
	wire.PathOpen:     {true, action(true, (*Pod).navigate)},
	wire.PathNavigate: {true, action(true, (*Pod).navigate)},
	wire.PathFollow:   {true, action(true, (*Pod).follow)},
	wire.PathScroll:   {true, action(true, (*Pod).scroll)},
	wire.PathBack:     {true, action(true, (*Pod).back)},
	wire.PathSnapshot: {false, action(false, (*Pod).snapshot)},
	wire.PathLink:     {false, action(false, (*Pod).link)},
	wire.PathExtract:  {false, action(false, (*Pod).extract)},
	wire.PathForm:     {false, action(false, (*Pod).readForm)},
	wire.PathSubmit:   {true, action(true, (*Pod).submit)},
}

// serve checks the envelope and does what the message says. visible: the page could notice the message, whatever came of it; begun: it came as far as
// to be done.
func (p *Pod) serve(r *http.Request) (v any, visible, begun bool, err error) {
	m, known := messages[r.URL.Path]
	if !known || r.Method != http.MethodPost {
		return nil, false, false, wire.NotFound
	}
	most := wire.MaxBody
	if r.URL.Path == wire.PathSubmit {
		most = wire.MaxSubmitBody
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(most)+1))
	if err != nil || len(body) > most {
		return nil, false, false, wire.BadRequest
	}
	c, err := p.verify.Verify(r.Header.Get("Authorization"), r.Method, r.URL.Path, body)
	if err != nil {
		return nil, false, false, err
	}
	if r.URL.Path != wire.PathClaim {
		p.mu.Lock()
		state, mine := p.state, c.Session == p.session
		if state == wire.Claimed && mine && p.idle != nil {
			p.idle.Reset(p.idleFor) // the manager is there
		}
		p.mu.Unlock()
		switch {
		case state == wire.Fresh:
			return nil, m.loads, false, wire.NotClaimed
		case !mine:
			return nil, m.loads, false, wire.WrongSession
		case state == wire.Ended && r.URL.Path != wire.PathStatus && r.URL.Path != wire.PathClose:
			return nil, m.loads, false, wire.SessionEnded
		}
	}
	v, err = p.do(m, c, body)
	return v, m.loads, true, err
}

// do does what a message says. A mistake in it ends the session: what state it left behind is not known, and a claim that broke
// off halfway would leave a pod that nothing ends.
func (p *Pod) do(m message, c wire.Claims, body []byte) (v any, err error) {
	defer func() {
		if r := recover(); r != nil {
			p.log.Error("a panic", "panic", r)
			p.End(wire.EndFault)
			v, err = nil, wire.SessionEnded
		}
	}()
	return m.do(p, c, body)
}

func (p *Pod) status() wire.Status {
	p.mu.Lock()
	s := wire.Status{Pod: p.cfg.PodID, State: p.state, Ended: p.ended, Busy: p.act.Load()}
	p.mu.Unlock()
	p.b.mu.Lock()
	s.Site, s.Generation = string(p.b.site), p.b.gen
	p.b.mu.Unlock()
	return s
}

var (
	registrationShape = regexp.MustCompile(`^[0-9a-f]{32,64}$`)
	tokenShape        = regexp.MustCompile(`^[A-Za-z0-9_~.+/=-]{32,256}$`)
	hostShape         = regexp.MustCompile(`^[A-Za-z0-9.:-]{1,253}$`)
)

// claim makes the pod the session of the message. A pod is claimed once; a claim that does not succeed ends the pod.
func (p *Pod) claim(c wire.Claims, body []byte) (any, error) {
	p.mu.Lock()
	if p.state != wire.Fresh {
		state := p.state
		p.mu.Unlock()
		if state == wire.Claimed {
			p.log.Warn("a second claim")
			return nil, wire.AlreadyClaimed
		}
		return nil, wire.SessionEnded
	}
	p.state, p.session = wire.Claimed, c.Session // whoever comes now is too late, whether this succeeds or not
	p.mu.Unlock()
	err := MarkClaimed(p.cfg.ProfileDir)
	if err == nil {
		err = p.begin(body)
	}
	if err != nil {
		p.log.Error("the claim failed", "err", err)
		p.End(wire.EndClaim)
		return nil, wire.ClaimFailed
	}
	return p.status(), nil
}

func (p *Pod) begin(body []byte) error {
	var c wire.Claim
	if err := wire.DecodeStrictly(body, &c); err != nil {
		return err
	}
	ms := func(n int64, max time.Duration) (time.Duration, bool) {
		return time.Duration(n) * time.Millisecond, n >= 1000 && n <= max.Milliseconds()
	}
	life, ok1 := ms(c.LifeMs, time.Hour)
	idle, ok2 := ms(c.IdleMs, time.Hour)
	limit, ok3 := ms(c.ActionMs, 30*time.Second)
	host, port, err := net.SplitHostPort(c.Proxy)
	n, perr := strconv.Atoi(port)
	switch {
	case !ok1 || !ok2 || !ok3:
		return errors.New("a limit is out of range")
	case err != nil || perr != nil || n < 1 || n > 65535 || !hostShape.MatchString(host):
		return errors.New("the proxy is not host:port")
	case !registrationShape.MatchString(c.Registration) || !tokenShape.MatchString(c.Token):
		return errors.New("the credential is not one of the proxy's")
	}
	base := p.memory(p.b.conn.Process.Pid)
	if base <= 0 { // then nothing would ever be too much
		return errors.New("the memory of the browser cannot be read")
	}
	hop, err := authhop.Start(c.Proxy, c.Registration, c.Token, time.Now().Add(life))
	if err != nil {
		return err
	}
	p.b.connect(hop.Addr(), p.cfg.TestRoots)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state != wire.Claimed {
		hop.Close()
		return wire.SessionEnded
	}
	p.hop, p.limit, p.idleFor = hop, limit, idle
	p.idle = time.AfterFunc(idle, func() { p.End(wire.EndIdle) })
	end := time.AfterFunc(life, func() { p.End(wire.EndLife) })
	context.AfterFunc(p.ctx, func() { end.Stop() })
	go p.watch(base)
	return nil
}

// watch ends the session when its browser has grown by more than it may.
func (p *Pod) watch(base int64) {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-t.C:
			if p.memory(p.b.conn.Process.Pid)-base > int64(p.cfg.MemoryMB)<<20 {
				p.End(wire.EndMemory)
				return
			}
		}
	}
}

// action wraps what is done with the page: one at a time, within the time of an action, a page navigating only while one that
// loads is under way.
func action(loads bool, do func(*Pod, context.Context, []byte) (any, error)) func(*Pod, wire.Claims, []byte) (any, error) {
	return func(p *Pod, _ wire.Claims, body []byte) (any, error) {
		if !p.act.CompareAndSwap(false, true) {
			return nil, wire.Busy
		}
		defer p.act.Store(false)
		p.mu.Lock()
		limit := p.limit
		p.mu.Unlock()
		if limit == 0 { // claimed, and the claim is not through yet
			return nil, wire.Busy
		}
		ctx, cancel := context.WithTimeout(p.ctx, limit)
		defer cancel()
		if loads {
			p.b.mu.Lock()
			p.b.action, p.b.counting = ctx, true
			p.b.mu.Unlock()
			defer func() {
				p.b.finish()
				p.b.mu.Lock()
				p.b.counting = false
				p.b.mu.Unlock()
			}()
		}
		return do(p, ctx, body)
	}
}
