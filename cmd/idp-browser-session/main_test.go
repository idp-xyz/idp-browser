package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/x509roots/fallback/bundle"

	"idp-browser/internal/addr"
	"idp-browser/internal/robots"
)

// The test binary is the session pod when it is asked to be.
func TestMain(m *testing.M) {
	if os.Getenv("SESSION_TEST_BE_MAIN") == "1" {
		main()
		return
	}
	if hop := os.Getenv("SESSION_TEST_ROBOTS_BY"); hop != "" { // the roots of a process are read once: this asks a new one
		a, err := addr.Target("https://example.com/")
		if err == nil {
			err = (&robots.Checker{Proxy: hop}).Check(context.Background(), a)
		}
		fmt.Println(err)
		return
	}
	os.Exit(m.Run())
}

// asMain runs the pod's main with these settings and no others, and returns its exit status and what it said.
func asMain(t *testing.T, env ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append([]string{"SESSION_TEST_BE_MAIN=1", "IDP_BROWSER_SESSION_LISTEN=127.0.0.1:0", "IDP_BROWSER_CHROME=/nonexistent"}, env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

// required are the settings without which a pod does not start: its key, and a profile directory that is there and empty.
func required(t *testing.T) (profile string, env []string) {
	t.Helper()
	dir := t.TempDir()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	key, profile := filepath.Join(dir, "manager.pub"), filepath.Join(dir, "profile")
	if err := errors.Join(os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600), os.Mkdir(profile, 0o700)); err != nil {
		t.Fatal(err)
	}
	return profile, []string{"IDP_BROWSER_SESSION_MANAGER_KEY_FILE=" + key, "IDP_BROWSER_PROFILE_DIR=" + profile, "IDP_BROWSER_SESSION_WRITABLE_DIRS=" + profile}
}

// Outside a container whose root is read-only the pod does not start, whatever it is told about its directories. The container in which it does is
// that of make test-browser (tests/browser, TestSessionTheProcessServesOneSessionAndExits).
func TestThePodDoesNotStartWhereMoreCanBeWrittenToThanItWasTold(t *testing.T) {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Skip("no /proc")
	}
	for line := range strings.Lines(string(mounts)) {
		if f := strings.Fields(line); len(f) > 5 && f[4] == "/" && strings.HasPrefix(f[5], "ro") {
			t.Skip("the root is read-only here")
		}
	}
	profile, env := required(t)
	if status, out := asMain(t, env...); status != 1 || !strings.Contains(out, "can be written to") {
		t.Errorf("%d: %s", status, out)
	}
	if left, _ := os.ReadDir(profile); len(left) != 0 {
		t.Errorf("a browser was started: %v", left)
	}
}

func TestTheKeysThatAreTrustedInTestsAreCheckedAndSaidAloud(t *testing.T) {
	_, env := required(t)
	hash := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for v, status := range map[string]int{hash: 1, hash + ", " + hash: 1, "x": 2, hash + ",": 2, hash[:40]: 2, hash[:43]: 2, hash + " --no-sandbox": 2} { // 1: past the settings, to a Chromium or a container that is none
		got, out := asMain(t, append(env, "IDP_BROWSER_TEST_TRUST_SPKI="+v)...)
		if got != status || strings.Contains(out, "TEST KEYS are trusted") != (status == 1) || status == 2 && !strings.Contains(out, "IDP_BROWSER_TEST_TRUST_SPKI") {
			t.Errorf("%q: %d %s", v, got, out)
		}
	}
	if _, out := asMain(t, env...); strings.Contains(out, "TEST KEYS") {
		t.Errorf("a warning about nothing: %s", out)
	}
}

// An acceptance has https sites under an authority of its own. For the fetch of robots.txt SSL_CERT_FILE is enough: the roots in the binary
// are only for a system that has none.
func TestRobotsTrustsTheAuthorityOfSSLCertFile(t *testing.T) {
	site := httptest.NewTLSServer(http.NotFoundHandler()) // of example.com; no robots.txt, so everything may be read
	defer site.Close()
	hop, err := net.Listen("tcp", "127.0.0.1:0") // CONNECT to anywhere is the site
	if err != nil {
		t.Fatal(err)
	}
	defer hop.Close()
	go func() {
		for {
			c, err := hop.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					return
				}
				s, err := net.Dial("tcp", site.Listener.Addr().String())
				if err != nil {
					return
				}
				defer s.Close()
				fmt.Fprint(c, "HTTP/1.1 200 OK\r\n\r\n")
				go func() { _, _ = io.Copy(s, c) }()
				_, _ = io.Copy(c, s)
			}()
		}
	}()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: site.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{ca: "<nil>", "/nonexistent": "cannot be read"} {
		cmd := exec.Command(os.Args[0])
		cmd.Env = []string{"SESSION_TEST_ROBOTS_BY=" + hop.Addr().String(), "SSL_CERT_FILE=" + file, "SSL_CERT_DIR=/nonexistent"}
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), want) {
			t.Errorf("%s: %v %s", file, err, out)
		}
	}
}

// The image has no CA certificates (Chromium brings its own), and the pod's own fetch of robots.txt must still be able to check
// one: without the roots in the binary every https site would be refused as robots_unreachable.
func TestTheRootsAreInTheBinary(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "/nonexistent") // as in the image
	t.Setenv("SSL_CERT_DIR", "/nonexistent")
	n := 0
	for r := range bundle.Roots() {
		c, err := x509.ParseCertificate(r.Certificate)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Verify(x509.VerifyOptions{}); err == nil {
			n++
		}
	}
	if n < 50 {
		t.Errorf("only %d of the public roots are trusted", n)
	}
}
