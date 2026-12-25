// Package mcp is a copy of idp-web's internal/mcp (commit 4a91784; mcp.go, assertion.go, their tests and the test vectors) for the
// session manager (internal/manager). The references to an ADR in it are to idp-web's. What is different, on purpose:
//
//   - a full replay table refuses (assertion.go, first);
//   - there is no server without a verifier, and nothing that reads the caller nobody signed (idp-web's MetaCaller, and Owner, which
//     makes one string of tenant and subject);
//   - a request is read up to 64 KiB, not a mebibyte;
//   - a refused assertion is logged with the name of the tool only if there is such a tool, and with a reason that is cut;
//   - a tool can have its arguments as they were written (ArgumentsOf), where a name that is there twice is still seen.
//
// Any other fix in one copy belongs in the other.
//
// It serves an MCP 2026-07-28 modern server over Streamable HTTP (JSON responses): server/discover, tools/list and tools/call. The
// admission rules are those of idp-mcp's gateway (copied, ADR-0001 D1): the gateway is the only client this server is meant to have.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// ProtocolVersion is the only revision spoken.
const ProtocolVersion = "2026-07-28"

const (
	metaVersion = "io.modelcontextprotocol/protocolVersion"
	metaCaps    = "io.modelcontextprotocol/clientCapabilities"
	metaServer  = "io.modelcontextprotocol/serverInfo"
)

// maxBody is how much of a request is read, and parsed, before anybody knows who sent it. The largest one the gateway can send here
// is a browser_submit: arguments of 10 KiB as browser_form writes them, in which a JSON that escapes everything outside ASCII needs six bytes for
// three (20 KiB), an assertion of maxAssertion (8 KiB), what else the gateway puts into _meta (the caller unsigned, a trace: less than the
// assertion), and the envelope: under 48 KiB. A browser_navigate, with an address of 2,048 characters, stays under 32 KiB.
const maxBody = 64 << 10

// refusedReason is how much of the reason of a refusal is logged: the header of an assertion is in it before anybody has verified it.
const refusedReason = 200

// JSON-RPC and MCP error codes.
const (
	CodeParse          = -32700
	CodeInvalidRequest = -32600
	CodeNotFound       = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
	CodeMismatch       = -32020
	CodeUnsupported    = -32022
)

// Error is a JSON-RPC error.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Tool is one callable. Call gets the validated arguments object.
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	// OutputSchema is the JSON Schema of the structuredContent of a successful result (MCP 2025-06-18 and later; the root
	// is an object). Nil declares none.
	OutputSchema map[string]any
	Annotations  map[string]any
	Call         func(r *http.Request, args map[string]json.RawMessage) Result
}

// Result is a tool result: text for the model, structured data for programs.
type Result struct {
	Text       string
	Structured any
	IsError    bool
}

// Caller is the caller of a tools/call, as the gateway signed it (assertion.go).
type Caller struct {
	Subject string
	Tenant  string
	Roles   []string
	Client  string
	Actor   string
}

type (
	callerKey    struct{}
	argumentsKey struct{}
)

// CallerFrom returns the caller of a tool request.
func CallerFrom(r *http.Request) Caller { return CallerOf(r.Context()) }

// CallerOf is CallerFrom for a tool that has the request's context.
func CallerOf(ctx context.Context) Caller {
	c, _ := ctx.Value(callerKey{}).(Caller)
	return c
}

// ArgumentsOf returns the arguments of a tool request as they were written, by the request's context, or nil when there are none. The map that Call
// gets has only the last of two with one name.
func ArgumentsOf(ctx context.Context) json.RawMessage {
	raw, _ := ctx.Value(argumentsKey{}).(json.RawMessage)
	return raw
}

// Server is the MCP endpoint.
type Server struct {
	Name, Version string
	Instructions  string
	Tools         []Tool
	byName        map[string]*Tool
	// callers makes every tools/call prove its caller with the gateway's assertion (ADR-0001 D2). There is no server without.
	callers *CallerVerifier
	Log     *slog.Logger
}

// New builds the server. callers is required.
func New(name, version, instructions string, tools []Tool, callers *CallerVerifier) (*Server, error) {
	if callers == nil {
		return nil, errors.New("no verifier of the gateway's caller assertion")
	}
	s := &Server{Name: name, Version: version, Instructions: instructions, Tools: tools, byName: map[string]*Tool{}, callers: callers}
	for i := range s.Tools {
		s.byName[s.Tools[i].Name] = &s.Tools[i]
	}
	return s, nil
}

func write(w http.ResponseWriter, status int, id json.RawMessage, result any, e *Error) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if e != nil {
		msg["error"] = e
	} else {
		msg["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(msg)
}

func validID(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	switch x := v.(type) {
	case string:
		return raw
	case json.Number:
		if _, err := x.Int64(); err == nil {
			return raw
		}
	}
	return nil
}

// ServeHTTP handles POST /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		write(w, http.StatusMethodNotAllowed, nil, nil, &Error{CodeInvalidRequest, "Use POST", nil})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		write(w, http.StatusRequestEntityTooLarge, nil, nil, &Error{CodeInvalidRequest, "Request body too large", nil})
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		write(w, 400, nil, nil, &Error{CodeInvalidRequest, "JSON-RPC batches are not supported", nil})
		return
	}
	var req request
	if json.Unmarshal(trimmed, &req) != nil {
		write(w, 400, nil, nil, &Error{CodeParse, "Parse error", nil})
		return
	}
	id := validID(req.ID)
	if req.JSONRPC != "2.0" || req.Method == "" || (len(req.ID) > 0 && string(bytes.TrimSpace(req.ID)) != "null" && id == nil) {
		write(w, 400, id, nil, &Error{CodeInvalidRequest, "Invalid JSON-RPC request", nil})
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != ProtocolVersion {
		write(w, 400, id, nil, &Error{CodeUnsupported, "Unsupported protocol version",
			map[string]any{"supported": []string{ProtocolVersion}}})
		return
	}
	// The header is required on every request, notifications included (2026-07-28 transport; idp-mcp ADR-0001 D12 made
	// the gateway require it): checked only when present, a client could send a body method the routing headers do not
	// show. It comes after the protocol-version check, as in the gateway, so a client of another revision is told the
	// revision is unsupported, not that a header of this one is missing; and before the notification return, so those
	// are not exempt.
	m := r.Header.Get("Mcp-Method")
	if m == "" {
		write(w, 400, id, nil, &Error{CodeMismatch, "Mcp-Method header is required", nil})
		return
	}
	if m != req.Method {
		write(w, 400, id, nil, &Error{CodeMismatch, "Mcp-Method header does not match the body method", nil})
		return
	}
	if len(id) == 0 { // a notification: accepted, no body
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(req.Params, &params) != nil || params == nil {
		write(w, 400, id, nil, &Error{CodeInvalidParams, "params must be an object", nil})
		return
	}
	var meta map[string]json.RawMessage
	if json.Unmarshal(params["_meta"], &meta) != nil || meta == nil {
		write(w, 400, id, nil, &Error{CodeInvalidParams, "params._meta must be an object", nil})
		return
	}
	var ver string
	if json.Unmarshal(meta[metaVersion], &ver) != nil || ver != ProtocolVersion {
		write(w, 400, id, nil, &Error{CodeMismatch, "MCP header/body protocol version mismatch", nil})
		return
	}
	var caps map[string]json.RawMessage
	if json.Unmarshal(meta[metaCaps], &caps) != nil || caps == nil {
		write(w, 400, id, nil, &Error{CodeInvalidParams, "params._meta is missing " + metaCaps, nil})
		return
	}
	switch req.Method {
	case "server/discover":
		res := map[string]any{"supportedVersions": []string{ProtocolVersion}, "resultType": "complete",
			"capabilities": map[string]any{"tools": map[string]any{}},
			"_meta":        map[string]any{metaServer: map[string]any{"name": s.Name, "version": s.Version}}}
		if s.Instructions != "" {
			res["instructions"] = s.Instructions
		}
		write(w, 200, id, res, nil)
	case "tools/list":
		tools := make([]map[string]any, 0, len(s.Tools))
		for _, t := range s.Tools {
			m := map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema}
			if t.OutputSchema != nil {
				m["outputSchema"] = t.OutputSchema
			}
			if t.Annotations != nil {
				m["annotations"] = t.Annotations
			}
			tools = append(tools, m)
		}
		write(w, 200, id, map[string]any{"tools": tools, "resultType": "complete"}, nil)
	case "tools/call":
		s.call(w, r, id, params)
	default:
		write(w, 404, id, nil, &Error{CodeNotFound, "Method not found: " + req.Method, nil})
	}
}

func (s *Server) call(w http.ResponseWriter, r *http.Request, id json.RawMessage, params map[string]json.RawMessage) {
	var name string
	if json.Unmarshal(params["name"], &name) != nil || name == "" {
		write(w, 400, id, nil, &Error{CodeInvalidParams, "params.name must be a non-empty string", nil})
		return
	}
	if h := r.Header.Get("Mcp-Name"); h != "" && h != name {
		write(w, 400, id, nil, &Error{CodeMismatch, "invalid MCP routing header: Mcp-Name", nil})
		return
	}
	var meta map[string]json.RawMessage
	var assertion string
	_ = json.Unmarshal(params["_meta"], &meta)
	_ = json.Unmarshal(meta[MetaCallerAssertion], &assertion)
	c, err := s.callers.Verify(assertion, "tools/call", params)
	if err != nil {
		if s.Log != nil {
			known, reason := "unknown", err.Error() // nobody has signed the name that was asked for
			if s.byName[name] != nil {
				known = name
			}
			if len(reason) > refusedReason {
				reason = strings.ToValidUTF8(reason[:refusedReason], "") + "…"
			}
			s.Log.Warn("caller assertion refused", "tool", known, "reason", reason, "remote", r.RemoteAddr)
		}
		write(w, http.StatusForbidden, id, nil, &Error{CodeInvalidRequest, ErrAssertion.Error(), nil})
		return
	}
	t := s.byName[name]
	if t == nil {
		write(w, 200, id, nil, &Error{CodeInvalidParams, "Unknown tool: " + name, nil})
		return
	}
	args := map[string]json.RawMessage{}
	if raw, ok := params["arguments"]; ok && string(bytes.TrimSpace(raw)) != "null" {
		if json.Unmarshal(raw, &args) != nil || args == nil {
			write(w, 200, id, nil, &Error{CodeInvalidParams, "arguments must be an object", nil})
			return
		}
	}
	ctx := context.WithValue(context.WithValue(r.Context(), callerKey{}, c), argumentsKey{}, params["arguments"])
	res := t.Call(r.WithContext(ctx), args)
	out := map[string]any{"resultType": "complete", "content": []map[string]any{{"type": "text", "text": res.Text}}}
	if res.Structured != nil {
		out["structuredContent"] = res.Structured
	}
	if res.IsError {
		out["isError"] = true
	}
	write(w, 200, id, out, nil)
}
