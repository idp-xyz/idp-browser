package session

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"idp-browser/internal/devtools"
	wire "idp-browser/internal/sessionwire"
)

const sid = "0123456789abcdef0123456789abcdef"

// stub is a pod whose browser is a process that says nothing.
func stub(t *testing.T) (*Pod, *wire.Signer) {
	t.Helper()
	conn, err := devtools.Start("/bin/cat", nil, nil, nil)
	if err != nil {
		t.Skip(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	p := &Pod{cfg: Config{PodID: "pod-1", ProfileDir: t.TempDir(), MemoryMB: 1000}, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		verify: &wire.Verifier{Key: pub, Pod: "pod-1"}, state: wire.Fresh, done: make(chan struct{}), memory: func(int) int64 { return 1 << 20 },
		b: &browser{conn: conn, send: conn.Send, rules: &rules{}, dir: t.TempDir(), gone: map[string]bool{}, refOf: map[string]string{}}}
	p.ctx, p.stop = context.WithCancel(context.Background())
	t.Cleanup(func() { p.End("test over") })
	return p, &wire.Signer{Key: priv}
}

func (p *Pod) say(s *wire.Signer, path, body string) (int, wire.Problem, []byte) {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", s.Sign("pod-1", sid, http.MethodPost, path, []byte(body), 30*time.Second))
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	var f wire.Failure
	_ = json.Unmarshal(w.Body.Bytes(), &f)
	return w.Code, f.Error, w.Body.Bytes()
}

const goodClaim = `{"proxy":"127.0.0.1:1","registration":"0123456789abcdef0123456789abcdef","token":"0123456789abcdef0123456789abcdef","lifeMs":60000,"idleMs":60000,"actionMs":5000}`

func ended(t *testing.T, p *Pod, why string) {
	t.Helper()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the pod goes on")
	}
	if p.Reason() != why {
		t.Errorf("ended for %q, want %q", p.Reason(), why)
	}
}

func TestAMistakeEndsTheSession(t *testing.T) {
	p, s := stub(t)
	if code, _, raw := p.say(s, wire.PathClaim, goodClaim); code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	_, err := p.do(message{false, action(false, func(p *Pod, _ context.Context, _ []byte) (any, error) {
		p.b.mu.Lock() // and leaves it held
		panic("a mistake")
	})}, wire.Claims{}, nil)
	if got := p.problem(err); got.Code != wire.SessionEnded || got.Ended != wire.EndFault {
		t.Errorf("%+v", got)
	}
	ended(t, p, wire.EndFault)

	p, s = stub(t) // in the middle of a claim, before anything is there that would end the pod
	p.memory = func(int) int64 { panic("a mistake") }
	if code, no, _ := p.say(s, wire.PathClaim, goodClaim); code != http.StatusGone || no.Ended != wire.EndFault {
		t.Errorf("%d %+v", code, no)
	}
	ended(t, p, wire.EndFault)
}

func TestAPodWhoseMemoryCannotBeReadTakesNoSession(t *testing.T) {
	p, s := stub(t)
	p.memory = func(int) int64 { return 0 }
	if _, no, _ := p.say(s, wire.PathClaim, goodClaim); no.Code != wire.ClaimFailed {
		t.Errorf("%+v", no)
	}
	ended(t, p, wire.EndClaim)
}

// The mark is there before anything else of a claim, and stays when the session has ended.
func TestAClaimLeavesItsMarkWhateverBecomesOfIt(t *testing.T) {
	for _, body := range []string{goodClaim, `{"proxy":"nonsense"}`} {
		p, s := stub(t)
		p.say(s, wire.PathClaim, body)
		p.End(wire.EndClosed)
		if CheckEmpty([]string{p.cfg.ProfileDir}) == nil {
			t.Errorf("no mark after %.30s", body)
		}
	}
	p, s := stub(t)
	p.cfg.ProfileDir = "/nonexistent"
	if _, no, _ := p.say(s, wire.PathClaim, goodClaim); no.Code != wire.ClaimFailed {
		t.Errorf("claimed without a mark: %+v", no)
	}
}

// The manager opens the network before it sends a message of a kind that loads. The page has seen that when the message is
// refused, too.
func TestEveryMessageThatLoadsIsVisibleToThePage(t *testing.T) {
	p, s := stub(t)
	if _, no, _ := p.say(s, wire.PathFollow, `{"ref":"e1","generation":1}`); no.Code != wire.NotClaimed || !no.PageVisible {
		t.Errorf("%+v", no)
	}
	if code, _, raw := p.say(s, wire.PathClaim, goodClaim); code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	for _, c := range []struct {
		path, body string
		want       wire.Code
		visible    bool
	}{
		{wire.PathOpen, `{"url":"https://exämple.com/"}`, wire.BadAddress, true},
		{wire.PathOpen, `{"url":"http://10.0.0.1/"}`, wire.NotAllowed, true},
		{wire.PathNavigate, `{"url":1}`, wire.BadRequest, true},
		{wire.PathFollow, `{"ref":"e1","generation":9}`, wire.StaleRef, true},
		{wire.PathFollow, `{"ref":"x","generation":9}`, wire.BadRequest, true},
		{wire.PathBack, `{}`, wire.NoPrevious, true},
		{wire.PathScroll, `{}`, wire.NoPage, true},
		{wire.PathSnapshot, `{}`, wire.NoPage, false},
		{wire.PathLink, `{"ref":"e1","generation":9}`, wire.StaleRef, false},
		{wire.PathExtract, `{}`, wire.NoPage, false},
		{wire.PathStatus, `{"x":1}`, wire.BadRequest, false},
		{wire.PathForm, `{"form":"f1","generation":1}`, wire.StaleRef, false}, // to read one is not
		{wire.PathForm, `{"form":"e1","generation":1}`, wire.BadRequest, false},
		{wire.PathSubmit, `{"form":"f1","digest":"d","button":"f1.b1","values":[]}`, wire.StaleRef, true},
	} {
		if _, no, _ := p.say(s, c.path, c.body); no.Code != c.want || no.PageVisible != c.visible {
			t.Errorf("%s %s: %+v, want %s, visible %v", c.path, c.body, no, c.want, c.visible)
		}
	}
	p.act.Store(true)
	if _, no, _ := p.say(s, wire.PathScroll, `{}`); no.Code != wire.Busy || !no.PageVisible {
		t.Errorf("%+v", no)
	}
	p.act.Store(false)
	p.End(wire.EndClosed)
	if _, no, _ := p.say(s, wire.PathScroll, `{}`); no.Code != wire.SessionEnded || !no.PageVisible {
		t.Errorf("%+v", no)
	}
	r := httptest.NewRequest(http.MethodPost, wire.PathOpen, strings.NewReader(`{}`)) // not from the manager: no window, no signal
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if !bytes.Contains(w.Body.Bytes(), []byte(`"unsigned"`)) || bytes.Contains(w.Body.Bytes(), []byte("pageVisible")) {
		t.Errorf("%s", w.Body)
	}
}

func TestAnAnswerThatIsTooLongIsAnError(t *testing.T) {
	p, _ := stub(t)
	w := httptest.NewRecorder()
	if p.answer(w, http.StatusOK, wire.Text{Text: strings.Repeat("x", wire.MaxAnswer)}) || w.Body.Len() != 0 {
		t.Errorf("%d bytes were written", w.Body.Len())
	}
	if !p.answer(w, http.StatusOK, wire.Text{Text: strings.Repeat("x", wire.MaxAnswer-1000)}) || w.Body.Len() > wire.MaxAnswer {
		t.Errorf("%d bytes", w.Body.Len())
	}
	const path = "/v1/test"
	messages[path] = message{true, func(*Pod, wire.Claims, []byte) (any, error) { return strings.Repeat("x", wire.MaxAnswer), nil }}
	defer delete(messages, path)
	p, s := stub(t)
	p.say(s, wire.PathClaim, goodClaim)
	if code, no, raw := p.say(s, path, `{}`); no.Code != wire.TooLarge || code != http.StatusBadGateway || len(raw) > 200 || !no.PageVisible {
		t.Errorf("%d %+v", code, no)
	}
}
