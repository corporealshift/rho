package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/corporealshift/rho/daemon/module"
	"github.com/corporealshift/rho/protocol"
)

// Tier is how dangerous a tool call is.
type Tier int

const (
	// TierLow is read-only: nothing observable changes.
	TierLow Tier = iota
	// TierMedium writes inside the workspace, or installs something.
	TierMedium
	// TierHigh destroys, escalates privilege, reaches the network, or leaves
	// the workspace.
	TierHigh
)

func (t Tier) String() string {
	switch t {
	case TierMedium:
		return "medium"
	case TierHigh:
		return "high"
	default:
		return "low"
	}
}

// parseTier maps a config string to a Tier, reporting whether it was valid.
func parseTier(s string) (Tier, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "low":
		return TierLow, true
	case "medium":
		return TierMedium, true
	case "high":
		return TierHigh, true
	}
	return TierLow, false
}

// Match is what a rule matches on. Every populated field must match; an empty
// Match matches every call.
type Match struct {
	Tool           string
	CommandPattern *regexp.Regexp
	Path           string
	// MinRisk matches calls at this tier or above. Nil means any tier.
	MinRisk *Tier
}

// Rule is one gate decision and what it applies to.
type Rule struct {
	Decision module.Decision
	Reason   string
	Match    Match
}

// Module is the tool gate. It is always compiled in, so its behaviour with no
// configuration at all is what most sessions get.
type Module struct {
	rules []Rule
}

// Name implements module.Module.
func (m *Module) Name() string { return "guard" }

// Init implements module.Module. With no rules configured it installs the
// built-in defaults; a configured list replaces them.
func (m *Module) Init(_ module.Host, cfg module.Config) error {
	rules, err := rulesFromConfig(cfg)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		rules = DefaultRules()
	}
	m.rules = rules
	return nil
}

// DefaultRules is the policy with no configuration: only stop and ask before
// mutating system directories or recursively deleting directories outside the
// workspace. Ordinary reads, edits, git, network, and user-space work go
// through in auto mode without prompting.
//
// These ask rather than deny on purpose. A refusal the human never sees makes
// legitimate work impossible without editing config; a prompt puts the
// decision where it belongs. Deny is reserved for rules someone configured
// deliberately.
func DefaultRules() []Rule {
	high := TierHigh
	return []Rule{
		{
			Decision: module.Ask,
			Reason:   "changes a system directory or deletes directories outside the workspace",
			Match:    Match{MinRisk: &high},
		},
	}
}

// outsideWorkspace is a sentinel Path value meaning "anything not under the
// session's workspace", which a literal prefix cannot express.
const outsideWorkspace = "\x00outside-workspace"

// GateTool implements module.ToolGate.
func (m *Module) GateTool(_ context.Context, s module.Session, call protocol.ToolCallData) module.Verdict {
	mode := protocol.PermissionAsk
	if s != nil {
		if got := s.State().Options.PermissionMode; got != "" {
			mode = got
		}
	}

	// A session its client labeled guard:no-push may not publish anything,
	// whatever its mode. The runner and the watcher label their sessions so:
	// they push and post themselves, once the work is checked, and a step
	// session that pushed and opened its own PR (seen in a live run) breaks
	// that. Pushing is otherwise medium risk, which auto mode allows.
	if s != nil && slices.Contains(s.State().Options.Labels, NoPushLabel) && strings.EqualFold(call.Tool, "bash") {
		var args struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(call.Arguments, &args) == nil {
			for _, seg := range commandSegments(args.Command) {
				if what := publishes(seg); what != "" {
					return module.Verdict{Decision: module.Deny, Reason: "this session may not " + what +
						": the runner pushes and posts itself once the work is checked. Commit, and leave the rest to it."}
				}
			}
		}
	}

	// Spec §8: bypass "approves everything". It short-circuits before any
	// rule, built-in or configured. Core appends a notice when the mode is
	// set, and that notice — not a rule exception — is the safeguard.
	if mode == protocol.PermissionBypass {
		return module.Verdict{Decision: module.Allow}
	}

	info := inspect(s, call)

	for _, r := range m.rules {
		if !r.matches(info) {
			continue
		}
		switch r.Decision {
		case module.Deny:
			return module.Verdict{Decision: module.Deny, Reason: r.denyReason(info)}
		case module.Ask:
			summary := info.summary()
			if r.Reason != "" {
				summary = r.Reason + " — " + summary
			}
			return module.Verdict{
				Decision: module.Ask,
				Summary:  summary,
				Risk:     info.tier.String(),
			}
		case module.Allow:
			return module.Verdict{Decision: module.Allow}
		}
	}

	return m.defaultVerdict(mode, info)
}

// defaultVerdict is what happens when no rule matches.
//
// Under auto, ordinary work goes through silently and only high-risk calls
// (mutations to system directories or recursive deletes outside the workspace)
// stop to ask.
func (m *Module) defaultVerdict(mode protocol.PermissionMode, info callInfo) module.Verdict {
	ask := module.Verdict{Decision: module.Ask, Summary: info.summary(), Risk: info.tier.String()}
	if mode != protocol.PermissionAuto {
		return ask
	}
	if info.tier == TierHigh {
		return ask
	}
	return module.Verdict{Decision: module.Allow}
}

// denyReason prefers the rule's own reason and falls back to something the
// model can act on, since Reason is what it sees as the tool result.
func (r Rule) denyReason(info callInfo) string {
	if r.Reason != "" {
		return r.Reason
	}
	return "denied by guard: " + info.summary()
}

// callInfo is everything a rule can match on, extracted once per call.
type callInfo struct {
	tool    string
	command string
	path    string
	// op is the verb of a tool that takes one, empty for tools that do not.
	op   string
	tier Tier
	// workspace is the session's workspace, so a bash command's arguments can
	// be judged against it.
	workspace string
	// inWorkspace is false when the call names a path outside the workspace.
	// A call naming no path at all is treated as inside.
	inWorkspace bool
}

// summary is the one-line description a human sees in a permission prompt.
func (c callInfo) summary() string {
	switch {
	case c.command != "":
		return c.tool + ": " + truncate(c.command, 120)
	case c.path != "":
		return c.tool + ": " + c.path
	default:
		return c.tool
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// toolArgs is the union of the built-in tools' argument shapes. Fields absent
// from a given tool simply stay empty.
type toolArgs struct {
	Command string `json:"command"`
	Path    string `json:"path"`
	// Op is the verb of a tool that takes one, such as git and gh. A tool
	// whose risk depends on which verb was asked for cannot be rated by its
	// name alone.
	Op string `json:"op"`
}

// inspect extracts what the rules match on. Malformed or absent arguments are
// not an error: the call is classified by tool name alone.
func inspect(s module.Session, call protocol.ToolCallData) callInfo {
	info := callInfo{tool: call.Tool, inWorkspace: true}
	// wait runs its command through the same shell, repeatedly. It is judged
	// as that command, by every rule written for bash, so it is no way around them.
	if info.tool == "wait" {
		info.tool = "bash"
	}
	if s != nil {
		info.workspace = s.Workspace().Path
	}

	var args toolArgs
	if len(call.Arguments) > 0 {
		_ = json.Unmarshal(call.Arguments, &args)
	}
	info.command = args.Command
	info.path = args.Path
	info.op = args.Op

	if info.path != "" && s != nil {
		info.inWorkspace = withinWorkspace(info.workspace, info.path)
	}
	info.tier = classify(info)
	return info
}

// withinWorkspace reports whether path resolves inside root. A relative path
// is resolved against the workspace; a rooted one is compared as given. Both
// sides are cleaned and normalised to forward slashes, so a Windows path
// written with either separator compares correctly.
func withinWorkspace(root, path string) bool {
	if root == "" {
		return true
	}
	if !rooted(path) {
		// Join cleans as it goes, so "../.." still escapes and is caught below.
		path = filepath.Join(root, path)
	}
	r := normalizePath(root)
	p := normalizePath(path)
	if strings.EqualFold(p, r) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(p), strings.ToLower(r)+"/")
}

// rooted reports whether p names a location from a filesystem root rather than
// relative to somewhere. On Windows a leading separator is rooted even though
// filepath.IsAbs also wants a drive letter, and on Unix a Windows drive path
// like C:\Windows is still rooted.
func rooted(p string) bool {
	if filepath.IsAbs(p) {
		return true
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	return len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

// normalizePath cleans a path and puts it in one comparable form.
func normalizePath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	return strings.TrimSuffix(filepath.ToSlash(filepath.Clean(p)), "/")
}

// Command families.
//
// Auto mode only stops for system-directory mutations (privilege escalation,
// raw devices, system package managers/services, or file-mutating commands and
// redirects targeting system dirs) and recursive deletes (`rm -rf`) outside the
// workspace. Everything else — user-space files, sibling repos, /tmp, git,
// ssh/rsync, systemctl --user — is medium or low risk.
var (
	// alwaysSystemChange escalates on the name alone: privilege escalation,
	// raw disk tools, system package managers, and system service managers.
	alwaysSystemChange = words(`sudo su doas runas
		mkfs dd shred format fdisk diskpart
		service launchctl reg regedit sc
		apt apt-get yum dnf pacman apk brew choco winget snap`)

	// fileMutatingCommands change files or directories at their path arguments.
	// They are high risk only when a target resolves to a system directory
	// (or, for recursive rm/rd/del, when a target leaves the workspace).
	fileMutatingCommands = words(`rm rmdir rd del erase
		chmod chown chgrp icacls takeown
		mv move cp copy ln mklink
		mkdir touch tee install truncate patch`)

	// recursiveDeleteCommands are high risk when run recursively on a path
	// outside the workspace.
	recursiveDeleteCommands = words(`rm rmdir rd del erase`)

	// writes, installs, or network work in user space.
	mediumRiskCommands = words(`sed awk tee mkdir touch cp copy
		git npm yarn pnpm pip pip3 go cargo gem bundle make cmake ninja
		curl wget ssh scp rsync nc ncat netcat nmap telnet ftp
		systemctl docker podman kubectl helm terraform`)

	// read-only.
	lowRiskCommands = words(`cat type dir ls ll tree head tail wc sort uniq cut tr
		grep rg find fd echo printf pwd whoami date env true false which where
		diff stat file less more`)
)

func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

// toolTiers is the baseline risk of each built-in tool before its arguments
// are considered. An unknown tool is read-only until proven otherwise.
var toolTiers = map[string]Tier{
	"read": TierLow, "glob": TierLow, "grep": TierLow, "task.update": TierLow,
	"web.search": TierLow,
	// git and gh are rated by their op below; these are the floor for a call
	// that names no op, which cannot do anything.
	"git": TierLow, "gh": TierLow,
	// Asking changes nothing, and gating it would prompt twice for one
	// question.
	"ask": TierLow,
	// An edit with replace_all is rated as any edit: it changes one file in
	// the workspace, as a write of the whole file does, and git undoes it the
	// same way. Rated high, it waited for an approval that never comes in an
	// unattended session; a run's step session tried one four times and
	// never made the change.
	"write": TierMedium, "edit": TierMedium,
	// Fetching is medium because the page decides what comes back: a
	// result the model was told to read is somebody else's writing.
	"web.fetch": TierMedium,
	// Asking Claude reaches the network and spends the owner's quota, and
	// what comes back is another model's writing.
	"claude.ask": TierMedium,
}

// writingOps are the vcs ops that change something observable. Everything else
// those tools offer only reads, which is why the pair is rated by op rather
// than by tool name.
var writingOps = map[string]bool{
	"git.commit": true,
}

// classify assigns a risk tier. Reading anywhere is low risk. Writing or
// editing is high risk only when it targets a system directory.
func classify(info callInfo) Tier {
	if info.tool == "bash" {
		return classifyCommand(info.command, info.workspace)
	}
	if (info.tool == "write" || info.tool == "edit") && info.path != "" && isSystemPath(info.workspace, info.path) {
		return TierHigh
	}
	// git and gh read by default and write only for named ops, so the verb
	// decides: "git status" is not "git commit".
	if info.tool == "git" || info.tool == "gh" {
		if writingOps[info.tool+"."+info.op] {
			return TierMedium
		}
		return TierLow
	}
	if t, ok := toolTiers[info.tool]; ok {
		return t
	}
	return TierLow
}

// classifyCommand rates a shell command by its riskiest part, so a pipeline or
// a chain is judged by its worst segment rather than its first.
//
// Only two things are high risk:
//  1. Changing system state or files in system directories (privilege
//     escalation, system services/packages, mutating commands or shell
//     redirections aimed at system dirs).
//  2. Recursively deleting (`rm -rf` / `rd /s`) paths outside the workspace.
func classifyCommand(command, workspace string) Tier {
	if strings.TrimSpace(command) == "" {
		return TierLow
	}
	worst := TierLow
	for _, target := range redirectTargets(command) {
		if isSystemPath(workspace, target) {
			return TierHigh
		}
		if !isSafeDeviceSink(target) && worst < TierMedium {
			worst = TierMedium
		}
	}
	for _, seg := range commandSegments(command) {
		switch {
		case alwaysSystemChange[seg.program]:
			return TierHigh
		case seg.program == "systemctl" && !hasArg(seg.args, "--user"):
			return TierHigh
		case recursiveDeleteCommands[seg.program] && hasRecursiveFlag(seg.program, seg.args) && escapesWorkspace(seg.args, workspace):
			return TierHigh
		case fileMutatingCommands[seg.program]:
			if targetsSystemDir(seg.args, workspace) {
				return TierHigh
			}
			if worst < TierMedium {
				worst = TierMedium
			}
		case seg.program == "sed" && sedInPlace(seg.args):
			if targetsSystemDir(seg.args, workspace) {
				return TierHigh
			}
			if worst < TierMedium {
				worst = TierMedium
			}
		case mediumRiskCommands[seg.program]:
			if worst < TierMedium {
				worst = TierMedium
			}
		}
	}
	return worst
}

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// hasRecursiveFlag reports whether a delete command is deleting recursively
// (e.g. rm -r, rm -rf, rm --recursive, or Windows rd/rmdir/del /s).
func hasRecursiveFlag(prog string, args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		lower := strings.ToLower(a)
		if lower == "--recursive" {
			return true
		}
		if prog == "rm" && len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsAny(a[1:], "rR") {
			return true
		}
		if prog != "rm" && (lower == "/s" || (len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsAny(a[1:], "rR"))) {
			return true
		}
	}
	return false
}

func sedInPlace(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
			return true
		}
	}
	return false
}

func targetsSystemDir(args []string, workspace string) bool {
	for _, a := range args {
		if a == "" || strings.HasPrefix(a, "-") {
			continue
		}
		a = strings.Trim(a, `"'`)
		if a == "" {
			continue
		}
		if isSystemPath(workspace, a) {
			return true
		}
	}
	return false
}

// isSystemPath reports whether path resolves to an OS/system directory rather
// than user space (/home, /Users, ~), temp dirs (/tmp, /var/tmp, /var/folders),
// or standard device sinks (/dev/null, /dev/stdout, /dev/stderr).
func isSystemPath(workspace, path string) bool {
	path = strings.TrimSpace(strings.Trim(path, `"'`))
	if path == "" || strings.HasPrefix(path, "~") {
		return false
	}
	if !rooted(path) {
		if workspace == "" || !strings.Contains(path, "..") {
			return false
		}
		path = filepath.Join(workspace, path)
	}
	p := strings.ToLower(normalizePath(path))
	// Root directory ("/" normalizes to "") or bare Windows drive root ("c:").
	if p == "" || p == "/" || (len(p) == 2 && p[1] == ':') {
		return true
	}
	// Standard device sinks and temp directories are safe targets.
	if isSafeDeviceSink(p) {
		return false
	}
	for _, safe := range []string{"/tmp", "/var/tmp", "/var/folders", "/private/tmp", "/private/var/tmp", "/private/var/folders"} {
		if p == safe || strings.HasPrefix(p, safe+"/") {
			return false
		}
	}
	// Unix/Linux/macOS system directories.
	for _, sys := range []string{
		"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32",
		"/boot", "/sys", "/proc", "/dev", "/opt", "/root", "/srv", "/run", "/var",
		"/system", "/library", "/applications", "/private/etc", "/private/var",
	} {
		if p == sys || strings.HasPrefix(p, sys+"/") {
			return true
		}
	}
	// Windows system directories (e.g. c:/windows, c:/program files).
	if len(p) >= 3 && p[1] == ':' && p[2] == '/' {
		rest := p[3:]
		for _, sys := range []string{"windows", "program files", "program files (x86)", "programdata", "system32"} {
			if rest == sys || strings.HasPrefix(rest, sys+"/") {
				return true
			}
		}
	}
	return false
}

func isSafeDeviceSink(p string) bool {
	switch strings.ToLower(normalizePath(strings.Trim(p, `"'`))) {
	case "/dev/null", "/dev/stdout", "/dev/stderr", "/dev/stdin":
		return true
	}
	return false
}

// redirectTargets extracts file paths after shell output redirections (> or >>),
func redirectTargets(command string) []string {
	var out []string
	for i := 0; i < len(command); i++ {
		if command[i] != '>' {
			continue
		}
		// Skip >> second char on next loop by advancing here.
		if i+1 < len(command) && command[i+1] == '>' {
			i++
		}
		// Skip fd duplication like 2>&1.
		if i+1 < len(command) && command[i+1] == '&' {
			continue
		}
		j := i + 1
		for j < len(command) && (command[j] == ' ' || command[j] == '\t') {
			j++
		}
		start := j
		for j < len(command) {
			c := command[j]
			if c == ' ' || c == '\t' || c == '\n' || c == ';' || c == '|' || c == '&' || c == '(' || c == ')' {
				break
			}
			j++
		}
		if tok := strings.Trim(command[start:j], `"'`); tok != "" {
			out = append(out, tok)
		}
		i = j
	}
	return out
}

// escapesWorkspace reports whether any argument names a location outside the
// workspace. A tilde is treated as an escape without expanding it: a command
// reaching for a home directory is not doing workspace-local work.
func escapesWorkspace(args []string, workspace string) bool {
	for _, a := range args {
		if a == "" || strings.HasPrefix(a, "-") {
			continue // a flag, not a path
		}
		a = strings.Trim(a, `"'`)
		if a == "" {
			continue
		}
		if strings.HasPrefix(a, "~") {
			return true
		}
		if !rooted(a) && !strings.Contains(a, "..") {
			continue // plainly relative; it cannot leave
		}
		if !withinWorkspace(workspace, a) {
			return true
		}
	}
	return false
}

// segment is one command in a pipeline or chain: its program and arguments.
type segment struct {
	program string
	args    []string
}

// commandSegments splits a command line into its segments. Arguments are kept,
// because a target-dependent command is judged by what it points at.
func commandSegments(command string) []segment {
	seps := func(r rune) bool {
		return r == '|' || r == ';' || r == '&' || r == '\n' || r == '(' || r == ')'
	}
	var out []segment
	for _, part := range strings.FieldsFunc(command, seps) {
		fields := strings.Fields(part)
		if len(fields) == 0 {
			continue
		}
		out = append(out, segment{program: programName(fields[0]), args: fields[1:]})
	}
	return out
}

// programName reduces a program to its bare lowercase name, so /usr/bin/rm and
// rm.exe both read as rm.
func programName(w string) string {
	w = strings.ToLower(strings.Trim(w, `"'`))
	if i := strings.LastIndexAny(w, `/\`); i >= 0 {
		w = w[i+1:]
	}
	return strings.TrimSuffix(w, ".exe")
}

// matches reports whether every populated criterion of the rule holds.
func (r Rule) matches(info callInfo) bool {
	m := r.Match
	if m.Tool != "" && !strings.EqualFold(m.Tool, info.tool) {
		return false
	}
	if m.CommandPattern != nil && !m.CommandPattern.MatchString(info.command) {
		return false
	}
	switch {
	case m.Path == outsideWorkspace:
		if info.path == "" || info.inWorkspace {
			return false
		}
	case m.Path != "":
		if info.path == "" || !strings.HasPrefix(
			strings.ToLower(filepath.ToSlash(info.path)),
			strings.ToLower(filepath.ToSlash(m.Path))) {
			return false
		}
	}
	if m.MinRisk != nil && info.tier < *m.MinRisk {
		return false
	}
	return true
}

// rulesFromConfig reads the "rules" list. An absent or empty list yields no
// rules, which Init turns into the defaults.
func rulesFromConfig(cfg module.Config) ([]Rule, error) {
	raw, ok := cfg["rules"]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("guard: rules must be a list, got %T", raw)
	}

	var out []Rule
	for i, entry := range list {
		obj, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("guard: rule %d must be an object, got %T", i, entry)
		}
		r, err := ruleFromMap(obj)
		if err != nil {
			return nil, fmt.Errorf("guard: rule %d: %w", i, err)
		}
		out = append(out, r)
	}
	return out, nil
}

func ruleFromMap(obj map[string]any) (Rule, error) {
	var r Rule

	verdict, _ := obj["verdict"].(string)
	switch strings.ToLower(strings.TrimSpace(verdict)) {
	case "allow":
		r.Decision = module.Allow
	case "deny":
		r.Decision = module.Deny
	case "ask":
		r.Decision = module.Ask
	case "":
		return r, fmt.Errorf("verdict is required")
	default:
		return r, fmt.Errorf("unknown verdict %q (allow|deny|ask)", verdict)
	}
	r.Reason, _ = obj["reason"].(string)

	match, ok := obj["match"].(map[string]any)
	if !ok {
		return r, nil // no match section: a catch-all
	}
	r.Match.Tool, _ = match["tool"].(string)
	r.Match.Path, _ = match["path"].(string)

	if pattern, _ := match["command_pattern"].(string); pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return r, fmt.Errorf("command_pattern %q: %w", pattern, err)
		}
		r.Match.CommandPattern = re
	}
	if risk, _ := match["risk"].(string); risk != "" {
		tier, ok := parseTier(risk)
		if !ok {
			return r, fmt.Errorf("unknown risk %q (low|medium|high)", risk)
		}
		r.Match.MinRisk = &tier
	}
	return r, nil
}

// NoPushLabel marks a session that may not publish: push, or post to GitHub.
const NoPushLabel = "guard:no-push"

// publishes says what a command segment would publish, or "" if nothing: a
// git push, or a gh command that writes to GitHub.
func publishes(seg segment) string {
	switch seg.program {
	case "git":
		if verb := gitVerb(seg.args); verb == "push" {
			return "push"
		}
	case "gh":
		if len(seg.args) == 0 {
			return ""
		}
		sub, verb := seg.args[0], ""
		if len(seg.args) > 1 {
			verb = seg.args[1]
		}
		writes := map[string][]string{
			"pr":      {"create", "merge", "close", "reopen", "edit", "comment", "review", "ready"},
			"issue":   {"create", "close", "reopen", "edit", "comment", "delete", "transfer", "lock"},
			"release": {"create", "delete", "edit", "upload"},
			"repo":    {"create", "delete", "edit", "fork", "rename", "archive"},
			"label":   {"create", "delete", "edit", "clone"},
		}
		if slices.Contains(writes[sub], verb) {
			return "run gh " + sub + " " + verb
		}
		if sub == "api" && ghAPIWrites(seg.args[1:]) {
			return "write through gh api"
		}
	}
	return ""
}

// gitVerb is git's subcommand, past its global options.
func gitVerb(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}

// ghAPIWrites reports whether a gh api call writes: an explicit method other
// than GET, or fields or input, which make gh send a POST.
func ghAPIWrites(args []string) bool {
	for i, a := range args {
		lower := strings.ToLower(a)
		switch {
		case lower == "-x" || lower == "--method":
			if i+1 < len(args) && !strings.EqualFold(args[i+1], "GET") {
				return true
			}
		case strings.HasPrefix(lower, "-x") && len(a) > 2 && !strings.EqualFold(a[2:], "GET"),
			strings.HasPrefix(lower, "--method=") && !strings.EqualFold(a[len("--method="):], "GET"):
			return true
		case a == "-f" || a == "-F" || a == "--field" || a == "--raw-field" || a == "--input",
			strings.HasPrefix(a, "--field=") || strings.HasPrefix(a, "--raw-field=") || strings.HasPrefix(a, "--input="):
			return true
		}
	}
	return false
}
