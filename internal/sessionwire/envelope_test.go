package sessionwire

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const sid = "0123456789abcdef0123456789abcdef"

func pair(t *testing.T) (*Signer, *Verifier) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &Signer{Key: priv}, &Verifier{Key: pub, Pod: "pod-1"}
}

func claims(body string) Claims {
	return Claims{Pod: "pod-1", Session: sid, Expires: time.Now().Add(30 * time.Second).Unix(), ID: rand.Text(), Method: "POST", Path: PathOpen, Body: Digest([]byte(body))}
}

func TestAMessageIsAcceptedOnceAndOnlyAsItWasSigned(t *testing.T) {
	s, v := pair(t)
	other, _ := pair(t)
	const body = `{"url":"https://example.com/"}`
	h := s.Sign("pod-1", sid, "POST", PathOpen, []byte(body), 30*time.Second)
	c, err := v.Verify(h, "POST", PathOpen, []byte(body))
	if err != nil || c.Session != sid {
		t.Fatalf("%v %v", c, err)
	}
	if _, err := v.Verify(h, "POST", PathOpen, []byte(body)); !errors.Is(err, Replayed) {
		t.Errorf("the second time: %v", err)
	}
	with := func(f func(*Claims)) string { c := claims(body); f(&c); return s.SignClaims(c) }
	tampered := func() string { // the claims changed, the signature kept
		h := s.SignClaims(claims(body))
		p, sig, _ := strings.Cut(strings.TrimPrefix(h, Scheme+" "), ".")
		raw, _ := base64.RawURLEncoding.DecodeString(p)
		return Scheme + " " + base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(raw), "pod-1", "pod-2", 1))) + "." + sig
	}
	bare := func() string { // signed without the line that says what it is for
		h := s.SignClaims(claims(body))
		p, _, _ := strings.Cut(strings.TrimPrefix(h, Scheme+" "), ".")
		return Scheme + " " + p + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.Key, []byte(p)))
	}
	raw := func(json string) string {
		p := base64.RawURLEncoding.EncodeToString([]byte(json))
		return Scheme + " " + p + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.Key, []byte(signedAs+p)))
	}
	for name, c := range map[string]struct {
		header, method, path, body string
		want                       Code
	}{
		"no header":                 {"", "POST", PathOpen, body, Unsigned},
		"another scheme":            {"Bearer " + strings.TrimPrefix(h, Scheme+" "), "POST", PathOpen, body, Unsigned},
		"a very long one":           {Scheme + " " + strings.Repeat("A", 4096), "POST", PathOpen, body, Unsigned},
		"no signature":              {strings.Split(h, ".")[0] + ".", "POST", PathOpen, body, BadSignature},
		"another key":               {other.SignClaims(claims(body)), "POST", PathOpen, body, BadSignature},
		"claims changed":            {tampered(), "POST", PathOpen, body, BadSignature},
		"signed as another use":     {bare(), "POST", PathOpen, body, BadSignature},
		"an unknown claim":          {raw(`{"pod":"pod-1","admin":true}`), "POST", PathOpen, body, BadEnvelope},
		"not an object":             {raw(`"pod-1"`), "POST", PathOpen, body, BadEnvelope},
		"a session of its own form": {with(func(c *Claims) { c.Session = "S" }), "POST", PathOpen, body, BadEnvelope},
		"no id":                     {with(func(c *Claims) { c.ID = "" }), "POST", PathOpen, body, BadEnvelope},
		"another pod":               {with(func(c *Claims) { c.Pod = "pod-2" }), "POST", PathOpen, body, WrongPod},
		"no pod":                    {with(func(c *Claims) { c.Pod = "" }), "POST", PathOpen, body, WrongPod},
		"expired":                   {with(func(c *Claims) { c.Expires = time.Now().Add(-time.Second).Unix() }), "POST", PathOpen, body, Expired},
		"no expiry":                 {with(func(c *Claims) { c.Expires = 0 }), "POST", PathOpen, body, Expired},
		"valid for too long":        {with(func(c *Claims) { c.Expires = time.Now().Add(62 * time.Second).Unix() }), "POST", PathOpen, body, ValidTooLong},
		"another body":              {with(func(*Claims) {}), "POST", PathOpen, body + " ", WrongRequest},
		"another path":              {with(func(*Claims) {}), "POST", PathNavigate, body, WrongRequest},
		"another method":            {with(func(*Claims) {}), "GET", PathOpen, body, WrongRequest},
	} {
		got, err := v.Verify(c.header, c.method, c.path, []byte(c.body))
		if !errors.Is(err, c.want) || got != (Claims{}) {
			t.Errorf("%s: %v %+v, want %s", name, err, got, c.want)
		}
	}
}

func TestTheIDsAreForgottenWhenTheyExpireAndAFullTableRefuses(t *testing.T) {
	s, v := pair(t)
	now := time.Now()
	v.Now = func() time.Time { return now }
	for i := 0; i < maxSeen; i++ {
		c := claims("")
		c.ID = fmt.Sprintf("id-%016d", i)
		if _, err := v.Verify(s.SignClaims(c), "POST", PathOpen, nil); err != nil {
			t.Fatal(i, err)
		}
	}
	if _, err := v.Verify(s.SignClaims(claims("")), "POST", PathOpen, nil); !errors.Is(err, Replayed) {
		t.Errorf("a full table: %v", err)
	}
	now = now.Add(40 * time.Second)
	c := claims("")
	c.Expires = now.Add(10 * time.Second).Unix()
	if _, err := v.Verify(s.SignClaims(c), "POST", PathOpen, nil); err != nil {
		t.Errorf("after they expired: %v", err)
	}
	if len(v.seen) != 1 {
		t.Errorf("%d ids kept", len(v.seen))
	}
}

func TestThePodTakesOneEd25519PublicKey(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(pub)
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	if k, err := ParsePublicKey(pubPEM); err != nil || !k.Equal(pub) {
		t.Fatal(err)
	}
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	if s, err := NewSigner(privPEM); err != nil || !s.Key.Equal(priv) {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"nothing": nil, "a private key": privPEM, "two keys": append(pubPEM, pubPEM...), "not PEM": []byte("x")} {
		if _, err := ParsePublicKey(b); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestDecodeStrict(t *testing.T) {
	for in, ok := range map[string]bool{
		`{"url":"x"}`: true, ` {"url":"x"} `: true, `{}`: true,
		`{"url":"x","more":1}`: false, `{"url":"x"}{}`: false, `[]`: false, `null`: false, ``: false, `{"url":1}`: false, `{"url":"x"`: false,
	} {
		var a Address
		if err := DecodeStrict([]byte(in), &a); (err == nil) != ok {
			t.Errorf("%q: %v", in, err)
		}
	}
}
