package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// What somebody without a signature can make this server do: read a request of a bounded size and write one short line about it.
func TestACallerWithoutASignatureFillsNeitherTheLogNorTheMemory(t *testing.T) {
	enc := func(v map[string]string) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	long := strings.Repeat("x", 5000)
	for name, c := range map[string]struct{ tool, assertion, says string }{
		"a long name":    {strings.Repeat("Tool ", 10_000), "", `"tool":"unknown"`},
		"a name of ours": {"echo", "", `"tool":"echo"`},
		"a long alg":     {"echo", enc(map[string]string{"alg": long}) + ".e30.AA", `"reason":"header alg`},
		"a long kid":     {"echo", enc(map[string]string{"alg": "ES256", "typ": assertionType, "kid": strings.Repeat("界", 1500)}) + ".e30.AA", "does not hold"},
	} {
		var log bytes.Buffer
		s := echo(t)
		s.Log = slog.New(slog.NewJSONHandler(&log, nil))
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + c.tool + `",` + strings.Replace(meta, `{`, `{"`+MetaCallerAssertion+`":"`+c.assertion+`",`, 1) + `}}`
		if w, _ := post(t, s, ok, body); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, w.Code)
		}
		if n := strings.Count(log.String(), "\n"); n != 1 || log.Len() > 600 || !strings.Contains(log.String(), c.says) || strings.Contains(log.String(), "Tool Tool") {
			t.Errorf("%s: %d lines of %d bytes: %.300s", name, n, log.Len(), log.String())
		}
	}
	// a request is read up to a bound, which the largest one the gateway can send is well within: an address of 2,048 characters that
	// JSON writes as six each, an assertion as long as any that is read, and as much again beside it
	call := func(url, beside string) int {
		p, _ := json.Marshal(map[string]any{"name": "echo", "arguments": map[string]any{"x": url}, "_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion": ProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}, "io.idp.telos/caller": beside}})
		w, _ := post(t, echo(t), ok, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+withAssertion(t, string(p))+`}`)
		return w.Code
	}
	if code := call(strings.Repeat("<", 2048), strings.Repeat("r", 2*maxAssertion)); code != 200 {
		t.Errorf("the largest request: %d", code)
	}
	if code := call("", strings.Repeat("r", 64<<10)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("a request beyond the bound: %d", code)
	}
}
