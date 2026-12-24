package proxy

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// Admin is the renderer's way to make a render live and to end it (ADR-0001 D5). It is on a port of its own, behind a
// key file that the renderer and the proxy share, and nothing the browser can reach is on it:
//
//	PUT    /v1/renders/{id}  {"token": "<base64 or hex, at least 16 bytes>", "lifetimeMs": 20000, "maxRequests": 300, ...}  -> 204
//	DELETE /v1/renders/{id}  -> 200 {"requests": ..., "blocked": ..., "bytesIn": ..., "bytesOut": ..., "limit": ..., "refused": [...]}
//
// The limits are optional and are lowered to the proxy's own ceiling when they are larger.
//
// The session manager has a key of its own for browsing sessions (ADR-0001 D15): each key opens its own paths and no other,
// and without a session key every session call is refused.
//
//	PUT    /v1/sessions/{id}         {"token": "...", "lifetimeMs": 3600000, "session": "<hex>", "tenant": "<hex>", "maxPageRequests": 300,
//	                                  "maxPageBytes": ..., "maxResponseBytes": ..., "maxRequests": 5000, "maxBytes": ..., "denyHosts": ["a.example", "*.b.example"]}  -> 204
//	PUT    /v1/sessions/{id}/window  {"durationMs": 30000, "newPage": true}  -> 204, the window is open
//	DELETE /v1/sessions/{id}/window  -> 204, it is closed and its tunnels are cut
//	DELETE /v1/sessions/{id}         -> 200, the usage of a render and {"refusedWhileClosed": ..., "sessionLimit": ..., "ended": ...}
//
// A session call that is refused is answered with a fixed code and nothing else (sessionStatus).
type Admin struct {
	Registry   *Registry
	Key        []byte // the renderer's bearer secret, at least 32 bytes
	Sessions   *Sessions
	SessionKey []byte // the session manager's; optional
}

// CheckAdminKeys says whether the admin port may start with these keys. The session key is optional (none: no sessions).
func CheckAdminKeys(render, session []byte) error {
	switch {
	case len(render) < 32:
		return errors.New("the renderer's admin key must hold at least 32 bytes")
	case len(session) == 0:
		return nil
	case len(session) < 32:
		return errors.New("the session admin key must hold at least 32 bytes")
	case subtle.ConstantTimeCompare(render, session) == 1:
		return errors.New("the session admin key is the renderer's: whoever holds that one could make sessions")
	}
	return nil
}

type registration struct {
	Token            string `json:"token"`
	LifetimeMs       int64  `json:"lifetimeMs"`
	MaxRequests      int    `json:"maxRequests"`
	MaxBytes         int64  `json:"maxBytes"`
	MaxResponseBytes int64  `json:"maxResponseBytes"`
}

func (a *Admin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" { // no key: it says nothing but that the process runs
		io.WriteString(w, "ok\n")
		return
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/sessions/"); ok {
		a.serveSession(w, r, rest, got)
		return
	}
	if len(a.Key) < 32 || subtle.ConstantTimeCompare([]byte(got), a.Key) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/v1/renders/")
	if !ok || id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var reg registration
		body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if err != nil || json.Unmarshal(body, &reg) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		err = a.Registry.Register(id, []byte(reg.Token), time.Duration(reg.LifetimeMs)*time.Millisecond,
			Limits{MaxRequests: reg.MaxRequests, MaxBytes: reg.MaxBytes, MaxResponseBytes: reg.MaxResponseBytes})
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		u, ok := a.Registry.Finish(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(u)
	default:
		w.Header().Set("Allow", "PUT, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

type sessionRegistration struct {
	Token            string   `json:"token"`
	LifetimeMs       int64    `json:"lifetimeMs"`
	Session          string   `json:"session"`
	Tenant           string   `json:"tenant"`
	MaxPageRequests  int      `json:"maxPageRequests"`
	MaxPageBytes     int64    `json:"maxPageBytes"`
	MaxResponseBytes int64    `json:"maxResponseBytes"`
	MaxRequests      int      `json:"maxRequests"`
	MaxBytes         int64    `json:"maxBytes"`
	DenyHosts        []string `json:"denyHosts"`
}

type windowOpening struct {
	DurationMs int64 `json:"durationMs"`
	NewPage    bool  `json:"newPage"`
}

// sessionStatus is the HTTP status of the codes that are not a 400.
var sessionStatus = map[SessionError]int{
	"unauthorized": http.StatusUnauthorized, "not_found": http.StatusNotFound, "method_not_allowed": http.StatusMethodNotAllowed,
	"no_such_session": http.StatusNotFound, "id_in_use": http.StatusConflict, "too_many_sessions": http.StatusConflict,
	// the session is there and over: only its usage can still be had
	"expired": http.StatusGone, "limit_session_requests": http.StatusGone, "limit_session_bytes": http.StatusGone,
}

// serveSession answers /v1/sessions/{rest}: the usage of a session that was ended, nothing, or a code.
func (a *Admin) serveSession(w http.ResponseWriter, r *http.Request, rest, key string) {
	u, err := a.session(r, rest, key)
	var code SessionError
	switch {
	case errors.As(err, &code):
		status := sessionStatus[code]
		if status == 0 {
			status = http.StatusBadRequest
		}
		http.Error(w, string(code), status)
	case u != nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(u)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// session does what the holder of the session key asks for. Every error is a SessionError; the usage comes with a DELETE.
func (a *Admin) session(r *http.Request, rest, key string) (*SessionUsage, error) {
	if a.Sessions == nil || len(a.SessionKey) < 32 || subtle.ConstantTimeCompare([]byte(key), a.SessionKey) != 1 {
		return nil, SessionError("unauthorized")
	}
	id, window := strings.CutSuffix(rest, "/window")
	if id == "" || strings.Contains(id, "/") {
		return nil, SessionError("not_found")
	}
	switch {
	case r.Method == http.MethodPut && window:
		var o windowOpening
		if err := readStrict(r.Body, 4<<10, &o); err != nil {
			return nil, err
		}
		return nil, a.Sessions.OpenWindow(id, millis(o.DurationMs), o.NewPage)
	case r.Method == http.MethodDelete && window:
		return nil, a.Sessions.CloseWindow(id)
	case r.Method == http.MethodPut:
		var reg sessionRegistration
		if err := readStrict(r.Body, 256<<10, &reg); err != nil {
			return nil, err
		}
		return nil, a.Sessions.Register(id, SessionSpec{Token: reg.Token, Life: millis(reg.LifetimeMs), Session: reg.Session, Tenant: reg.Tenant,
			Page:        Limits{MaxRequests: reg.MaxPageRequests, MaxBytes: reg.MaxPageBytes, MaxResponseBytes: reg.MaxResponseBytes},
			MaxRequests: reg.MaxRequests, MaxBytes: reg.MaxBytes, DenyHosts: reg.DenyHosts})
	case r.Method == http.MethodDelete:
		u, err := a.Sessions.Finish(id)
		if err != nil {
			return nil, err
		}
		return &u, nil
	}
	return nil, SessionError("method_not_allowed")
}

// readStrict reads one JSON object of at most limit bytes and nothing after it; a field it does not know is refused.
func readStrict(body io.Reader, limit int64, v any) error {
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return SessionError("bad_request")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		return SessionError("bad_request")
	}
	if _, err := d.Token(); err != io.EOF {
		return SessionError("bad_request")
	}
	return nil
}

// millis is ms as a duration; a number that a duration cannot hold is a refused one, not a small one.
func millis(ms int64) time.Duration {
	if ms < 0 || ms > int64(24*time.Hour/time.Millisecond) {
		return -1
	}
	return time.Duration(ms) * time.Millisecond
}
