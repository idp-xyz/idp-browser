//go:build browser

package browsertest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-browser/internal/proxy"
	"idp-browser/internal/session"
	wire "idp-browser/internal/sessionwire"
)

// The tests of the session pod (layer 2, L2-2). The harness plays the session manager: it registers a session at a real proxy
// with the session admin key, opens and closes the session's window around the actions that load, and signs what it sends.
// The pod runs in this process with a real Chromium; the origins are one server under many names, which the proxy's resolver
// knows and nothing else does, and which are exempt from the address rules as test origins.
var siteNames = []string{"alpha.test", "www.alpha.test", "beta.test", "evil.test", "ads.test", "alice.github.io", "bob.github.io", "nowhere.test"}

type srig struct {
	t      *testing.T
	mux    *http.ServeMux
	http   string // port of the plain origin
	https  string
	audit  *capture
	admin  string
	key    string
	pod    *session.Pod
	cfg    session.Config
	podURL string
	id     string // the pod's identity
	signer *wire.Signer
	sid    string
	reg    string // the registration at the proxy
	token  string
	px     string // the proxy's address
	limits wire.Claim
	hold   bool       // the window stays open between the actions
	cert   []byte     // of the secure origin
	live   func() int // sessions registered at the proxy, the harness's own among them

	mu   sync.Mutex
	hits []string // "GET host/path?query", as they came
	seen []http.Header
	got  []string // the bodies
}

type sopts struct {
	cfg    func(*session.Config)
	limits func(*wire.Claim)
	fresh  bool // do not claim
	http1  bool // the secure origin speaks HTTP/1.1 only
}

// certFor makes a self-signed certificate for the names; Chromium trusts its key, and the pod's fetch of robots.txt its
// certificate.
func certFor(t *testing.T, names []string) (tls.Certificate, *x509.CertPool, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "l22 test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true, DNSNames: names}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool, base64.StdEncoding.EncodeToString(sum[:])
}

func newSession(t *testing.T, o sopts) *srig {
	t.Helper()
	r := &srig{t: t, mux: http.NewServeMux(), audit: &capture{}, id: "pod-" + rand.Text(), sid: hexes(16), reg: hexes(16), token: hexes(32)}
	h := http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		host, _, _ := net.SplitHostPort(q.Host)
		body, _ := io.ReadAll(q.Body)
		r.mu.Lock()
		r.hits = append(r.hits, q.Method+" "+host+q.URL.RequestURI())
		r.seen = append(r.seen, q.Header.Clone())
		r.got = append(r.got, string(body))
		r.mu.Unlock()
		q.Body = io.NopCloser(bytes.NewReader(body))
		r.mux.ServeHTTP(w, q)
	})
	plain := httptest.NewServer(h)
	t.Cleanup(plain.Close)
	cert, roots, spki := certFor(t, siteNames)
	r.cert = cert.Certificate[0]
	secure := httptest.NewUnstartedServer(h)
	secure.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	secure.EnableHTTP2 = !o.http1
	secure.StartTLS()
	t.Cleanup(secure.Close)
	_, r.http, _ = net.SplitHostPort(strings.TrimPrefix(plain.URL, "http://"))
	_, r.https, _ = net.SplitHostPort(strings.TrimPrefix(secure.URL, "https://"))
	origins, names := map[string]bool{}, resolver{"private.test": {netip.MustParseAddr("10.1.1.1")}}
	for _, n := range siteNames {
		origins[n+":"+r.http], origins[n+":"+r.https] = true, true
		names[n] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	}
	delete(names, "nowhere.test")
	origins["127.0.0.1:"+r.http] = true

	sessions := &proxy.Sessions{Audit: r.audit}
	r.live = sessions.Live
	px := &proxy.Proxy{Audit: r.audit, TestOrigins: origins, Resolver: names, Sessions: sessions}
	pxs := httptest.NewServer(px)
	t.Cleanup(pxs.Close)
	r.px = strings.TrimPrefix(pxs.URL, "http://")
	r.key = hexes(32)
	admin := httptest.NewServer(&proxy.Admin{Key: []byte(hexes(32)), Sessions: sessions, SessionKey: []byte(r.key), Registry: &proxy.Registry{}})
	t.Cleanup(admin.Close)
	r.admin = admin.URL

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r.signer = &wire.Signer{Key: priv}
	dir := t.TempDir()
	cfg := session.Config{PodID: r.id, Key: pub, ChromePath: chromePath(), ProfileDir: dir, WritableDirs: []string{dir}, TestOrigins: origins, TestTrustSPKI: []string{spki}, TestRoots: roots,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if v := os.Getenv("IDP_BROWSER_TEST_NO_SANDBOX"); v != "" {
		cfg.NoSandbox, cfg.IsolatedBy = true, v
	}
	if testing.Verbose() && os.Getenv("L22_LOG") != "" {
		cfg.Log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if o.cfg != nil {
		o.cfg(&cfg)
	}
	r.cfg = cfg
	if r.pod, err = session.Start(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.pod.End("test over") })
	srv := httptest.NewServer(r.pod)
	t.Cleanup(srv.Close)
	r.podURL = srv.URL
	r.adminCall(http.MethodPut, "", map[string]any{"token": r.token, "lifetimeMs": 600000, "session": hexes(16), "tenant": hexes(16)}, http.StatusNoContent)
	r.limits = wire.Claim{Proxy: r.px, Registration: r.reg, Token: r.token, LifeMs: 600000, IdleMs: 300000, ActionMs: 20000}
	if o.limits != nil {
		o.limits(&r.limits)
	}
	if !o.fresh {
		if code, raw := r.send(wire.PathClaim, r.limits); code != http.StatusOK {
			t.Fatalf("claim: %d %s", code, raw)
		}
	}
	return r
}

func hexes(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (r *srig) adminCall(method, sub string, body any, want int) {
	r.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, r.admin+"/v1/sessions/"+r.reg+sub, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+r.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		raw, _ := io.ReadAll(resp.Body)
		r.t.Fatalf("proxy admin %s %s: %d %s", method, sub, resp.StatusCode, raw)
	}
}

func (r *srig) open() {
	r.t.Helper()
	r.adminCall(http.MethodPut, "/window", map[string]any{"durationMs": 30000, "newPage": true}, http.StatusNoContent)
}

func (r *srig) shut() {
	r.t.Helper()
	r.adminCall(http.MethodDelete, "/window", nil, http.StatusNoContent)
}

// post sends one message with the header given.
func (r *srig) post(path, header string, body []byte) (int, []byte) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, r.podURL+path, bytes.NewReader(body))
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatalf("%s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		r.t.Fatalf("%s: %v", path, err)
	}
	if len(raw) > wire.MaxAnswer {
		r.t.Errorf("%s: an answer of %d bytes", path, len(raw))
	}
	return resp.StatusCode, raw
}

func (r *srig) sign(path string, body []byte) string {
	return r.signer.Sign(r.id, r.sid, http.MethodPost, path, body, 30*time.Second)
}

// send does what the manager does: the window is open while an action that loads is under way, and closed when it is answered.
func (r *srig) send(path string, v any) (int, []byte) {
	r.t.Helper()
	body, _ := json.Marshal(v)
	loads := slices.Contains([]string{wire.PathOpen, wire.PathNavigate, wire.PathFollow, wire.PathBack, wire.PathScroll, wire.PathSubmit}, path)
	if loads && !r.hold {
		r.open()
		defer r.shut()
	}
	return r.post(path, r.sign(path, body), body)
}

func (r *srig) ok(path string, v, out any) {
	r.t.Helper()
	code, raw := r.send(path, v)
	if code != http.StatusOK {
		r.t.Fatalf("%s %v: %d %s", path, v, code, raw)
	}
	if err := wire.DecodeStrict(raw, out); err != nil {
		r.t.Fatalf("%s: %v in %.300s", path, err, raw)
	}
}

func (r *srig) page(path string, v any) *wire.Page {
	r.t.Helper()
	p := &wire.Page{}
	r.ok(path, v, p)
	return p
}

func (r *srig) refused(path string, v any, want wire.Code) wire.Problem {
	r.t.Helper()
	code, raw := r.send(path, v)
	var f wire.Failure
	if code == http.StatusOK || wire.DecodeStrict(raw, &f) != nil || f.Error.Code != want || code != wire.HTTPStatus(want) {
		r.t.Fatalf("%s %v: %d %.600s, want %s", path, v, code, raw, want)
	}
	return f.Error
}

func (r *srig) goTo(u string) *wire.Page {
	r.t.Helper()
	return r.page(wire.PathOpen, wire.Address{URL: u})
}
func (r *srig) navigate(u string) *wire.Page {
	r.t.Helper()
	return r.page(wire.PathNavigate, wire.Address{URL: u})
}
func (r *srig) snapshot() *wire.Page { r.t.Helper(); return r.page(wire.PathSnapshot, wire.Empty{}) }
func (r *srig) back() *wire.Page     { r.t.Helper(); return r.page(wire.PathBack, wire.Empty{}) }
func (r *srig) follow(p *wire.Page, text string) *wire.Page {
	r.t.Helper()
	return r.page(wire.PathFollow, wire.Ref{Ref: r.ref(p, text), Generation: p.Generation})
}

// ref is the ref of the link with this text.
func (r *srig) ref(p *wire.Page, text string) string {
	r.t.Helper()
	for _, it := range p.Items {
		if it.Role == "link" && it.Text == text {
			if it.Ref == "" {
				r.t.Fatalf("the link %q has no ref", text)
			}
			return it.Ref
		}
	}
	r.t.Fatalf("no link %q in %+v", text, p.Items)
	return ""
}

func find(p *wire.Page, role, text string) *wire.Item {
	for i, it := range p.Items {
		if it.Role == role && strings.Contains(it.Text, text) {
			return &p.Items[i]
		}
	}
	return nil
}

func words(p *wire.Page) string {
	var s []string
	for _, it := range p.Items {
		s = append(s, it.Text)
	}
	return strings.Join(s, " | ")
}

// u is a plain address, s a secure one: alpha.test/path at the origin's port.
func (r *srig) u(at string) string {
	h, p, _ := strings.Cut(at, "/")
	return "http://" + h + ":" + r.http + "/" + p
}
func (r *srig) s(at string) string {
	h, p, _ := strings.Cut(at, "/")
	return "https://" + h + ":" + r.https + "/" + p
}

// html serves a page; HTTP: and HTTPS: in it are the two ports (http://evil.test:HTTP/).
func (r *srig) html(at, body string) {
	body = strings.NewReplacer(":HTTPS", ":"+r.https, ":HTTP", ":"+r.http).Replace(body)
	r.mux.HandleFunc(at, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, body)
	})
}

func (r *srig) redirect(at, to string) {
	to = strings.NewReplacer(":HTTPS", ":"+r.https, ":HTTP", ":"+r.http).Replace(to)
	r.mux.HandleFunc(at, func(w http.ResponseWriter, q *http.Request) { http.Redirect(w, q, to, http.StatusFound) })
}

// asked are the requests that reached the origin for a host ("evil.test") or a path of one ("alpha.test/a"), without robots.txt.
func (r *srig) asked(at string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, h := range r.hits {
		_, u, _ := strings.Cut(h, " ")
		if !strings.HasSuffix(u, "/robots.txt") && (u == at || strings.HasPrefix(u, at+"?") || !strings.Contains(at, "/") && strings.HasPrefix(u, at+"/")) {
			out = append(out, h)
		}
	}
	return out
}

func (r *srig) never(at string) {
	r.t.Helper()
	if h := r.asked(at); len(h) > 0 {
		r.t.Errorf("%s was asked: %v", at, h)
	}
}

func (r *srig) once(at string) {
	r.t.Helper()
	if h := r.asked(at); len(h) != 1 {
		r.t.Errorf("%s was asked %d times: %v", at, len(h), h)
	}
}
