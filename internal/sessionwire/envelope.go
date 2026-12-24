// Package sessionwire is what the session manager and a session pod say to each other (ADR-0001 D22; the README has the
// format in short). The pod uses the Verifier, the manager the Signer; both use the types of messages.go.
//
// Every message that does anything carries
//
//	Authorization: Idp-Session <claims>.<signature>
//
// both base64url without padding: the claims are the JSON of Claims, the signature is Ed25519 over the line
// "idp-browser-session/1" LF and the claims as they were sent (the base64url text). There is no algorithm to choose and no key
// to name: the pod holds one public key. A message is for one pod, one session, one method, path and body, for at most a
// minute, and once.
package sessionwire

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	Scheme = "Idp-Session"
	// MaxValid is the longest a message may still be valid when it arrives.
	MaxValid = time.Minute

	signedAs    = "idp-browser-session/1\n"
	maxEnvelope = 2048
	maxSeen     = 4096 // ids remembered: only the manager's own messages get that far, and a full table refuses
)

// Claims are what the manager signs about a message.
type Claims struct {
	Pod     string `json:"pod"`     // GET /v1/identity: the pod's UID, not its address, which is used again
	Session string `json:"session"` // 32 lower-case hex digits
	Expires int64  `json:"exp"`     // Unix seconds
	ID      string `json:"id"`      // 16 to 64 characters of A-Z a-z 0-9 _ -, never used twice
	Method  string `json:"method"`
	Path    string `json:"path"`
	Body    string `json:"body"` // SHA-256 of the body as sent, hex
}

var (
	sessionShape = regexp.MustCompile(`^[0-9a-f]{32}$`)
	idShape      = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
)

// Digest is Claims.Body for a body.
func Digest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Signer makes the envelopes. It is the manager's; here only tests use it.
type Signer struct{ Key ed25519.PrivateKey }

// NewSigner reads a PKCS#8 PEM.
func NewSigner(pemBytes []byte) (*Signer, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("not an Ed25519 key")
	}
	return &Signer{Key: key}, nil
}

// Sign returns the Authorization header of one message, valid for d from now.
func (s *Signer) Sign(pod, session, method, path string, body []byte, d time.Duration) string {
	return s.SignClaims(Claims{Pod: pod, Session: session, Expires: time.Now().Add(d).Unix(), ID: rand.Text(), Method: method, Path: path, Body: Digest(body)})
}

// SignClaims signs c as it is.
func (s *Signer) SignClaims(c Claims) string {
	b, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(b)
	return Scheme + " " + p + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.Key, []byte(signedAs+p)))
}

// ParsePublicKey reads the pod's key: one PEM block, PKIX, Ed25519.
func ParsePublicKey(pemBytes []byte) (ed25519.PublicKey, error) {
	block, rest := pem.Decode(pemBytes)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("no PEM public key")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("more than one key: the pod holds one")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("not an Ed25519 key")
	}
	return key, nil
}

// Verifier checks the envelopes for one pod.
type Verifier struct {
	Key ed25519.PublicKey
	Pod string

	Now  func() time.Time // default time.Now
	mu   sync.Mutex
	seen map[string]int64
}

// Verify says whether header is the manager's word about exactly this message, now and for the first time. The claims come
// back only with a nil error; an error is one of the codes of the envelope (codes.go).
func (v *Verifier) Verify(header, method, path string, body []byte) (Claims, error) {
	var c Claims
	scheme, token, _ := strings.Cut(header, " ")
	if scheme != Scheme || token == "" || len(token) > maxEnvelope {
		return c, Unsigned
	}
	p, sig, ok := strings.Cut(token, ".")
	s, err := base64.RawURLEncoding.Strict().DecodeString(sig)
	if !ok || err != nil || len(v.Key) != ed25519.PublicKeySize || !ed25519.Verify(v.Key, []byte(signedAs+p), s) {
		return c, BadSignature
	}
	// from here on it is the manager that speaks; what it says is checked all the same
	raw, err := base64.RawURLEncoding.Strict().DecodeString(p)
	if err != nil || DecodeStrict(raw, &c) != nil || !sessionShape.MatchString(c.Session) || !idShape.MatchString(c.ID) {
		return Claims{}, BadEnvelope
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	left := time.Unix(c.Expires, 0).Sub(now())
	switch {
	case v.Pod == "" || subtle.ConstantTimeCompare([]byte(c.Pod), []byte(v.Pod)) != 1:
		return Claims{}, WrongPod
	case left <= 0:
		return Claims{}, Expired
	case left > MaxValid:
		return Claims{}, ValidTooLong
	case c.Method != method || c.Path != path || c.Body != Digest(body):
		return Claims{}, WrongRequest
	}
	if !v.first(c.ID, c.Expires, now().Unix()) {
		return Claims{}, Replayed
	}
	return c, nil
}

// first records id until exp and says whether it is new. A table full of ids that are still valid refuses.
func (v *Verifier) first(id string, exp, now int64) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = map[string]int64{}
	}
	for k, e := range v.seen {
		if e < now {
			delete(v.seen, k)
		}
	}
	if _, dup := v.seen[id]; dup || len(v.seen) >= maxSeen {
		return false
	}
	v.seen[id] = exp
	return true
}

// DecodeStrictly is DecodeStrict for the body of a message: what is wrong with it is BadRequest.
func DecodeStrictly(b []byte, v any) error {
	if DecodeStrict(b, v) != nil {
		return BadRequest
	}
	return nil
}

// DecodeStrict reads one JSON object and nothing after it; a field that v does not have is refused.
func DecodeStrict(b []byte, v any) error {
	if t := bytes.TrimLeft(b, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return errors.New("not an object")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("more than one value")
	}
	return nil
}
