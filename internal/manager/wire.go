package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"idp-browser/internal/confirm"
	"idp-browser/internal/proxy"
	wire "idp-browser/internal/sessionwire"
)

// The two that the manager talks to: a session pod, whose browser may have been taken over, so that nothing it answers is
// believed; and the egress proxy's admin port.

// errTooLong: an answer that is longer than any may be.
var errTooLong = errors.New("the answer is too long")

// client makes one connection for one request, because the address of a pod is another pod's a moment later. It follows no
// redirect, uses no proxy of the environment and undoes no compression.
var client = &http.Client{
	Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10,
		DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// exchange sends req and reads the answer, of at most max bytes, within the time of req's context.
func exchange(req *http.Request, max int64) (status int, body []byte, err error) {
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err == nil && int64(len(body)) > max {
		err = errTooLong
	}
	return resp.StatusCode, body, err
}

// request makes a request with a JSON body, or none.
func request(ctx context.Context, method, url string, body any) (*http.Request, []byte, error) {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return nil, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(raw))
	return req, raw, err
}

// signedFor is how long a message is valid: half of what a pod accepts, because the clocks may differ by a few seconds.
const signedFor = 30 * time.Second

// patience is how long the manager waits for an answer. A call has a minute at the gateway, and all it does has to fit into that.
type patience struct {
	answer time.Duration // of a pod to an action: longer than the pod's own limit (actionTime), shorter than the window
	claim  time.Duration
	close  time.Duration // the pod kills its browser before it answers
	proxy  time.Duration

	// list is for the list of the pods, the same when a call waits for it and when they are tidied up: this process is not ready when a call
	// could not get one
	list     time.Duration
	identity time.Duration // for the pods to say who they are, all of them together
	name     time.Duration // to look up the proxy
	retire   time.Duration // to delete a pod and to see that it is gone
	round    time.Duration // to tidy up: what is left is for the next time
}

// forAction is what a window needs: to be opened, the pod's answer, to be closed. forClaim is that and a pod before it, which is told where
// the proxy is. forOpen is that and the list of the pods.
func (p patience) forAction() time.Duration { return p.proxy + p.answer + p.proxy }
func (p patience) forClaim() time.Duration  { return p.name + p.proxy + p.claim + p.forAction() }
func (p patience) forOpen() time.Duration   { return p.list + p.identity + p.forClaim() }

var usual = patience{answer: 28 * time.Second, claim: 5 * time.Second, close: 7 * time.Second, proxy: 4 * time.Second,
	list: 2 * time.Second, identity: identityTime, name: 1500 * time.Millisecond, retire: 5 * time.Second, round: 30 * time.Second}

// tell sends one message to the pod of l and reads its answer into out. Every error is a failure: what the pod refused, by the
// table of codes.go, or the pod itself, after which it is not used any more. The caller's going away does not stop it: what the
// pod does would go on, and nobody would know of it.
func (m *Manager) tell(ctx context.Context, l *lease, path string, in, out any, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	defer cancel()
	broken := func(why string) error { return &failure{code: cPodFailed, over: true, why: path + ": " + why} }
	req, body, err := request(ctx, http.MethodPost, "http://"+l.pod.Addr+path, in)
	if err != nil {
		return broken("no request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", m.cfg.Signer.Sign(l.pod.ID, l.session, http.MethodPost, path, body, signedFor))
	status, raw, err := exchange(req, wire.MaxAnswer)
	var op *net.OpError
	switch {
	case errors.As(err, &op) && op.Op == "dial": // nobody is there: the pod is gone, and has not heard of this
		return &failure{code: cEnded, over: true, why: path + ": no pod answers", sent: onlyFor(path, wire.SentNo)}
	case errors.Is(err, errTooLong):
		return broken("an answer that is too long")
	case ctx.Err() != nil:
		return broken("no answer in time")
	case err != nil:
		return broken("no answer")
	case status == http.StatusOK:
		if wire.DecodeStrict(raw, out) != nil {
			return broken("an answer that is not one")
		}
		return nil
	}
	var f wire.Failure
	if wire.DecodeStrict(raw, &f) != nil {
		return broken(fmt.Sprintf("status %d and no reason", status))
	}
	c, sent := f.Error.Code, onlyFor(path, f.Error.Sent)
	if c == wire.AlreadyClaimed || c == wire.ClaimFailed {
		return &failure{code: cPodFailed, over: true, taken: c == wire.AlreadyClaimed, why: string(c)}
	}
	to, known := ofPod[c]
	if form, ok := ofForm[c]; ok && (path == wire.PathForm || path == wire.PathSubmit) {
		to, known = form, true
	}
	if answer, ok := ofAnswer[c]; ok && path == wire.PathSubmit {
		to, known = answer, true
	}
	if !known || wire.HTTPStatus(c) != status {
		no := &failure{code: cPodFailed, over: true, why: path + ": a refusal it has no reason for"} // its word is not repeated, not even in the log
		if wire.HTTPStatus(c) == status {
			no.sent = sent
		}
		return no
	}
	no := &failure{code: to, why: path + ": " + string(c), over: to == cEnded, sent: sent, status: f.Error.Status}
	switch to {
	case cOffSite:
		no.host = f.Error.Host
	case cNotAllowed:
		if f.Error.Detail == "denied_host" {
			no.code = cDenied
		}
	case cBadAddress:
		if asked, ok := in.(wire.Address); ok {
			no.address = m.otherForm(f.Error.Address, asked.URL)
		}
	}
	return no
}

// onlyFor is what is known of a form that was to be sent, when the message was to send one; anything but a clear yes or no is nothing.
func onlyFor(path, sent string) string {
	if path == wire.PathSubmit && (sent == wire.SentNo || sent == wire.SentYes) {
		return sent
	}
	return ""
}

// otherForm is the address a pod offers in place of one it refused for its form, if it is an address, and one of the host that was
// asked for. The member confirms it like any other.
func (m *Manager) otherForm(offered, asked string) string {
	form, err := m.pageAddress(offered)
	if a, aerr := confirm.Parse(asked, m.addresses()); err != nil || aerr != nil || a.Host != form.Host {
		return ""
	}
	return showAddress(offered)
}

// egress is the session admin of the proxy (internal/proxy/admin.go).
type egress struct {
	base string // http://host:3129
	key  string
	time time.Duration
}

// refusedByProxy is a code of the proxy: the registration is over, or it was asked for something wrong.
type refusedByProxy string

func (e refusedByProxy) Error() string { return "the proxy says " + string(e) }

var proxyCode = regexp.MustCompile(`^[a-z_]{1,40}$`)

func (e *egress) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.time)
	defer cancel()
	req, _, err := request(ctx, method, e.base+"/v1/sessions/"+path, in)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	status, raw, err := exchange(req, 64<<10)
	switch {
	case err != nil:
		return err
	case status == http.StatusNoContent && out == nil:
		return nil
	case status == http.StatusOK && out != nil:
		return json.Unmarshal(raw, out)
	}
	if c := strings.TrimSpace(string(raw)); proxyCode.MatchString(c) {
		return refusedByProxy(c)
	}
	return fmt.Errorf("the proxy answers %d", status)
}

// sessionBytes is the most a session may load in all: the proxy's own ceiling (internal/proxy/sessions.go), named here because it is
// also what a session is taken to have used when the proxy cannot say.
const sessionBytes = 300 << 20

func (e *egress) register(ctx context.Context, l *lease, life time.Duration, session, tenant string, deny []string) error {
	return e.call(ctx, http.MethodPut, l.registration, map[string]any{"token": l.token, "lifetimeMs": life.Milliseconds(),
		"session": session, "tenant": tenant, "maxBytes": sessionBytes, "denyHosts": deny}, nil)
}

func (e *egress) openWindow(ctx context.Context, l *lease, newPage bool) error {
	return e.call(ctx, http.MethodPut, l.registration+"/window", map[string]any{"durationMs": proxy.MaxWindow.Milliseconds(), "newPage": newPage}, nil)
}

func (e *egress) closeWindow(ctx context.Context, l *lease) error {
	return e.call(ctx, http.MethodDelete, l.registration+"/window", nil, nil)
}

func (e *egress) finish(ctx context.Context, l *lease) (proxy.SessionUsage, error) {
	var u proxy.SessionUsage
	err := e.call(ctx, http.MethodDelete, l.registration, nil, &u)
	return u, err
}

// healthy: the admin port answers.
func (e *egress) healthy(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, e.time)
	defer cancel()
	req, _, err := request(ctx, http.MethodGet, e.base+"/healthz", nil)
	if err != nil {
		return err
	}
	status, _, err := exchange(req, 4<<10)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("the proxy answers %d", status)
	}
	return err
}
