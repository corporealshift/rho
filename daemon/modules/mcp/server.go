package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/corporealshift/rho/daemon/module"
	"github.com/corporealshift/rho/protocol"
)

// protocolVersion is the MCP version asked for. A server may answer with
// another, and the few messages used here are the same in all of these.
const protocolVersion = "2025-06-18"

var knownVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}

// startTimeout bounds starting one server, through to its list of tools. A
// variable so that a test need not wait it out.
var startTimeout = 10 * time.Second

// server is one configured server. Its process is shared by every session and
// replaced when it dies; its tools are fixed at daemon start, because they are
// part of every request's prefix.
type server struct {
	name  string
	cfg   serverConfig
	log   *slog.Logger
	start time.Duration

	// Set by open, then only read.
	instructions string
	tools        []tool
	failed       error // why this server offers nothing

	// turn is held while looking at or replacing proc, so that two calls
	// finding it dead start one process and not two. A channel rather than a
	// mutex, so that waiting for it can be interrupted.
	turn chan struct{}
	proc *conn
}

// tool is one tool a server offers and the config allows.
type tool struct {
	server *server
	remote string // the server's own name for it
	ask    bool   // a person approves every call
	about  string
	schema json.RawMessage
}

func (t tool) name() string { return t.server.name + "." + t.remote }

func newServer(name string, cfg serverConfig, log *slog.Logger) *server {
	return &server{name: name, cfg: cfg, log: log.With("server", name), start: startTimeout, turn: make(chan struct{}, 1)}
}

// open starts the server and reads its tools. A failure is kept in s.failed:
// it costs the sessions that would have had this server, and nobody else.
func (s *server) open() {
	ctx, cancel := context.WithTimeout(context.Background(), s.start)
	defer cancel()
	c, err := s.live(ctx)
	if err != nil {
		s.failed = err
		return
	}
	listed, err := list(ctx, c)
	if err != nil {
		c.stop()
		s.failed = s.startError(c, "tools/list", err)
		return
	}
	s.tools = s.choose(listed)
}

// live is the running process, started if there is none or the last one died.
// One attempt: the caller reports a failure rather than trying again.
func (s *server) live(ctx context.Context) (*conn, error) {
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if s.proc != nil && s.proc.alive() {
		return s.proc, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.start)
	defer cancel()
	c, err := launch(s.cfg, s.log)
	if err != nil {
		return nil, err
	}
	hello, err := initialize(ctx, c)
	if err != nil {
		c.stop()
		return nil, s.startError(c, "initialize", err)
	}
	s.log.Info("mcp: server started", "name", hello.ServerInfo.Name, "version", hello.ServerInfo.Version)
	if s.proc == nil { // a restart keeps what sessions have already been given
		s.instructions = strings.TrimSpace(hello.Instructions)
	}
	s.proc = c
	return c, nil
}

// startError explains a server that did not get as far as offering tools.
func (s *server) startError(c *conn, step string, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("it did not answer %s within %s", step, s.start)
	case errors.Is(err, errGone):
		return errors.New(c.obituary())
	}
	return fmt.Errorf("%s: %w", step, err)
}

type helloResult struct {
	ProtocolVersion string `json:"protocolVersion"`
	Instructions    string `json:"instructions"`
	ServerInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

func initialize(ctx context.Context, c *conn) (helloResult, error) {
	var hello helloResult
	raw, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    struct{}{},
		"clientInfo":      map[string]string{"name": "rho", "version": protocol.Version},
	})
	if err != nil {
		return hello, err
	}
	if err := json.Unmarshal(raw, &hello); err != nil {
		return hello, err
	}
	if !slices.Contains(knownVersions, hello.ProtocolVersion) {
		return hello, fmt.Errorf("it speaks MCP %q, which rho does not know", hello.ProtocolVersion)
	}
	c.notify("notifications/initialized", nil)
	return hello, nil
}

type listedTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

func list(ctx context.Context, c *conn) ([]listedTool, error) {
	var all []listedTool
	params := map[string]any{}
	for {
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools      []listedTool `json:"tools"`
			NextCursor string       `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Tools...)
		if page.NextCursor == "" {
			return all, nil
		}
		params["cursor"] = page.NextCursor
	}
}

// choose keeps the tools the config names, and logs where the two disagree.
func (s *server) choose(listed []listedTool) []tool {
	var out []tool
	seen := map[string]bool{}
	for _, l := range listed {
		if seen[l.Name] {
			continue
		}
		seen[l.Name] = true
		rule, ok := s.cfg.Tools[l.Name]
		if !ok {
			s.log.Info("mcp: a tool the config does not name is not offered", "tool", l.Name)
			continue
		}
		schema := l.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out = append(out, tool{server: s, remote: l.Name, ask: rule == askTool, about: l.Description, schema: schema})
	}
	for name := range s.cfg.Tools {
		if !seen[name] {
			s.log.Warn("mcp: the config names a tool the server does not have", "tool", name)
		}
	}
	return out
}

// run calls the tool. A call whose answer was lost is never made again: the
// server may have acted on it, and a message sent twice is worse than one
// reported as uncertain.
func (t tool) run(ctx context.Context, raw json.RawMessage) (string, error) {
	s := t.server
	args, err := readArgs(raw)
	if err != nil {
		return "", module.Fail(protocol.ToolErrorInvalidArgs, "invalid arguments: %s", err)
	}
	c, err := s.live(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", module.Fail(protocol.ToolErrorIO, "%s had stopped and could not be started again: %s. The call was not made.", s.name, err)
	}

	cctx, cancel := context.WithTimeout(ctx, s.cfg.timeout())
	defer cancel()
	res, err := c.call(cctx, "tools/call", map[string]any{"name": t.remote, "arguments": args})
	var lost *unanswered
	var refused *rpcError
	switch {
	case errors.As(err, &lost):
		return "", t.lostCall(ctx, lost)
	case errors.As(err, &refused):
		kind := ""
		if refused.Code == codeInvalidParams {
			kind = protocol.ToolErrorInvalidArgs
		}
		return "", module.Fail(kind, "%s: %s", s.name, refused.Message)
	case err != nil:
		return "", err
	}
	return s.readResult(res)
}

// lostCall is the error for a call that got no answer. ctx is the session's,
// which is done only when the person interrupted.
func (t tool) lostCall(ctx context.Context, lost *unanswered) error {
	s := t.server
	after := "Call it again if you still need it."
	switch {
	case !lost.sent:
		after = "The call never reached it."
	case t.ask:
		after = "The call may have taken effect. Do not repeat it without finding out."
	}
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("interrupted before %s answered (%w). %s", s.name, ctx.Err(), after)
	case errors.Is(lost, context.DeadlineExceeded):
		return module.Fail(protocol.ToolErrorTimeout, "%s did not answer within %s. %s", s.name, s.cfg.timeout(), after)
	}
	return module.Fail(protocol.ToolErrorIO, "%s stopped before it answered. %s", s.name, after)
}

// block is one piece of a tool's result.
type block struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	MimeType string `json:"mimeType"`
	URI      string `json:"uri"`
	Resource struct {
		URI string `json:"uri"`
	} `json:"resource"`
}

// describe stands in for content the model cannot be given.
func (b block) describe() string {
	what := b.Type
	for _, detail := range []string{b.MimeType, b.URI, b.Resource.URI} {
		if detail != "" {
			what += " " + detail
		}
	}
	return "[" + what + ", not shown]"
}

// readResult turns a tools/call result into what the model sees.
func (s *server) readResult(raw json.RawMessage) (string, error) {
	var res struct {
		Content    []block         `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", module.Fail(protocol.ToolErrorIO, "%s sent a result that cannot be read: %s", s.name, err)
	}
	var parts []string
	hasText := false
	for _, b := range res.Content {
		if b.Type == "text" {
			hasText = true
			parts = append(parts, b.Text)
		} else {
			parts = append(parts, b.describe())
		}
	}
	// Servers send the same thing as text and as structured content, so the
	// second counts only when the first is missing.
	if !hasText && len(res.Structured) > 0 && string(res.Structured) != "null" {
		parts = append(parts, string(res.Structured))
	}
	out := cut(strings.Join(parts, "\n"), s.cfg.MaxOutput)
	if strings.TrimSpace(out) == "" {
		out = "(" + s.name + " returned nothing)"
	}
	if res.IsError {
		return "", errors.New(out)
	}
	return out, nil
}

// cut limits s to n bytes, on a character boundary, and says when it did.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	end := n
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + fmt.Sprintf("\n[cut at %d bytes of %d; ask for less]", end, len(s))
}

// readArgs decodes a call's arguments. What a person approves and what the
// server is sent both come from here, so that a key given twice, say, cannot
// be read one way by the one and another way by the other.
func readArgs(raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return args, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // a chat ID must not become a float
	if err := dec.Decode(&args); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON value")
	}
	if args == nil { // a literal null
		args = map[string]any{}
	}
	return args, nil
}
