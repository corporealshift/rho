package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/corporealshift/rho/daemon/module"
	"github.com/corporealshift/rho/daemon/modules"
	"github.com/corporealshift/rho/daemon/modules/guard"
	"github.com/corporealshift/rho/daemon/modules/mcp"
	"github.com/corporealshift/rho/daemon/provider"
	"github.com/corporealshift/rho/daemon/session"
	"github.com/corporealshift/rho/daemon/tools"
	"github.com/corporealshift/rho/protocol"
)

const mcpFakeEnv = "RHO_AGENT_MCP_FAKE"

// With mcpFakeEnv set, this test binary is an MCP server with one tool, send.
func TestMain(m *testing.M) {
	if os.Getenv(mcpFakeEnv) == "" {
		os.Exit(m.Run())
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		result := map[string]string{
			"initialize": `{"protocolVersion":"2025-06-18"}`,
			"tools/list": `{"tools":[{"name":"send","inputSchema":{"type":"object"}}]}`,
			"tools/call": `{"content":[{"type":"text","text":"sent"}]}`,
		}
		if json.Unmarshal(in.Bytes(), &req) == nil && result[req.Method] != "" {
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", req.ID, result[req.Method])
		}
	}
}

// newMCPHarness has the mcp and guard modules, in the order the daemon has
// them, with the fake server for every session.
func newMCPHarness(t *testing.T) *harness {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := session.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	builtins := &tools.Builtins{}
	mods := []module.Module{builtins}
	for _, m := range modules.All {
		switch m.Name() {
		case "mcp":
			mods = append(mods, &mcp.Module{})
		case "guard":
			mods = append(mods, &guard.Module{})
		}
	}
	if len(mods) != 3 {
		t.Fatal("mcp and guard must both be registered")
	}
	fake := &provider.Fake{}
	pr := provider.NewRegistry()
	pr.Add(provider.Config{Name: "fake", ContextWindow: 8000}, fake, true)
	m, err := New(Deps{Store: store, Providers: pr, Builtins: builtins, Root: dir, Log: testLogger(),
		Modules: module.NewRegistry(mods, module.Options{Log: testLogger()})},
		Config{DefaultModel: "fake/m", ModuleConfigs: Modules(map[string]map[string]any{
			"mcp": {"servers": map[string]any{"chat": map[string]any{
				"command": exe, "env": map[string]any{mcpFakeEnv: "1"},
				"workspaces": []any{"*"}, "tools": map[string]any{"send": "ask"}}}}})})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	return &harness{m: m, fake: fake, store: store, dir: dir}
}

// The person approving a message has to see the message. guard rates a tool it
// does not know as low risk, which auto mode allows unasked, and in ask mode
// its prompt would be the tool's name alone.
func TestAnMCPToolMarkedAskShowsWhatItIsAboutToDo(t *testing.T) {
	h := newMCPHarness(t)
	call := protocol.ToolCallData{CallID: "c1", Tool: "chat.send", Source: "model",
		Arguments: json.RawMessage(`{"to_name":"Dana","text":"hello\nthere"}`)}
	const want = "chat.send\ntext: \"hello\\nthere\"\nto_name: \"Dana\""

	for _, mode := range []protocol.PermissionMode{protocol.PermissionAuto, protocol.PermissionAsk} {
		t.Run(string(mode), func(t *testing.T) {
			asker := &fakeAsker{}
			h.m.deps.Asker = asker
			s, err := h.m.Create(context.Background(), h.dir, CreateOptions{PermissionMode: mode})
			if err != nil {
				t.Fatal(err)
			}
			hd, _ := h.m.handle(s.ID())
			res := h.m.executeTool(context.Background(), hd, call)
			if asker.asked != 1 || asker.risk != "high" || asker.summary != want {
				t.Errorf("asked %d times, risk %q, summary %q", asker.asked, asker.risk, asker.summary)
			}
			if res.Status != "error" || res.Kind != protocol.ToolErrorDenied {
				t.Errorf("refused by the person, yet: %+v", res)
			}
			asker.approve = true
			if res := h.m.executeTool(context.Background(), hd, call); res.Status != "ok" || res.Content != "sent" {
				t.Errorf("approved: %+v", res)
			}
		})
	}

	// Bypass approves everything, as architecture design §8 has it.
	t.Run("bypass", func(t *testing.T) {
		asker := &fakeAsker{}
		h.m.deps.Asker = asker
		s, err := h.m.Create(context.Background(), h.dir, CreateOptions{PermissionMode: protocol.PermissionBypass})
		if err != nil {
			t.Fatal(err)
		}
		hd, _ := h.m.handle(s.ID())
		if res := h.m.executeTool(context.Background(), hd, call); res.Status != "ok" || asker.asked != 0 {
			t.Errorf("%+v, asked %d times", res, asker.asked)
		}
	})
}

// A run or a GitHub job has no business in a personal account, even in a
// workspace that has one.
func TestAnUnattendedSessionHasNoMCPTools(t *testing.T) {
	h := newMCPHarness(t)
	s, err := h.m.Create(context.Background(), h.dir, CreateOptions{Labels: []string{protocol.LabelUnattended}})
	if err != nil {
		t.Fatal(err)
	}
	hd, _ := h.m.handle(s.ID())
	for _, spec := range h.m.toolsFor(provider.Config{}, hd) {
		if strings.HasPrefix(spec.Name, "chat.") {
			t.Errorf("offered %s", spec.Name)
		}
	}
	res := h.m.executeTool(context.Background(), hd, protocol.ToolCallData{CallID: "c1", Tool: "chat.send", Arguments: json.RawMessage(`{}`)})
	if res.Kind != protocol.ToolErrorNotFound {
		t.Errorf("calling it anyway: %+v", res)
	}
}
