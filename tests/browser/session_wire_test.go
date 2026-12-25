//go:build browser

package browsertest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"idp-browser/internal/session"
	wire "idp-browser/internal/sessionwire"
)

func (r *srig) robots(host, body string, status int) *int {
	n := new(int)
	r.mux.HandleFunc(host+"/robots.txt", func(w http.ResponseWriter, _ *http.Request) { *n++; w.WriteHeader(status); io.WriteString(w, body) })
	return n
}

func TestSessionRobotsTxtIsAskedOnceAndObeyedAtEveryStep(t *testing.T) {
	r := newSession(t, sopts{})
	n := r.robots("alpha.test", "User-agent: *\nDisallow: /private\n\nUser-agent: chrome\nDisallow: /\n", 200)
	r.html("alpha.test/", `HOME <a href="/private/a">private</a><a href="/hop">hop</a><a href="/js">js</a><a href="/other">other</a>`)
	r.html("alpha.test/private/a", `PRIVATE`)
	r.html("alpha.test/js", `STAYS<script>setTimeout(() => { location = '/private/a' }, 50)</script>`)
	r.redirect("alpha.test/hop", "/private/a?hop")
	p := r.goTo(r.u("alpha.test/"))
	if no := r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, "private"), Generation: p.Generation}, wire.RobotsDisallowed); !no.PageVisible || no.Host != "alpha.test" {
		t.Errorf("%+v", no)
	}
	r.refused(wire.PathNavigate, wire.Address{URL: r.u("alpha.test/private/a")}, wire.RobotsDisallowed)
	r.refused(wire.PathFollow, wire.Ref{Ref: r.ref(p, "hop"), Generation: p.Generation}, wire.RobotsDisallowed)
	if q := r.follow(p, "js"); len(q.Stopped) != 1 || q.Stopped[0].Code != wire.RobotsDisallowed || !strings.Contains(words(q), "STAYS") {
		t.Errorf("%+v", q)
	}
	r.never("alpha.test/private/a")
	if *n != 1 {
		t.Errorf("robots.txt was asked %d times", *n)
	}
}

// A page can fill the table with the names of its site. What a member confirms later does not pay for that.
func TestSessionEverySiteHasARobotsTableOfItsOwn(t *testing.T) {
	r := newSession(t, sopts{})
	n := r.robots("alpha.test", "", 200)
	r.html("alpha.test/", `ALPHA`)
	r.html("beta.test/", `BETA`)
	r.goTo(r.u("alpha.test/"))
	r.navigate(r.u("alpha.test/"))
	if *n != 1 {
		t.Errorf("asked %d times", *n)
	}
	r.navigate(r.u("beta.test/"))
	r.navigate(r.u("alpha.test/"))
	if *n != 2 {
		t.Errorf("asked %d times: the table of the site before is still there", *n)
	}
}

func TestSessionARobotsTxtThatCannotBeHadMeansNo(t *testing.T) {
	r := newSession(t, sopts{})
	r.robots("alpha.test", "", 503)
	r.robots("beta.test", "User-agent: *\nDisallow: /", 404)
	r.html("alpha.test/", `ALPHA`)
	r.html("beta.test/", `BETA`)
	r.refused(wire.PathOpen, wire.Address{URL: r.u("alpha.test/")}, wire.RobotsUnreachable)
	r.never("alpha.test/")
	if p := r.navigate(r.u("beta.test/")); !strings.Contains(words(p), "BETA") {
		t.Errorf("%q", words(p))
	}
}

// The fetch of robots.txt checks certificates with the roots of the binary: the test's own certificate is trusted only because
// the test says so.
func TestSessionRobotsTxtOverHTTPSNeedsACertificateThatIsTrusted(t *testing.T) {
	r := newSession(t, sopts{})
	r.robots("alpha.test", "User-agent: idp-web\nDisallow: /no", 200)
	r.html("alpha.test/", `HERE`)
	r.goTo(r.s("alpha.test/"))
	r.refused(wire.PathNavigate, wire.Address{URL: r.s("alpha.test/no")}, wire.RobotsDisallowed)
	r2 := newSession(t, sopts{cfg: func(c *session.Config) { c.TestRoots = nil }})
	r2.html("alpha.test/", `HERE`)
	r2.refused(wire.PathOpen, wire.Address{URL: r2.s("alpha.test/")}, wire.RobotsUnreachable)
	r2.never("alpha.test/")
}

func TestSessionOnlyTheManagersWordCountsAndOnlyOnce(t *testing.T) {
	r := newSession(t, sopts{fresh: true})
	r.html("alpha.test/", `HERE`)
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	claim, _ := json.Marshal(r.limits)
	good := func() wire.Claims {
		return wire.Claims{Pod: r.id, Session: r.sid, Expires: time.Now().Add(30 * time.Second).Unix(), ID: rand.Text(), Method: "POST", Path: wire.PathClaim, Body: wire.Digest(claim)}
	}
	with := func(f func(*wire.Claims)) string { c := good(); f(&c); return r.signer.SignClaims(c) }
	expect := func(name, path, header string, body []byte, want wire.Code) {
		t.Helper()
		code, raw := r.post(path, header, body)
		var f wire.Failure
		if wire.DecodeStrict(raw, &f) != nil || f.Error.Code != want || code != wire.HTTPStatus(want) {
			t.Errorf("%s: %d %s, want %s", name, code, raw, want)
		}
	}
	expect("unsigned", wire.PathClaim, "", claim, wire.Unsigned)
	expect("another key", wire.PathClaim, (&wire.Signer{Key: stranger}).SignClaims(good()), claim, wire.BadSignature)
	expect("another pod", wire.PathClaim, with(func(c *wire.Claims) { c.Pod = "pod-other" }), claim, wire.WrongPod)
	expect("expired", wire.PathClaim, with(func(c *wire.Claims) { c.Expires = time.Now().Unix() - 1 }), claim, wire.Expired)
	expect("valid for too long", wire.PathClaim, with(func(c *wire.Claims) { c.Expires = time.Now().Unix() + 90 }), claim, wire.ValidTooLong)
	expect("another body", wire.PathClaim, r.signer.SignClaims(good()), append(claim, ' '), wire.WrongRequest)
	expect("another path", wire.PathOpen, r.signer.SignClaims(good()), claim, wire.WrongRequest)
	expect("before the claim", wire.PathSnapshot, r.sign(wire.PathSnapshot, []byte("{}")), []byte("{}"), wire.NotClaimed)
	expect("no such path", "/v1/evaluate", r.sign("/v1/evaluate", []byte("{}")), []byte("{}"), wire.NotFound)
	var id wire.Identity
	resp, err := http.Get(r.podURL + wire.PathIdentity)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if wire.DecodeStrict(raw, &id) != nil || id != (wire.Identity{Pod: r.id, State: wire.Fresh}) { // none of these has used the pod up
		t.Fatalf("%s", raw)
	}
	h := r.signer.SignClaims(good())
	if code, raw := r.post(wire.PathClaim, h, claim); code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	expect("replayed", wire.PathClaim, h, claim, wire.Replayed)
	expect("a second claim", wire.PathClaim, r.signer.SignClaims(good()), claim, wire.AlreadyClaimed)
	expect("another session's claim", wire.PathClaim, with(func(c *wire.Claims) { c.Session = hexes(16) }), claim, wire.AlreadyClaimed)
	expect("another session", wire.PathSnapshot, r.signer.Sign(r.id, hexes(16), "POST", wire.PathSnapshot, []byte("{}"), time.Second*20), []byte("{}"), wire.WrongSession)
	for name, c := range map[string][2]string{
		"an unknown field":                        {wire.PathOpen, `{"url":"` + r.u("alpha.test/") + `","confirmed":true}`},
		"not an object":                           {wire.PathOpen, `"x"`},
		"two objects":                             {wire.PathSnapshot, `{}{}`},
		"a ref of a form of its own":              {wire.PathFollow, `{"ref":"e1 ","generation":1}`},
		"no generation":                           {wire.PathLink, `{"ref":"e1"}`},
		"something to say where there is nothing": {wire.PathScroll, `{"to":"top"}`},
		"nothing at all":                          {wire.PathClose, ``},
		"a very long body":                        {wire.PathOpen, `{"url":"` + strings.Repeat("x", wire.MaxBody) + `"}`},
	} {
		expect(name, c[0], r.sign(c[0], []byte(c[1])), []byte(c[1]), wire.BadRequest)
	}
	r.never("alpha.test/")
	if p := r.goTo(r.u("alpha.test/")); !strings.Contains(words(p), "HERE") { // and the session is none the worse for all that
		t.Errorf("%+v", p)
	}
}

func TestSessionAClaimThatFailsEndsThePod(t *testing.T) {
	for name, f := range map[string]func(*wire.Claim){
		"no credential":   func(c *wire.Claim) { c.Token = "" },
		"no proxy":        func(c *wire.Claim) { c.Proxy = "proxy" },
		"too long a life": func(c *wire.Claim) { c.LifeMs = 3600001 },
	} {
		r := newSession(t, sopts{fresh: true, limits: f})
		if code, raw := r.send(wire.PathClaim, r.limits); code != wire.HTTPStatus(wire.ClaimFailed) || !strings.Contains(string(raw), `"claim_failed"`) {
			t.Errorf("%s: %d %s", name, code, raw)
		}
		select {
		case <-r.pod.Done():
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the pod is still there", name)
		}
	}
}

// Once claimed is claimed for good, however the session ended: the next pod on the same directories does not start.
func TestSessionAPodThatHadItsSessionDoesNotStartAgain(t *testing.T) {
	r := newSession(t, sopts{fresh: true})
	r.pod.End(wire.EndStop) // never claimed: it left nothing
	unused, err := session.Start(r.cfg)
	if err != nil {
		t.Fatalf("after a pod that was never claimed: %v", err)
	}
	unused.End(wire.EndStop)
	// the profile outlives the container here, and what is listed first does not
	c := newSession(t, sopts{cfg: func(c *session.Config) { c.WritableDirs = []string{t.TempDir(), c.ProfileDir} }})
	c.pod.End(wire.EndMemory)
	c.cfg.WritableDirs[0] = t.TempDir()
	if p, err := session.Start(c.cfg); err == nil {
		p.End(wire.EndStop)
		t.Error("a second session would be taken")
	}
}

func TestSessionThePodEndsItself(t *testing.T) {
	idle := newSession(t, sopts{limits: func(c *wire.Claim) { c.IdleMs = 2000 }})
	life := newSession(t, sopts{limits: func(c *wire.Claim) { c.LifeMs = 4000; c.IdleMs = 2000 }})
	start := time.Now()
	for time.Since(start) < 3*time.Second { // the manager's heartbeat
		var s wire.Status
		life.ok(wire.PathStatus, wire.Empty{}, &s)
		time.Sleep(300 * time.Millisecond)
	}
	if why := idle.pod.Reason(); why != wire.EndIdle {
		t.Errorf("without a message: %q", why)
	}
	if why := life.pod.Reason(); why != "" {
		t.Errorf("with a heartbeat: %q", why)
	}
	for time.Since(start) < 3900*time.Millisecond {
		if code, _ := life.send(wire.PathStatus, wire.Empty{}); code != http.StatusOK {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	select {
	case <-life.pod.Done():
	case <-time.After(5 * time.Second):
	}
	if why := life.pod.Reason(); why != wire.EndLife {
		t.Errorf("after its life: %q", why)
	}
}

func TestSessionOneActionAtATimeAndCloseAtAnyTime(t *testing.T) {
	r := newSession(t, sopts{})
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	asked := make(chan struct{})
	r.mux.HandleFunc("alpha.test/", func(http.ResponseWriter, *http.Request) { close(asked); <-never })
	r.open()
	r.hold = true
	got := make(chan string)
	go func() { _, raw := r.send(wire.PathOpen, wire.Address{URL: r.u("alpha.test/")}); got <- string(raw) }()
	<-asked
	r.refused(wire.PathSnapshot, wire.Empty{}, wire.Busy)
	var s wire.Status
	if r.ok(wire.PathStatus, wire.Empty{}, &s); !s.Busy {
		t.Errorf("%+v", s)
	}
	if r.ok(wire.PathClose, wire.Empty{}, &s); s.State != wire.Ended || s.Ended != wire.EndClosed {
		t.Errorf("%+v", s)
	}
	select {
	case raw := <-got:
		if !strings.Contains(raw, `"session_ended"`) || !strings.Contains(raw, `"closed"`) {
			t.Errorf("the action under way: %s", raw)
		}
	case <-time.After(5 * time.Second):
		t.Error("the action under way was not answered")
	}
	r.refused(wire.PathSnapshot, wire.Empty{}, wire.SessionEnded)
}

// The binary of the image, in a container as it is deployed: the root is read-only, and the three directories are all that can be written to. It
// needs its key and its directories, takes one session, and exits when that is over.
func TestSessionTheProcessServesOneSessionAndExits(t *testing.T) {
	const binary = "/idp-browser-session"
	if _, err := os.Stat(binary); err != nil {
		t.Skip("not in the image")
	}
	r := newSession(t, sopts{fresh: true})
	r.html("alpha.test/", `HERE <a href="/x">x</a>`)
	der, _ := x509.MarshalPKIXPublicKey(r.signer.Key.Public())
	r.pod.End(wire.EndStop) // the one of the harness, whose files are in /tmp
	_ = os.RemoveAll(filepath.Dir(r.cfg.ProfileDir))
	const profile, dirs = "/profile", "/profile,/tmp,/dev/shm"
	for _, d := range strings.Split(dirs, ",") {
		if left, err := os.ReadDir(d); err != nil || len(left) > 0 {
			t.Fatalf("%s is not as in a new container: %v %v", d, left, err)
		}
	}
	defer os.Remove(profile + "/claimed")
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	env := map[string]string{"IDP_BROWSER_SESSION_LISTEN": addr, "IDP_BROWSER_SESSION_MANAGER_KEY_FILE": "/proc/self/fd/3", "IDP_BROWSER_SESSION_WRITABLE_DIRS": dirs,
		"IDP_BROWSER_PROFILE_DIR": profile, "IDP_BROWSER_CHROME": chromePath(), "IDP_BROWSER_TEST_ORIGINS": "alpha.test:" + r.http, "POD_UID": "uid-1"}
	run := func(change map[string]string) (*exec.Cmd, *bytes.Buffer) {
		cmd, out := exec.Command(binary), &bytes.Buffer{}
		cmd.Stdout, cmd.Stderr = out, out
		cmd.Env = []string{}
		for k, v := range env {
			if c, ok := change[k]; ok {
				v = c
			}
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		key, w, err := os.Pipe() // there is no place for a file that would not count as something left
		if err != nil {
			t.Fatal(err)
		}
		defer key.Close()
		_ = pem.Encode(w, &pem.Block{Type: "PUBLIC KEY", Bytes: der})
		w.Close()
		cmd.ExtraFiles = []*os.File{key}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, out
	}
	const left = "/tmp/left"
	for name, c := range map[string]struct {
		change map[string]string
		status int
		says   string
	}{
		"no key":                   {map[string]string{"IDP_BROWSER_SESSION_MANAGER_KEY_FILE": ""}, 2, "MANAGER_KEY_FILE"},
		"no directories":           {map[string]string{"IDP_BROWSER_SESSION_WRITABLE_DIRS": ""}, 2, "WRITABLE_DIRS"},
		"not the profile":          {map[string]string{"IDP_BROWSER_SESSION_WRITABLE_DIRS": "/dev/shm"}, 2, "profile"},
		"an open address":          {map[string]string{"IDP_BROWSER_SESSION_LISTEN": "0.0.0.0:0"}, 2, "PRIVATE_NETWORK"},
		"something is left":        {nil, 1, "not empty"},
		"a wrong name":             {map[string]string{"IDP_BROWSER_SESSION_WRITABLE_DIRS": dirs + ",/tpm"}, 1, "no such file"},
		"one that is not named":    {map[string]string{"IDP_BROWSER_SESSION_WRITABLE_DIRS": "/profile,/tmp"}, 1, "/dev/shm (tmpfs) can be written to"},
		"another one is not named": {map[string]string{"IDP_BROWSER_SESSION_WRITABLE_DIRS": "/profile,/dev/shm"}, 1, "/tmp (tmpfs) can be written to"},
	} {
		if name == "something is left" {
			_ = os.WriteFile(left, nil, 0o600)
		}
		cmd, out := run(c.change)
		late := time.AfterFunc(15*time.Second, func() { _ = cmd.Process.Kill() }) // it did start
		_ = cmd.Wait()
		late.Stop()
		_ = os.Remove(left)
		if cmd.ProcessState.ExitCode() != c.status || !strings.Contains(out.String(), c.says) {
			t.Errorf("%s: %d %s", name, cmd.ProcessState.ExitCode(), out)
		}
	}
	cmd, out := run(nil)
	defer func() { _ = cmd.Process.Kill() }()
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	r.podURL, r.id = "http://"+addr, "uid-1"
	for i := 0; ; i++ {
		if resp, err := http.Get(r.podURL + wire.PathIdentity); err == nil {
			resp.Body.Close()
			break
		} else if i > 300 {
			mounts, _ := os.ReadFile("/proc/self/mountinfo")
			t.Fatalf("%v\n%s\n%s", err, out, mounts)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code, raw := r.send(wire.PathClaim, r.limits); code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	if p := r.goTo(r.u("alpha.test/")); !strings.Contains(words(p), "HERE") {
		t.Errorf("%+v", p)
	}
	var s wire.Status
	if r.ok(wire.PathClose, wire.Empty{}, &s); s.Ended != wire.EndClosed {
		t.Errorf("%+v", s)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the process is still there")
	}
	if cmd.ProcessState.ExitCode() != 0 {
		t.Errorf("exit status %d\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if left, _ := os.ReadDir(profile); len(left) != 1 || left[0].Name() != "claimed" { // nothing of the browser, and the mark
		t.Errorf("left in the profile directory: %v", left)
	}
	again, said := run(nil) // the container is started again in the same pod, with the same UID and the same volume
	late := time.AfterFunc(15*time.Second, func() { _ = again.Process.Kill() })
	_ = again.Wait()
	late.Stop()
	if again.ProcessState.ExitCode() != 1 || !strings.Contains(said.String(), "not empty") {
		t.Errorf("a pod that has had its session started again: %d %s", again.ProcessState.ExitCode(), said)
	}
	if s := out.String(); strings.Contains(s, "alpha.test/") || strings.Contains(s, "HERE") || strings.Contains(s, r.token) {
		t.Errorf("the log says where the session was, or its token: %s", s)
	}
}

// An acceptance submits forms, which go over https only, to a site of its own: the process is told to trust that site's key (Chromium) and its
// authority (the fetch of robots.txt). The binary is the one next to the tests, or the image's.
func TestSessionTheProcessOpensATestSiteOverHTTPS(t *testing.T) {
	binary := filepath.Join(filepath.Dir(os.Args[0]), "idp-browser-session")
	if _, err := os.Stat(binary); err != nil {
		binary = "/idp-browser-session"
	}
	if _, err := os.Stat(binary); err != nil {
		t.Skip("not in the image")
	}
	r := newSession(t, sopts{fresh: true})
	r.html("alpha.test/", `HERE`)
	der, _ := x509.MarshalPKIXPublicKey(r.signer.Key.Public())
	r.pod.End(wire.EndStop) // the one of the harness, whose files are in /tmp
	_ = os.RemoveAll(filepath.Dir(r.cfg.ProfileDir))
	env := []string{"IDP_BROWSER_SESSION_WRITABLE_DIRS=/profile,/tmp,/dev/shm", "IDP_BROWSER_PROFILE_DIR=/profile", "IDP_BROWSER_CHROME=" + chromePath(),
		"IDP_BROWSER_TEST_ORIGINS=alpha.test:" + r.https, "IDP_BROWSER_SESSION_MANAGER_KEY_FILE=/proc/self/fd/3", "POD_UID=uid-1"}
	for _, c := range []struct {
		name string
		more []string
		want string
	}{
		{"as it is", nil, "robots_unreachable"},
		{"the authority only", []string{"SSL_CERT_FILE=/proc/self/fd/4"}, "ERR_CERT_AUTHORITY_INVALID"},
		{"the key only", []string{"IDP_BROWSER_TEST_TRUST_SPKI=" + r.cfg.TestTrustSPKI[0]}, "robots_unreachable"},
		{"both", []string{"SSL_CERT_FILE=/proc/self/fd/4", "IDP_BROWSER_TEST_TRUST_SPKI=" + r.cfg.TestTrustSPKI[0]}, "HERE"},
	} {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := l.Addr().String()
		l.Close()
		cmd, out := exec.Command(binary), &bytes.Buffer{}
		cmd.Stdout, cmd.Stderr = out, out
		cmd.Env = append(append([]string{"IDP_BROWSER_SESSION_LISTEN=" + addr, "SSL_CERT_DIR=/nonexistent"}, env...), c.more...)
		for _, b := range []*pem.Block{{Type: "PUBLIC KEY", Bytes: der}, {Type: "CERTIFICATE", Bytes: r.cert}} { // there is no place for a file that would not count as something left
			f, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			_ = pem.Encode(w, b)
			w.Close()
			defer f.Close()
			cmd.ExtraFiles = append(cmd.ExtraFiles, f)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		r.podURL, r.id = "http://"+addr, "uid-1"
		up := false
		for i := 0; i < 300 && !up; i++ {
			resp, err := http.Get(r.podURL + wire.PathIdentity)
			if up = err == nil; up {
				resp.Body.Close()
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !up {
			_ = cmd.Process.Kill()
			t.Fatalf("%s: not there\n%s", c.name, out)
		}
		if code, raw := r.send(wire.PathClaim, r.limits); code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.name, code, raw)
		}
		if _, raw := r.send(wire.PathOpen, wire.Address{URL: r.s("alpha.test/")}); !strings.Contains(string(raw), c.want) {
			t.Errorf("%s: %s, want %s", c.name, raw, c.want)
		}
		r.send(wire.PathClose, wire.Empty{})
		_ = cmd.Wait()
		_ = os.Remove("/profile/claimed") // the next one is another container
	}
}
