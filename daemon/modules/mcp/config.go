package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/corporealshift/rho/daemon/module"
	"github.com/corporealshift/rho/protocol"
)

const (
	defaultTimeout   = 60 * time.Second
	defaultMaxOutput = 32 << 10

	// The two things the config may say about a tool.
	allowTool = "allow"
	askTool   = "ask"

	// everyWorkspace in workspaces offers a server to every session.
	everyWorkspace = "*"
)

// serverConfig is one entry under modules.mcp.servers.
type serverConfig struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	// Workspaces and Labels say which sessions get the server; one matching
	// is enough, and with neither set none does.
	Workspaces []string `json:"workspaces"`
	Labels     []string `json:"labels"`
	// Tools is an allowlist: a tool it does not name is not offered, so an
	// updated server cannot add one to rho unnoticed.
	Tools          map[string]string `json:"tools"`
	TimeoutSeconds int               `json:"timeout_seconds"`
	MaxOutput      int               `json:"max_output"`
}

var serverName = regexp.MustCompile(`^[a-z0-9_-]+$`)

// readServers reads modules.mcp.servers. Any mistake is an error rather than
// an entry dropped: this config decides who may act as the owner, and one
// that silently means something else is worse than a module that is off.
func readServers(cfg module.Config) (map[string]serverConfig, error) {
	raw, ok := cfg["servers"]
	if !ok || raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("mcp: servers: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var servers map[string]serverConfig
	if err := dec.Decode(&servers); err != nil {
		return nil, fmt.Errorf("mcp: servers: %w", err)
	}
	for name, sc := range servers {
		if !serverName.MatchString(name) {
			return nil, fmt.Errorf("mcp: server name %q must be lower-case letters, digits, _ and -", name)
		}
		if err := sc.check(); err != nil {
			return nil, fmt.Errorf("mcp: server %s: %w", name, err)
		}
		servers[name] = sc
	}
	return servers, nil
}

// check validates one server, expands ~ and fills in the defaults.
func (c *serverConfig) check() error {
	if strings.TrimSpace(c.Command) == "" {
		return fmt.Errorf("command is required")
	}
	c.Command = expandHome(c.Command)
	for i, a := range c.Args {
		c.Args[i] = expandHome(a)
	}
	for i, w := range c.Workspaces {
		if w == everyWorkspace {
			continue
		}
		if w = expandHome(w); !filepath.IsAbs(w) {
			return fmt.Errorf("workspace %q must be a full path, start with ~, or be %q", w, everyWorkspace)
		}
		c.Workspaces[i] = filepath.Clean(w)
	}
	for tool, rule := range c.Tools {
		if rule != allowTool && rule != askTool {
			return fmt.Errorf("tool %s is %q; it must be %q or %q", tool, rule, allowTool, askTool)
		}
	}
	if c.TimeoutSeconds < 0 || c.MaxOutput < 0 {
		return fmt.Errorf("timeout_seconds and max_output cannot be negative")
	}
	if c.MaxOutput == 0 {
		c.MaxOutput = defaultMaxOutput
	}
	return nil
}

func (c serverConfig) timeout() time.Duration {
	if c.TimeoutSeconds == 0 {
		return defaultTimeout
	}
	return time.Duration(c.TimeoutSeconds) * time.Second
}

// offeredTo reports whether a session gets this server. One a client started
// for itself never does, whatever else matches: a runner or GitHub job has no
// business in a personal account.
func (c serverConfig) offeredTo(s module.Session) bool {
	labels := s.State().Options.Labels
	if slices.Contains(labels, protocol.LabelUnattended) {
		return false
	}
	for _, l := range c.Labels {
		if slices.Contains(labels, l) {
			return true
		}
	}
	ws := s.Workspace().Path
	for _, w := range c.Workspaces {
		if w == everyWorkspace || (ws != "" && samePath(w, filepath.Clean(ws))) {
			return true
		}
	}
	return false
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// childEnv is the whole environment a server starts with. The daemon's own is
// not passed on: it can hold keys that are none of a server's business.
func childEnv(configured map[string]string) []string {
	pass := []string{"PATH", "HOME"}
	if runtime.GOOS == "windows" {
		pass = append(pass, "USERPROFILE", "SystemRoot")
	}
	var env []string
	for _, k := range pass {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	// Last, so a configured value wins over an inherited one.
	for k, v := range configured {
		env = append(env, k+"="+v)
	}
	return env
}

// expandHome resolves a leading ~ so a configured path can be written the way
// a person would type it.
func expandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, strings.TrimLeft(p[1:], `/\`))
}
