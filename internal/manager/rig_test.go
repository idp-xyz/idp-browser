package manager

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"idp-browser/internal/kube/kubetest"
	"idp-browser/internal/mcp"
	"idp-browser/internal/mcp/mcptest"
	"idp-browser/internal/proxy"
	wire "idp-browser/internal/sessionwire"
)

// rig is a manager behind its MCP endpoint, with pods that are not real and the real session admin of the proxy behind a door that
// writes down who knocks. What the pods and the proxy are asked is one list, in the order it came.
type rig struct {
	t        *testing.T
	m        *Manager
	h        http.Handler
	gw       *mcptest.Gateway
	log      *safeBuffer
	verify   *wire.Verifier
	pods     []*fakePod
	key      ed25519.PublicKey // of the manager, which the pods have
	sessions *proxy.Sessions

	mu     sync.Mutex
	events []string
	bodies map[string][]byte                         // of the last call of each kind to the proxy
	refuse map[string]func(http.ResponseWriter) bool // what the proxy does instead; true: it has answered
	usage  *proxy.SessionUsage                       // what it says a session used, instead of the truth
	list   func([]Pod) []Pod                         // what the list of the pods says instead
	at     time.Time
	waits  []time.Duration
	taken  []string // the pods that were retired
	api    *kubetest.API
}

// The tests make thousands of calls, each on a connection of its own as in earnest. Over the network of the machine that would use
// up its ports, so the servers of the rig are in memory: an address made by serve is one of these.
var (
	inMemory sync.Map // address -> *listener
	servers  atomic.Int64
)

type listener struct {
	addr  string
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *listener) Close() error    { l.once.Do(func() { close(l.done) }); return nil }
func (l *listener) Addr() net.Addr  { return l }
func (l *listener) Network() string { return "memory" }
func (l *listener) String() string  { return l.addr }

// serve is httptest.NewServer without a port.
func serve(t *testing.T, h http.Handler) (addr string) {
	l := &listener{addr: fmt.Sprintf("server-%d.memory:80", servers.Add(1)), conns: make(chan net.Conn), done: make(chan struct{})}
	inMemory.Store(l.addr, l)
	s := &httptest.Server{Listener: l, Config: &http.Server{Handler: h, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0)}}
	s.Start()
	t.Cleanup(s.Close)
	return l.addr
}

func TestMain(m *testing.M) {
	tr := client.Transport.(*http.Transport)
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		v, ok := inMemory.Load(addr)
		if !ok {
			return dial(ctx, network, addr)
		}
		l := v.(*listener)
		here, there := net.Pipe()
		select {
		case l.conns <- there:
			return here, nil
		case <-l.done:
			return nil, &net.OpError{Op: "dial", Net: network, Err: net.ErrClosed}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	os.Exit(m.Run())
}

func TestTheClientTrustsNobody(t *testing.T) {
	tr := client.Transport.(*http.Transport)
	if tr.Proxy != nil || !tr.DisableKeepAlives || !tr.DisableCompression || tr.MaxResponseHeaderBytes == 0 || tr.MaxResponseHeaderBytes > 1<<16 {
		t.Errorf("%+v", tr)
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *safeBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

const goodTenants = `
tenants:
  acme: {enabled: true, concurrentSessions: 10, denyHosts: ["denied.test", "*.denied.test"]}
  other: {enabled: true, concurrentSessions: 10}
  acm: {enabled: true}
  small: {enabled: true}
  off: {enabled: false}
`

type options struct {
	tenants string
	pods    int
	limits  Limits
	cluster bool // the pods are on Kubernetes (cluster_test.go)
}

func newRig(t *testing.T, o options) *rig {
	t.Helper()
	if o.tenants == "" {
		o.tenants = goodTenants
	}
	if o.pods == 0 {
		o.pods = 2
	}
	r := &rig{t: t, log: &safeBuffer{}, bodies: map[string][]byte{}, refuse: map[string]func(http.ResponseWriter) bool{}, sessions: &proxy.Sessions{Audit: proxy.SlogAuditor{Log: slog.New(slog.DiscardHandler)}},
		at: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)}
	tenants, err := ParseTenants([]byte(o.tenants))
	if err != nil {
		t.Fatal(err)
	}
	key := []byte(random(32))
	admin := &proxy.Admin{Key: []byte(random(32)), Registry: &proxy.Registry{}, Sessions: r.sessions, SessionKey: key}
	px := serve(t, http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		body, _ := io.ReadAll(q.Body)
		q.Body = io.NopCloser(bytes.NewReader(body))
		what := q.Method
		switch window := strings.HasSuffix(q.URL.Path, "/window"); {
		case q.URL.Path == "/healthz":
			what = "health"
		case window && q.Method == http.MethodPut && strings.Contains(string(body), `"newPage":true`):
			what = "window(new page)"
		case window && q.Method == http.MethodPut:
			what = "window(same page)"
		case window:
			what = "window closed"
		case q.Method == http.MethodPut:
			what = "register"
		case q.Method == http.MethodDelete:
			what = "finish"
		}
		r.mu.Lock()
		r.events = append(r.events, what)
		r.bodies[what] = body
		f, usage := r.refuse[what], r.usage
		r.mu.Unlock()
		if f != nil && f(w) {
			return
		}
		if what == "finish" && usage != nil {
			admin.ServeHTTP(httptest.NewRecorder(), q)
			_ = json.NewEncoder(w).Encode(usage)
			return
		}
		admin.ServeHTTP(w, q)
	}))

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	for i := range o.pods {
		r.pods = append(r.pods, newPod(r, fmt.Sprint("pod", i+1), pub))
	}
	var pods Pods = listed{r}
	if r.key = pub; o.cluster {
		pods = r.onKubernetes()
	}
	r.m, err = New(Config{Log: slog.New(slog.NewJSONHandler(r.log, nil)), Tenants: tenants, Pods: pods, Signer: &wire.Signer{Key: priv},
		ProxyAdmin: "http://" + px, ProxyAdminKey: key, Proxy: "proxy.test:3128", TagKey: []byte(random(32)), Limits: o.limits, TestOrigins: map[string]bool{"alpha.test:8080": true}})
	if err != nil {
		t.Fatal(err)
	}
	r.m.now = r.now
	r.m.resolve = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.96.0.9")}, nil
	}
	r.m.sleep = func(_ context.Context, d time.Duration) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if d > 0 {
			r.waits = append(r.waits, d)
			r.at = r.at.Add(d)
		}
		return nil
	}
	r.gw = mcptest.New("http://sessions.test/mcp")
	callers, err := mcp.NewCallerVerifier(r.gw.Public, "http://sessions.test/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if r.h, err = r.m.Handler(callers, "test"); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) now() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.at }
func (r *rig) later(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.at = r.at.Add(d)
}

func (r *rig) note(what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, what)
}

// did is what happened since the last time it was asked.
func (r *rig) did() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.events
	r.events = nil
	return e
}

// expect compares it, in order.
func (r *rig) expect(name string, want ...string) {
	r.t.Helper()
	if got := r.did(); !slices.Equal(got, want) {
		r.t.Errorf("%s:\n got %s\nwant %s", name, strings.Join(got, " → "), strings.Join(want, " → "))
	}
}

func (r *rig) call(tenant, member, tool string, a map[string]any) mcptest.Answer {
	return r.gw.Call(r.h, tenant, member, tool, a)
}

// do is a call of the usual member that has to succeed, refused one that has to be refused with a code.
func (r *rig) do(tool string, a map[string]any) string {
	r.t.Helper()
	got := r.call("acme", "ann", tool, a)
	if got.Status != 200 || got.IsError || got.Text == "" {
		r.t.Fatalf("%s %v: %d %s", tool, a, got.Status, got.Raw)
	}
	return got.Text
}

func (r *rig) refused(tool string, a map[string]any, want code) mcptest.Answer {
	r.t.Helper()
	return r.refusedFor("acme", "ann", tool, a, want)
}

func (r *rig) refusedFor(tenant, member, tool string, a map[string]any, want code) mcptest.Answer {
	r.t.Helper()
	got := r.call(tenant, member, tool, a)
	if got.Status != 200 || !got.IsError || got.Code != string(want) {
		r.t.Fatalf("%s %v: %d %s, want %s", tool, a, got.Status, got.Raw, want)
	}
	return got
}

var idIn = regexp.MustCompile(`(?m)^Browsing session ([0-9a-f]{32})$`)

func sessionIn(t *testing.T, text string) string {
	t.Helper()
	found := idIn.FindStringSubmatch(text)
	if found == nil {
		t.Fatalf("no session in %q", text)
	}
	return found[1]
}

const alpha = "https://alpha.test/"

// open opens a session for the usual member.
func (r *rig) open() string {
	r.t.Helper()
	return sessionIn(r.t, r.do("browser_open", map[string]any{"url": alpha}))
}

func (r *rig) openFor(tenant, member string) string {
	r.t.Helper()
	a := r.call(tenant, member, "browser_open", map[string]any{"url": alpha})
	if a.IsError || a.Status != 200 {
		r.t.Fatalf("%s/%s: %s", tenant, member, a.Raw)
	}
	return sessionIn(r.t, a.Text)
}

func of(session string, more ...any) map[string]any {
	a := map[string]any{"session": session}
	for i := 0; i+1 < len(more); i += 2 {
		a[more[i].(string)] = more[i+1]
	}
	return a
}

// live is the number of sessions the proxy has, and the manager.
func (r *rig) live(want int) {
	r.t.Helper()
	r.m.mu.Lock()
	n := len(r.m.sessions)
	r.m.mu.Unlock()
	if n != want || r.sessions.Live() != want {
		r.t.Errorf("%d sessions here and %d at the proxy, want %d", n, r.sessions.Live(), want)
	}
}

// noWindow fails when a session at the proxy has its window open: a request would then be let through.
func (r *rig) noWindow(name string) {
	r.t.Helper()
	open := 0
	for _, e := range r.did() {
		switch {
		case strings.HasPrefix(e, "window("):
			open++
		case e == "window closed" || e == "finish":
			open = 0
		}
	}
	if open > 0 {
		r.t.Errorf("%s: the window was left open", name)
	}
}

// listed are the pods of the rig, asked as the static list asks.
type listed struct{ r *rig }

func (l listed) List(ctx context.Context) ([]Pod, error) {
	var out []Pod
	for _, p := range l.r.pods {
		out = append(out, Identify(ctx, p.addr))
	}
	if l.r.list != nil {
		out = l.r.list(out)
	}
	return out, nil
}

func (l listed) Retire(_ context.Context, p Pod) error {
	l.r.mu.Lock()
	defer l.r.mu.Unlock()
	l.r.taken = append(l.r.taken, p.ID)
	l.r.events = append(l.r.events, "retire")
	return nil
}

// fakePod checks the messages as a real one does, and answers what a test wants.
type fakePod struct {
	r    *rig
	name string
	addr string
	key  ed25519.PublicKey

	mu       sync.Mutex
	id       string
	state    string
	session  string
	verify   *wire.Verifier
	claims   []wire.Claims
	claim    wire.Claim
	gen      int64
	refs     int
	base     string // of the site it is on
	asked    int    // how often it was asked who it is
	bodies   map[string]string
	instead  map[string]func(w http.ResponseWriter, body []byte) bool // by path; true: it has answered
	restarts bool
}

func newPod(r *rig, name string, key ed25519.PublicKey) *fakePod {
	p := &fakePod{r: r, name: name, key: key, refs: 2, base: alpha, bodies: map[string]string{}, instead: map[string]func(http.ResponseWriter, []byte) bool{}, restarts: true}
	p.start()
	p.addr = serve(r.t, p)
	return p
}

// start is a new process at the address, as when the container is started again. mu held, or not needed yet.
func (p *fakePod) start() {
	p.id, p.state, p.session, p.gen = "boot-"+random(8), wire.Fresh, "", 0
	p.verify = &wire.Verifier{Key: p.key, Pod: p.id}
}

func (p *fakePod) set(path string, f func(w http.ResponseWriter, body []byte) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.instead[path] = f
}

// says makes the pods answer path with this.
func (r *rig) says(path string, status int, raw string) {
	for _, p := range r.pods {
		p.set(path, func(w http.ResponseWriter, _ []byte) bool { w.WriteHeader(status); io.WriteString(w, raw); return true })
	}
}

// tells makes them answer it with v.
func (r *rig) tells(path string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		r.t.Fatal(err)
	}
	r.says(path, 200, string(raw))
}

func (r *rig) fails(path string, no wire.Problem) {
	raw, _ := json.Marshal(wire.Failure{Error: no})
	r.says(path, wire.HTTPStatus(no.Code), string(raw))
}

func (r *rig) asUsual(path string) {
	for _, p := range r.pods {
		p.set(path, nil)
	}
}

func (p *fakePod) page(at string) *wire.Page {
	out := &wire.Page{URL: at, Title: "A page", Status: 200, Generation: p.gen, PageVisible: true, Settled: true, Refs: p.refs, Items: []wire.Item{{Role: "text", Text: "Words."}}}
	for i := range p.refs {
		out.Items = append(out.Items, wire.Item{Role: "link", Text: fmt.Sprint("link ", i+1), Ref: fmt.Sprint("e", i+1)})
	}
	return out
}

func (p *fakePod) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	body, _ := io.ReadAll(q.Body)
	p.mu.Lock()
	f := p.instead[q.URL.Path]
	if q.URL.Path == wire.PathIdentity {
		id := wire.Identity{Pod: p.id, State: p.state}
		p.asked++
		p.mu.Unlock()
		if f == nil || !f(w, body) {
			_ = json.NewEncoder(w).Encode(id)
		}
		return
	}
	p.mu.Unlock()
	what := strings.TrimPrefix(q.URL.Path, "/v1/")
	p.r.note(p.name + " " + what)
	c, err := p.verify.Verify(q.Header.Get("Authorization"), q.Method, q.URL.Path, body)
	if err != nil {
		p.r.t.Errorf("%s: a message that a pod would refuse: %v", what, err)
	}
	p.mu.Lock()
	p.claims = append(p.claims, c)
	p.bodies[q.URL.Path] = string(body)
	p.mu.Unlock()
	if f != nil && f(w, body) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	refuse := func(c wire.Code) {
		w.WriteHeader(wire.HTTPStatus(c))
		answer(wire.Failure{Error: wire.Problem{Code: c}})
	}
	if q.URL.Path == wire.PathClaim {
		if p.state != wire.Fresh {
			refuse(wire.AlreadyClaimed)
			return
		}
		p.state, p.session = wire.Claimed, c.Session
		_ = json.Unmarshal(body, &p.claim)
		answer(wire.Status{Pod: p.id, State: p.state})
		return
	}
	if c.Session != p.session {
		refuse(wire.WrongSession)
		return
	}
	var a wire.Address
	var ref wire.Ref
	_ = json.Unmarshal(body, &a)
	_ = json.Unmarshal(body, &ref)
	switch q.URL.Path {
	case wire.PathOpen, wire.PathNavigate:
		p.gen++
		if u, err := url.Parse(a.URL); err == nil {
			p.base = u.Scheme + "://" + u.Host + "/"
		}
		answer(p.page(a.URL))
	case wire.PathFollow:
		if ref.Generation != p.gen {
			refuse(wire.StaleRef)
			return
		}
		p.gen++
		answer(p.page(p.base + ref.Ref))
	case wire.PathBack:
		p.gen++
		answer(p.page(p.base + "back"))
	case wire.PathScroll, wire.PathSnapshot:
		answer(p.page(p.base + "same"))
	case wire.PathLink:
		if ref.Generation != p.gen {
			refuse(wire.StaleRef)
			return
		}
		answer(wire.Link{Ref: ref.Ref, URL: "https://beta.test/x?y=1", OffSite: true})
	case wire.PathForm:
		refuse(wire.NoSuchRef) // a test says which forms there are (tells)
	case wire.PathSubmit:
		p.gen++
		sent := p.page(p.base + "sent")
		sent.Sent = wire.SentYes
		answer(sent)
	case wire.PathExtract:
		answer(wire.Text{URL: p.base + "same", Title: "A page", Status: 200, Generation: p.gen, Text: "The main text.\nTwo lines."})
	case wire.PathClose:
		answer(wire.Status{Pod: p.id, State: wire.Ended, Ended: wire.EndClosed})
		p.state = wire.Ended
		if p.restarts {
			p.start()
		}
	default:
		refuse(wire.NotFound)
	}
}
