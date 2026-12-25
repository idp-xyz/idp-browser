package mcp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ownKey is a gateway of the tests: what it signs (withAssertion) the servers of the tests accept.
var ownKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)

const ownAudience = "http://web:8580/mcp"

func newServer(t *testing.T, tools []Tool) *Server {
	t.Helper()
	der, _ := x509.MarshalPKIXPublicKey(&ownKey.PublicKey)
	v, err := NewCallerVerifier(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), ownAudience)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New("t", "1", "", tools, v)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func echo(t *testing.T) *Server {
	return newServer(t, []Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"},
		Call: func(_ *http.Request, a map[string]json.RawMessage) Result {
			return Result{Text: string(a["x"]), Structured: map[string]any{"x": string(a["x"])}}
		}}})
}

// withAssertion signs the params of a tools/call as the gateway does.
func withAssertion(t *testing.T, params string) string {
	t.Helper()
	var p map[string]json.RawMessage
	var m map[string]any
	if json.Unmarshal([]byte(params), &p) != nil || json.Unmarshal(p["_meta"], &m) != nil {
		t.Fatalf("params %s", params)
	}
	req, err := requestDigest("tools/call", p)
	if err != nil {
		t.Fatal(err)
	}
	kid, _ := keyID(&ownKey.PublicKey)
	now := time.Now()
	m[MetaCallerAssertion] = forge(t, ownKey, map[string]any{"alg": "ES256", "typ": assertionType, "kid": kid},
		map[string]any{"aud": ownAudience, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": rand.Text(), "sub": "ann", "tenant_id": "t1", "req": req})
	p["_meta"], _ = json.Marshal(m)
	out, _ := json.Marshal(p)
	return string(out)
}

func post(t *testing.T, s *Server, headers map[string]string, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	// Mcp-Method is required: unless a test names it (an empty value sends none), it is the body's own method, as every
	// real client sends it.
	if _, named := headers["Mcp-Method"]; !named {
		var b struct{ Method string }
		_ = json.Unmarshal([]byte(body), &b)
		if b.Method != "" {
			r.Header.Set("Mcp-Method", b.Method)
		}
	}
	if r.Header.Get("Mcp-Method") == "" {
		r.Header.Del("Mcp-Method")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w, m
}

var ok = map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Content-Type": "application/json"}

const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

func TestDiscoverIsStrictlyModernAndOffersTools(t *testing.T) {
	w, m := post(t, echo(t), ok, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{`+meta+`}}`)
	res, _ := m["result"].(map[string]any)
	if w.Code != 200 || res["resultType"] != "complete" || len(res["supportedVersions"].([]any)) != 1 || res["supportedVersions"].([]any)[0] != "2026-07-28" {
		t.Fatalf("%d %v", w.Code, m)
	}
	if _, ok := res["capabilities"].(map[string]any)["tools"]; !ok {
		t.Fatal("no tools capability")
	}
	info := res["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"].(map[string]any)
	if info["name"] != "t" {
		t.Fatalf("%v", info)
	}
}

func TestToolsListAndCall(t *testing.T) {
	_, m := post(t, echo(t), ok, `{"jsonrpc":"2.0","id":"a","method":"tools/list","params":{`+meta+`}}`)
	tools := m["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "echo" {
		t.Fatalf("%v", m)
	}
	h := map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Method": "tools/call", "Mcp-Name": "echo"}
	w, m := post(t, echo(t), h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":`+withAssertion(t, `{"name":"echo","arguments":{"x":5},`+meta+`}`)+`}`)
	res := m["result"].(map[string]any)
	if w.Code != 200 || res["resultType"] != "complete" || res["content"].([]any)[0].(map[string]any)["text"] != "5" || res["structuredContent"] == nil {
		t.Fatalf("%d %v", w.Code, m)
	}
}

func TestAdmissionRules(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		body    string
		status  int
		code    float64
	}{
		{"no version header", nil, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + meta + `}}`, 400, CodeUnsupported},
		{"old version", map[string]string{"MCP-Protocol-Version": "2025-06-18"}, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + meta + `}}`, 400, CodeUnsupported},
		{"legacy initialize", ok, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{` + meta + `}}`, 404, CodeNotFound},
		{"batch", ok, `[{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`, 400, CodeInvalidRequest},
		{"garbage", ok, `{`, 400, CodeParse},
		{"method header mismatch", map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Method": "tools/call"}, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + meta + `}}`, 400, CodeMismatch},
		{"no method header", map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Method": ""}, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + meta + `}}`, 400, CodeMismatch},
		{"no method header on a notification", map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Method": ""}, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`, 400, CodeMismatch},
		{"no version header and no method header", map[string]string{"Mcp-Method": ""}, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + meta + `}}`, 400, CodeUnsupported},
		{"no _meta", ok, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, 400, CodeInvalidParams},
		{"body version differs", ok, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2025-06-18","io.modelcontextprotocol/clientCapabilities":{}}}}`, 400, CodeMismatch},
		{"no capabilities", ok, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`, 400, CodeInvalidParams},
		{"ping is removed", ok, `{"jsonrpc":"2.0","id":1,"method":"ping","params":{` + meta + `}}`, 404, CodeNotFound},
		{"fractional id", ok, `{"jsonrpc":"2.0","id":1.5,"method":"tools/list","params":{` + meta + `}}`, 400, CodeInvalidRequest},
		{"name header mismatch", map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Name": "other"}, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo",` + meta + `}}`, 400, CodeMismatch},
	}
	for _, c := range cases {
		w, m := post(t, echo(t), c.headers, c.body)
		e, _ := m["error"].(map[string]any)
		if w.Code != c.status || e == nil || e["code"] != c.code {
			t.Errorf("%s: %d %v", c.name, w.Code, m)
		}
	}
}

func TestTheMethodHeaderIsRequiredAndMustMatchTheBody(t *testing.T) {
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + meta + `}}`
	h := func(method string) map[string]string {
		return map[string]string{"MCP-Protocol-Version": ProtocolVersion, "Mcp-Method": method}
	}
	w, m := post(t, echo(t), h(""), body)
	e, _ := m["error"].(map[string]any)
	if w.Code != 400 || e == nil || e["code"] != float64(CodeMismatch) || !strings.Contains(e["message"].(string), "required") {
		t.Fatalf("without the header: %d %v", w.Code, m)
	}
	w, m = post(t, echo(t), h("tools/call"), body)
	e, _ = m["error"].(map[string]any)
	if w.Code != 400 || e == nil || e["code"] != float64(CodeMismatch) || !strings.Contains(e["message"].(string), "does not match") {
		t.Fatalf("with another method: %d %v", w.Code, m)
	}
	if w, m = post(t, echo(t), h("tools/list"), body); w.Code != 200 || m["result"] == nil {
		t.Fatalf("with the matching header: %d %v", w.Code, m)
	}
	// a notification has no response body but is not exempt
	note := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`
	if w, _ = post(t, echo(t), h(""), note); w.Code != 400 {
		t.Fatalf("a notification without the header: %d", w.Code)
	}
	if w, _ = post(t, echo(t), h("notifications/cancelled"), note); w.Code != 202 {
		t.Fatalf("a notification with the header: %d", w.Code)
	}
}

// The assertion signs the arguments, but of two with one name a map keeps the last. A tool that has to know gets them as they were written.
func TestAToolCanHaveItsArgumentsAsTheyWereWritten(t *testing.T) {
	var got json.RawMessage
	s := newServer(t, []Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}, Call: func(r *http.Request, _ map[string]json.RawMessage) Result {
		got = ArgumentsFrom(r)
		return Result{Text: "x"}
	}}})
	for params, want := range map[string]string{`"arguments":{"x":1,"x":2, "y":"\u005b"},`: `{"x":1,"x":2, "y":"\u005b"}`, ``: ``} {
		if w, m := post(t, s, ok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+withRawArguments(t, `{"name":"echo",`+params+meta+`}`)+`}`); w.Code != 200 || string(got) != want {
			t.Errorf("%d %v: got %s, want %s", w.Code, m, got, want)
		}
	}
	if ArgumentsFrom(httptest.NewRequest(http.MethodPost, "/", nil)) != nil {
		t.Error("arguments of a request that has none")
	}
}

// withRawArguments is withAssertion without a change to how the arguments are written, which encoding/json would make.
func withRawArguments(t *testing.T, params string) string {
	t.Helper()
	var signed struct {
		Meta json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal([]byte(withAssertion(t, params)), &signed); err != nil {
		t.Fatal(err)
	}
	return strings.Replace(params, strings.TrimPrefix(meta, `"_meta":`), string(signed.Meta), 1)
}

func TestUnknownToolAndBadArguments(t *testing.T) {
	_, m := post(t, echo(t), ok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+withAssertion(t, `{"name":"nope",`+meta+`}`)+`}`)
	if m["error"].(map[string]any)["code"] != float64(CodeInvalidParams) {
		t.Fatalf("%v", m)
	}
	_, m = post(t, echo(t), ok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+withAssertion(t, `{"name":"echo","arguments":[1],`+meta+`}`)+`}`)
	if m["error"].(map[string]any)["code"] != float64(CodeInvalidParams) {
		t.Fatalf("%v", m)
	}
}

func TestOnlyPostAndNotificationsAreAccepted(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	w := httptest.NewRecorder()
	echo(t).ServeHTTP(w, r)
	if w.Code != 405 {
		t.Fatalf("%d", w.Code)
	}
	w, _ = post(t, echo(t), ok, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`)
	if w.Code != 202 {
		t.Fatalf("%d", w.Code)
	}
}

// With a verifier configured a tools/call without an assertion is refused with 403 before the tool is looked up, let
// alone run; the two methods the gateway uses without a caller (its discovery and its drift check) still answer.
func TestWithAVerifierACallWithoutAnAssertionIsRefusedAndTheToolNeverRuns(t *testing.T) {
	ran := 0
	s := newServer(t, []Tool{{Name: "web_search", InputSchema: map[string]any{"type": "object"},
		Call: func(*http.Request, map[string]json.RawMessage) Result { ran++; return Result{Text: "ran"} }}})
	w, m := post(t, s, ok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"web_search","arguments":{},`+meta+`}}`)
	if w.Code != http.StatusForbidden || ran != 0 || m["error"] == nil {
		t.Fatalf("%d, the tool ran %d times: %v", w.Code, ran, m)
	}
	if w, m := post(t, s, ok, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{`+meta+`}}`); w.Code != 200 || m["result"] == nil {
		t.Fatalf("tools/list needs no caller: %d %v", w.Code, m)
	}
	if w, m := post(t, s, ok, `{"jsonrpc":"2.0","id":3,"method":"server/discover","params":{`+meta+`}}`); w.Code != 200 || m["result"] == nil {
		t.Fatalf("server/discover needs no caller: %d %v", w.Code, m)
	}
}
