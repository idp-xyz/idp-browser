// Package devtools is a client of the DevTools protocol over the browser's own pipe, as small as the session pod needs
// (ADR-0001 D21). Layer 1 drives Chromium through chromedp; a session cannot, because its rules hang on things chromedp
// decides for itself: it attaches to new targets without pausing them, drops the events of every target it did not open, and
// switches on the Runtime domain, which pages have found ways to notice.
//
// Events are handed to one function, on one goroutine, in the order the browser sent them, and an answer is released only
// after every event before it has been handled: what the caller sees after a call is never older than the answer.
package devtools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
)

// maxMessage is the longest message that is read; a longer one is dropped whole. A page decides how long some of them are (the
// body of a request it makes is in the event), and the pod is not to hold whatever a page thinks of.
const maxMessage = 32 << 20

// ErrGone: the browser is not there any more.
var ErrGone = errors.New("the browser is gone")

// Error is the browser's own refusal of a command.
type Error struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("devtools: %s (%d)", e.Message, e.Code) }

type message struct {
	ID      int64           `json:"id,omitempty"`
	Session string          `json:"sessionId,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Conn is one browser process and the pipe to it.
type Conn struct {
	Process *os.Process

	onEvent func(session, method string, params json.RawMessage)
	r       *os.File
	w       *os.File

	mu     sync.Mutex
	next   int64
	wait   map[int64]chan message
	closed bool
	out    [][]byte // written by one goroutine: neither the reader nor a caller waits for the browser to read
	wake   chan struct{}
	gone   chan struct{} // closed when the browser no longer answers
	exited chan struct{} // closed when the process has been reaped
}

// Start runs the browser with its debugging pipe on file descriptors 3 and 4. onEvent must not call Call: it runs on the
// goroutine that delivers the answers. It may call Send.
func Start(path string, args, env []string, onEvent func(session, method string, params json.RawMessage)) (*Conn, error) {
	cr, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	r, cw, err := os.Pipe()
	if err != nil {
		cr.Close()
		w.Close()
		return nil, err
	}
	cmd := exec.Command(path, append(append([]string(nil), args...), "--remote-debugging-pipe")...)
	cmd.Env = env
	if env == nil {
		cmd.Env = []string{} // nil would be this process's own
	}
	cmd.ExtraFiles = []*os.File{cr, cw}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	c := &Conn{onEvent: onEvent, r: r, w: w, wait: map[int64]chan message{}, wake: make(chan struct{}, 1), gone: make(chan struct{}), exited: make(chan struct{})}
	started := make(chan error)
	go func() {
		// the browser is killed when the THREAD that started it ends, so this goroutine keeps its thread until the browser is dead
		runtime.LockOSThread()
		err := cmd.Start()
		started <- err
		if err == nil {
			_ = cmd.Wait()
			close(c.exited)
			c.lost()
		}
	}()
	err = <-started
	cr.Close()
	cw.Close()
	if err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	c.Process = cmd.Process
	go c.write()
	go c.read()
	return c, nil
}

// Gone is closed when the browser no longer answers, whatever the reason; Exited when its process has ended.
func (c *Conn) Gone() <-chan struct{}   { return c.gone }
func (c *Conn) Exited() <-chan struct{} { return c.exited }

func (c *Conn) lost() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.gone)
	}
}

// Call sends a command to a session ("" is the browser's own) and waits for its answer. result may be nil.
func (c *Conn) Call(ctx context.Context, session, method string, params, result any) error {
	ch := make(chan message, 1)
	id, err := c.send(session, method, params, ch)
	if err != nil {
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return m.Error
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(m.Result, result)
	case <-ctx.Done():
		err = ctx.Err()
	case <-c.gone:
		err = ErrGone
	}
	c.mu.Lock()
	delete(c.wait, id)
	c.mu.Unlock()
	return err
}

// Send is Call without the answer.
func (c *Conn) Send(session, method string, params any) { _, _ = c.send(session, method, params, nil) }

func (c *Conn) send(session, method string, params any, answer chan message) (int64, error) {
	m := message{Session: session, Method: method}
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return 0, err
		}
		m.Params = b
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, ErrGone
	}
	c.next++
	m.ID = c.next
	b, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	if answer != nil {
		c.wait[m.ID] = answer
	}
	c.out = append(c.out, append(b, 0))
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return m.ID, nil
}

func (c *Conn) write() {
	defer c.w.Close()
	for {
		select {
		case <-c.wake:
		case <-c.gone:
			return
		}
		c.mu.Lock()
		out := c.out
		c.out = nil
		c.mu.Unlock()
		for _, b := range out {
			if _, err := c.w.Write(b); err != nil {
				c.lost()
				return
			}
		}
	}
}

func (c *Conn) read() {
	defer c.r.Close()
	defer c.lost()
	br := bufio.NewReaderSize(c.r, 64<<10)
	for {
		b, err := readMessage(br)
		if err != nil {
			return
		}
		var m message
		if b == nil || json.Unmarshal(b, &m) != nil {
			continue
		}
		if m.Method != "" {
			c.onEvent(m.Session, m.Method, m.Params)
			continue
		}
		c.mu.Lock()
		ch := c.wait[m.ID]
		delete(c.wait, m.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
}

// readMessage reads up to the next zero byte; a message over maxMessage is nil.
func readMessage(br *bufio.Reader) ([]byte, error) {
	var b []byte
	over := false
	for {
		part, err := br.ReadSlice(0)
		if !over {
			if len(b)+len(part) > maxMessage {
				b, over = nil, true
			} else {
				b = append(b, part...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if over {
			return nil, nil
		}
		return b[:len(b)-1], nil
	}
}
