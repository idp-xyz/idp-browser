// Package mcptest is a gateway for tests: it signs the caller assertion of idp-mcp (ADR-0001 D44 there) and calls a tool with it,
// as the real gateway does. Only tests use it.
package mcptest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"time"

	"idp-browser/internal/mcp"
)

// Gateway holds a signing key of its own.
type Gateway struct {
	key      *ecdsa.PrivateKey
	audience string
	Public   []byte           // PEM, for mcp.NewCallerVerifier
	Now      func() time.Time // of the assertions; nil is time.Now
}

// New makes a gateway whose assertions are for audience.
func New(audience string) *Gateway {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		panic(err)
	}
	return &Gateway{key: key, audience: audience, Public: pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})}
}

// plain is the canonical JSON the digest is made of: keys sorted, no HTML escapes.
func plain(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		panic(err)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// Request is the body of a tools/call of tool for a member. arguments is any JSON object; more is put into the claims.
func (g *Gateway) Request(tenant, member, tool string, arguments any, more map[string]any) []byte {
	var args any
	raw, err := json.Marshal(arguments)
	if err != nil {
		panic(err)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&args); err != nil {
		panic(err)
	}
	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	sum := sha256.Sum256(plain(map[string]any{"method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}))
	claims := map[string]any{"iss": "idp-mcp-gateway:test", "aud": g.audience, "iat": now().Unix(), "exp": now().Add(time.Minute).Unix(), "jti": rand.Text(),
		"sub": member, "tenant_id": tenant, "roles": []string{"member"}, "client": "idp-host", "actor": "idp-host", "req": "sha256:" + hex.EncodeToString(sum[:])}
	for k, v := range more {
		claims[k] = v
	}
	return plain(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args,
		"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": mcp.ProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}, mcp.MetaCallerAssertion: g.sign(claims)}}})
}

func (g *Gateway) sign(claims map[string]any) string {
	pub, err := g.key.PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	kid := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + enc(pub[1:33]) + `","y":"` + enc(pub[33:]) + `"}`))
	in := enc(plain(map[string]string{"alg": "ES256", "kid": enc(kid[:]), "typ": "idp-caller+jwt"})) + "." + enc(plain(claims))
	sum := sha256.Sum256([]byte(in))
	r, s, err := ecdsa.Sign(rand.Reader, g.key, sum[:])
	if err != nil {
		panic(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return in + "." + enc(sig)
}

// Answer is what came back.
type Answer struct {
	Status     int
	Text       string
	IsError    bool
	Structured map[string]any
	Code       string // structuredContent.errorCode
	Error      string // the JSON-RPC error's message
	Raw        []byte
}

// Post sends a body to h as the gateway does.
func Post(h http.Handler, method, tool string, body []byte) Answer {
	r := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("MCP-Protocol-Version", mcp.ProtocolVersion)
	r.Header.Set("Mcp-Method", method)
	if tool != "" {
		r.Header.Set("Mcp-Name", tool)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	a := Answer{Status: w.Code, Raw: w.Body.Bytes()}
	var m struct {
		Result struct {
			Content    []struct{ Text string }
			IsError    bool
			Structured map[string]any `json:"structuredContent"`
		}
		Error struct{ Message string }
	}
	if json.Unmarshal(a.Raw, &m) == nil {
		a.IsError, a.Structured, a.Error = m.Result.IsError, m.Result.Structured, m.Error.Message
		if len(m.Result.Content) > 0 {
			a.Text = m.Result.Content[0].Text
		}
		a.Code, _ = a.Structured["errorCode"].(string)
	}
	return a
}

// Call calls a tool for a member.
func (g *Gateway) Call(h http.Handler, tenant, member, tool string, arguments any) Answer {
	return Post(h, "tools/call", tool, g.Request(tenant, member, tool, arguments, nil))
}
