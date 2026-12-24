package devtools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The test binary is its own browser: started with FAKE_BROWSER it speaks the protocol on descriptors 3 and 4.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_BROWSER") != "" {
		fake()
		return
	}
	os.Exit(m.Run())
}

func fake() {
	in, out := bufio.NewReader(os.NewFile(3, "in")), os.NewFile(4, "out")
	for {
		b, err := in.ReadBytes(0)
		if err != nil {
			return
		}
		var m message
		_ = json.Unmarshal(b[:len(b)-1], &m)
		say := func(format string, args ...any) { fmt.Fprintf(out, format+"\x00", args...) }
		switch m.Method {
		case "events": // many events, then the answer
			for i := 0; i < 1000; i++ {
				say(`{"method":"tick","sessionId":"s","params":{"i":%d}}`, i)
			}
			say(`{"id":%d,"result":{"n":1000}}`, m.ID)
		case "huge":
			say(`{"method":"tick","params":{"x":"%s"}}`, strings.Repeat("x", maxMessage))
			say(`{"id":%d,"result":{}}`, m.ID)
		case "nonsense":
			say(`nonsense`)
			say(``)
			say(`{"id":999999,"result":{}}`)
			say(`{"id":%d,"result":{}}`, m.ID)
		case "refuse":
			say(`{"id":%d,"error":{"code":-32000,"message":"no"}}`, m.ID)
		case "silent":
		case "exit":
			return
		}
	}
}

func start(t *testing.T, on func(session, method string, params json.RawMessage)) (*Conn, context.Context) {
	t.Helper()
	c, err := Start(os.Args[0], nil, []string{"FAKE_BROWSER=1"}, on)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); <-c.Exited() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c, ctx
}

func TestAnAnswerComesAfterTheEventsBeforeIt(t *testing.T) {
	var n atomic.Int64
	c, ctx := start(t, func(session, method string, params json.RawMessage) {
		var e struct{ I int64 }
		if json.Unmarshal(params, &e) != nil || session != "s" || method != "tick" || e.I != n.Load()%1000 {
			t.Errorf("event %d is %s %s %s", n.Load(), session, method, params)
		}
		n.Add(1)
	})
	for round := int64(1); round <= 20; round++ {
		var r struct{ N int }
		if err := c.Call(ctx, "", "events", nil, &r); err != nil || r.N != 1000 {
			t.Fatal(r, err)
		}
		if n.Load() != 1000*round {
			t.Fatalf("answered after %d events", n.Load())
		}
	}
}

func TestAMessageThatIsTooLongIsDroppedAndNothingElse(t *testing.T) {
	c, ctx := start(t, func(string, string, json.RawMessage) { t.Error("an event of more than the maximum was handled") })
	for _, method := range []string{"huge", "nonsense"} {
		if err := c.Call(ctx, "", method, nil, nil); err != nil {
			t.Errorf("%s: %v", method, err)
		}
	}
	var e *Error
	if err := c.Call(ctx, "", "refuse", nil, nil); !errors.As(err, &e) || e.Code != -32000 {
		t.Errorf("%v", err)
	}
}

func TestACallEndsWithItsContextAndWithTheBrowser(t *testing.T) {
	c, ctx := start(t, func(string, string, json.RawMessage) {})
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := c.Call(short, "", "silent", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
	if len(c.wait) != 0 {
		t.Error("the call is still waited for")
	}
	if err := c.Call(ctx, "", "exit", nil, nil); !errors.Is(err, ErrGone) {
		t.Errorf("%v", err)
	}
	<-c.Gone()
	<-c.Exited()
	if err := c.Call(ctx, "", "events", nil, nil); !errors.Is(err, ErrGone) {
		t.Errorf("after its end: %v", err)
	}
}

func TestTheBrowserGetsNoneOfThisProcessesEnvironment(t *testing.T) {
	t.Setenv("FAKE_BROWSER", "1") // inherited, it would answer
	c, err := Start(os.Args[0], []string{"-test.run=^$"}, nil, func(string, string, json.RawMessage) {})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Exited():
	case <-time.After(20 * time.Second):
		_ = c.Process.Kill()
		t.Error("the environment was inherited")
	}
}
