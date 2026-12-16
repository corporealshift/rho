package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	// maxMessage bounds one line from a server. Past it the server is treated
	// as broken, rather than read into memory without end.
	maxMessage = 16 << 20
	// stopGrace is how long a server has to exit once its stdin has closed.
	stopGrace = 2 * time.Second

	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

// errGone is a server whose stdout has ended: it will answer nothing more.
var errGone = errors.New("the server stopped")

// rpcError is a JSON-RPC error a server answered with.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

// unanswered is a request no reply came back for. sent says whether the
// server may have seen it, and so may have acted on it.
type unanswered struct {
	sent  bool
	cause error // errGone, or the context's error
}

func (e *unanswered) Error() string { return e.cause.Error() }
func (e *unanswered) Unwrap() error { return e.cause }

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type reply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// message is anything a server can send: an answer to a request of ours, a
// request of its own, or a notification.
type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// conn is one running server process, spoken to in JSON-RPC, one message a
// line. Many calls may be open at once; each gets the reply carrying its id.
type conn struct {
	cmd    *exec.Cmd
	stdin  io.Closer
	stdout io.Closer
	stderr *lineLog
	log    *slog.Logger

	// out hands messages to the one goroutine that writes. It has no buffer,
	// so a message taken from it is being written and one not taken never was.
	out chan []byte
	// gone closes when stdout ends, exited when the process has been reaped.
	gone, exited chan struct{}
	exitErr      error // set before exited closes

	mu      sync.Mutex
	lastID  int64
	waiting map[int64]chan message
}

// launch starts a server's process. Nothing has been said to it yet.
func launch(cfg serverConfig, log *slog.Logger) (*conn, error) {
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = childEnv(cfg.Env)
	// A grandchild holding stderr open must not keep Wait from returning.
	cmd.WaitDelay = time.Second
	stderr := &lineLog{log: log}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &conn{
		cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr, log: log,
		out: make(chan []byte), gone: make(chan struct{}), exited: make(chan struct{}),
		waiting: map[int64]chan message{},
	}
	go c.write(stdin)
	go c.read(stdout)
	return c, nil
}

func (c *conn) alive() bool {
	select {
	case <-c.gone:
		return false
	default:
		return true
	}
}

// write is the only writer. A server that will not take a message is done for:
// it is killed, so that the calls waiting on it hear so.
func (c *conn) write(w io.Writer) {
	for {
		select {
		case <-c.gone:
			return
		case b := <-c.out:
			if _, err := w.Write(append(b, '\n')); err != nil {
				_ = c.cmd.Process.Kill()
				return
			}
		}
	}
}

// read takes the server's messages until its stdout ends, then reaps it.
func (c *conn) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxMessage)
	for sc.Scan() {
		c.receive(sc.Bytes())
	}
	if err := sc.Err(); err != nil {
		c.log.Warn("mcp: reading from the server", "error", err)
	}
	close(c.gone)
	_ = c.stdin.Close()
	kill := time.AfterFunc(stopGrace, func() { _ = c.cmd.Process.Kill() })
	c.exitErr = c.cmd.Wait()
	kill.Stop()
	close(c.exited)
}

func (c *conn) receive(line []byte) {
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		// Its length and not its text: what a server says can be private.
		c.log.Debug("mcp: ignored a line that is not a message", "bytes", len(line))
		return
	}
	if m.Method != "" {
		if len(m.ID) > 0 {
			// Not from this goroutine: a server that is not reading would
			// stop us reading too, and neither side would ever move.
			go c.answer(m)
		}
		return // a notification; none of them changes anything here
	}
	var id int64
	if json.Unmarshal(m.ID, &id) != nil {
		return
	}
	c.mu.Lock()
	ch := c.waiting[id]
	delete(c.waiting, id)
	c.mu.Unlock()
	if ch != nil { // otherwise its caller gave up
		ch <- m
	}
}

// answer replies to a request the server made. We offer it nothing, so ping
// is the only one with a result.
func (c *conn) answer(m message) {
	r := reply{JSONRPC: "2.0", ID: m.ID}
	if m.Method == "ping" {
		r.Result = struct{}{}
	} else {
		r.Error = &rpcError{Code: codeMethodNotFound, Message: "rho does not support " + m.Method}
	}
	c.post(r)
}

// notify sends a message that gets no answer.
func (c *conn) notify(method string, params any) {
	c.post(request{JSONRPC: "2.0", Method: method, Params: params})
}

// post sends v, or drops it when the server will not take it.
func (c *conn) post(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	select {
	case c.out <- b:
	case <-c.gone:
	case <-time.After(stopGrace):
	}
}

// call makes one request and waits for its answer. The error is an *rpcError
// when the server refused, and an *unanswered when it said nothing.
func (c *conn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	answered := make(chan message, 1)
	c.mu.Lock()
	c.lastID++
	id := c.lastID
	c.waiting[id] = answered
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
	}()

	b, err := json.Marshal(request{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	select {
	case c.out <- b:
	case <-c.gone:
		return nil, &unanswered{cause: errGone}
	case <-ctx.Done():
		return nil, &unanswered{cause: ctx.Err()}
	}

	select {
	case m := <-answered:
		return m.unpack()
	case <-c.gone:
		// The answer may have been the last thing it said.
		select {
		case m := <-answered:
			return m.unpack()
		default:
			return nil, &unanswered{sent: true, cause: errGone}
		}
	case <-ctx.Done():
		if method != "initialize" { // the protocol forbids cancelling that one
			go c.notify("notifications/cancelled", map[string]any{"requestId": id, "reason": ctx.Err().Error()})
		}
		return nil, &unanswered{sent: true, cause: ctx.Err()}
	}
}

func (m message) unpack() (json.RawMessage, error) {
	if m.Error != nil {
		return nil, m.Error
	}
	return m.Result, nil
}

// stop ends the process: stdin closes, and one that stays is killed. It
// returns once the process is gone, or after long enough that it should be.
func (c *conn) stop() {
	_ = c.stdin.Close()
	select {
	case <-c.exited:
		return
	case <-time.After(stopGrace):
	}
	_ = c.cmd.Process.Kill()
	// Something the server started can hold its stdout open after it dies.
	_ = c.stdout.Close()
	select {
	case <-c.exited:
	case <-time.After(stopGrace):
	}
}

// obituary says how a stopped server ended, for a person to read.
func (c *conn) obituary() string {
	how := "it exited"
	select {
	case <-c.exited:
		if c.exitErr != nil {
			how += " (" + c.exitErr.Error() + ")"
		}
	default:
		how = "it closed its output"
	}
	if last := c.stderr.lastLine(); last != "" {
		how += ": " + last
	}
	return how
}

// lineLog writes a server's stderr to the daemon log, a line at a time, and
// remembers the last one: it is usually why the server stopped.
type lineLog struct {
	log  *slog.Logger
	mu   sync.Mutex
	part []byte
	last string
}

// maxLogLine cuts a stderr line. Output with no line breaks is kept to this
// much at a time too.
const maxLogLine = 4 << 10

func (l *lineLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.part = append(l.part, p...)
	for {
		i := bytes.IndexByte(l.part, '\n')
		if i < 0 {
			if len(l.part) < maxLogLine {
				return len(p), nil
			}
			i = maxLogLine - 1
		}
		l.line(l.part[:i+1])
		l.part = l.part[i+1:]
	}
}

func (l *lineLog) line(b []byte) {
	s := strings.TrimSpace(string(b))
	if s == "" {
		return
	}
	if len(s) > maxLogLine {
		s = s[:maxLogLine]
	}
	l.last = s
	l.log.Info("mcp: server stderr", "line", s)
}

func (l *lineLog) lastLine() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rest := strings.TrimSpace(string(l.part)); rest != "" {
		return rest
	}
	return l.last
}
