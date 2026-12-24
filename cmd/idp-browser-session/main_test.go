package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/x509roots/fallback/bundle"
)

// The test binary is the session pod when it is asked to be.
func TestMain(m *testing.M) {
	if os.Getenv("SESSION_TEST_BE_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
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
	cmd := exec.Command(os.Args[0])
	cmd.Env = []string{"SESSION_TEST_BE_MAIN=1", "IDP_BROWSER_SESSION_LISTEN=127.0.0.1:0", "IDP_BROWSER_SESSION_MANAGER_KEY_FILE=" + key, "IDP_BROWSER_PROFILE_DIR=" + profile,
		"IDP_BROWSER_SESSION_WRITABLE_DIRS=" + profile, "IDP_BROWSER_CHROME=/nonexistent"}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "can be written to") {
		t.Errorf("%v: %s", err, out)
	}
	if left, _ := os.ReadDir(profile); len(left) != 0 {
		t.Errorf("a browser was started: %v", left)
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
