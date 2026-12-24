package main

import (
	"crypto/x509"
	"testing"

	"golang.org/x/crypto/x509roots/fallback/bundle"
)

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
