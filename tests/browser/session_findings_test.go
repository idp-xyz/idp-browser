//go:build browser

package browsertest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"idp-browser/internal/devtools"
	"idp-browser/internal/render"
)

// What the platform design (section 13) could not settle by reading code, asked of this Chromium directly. The pod does not read
// the accessibility tree (ADR-0001 D24); these are the facts that choice rests on, and a new Chromium has to be asked again.
func TestFindingsAboutThisChromium(t *testing.T) {
	var notes, armed atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { // origin and proxy in one: plain http only
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch q.URL.Path {
		case "/note":
			notes.Add(1)
		case "/armed":
			armed.Add(1)
		case "/frames":
			io.WriteString(w, `<iframe src="http://other.test/f"></iframe>`)
		case "/f":
			io.WriteString(w, `IN THE FRAME`)
		case "/":
			io.WriteString(w, recorder+`<div id=c></div><script>c.attachShadow({mode: 'closed'}).innerHTML = '<p>CLOSED SHADOW</p>'</script><p style="display:none">HIDDEN</p><p>PLAIN BOTTOM</p><iframe src="http://other.test/f"></iframe>`)
		}
	}))
	defer origin.Close()
	type info struct {
		Session string                `json:"sessionId"`
		Info    struct{ Type string } `json:"targetInfo"`
	}
	run := func(path string, more ...string) (call func(method string, params any) string, frames *atomic.Int64) {
		cfg, dir := render.DefaultConfig(), t.TempDir()
		for _, s := range []string{"/config", "/cache", "/tmp"} {
			_ = os.MkdirAll(dir+s, 0o700)
		}
		page := make(chan string, 1)
		frames = &atomic.Int64{}
		c, err := devtools.Start(chromePath(), append(cfg.CommandLine(dir), more...), render.ChromeEnv(dir), func(session, method string, params json.RawMessage) {
			var e info
			if method != "Target.attachedToTarget" || json.Unmarshal(params, &e) != nil {
				return
			}
			switch e.Info.Type {
			case "page":
				page <- e.Session
			case "iframe":
				frames.Add(1)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { render.KillTree(c.Process.Pid); <-c.Exited() })
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		t.Cleanup(cancel)
		session := ""
		call = func(method string, params any) string {
			t.Helper()
			var r json.RawMessage
			if err := c.Call(ctx, session, method, params, &r); err != nil {
				t.Fatalf("%s: %v", method, err)
			}
			return string(r)
		}
		attach := map[string]any{"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true}
		call("Target.setAutoAttach", attach)
		var bc struct{ BrowserContextID string }
		_ = json.Unmarshal([]byte(call("Target.createBrowserContext", map[string]any{"proxyServer": strings.TrimPrefix(origin.URL, "http://"), "proxyBypassList": "<-loopback>"})), &bc)
		call("Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bc.BrowserContextID})
		select {
		case session = <-page:
		case <-ctx.Done():
			t.Fatal("no page")
		}
		call("Target.setAutoAttach", attach)
		call("Page.navigate", map[string]any{"url": "http://alpha.test" + path})
		return call, frames
	}

	call, _ := run("/")
	for i := 0; i < 200 && armed.Load() == 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	var tree string
	for i := 0; i < 20; i++ {
		tree = call("Accessibility.getFullAXTree", nil)
	}
	time.Sleep(500 * time.Millisecond)
	if armed.Load() != 1 || notes.Load() != 0 {
		t.Errorf("the page noticed the accessibility tree being read: %d notes (armed %d)", notes.Load(), armed.Load())
	}
	for what, want := range map[string]bool{
		`link one`: true, `PLAIN BOTTOM`: true, // the whole document, without a scroll,
		`far down`: false, // but not what the page has the browser skip while it is off the screen (content-visibility: auto): read.js has it
		`"name":"url","value":{"type":"string","value":"http://alpha.test/y"}`: true, // a link has its resolved address
		`CLOSED SHADOW`: true, `HIDDEN`: false, `IN THE FRAME`: false,
	} {
		if strings.Contains(tree, what) != want {
			t.Errorf("%s in the accessibility tree: %v", what, !want)
		}
	}
	t.Logf("a small page's accessibility tree is %d bytes; it cannot be asked for in part", len(tree))
	call("Runtime.evaluate", map[string]any{"expression": "scrollTo(0, 100)"})
	time.Sleep(500 * time.Millisecond)
	if notes.Load() == 0 {
		t.Error("the page noticed no scroll either: the test proves nothing")
	}

	// frames of another site: not a process of their own, unless the browser is told so
	for flag, want := range map[string]int64{"": 0, "--site-per-process": 1} {
		var more []string
		if flag != "" {
			more = []string{flag}
		}
		_, frames := run("/frames", more...)
		time.Sleep(1500 * time.Millisecond)
		if n := frames.Load(); n != want {
			t.Errorf("%q: %d frames of another site are targets of their own, not %d", flag, n, want)
		}
	}
}
