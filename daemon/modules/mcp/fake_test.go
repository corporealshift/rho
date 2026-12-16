package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests talk to a real process: this test binary, started again with
// fakeEnv set, which then is an MCP server and runs no tests. So the gate
// needs no Python and runs on Windows.
const (
	fakeEnv = "RHO_MCP_FAKE"     // which server to be
	logEnv  = "RHO_MCP_FAKE_LOG" // where to write every line received
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeEnv); mode != "" {
		fakeServer(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeServer(mode string) {
	var mu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		mu.Lock()
		defer mu.Unlock()
		os.Stdout.Write(append(b, '\n'))
	}
	record := func(line string) {
		if path := os.Getenv(logEnv); path != "" {
			f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err == nil {
				fmt.Fprintln(f, line)
				f.Close()
			}
		}
	}
	record("started")
	if mode == "broken" {
		fmt.Fprintln(os.Stderr, "no module named telethon")
		os.Exit(3)
	}

	ponged := make(chan struct{}, 1)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		record(in.Text())
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Cursor    string          `json:"cursor"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &m) != nil || mode == "silent" {
			continue
		}
		result := func(v any) { send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": v}) }
		refuse := func(code int, msg string) {
			send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": code, "message": msg}})
		}
		text := func(s string) any {
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}}
		}
		switch m.Method {
		case "":
			ponged <- struct{}{} // the answer to our ping
		case "initialize":
			fmt.Println("a server that prints to stdout") // some do; it is not a message
			version := protocolVersion
			if mode == "future" {
				version = "2099-01-01"
			}
			result(map[string]any{"protocolVersion": version, "instructions": "Be kind to the fake.",
				"serverInfo": map[string]string{"name": "fake", "version": "1"}})
		case "tools/list":
			tool := func(names ...string) []any {
				var out []any
				for _, n := range names {
					out = append(out, map[string]any{"name": n, "description": "does " + n,
						"inputSchema": map[string]any{"type": "object"}})
				}
				return out
			}
			if m.Params.Cursor == "" {
				result(map[string]any{"tools": tool("echo", "send", "unlisted"), "nextCursor": "2"})
			} else {
				result(map[string]any{"tools": tool("die", "hang", "fail", "refuse", "picture", "both", "ping", "env")})
			}
		case "tools/call":
			switch m.Params.Name {
			case "echo", "send":
				go func() {
					var a struct {
						Text string `json:"text"`
						MS   int    `json:"ms"`
					}
					_ = json.Unmarshal(m.Params.Arguments, &a)
					time.Sleep(time.Duration(a.MS) * time.Millisecond)
					result(text(m.Params.Name + ": " + a.Text))
				}()
			case "die":
				os.Exit(1)
			case "hang":
			case "fail":
				r := text("no such chat").(map[string]any)
				r["isError"] = true
				result(r)
			case "refuse":
				refuse(codeInvalidParams, "chat is required")
			case "picture":
				result(map[string]any{"content": []any{map[string]any{"type": "image", "mimeType": "image/png", "data": "AAAA"}},
					"structuredContent": map[string]any{"width": 4}})
			case "both":
				r := text("as text").(map[string]any)
				r["structuredContent"] = map[string]any{"as": "data"}
				result(r)
			case "ping":
				send(map[string]any{"jsonrpc": "2.0", "id": "p-1", "method": "ping"})
				go func() {
					<-ponged
					result(text("ponged"))
				}()
			case "env":
				var names []string
				for _, kv := range os.Environ() {
					names = append(names, strings.SplitN(kv, "=", 2)[0])
				}
				result(text(strings.Join(names, " ")))
			}
		}
	}
}
