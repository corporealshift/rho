package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/corporealshift/rho/clients/goclient"
	"github.com/corporealshift/rho/protocol"
)

// ---- fakes -------------------------------------------------------------

type fakeHome struct {
	workspace, description, lastPrompt, transcript string
	labels                                         []string
	labelHistory                                   [][]string
	// parent is the goal a run's home was made under; tasks is the home's
	// task list.
	parent string
	tasks  []protocol.Task
	// context and effort are the home's context size and effort.
	context, effort string
	// statuses is every status set on the home, oldest first.
	statuses []protocol.StatusData
}

type fakeSession struct {
	workspace, parent, context, effort string
	turns                              int
	goals, prompts                     []string
	// sent is each prompt's dedup key, as the daemon's client_id.
	sent  map[string]bool
	state protocol.SessionState
	// log is the session's messages: a user one per prompt, an assistant
	// one per finish.
	log []protocol.Event
	// met is the session's goal judged met; goalActive whether its goal
	// still drives it, and cleared how many times one was cleared.
	met        bool
	goalActive bool
	cleared    int
}

func (s *fakeSession) say(role, text string) {
	s.add(protocol.EventMessage, protocol.MessageData{Role: role, Content: text})
}

// add logs an event, with an id as the daemon gives one.
func (s *fakeSession) add(typ protocol.EventType, data any) {
	b, _ := json.Marshal(data)
	s.log = append(s.log, protocol.Event{ID: fmt.Sprintf("e%d", len(s.log)+1), Type: typ, Data: b})
}

type fakeDaemon struct {
	homes    map[string]*fakeHome
	sessions map[string]*fakeSession
	order    []string
	// statusErr, when set, is what SetStatus fails with. statusCalls counts
	// every call, failed or not.
	statusErr   error
	statusCalls int
	// stateErr, when set, is what State answers with for a session it does
	// have: a daemon that is down, or restarting.
	stateErr error
	// reads is the cursor of each EventsAfter call.
	reads []string
}

func newFakeDaemon() *fakeDaemon {
	return &fakeDaemon{homes: map[string]*fakeHome{}, sessions: map[string]*fakeSession{}}
}

func (d *fakeDaemon) Requested(_ context.Context, label string) ([]Home, error) {
	var out []Home
	for id, h := range d.homes {
		if slices.Contains(h.labels, label) {
			out = append(out, Home{ID: id, Workspace: h.workspace, Labels: slices.Clone(h.labels), LastPrompt: h.lastPrompt})
		}
	}
	return out, nil
}

func (d *fakeDaemon) Home(_ context.Context, id string) (Home, error) {
	h, ok := d.homes[id]
	if !ok {
		return Home{}, errors.New("no home")
	}
	return Home{ID: id, Workspace: h.workspace, Brief: h.description, Labels: slices.Clone(h.labels), LastPrompt: h.lastPrompt, Context: h.context, Effort: h.effort}, nil
}

func (d *fakeDaemon) Transcript(_ context.Context, id string) (string, error) {
	return d.homes[id].transcript, nil
}

func (d *fakeDaemon) SetLabels(_ context.Context, id string, labels []string) error {
	h := d.homes[id]
	h.labels = slices.Clone(labels)
	h.labelHistory = append(h.labelHistory, h.labels)
	return nil
}

func (d *fakeDaemon) SetDescription(_ context.Context, id, text string) error {
	d.homes[id].description = text
	return nil
}

func (d *fakeDaemon) SetGoal(_ context.Context, id, condition string) error {
	if _, ok := d.homes[id]; ok {
		// A goal on the home starts it working in the checkout.
		return errors.New("a goal was set on a run's home")
	}
	s := d.sessions[id]
	s.goals, s.goalActive = append(s.goals, condition), true
	return nil
}

func (d *fakeDaemon) ClearGoal(_ context.Context, id string) error {
	s := d.sessions[id]
	if !s.goalActive {
		return errors.New("rho_invalid_transition: no goal is active")
	}
	s.goalActive, s.cleared = false, s.cleared+1
	return nil
}

func (d *fakeDaemon) Create(_ context.Context, ws, parent string, turns int, set Settings) (string, error) {
	id := fmt.Sprintf("S%d", len(d.order)+1)
	d.order = append(d.order, id)
	d.sessions[id] = &fakeSession{workspace: ws, parent: parent, context: set.Context, effort: set.Effort, turns: turns, state: protocol.StateIdle}
	return id, nil
}

func (d *fakeDaemon) CreateHome(_ context.Context, ws, parent, description string, set Settings) (string, error) {
	id := fmt.Sprintf("R%d", len(d.homes)+1)
	d.homes[id] = &fakeHome{workspace: ws, parent: parent, description: description, context: set.Context, effort: set.Effort}
	return id, nil
}

// SetStatus checks what the daemon would refuse, and records the rest.
func (d *fakeDaemon) SetStatus(_ context.Context, id, kind string, data json.RawMessage) error {
	d.statusCalls++
	if d.statusErr != nil {
		return d.statusErr
	}
	st := protocol.StatusData{Source: "client", Kind: kind, Data: slices.Clone(data)}
	if err := protocol.ValidateStatus(st); err != nil {
		return err
	}
	d.homes[id].statuses = append(d.homes[id].statuses, st)
	return nil
}

// UpdateTasks checks what the daemon would refuse.
func (d *fakeDaemon) UpdateTasks(_ context.Context, id string, tasks []protocol.Task) error {
	if len(tasks) == 0 {
		return errors.New("tasks must not be empty")
	}
	for _, t := range tasks {
		if t.ID == "" || t.Title == "" || t.BlockedBy == nil || t.Status == "" {
			return fmt.Errorf("task %+v would be refused", t)
		}
	}
	d.homes[id].tasks = slices.Clone(tasks)
	return nil
}

// SendPrompt deduplicates as the daemon does by client_id: the same text
// and n again appends nothing.
func (d *fakeDaemon) SendPrompt(_ context.Context, id, text string, n int) error {
	s := d.sessions[id]
	key := fmt.Sprintf("%d\x00%s", n, text)
	if s.sent[key] {
		return nil
	}
	if s.sent == nil {
		s.sent = map[string]bool{}
	}
	s.sent[key] = true
	s.prompts = append(s.prompts, text)
	s.say("user", text)
	s.state = protocol.StateRunning
	return nil
}

// session is what Handler.getSession is: every method that names a session
// answers an id it does not have with -32001, and a run whose history names a
// session the daemon lost has to be told so, not crash the fake.
func (d *fakeDaemon) session(id string) (*fakeSession, error) {
	s, ok := d.sessions[id]
	if !ok {
		return nil, &goclient.RPCError{Code: protocol.CodeSessionNotFound, Message: id}
	}
	return s, nil
}

func (d *fakeDaemon) State(_ context.Context, id string) (protocol.State, error) {
	s, err := d.session(id)
	if err != nil {
		return protocol.State{}, err
	}
	if d.stateErr != nil {
		return protocol.State{}, d.stateErr
	}
	st := protocol.State{State: s.state}
	switch {
	case s.met:
		st.Goal = &protocol.GoalData{Condition: s.goals[len(s.goals)-1], State: "met"}
	case s.goalActive:
		st.Goal = &protocol.GoalData{Condition: s.goals[len(s.goals)-1], State: "unmet"}
	}
	return st, nil
}

func (d *fakeDaemon) Events(_ context.Context, id string) ([]protocol.Event, error) {
	s, err := d.session(id)
	if err != nil {
		return nil, err
	}
	return slices.Clone(s.log), nil
}

func (d *fakeDaemon) EventsAfter(_ context.Context, id, after string) ([]protocol.Event, error) {
	s, err := d.session(id)
	if err != nil {
		return nil, err
	}
	log := s.log
	d.reads = append(d.reads, after)
	if after == "" {
		return slices.Clone(log), nil
	}
	for i, e := range log {
		if e.ID == after {
			return slices.Clone(log[i+1:]), nil
		}
	}
	return nil, errors.New("no such event")
}

func (d *fakeDaemon) Stop(_ context.Context, id string) error {
	s, err := d.session(id)
	if err != nil {
		return err
	}
	s.state = protocol.StateCompleted
	return nil
}

func (d *fakeDaemon) Close() {}

// last is the newest session.
func (d *fakeDaemon) last() (string, *fakeSession) {
	id := d.order[len(d.order)-1]
	return id, d.sessions[id]
}

type commit struct {
	sha, msg string
	files    []string
}

// fakeGit keeps a commit log over a real worktree directory, so the runner's
// file reads and writes are real and its git calls are recorded.
type fakeGit struct {
	log     []commit
	dirty   map[string]bool
	resets  []string
	pushed  []string
	fetches int
	// cleanErr is what ResetHard returns after resetting, for a file it
	// could not remove.
	cleanErr error
	// pushErrs are taken in order by Push; an empty queue pushes.
	pushErrs []error
	// from is the base of each worktree added, in order.
	from []string
	// history is every commit message, in every worktree: log starts again
	// with each worktree added.
	history []string
}

func (g *fakeGit) DefaultBranch(context.Context, string) (string, error) { return "main", nil }
func (g *fakeGit) Fetch(context.Context, string) error                   { g.fetches++; return nil }

func (g *fakeGit) AddBranchWorktree(_ context.Context, _, path, _, from string) error {
	g.from = append(g.from, from)
	g.log = []commit{{sha: "base"}}
	return os.MkdirAll(path, 0o755)
}

func (g *fakeGit) Head(context.Context, string) (string, error) { return g.log[len(g.log)-1].sha, nil }

func (g *fakeGit) Changed(_ context.Context, _, from string) ([]string, error) {
	var out []string
	after := false
	for _, c := range g.log {
		if after {
			out = append(out, c.files...)
		}
		if c.sha == from {
			after = true
		}
	}
	return out, nil
}

func (g *fakeGit) Dirty(context.Context, string) ([]string, error) {
	var out []string
	for p := range g.dirty {
		out = append(out, p)
	}
	return out, nil
}

func (g *fakeGit) ResetHard(_ context.Context, _, sha string) error {
	g.resets = append(g.resets, sha)
	for i, c := range g.log {
		if c.sha == sha {
			g.log = g.log[:i+1]
		}
	}
	g.dirty = map[string]bool{}
	return g.cleanErr
}

func (g *fakeGit) commit(msg string, files ...string) {
	g.log = append(g.log, commit{sha: fmt.Sprintf("c%d", len(g.log)), msg: msg, files: files})
	g.history = append(g.history, msg)
	for _, f := range files {
		delete(g.dirty, f)
	}
}

func (g *fakeGit) Commit(_ context.Context, _, msg string, paths ...string) error {
	g.commit(msg, paths...)
	return nil
}

func (g *fakeGit) Remove(_ context.Context, dir, msg, path string) error {
	os.Remove(filepath.Join(dir, filepath.FromSlash(path)))
	g.commit(msg, path)
	return nil
}

func (g *fakeGit) Push(_ context.Context, _, branch string) error {
	if len(g.pushErrs) > 0 {
		err := g.pushErrs[0]
		g.pushErrs = g.pushErrs[1:]
		if err != nil {
			return err
		}
	}
	g.pushed = append(g.pushed, branch)
	return nil
}

func (g *fakeGit) Diffed(context.Context, string, string) ([]string, error) {
	return []string{"stats.go"}, nil
}

func (g *fakeGit) messages() []string {
	var out []string
	for _, c := range g.log[1:] {
		out = append(out, c.msg)
	}
	return out
}

type fakeClaude struct {
	missing bool
	// answers are taken in order for each kind; an empty queue gives the
	// kind's easy answer.
	answers map[string][]string
	asked   []string
	// prompts is every prompt, by kind.
	prompts map[string][]string
}

func (c *fakeClaude) Available() bool { return !c.missing }

func kindOf(prompt string) string {
	switch {
	case strings.Contains(prompt, "break it into briefs"):
		return "breakdown"
	case strings.Contains(prompt, "judge whether the goal is met"):
		return "check"
	case strings.Contains(prompt, "Report only blockers"):
		return "final"
	default:
		return "other"
	}
}

func (c *fakeClaude) Ask(_ context.Context, _, prompt string) (string, error) {
	k := kindOf(prompt)
	c.asked = append(c.asked, k)
	if c.prompts == nil {
		c.prompts = map[string][]string{}
	}
	c.prompts[k] = append(c.prompts[k], prompt)
	if q := c.answers[k]; len(q) > 0 {
		c.answers[k] = q[1:]
		switch q[0] {
		case "ERROR":
			return "", errors.New("claude timed out")
		case "LIMIT":
			return "", ClaudeUnavailable{limitReason}
		}
		return q[0], nil
	}
	return map[string]string{
		"final": "```json\n{\"blockers\":[],\"notes\":[\"consider generics\"]}\n```",
		"breakdown": "```json\n{\"done_when\":[\"stats has Median and Mode\"],\"briefs\":[" +
			"{\"title\":\"Median\",\"brief\":\"Add a Median function to stats.\"}," +
			"{\"title\":\"Mode\",\"brief\":\"Add a Mode function to stats.\"}]}\n```",
		"check": "```json\n{\"met\":true,\"reason\":\"both are there, tested\"}\n```",
	}[k], nil
}

type poll struct {
	state  string
	head   string
	checks []Check
	err    error
}

type fakeGH struct {
	prs []string
	// polls are taken in order by PRChecks; an empty queue is an open PR
	// whose one check passed.
	polls []poll
	logs  []string
	// logTexts overrides FailedLog's answer for a run id, so a test can serve
	// an empty log for a check whose job never started; an id absent here gets
	// the default non-empty log.
	logTexts map[string]string
	// reruns are each run id Rerun was asked for, whether it was refused or
	// not; rerunErr, when set, is what every Rerun refuses with.
	reruns   []string
	rerunErr error
	// issueComments are "#n: body".
	issueComments []string
	// existing is a PR already open for the run's branch, by number; zero
	// means none. edits are "n|title|label|body".
	existing int
	edits    []string
	// merged is each PR merged; mergeErrs are taken in order by MergePR.
	merged    []int
	mergeErrs []error
}

func (g *fakeGH) MergePR(_ context.Context, _ string, n int) error {
	if len(g.mergeErrs) > 0 {
		err := g.mergeErrs[0]
		g.mergeErrs = g.mergeErrs[1:]
		if err != nil {
			return err
		}
	}
	g.merged = append(g.merged, n)
	return nil
}

func (g *fakeGH) OpenPRFor(context.Context, string, string) (int, string, bool, error) {
	if g.existing == 0 {
		return 0, "", false, nil
	}
	return g.existing, fmt.Sprintf("https://github.com/kyle/x/pull/%d", g.existing), true, nil
}

func (g *fakeGH) EditPR(_ context.Context, _ string, n int, title, body, label string) error {
	g.edits = append(g.edits, strings.Join([]string{fmt.Sprint(n), title, label, body}, "|"))
	return nil
}

func (g *fakeGH) CommentIssue(_ context.Context, _ string, n int, body string) error {
	g.issueComments = append(g.issueComments, fmt.Sprintf("#%d: %s", n, body))
	return nil
}

func (g *fakeGH) PRChecks(context.Context, string, int) (string, string, []Check, error) {
	if len(g.polls) == 0 {
		return "OPEN", "", []Check{{Name: "build", State: "SUCCESS"}}, nil
	}
	p := g.polls[0]
	g.polls = g.polls[1:]
	return p.state, p.head, p.checks, p.err
}

func (g *fakeGH) FailedLog(_ context.Context, _, id string) (string, error) {
	g.logs = append(g.logs, id)
	if text, ok := g.logTexts[id]; ok {
		return text, nil
	}
	return "log of run " + id + ": gofmt -l found stats.go", nil
}

func (g *fakeGH) Rerun(_ context.Context, _, id string) error {
	g.reruns = append(g.reruns, id)
	return g.rerunErr
}

var (
	pending = poll{state: "OPEN", checks: []Check{{Name: "build", State: "IN_PROGRESS"}}}
	failing = poll{state: "OPEN", checks: []Check{
		{Name: "lint", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/42/job/1"},
		{Name: "lint (windows)", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/42/job/2"},
		{Name: "build", State: "SUCCESS"}}}
)

func (g *fakeGH) CreatePR(_ context.Context, _, base, head, title, body, label string) (int, string, error) {
	g.prs = append(g.prs, strings.Join([]string{base, head, title, label, body}, "|"))
	return 7, "https://github.com/kyle/x/pull/7", nil
}

// ---- rig ---------------------------------------------------------------

type rig struct {
	t      *testing.T
	rn     *Runner
	d      *fakeDaemon
	git    *fakeGit
	claude *fakeClaude
	gh     *fakeGH
	log    bytes.Buffer
	now    time.Time
	// holdReflect leaves a run's reflection running, for the test to finish.
	holdReflect bool
}

func newRig(t *testing.T) *rig {
	t.Helper()
	g := &rig{t: t, d: newFakeDaemon(), git: &fakeGit{dirty: map[string]bool{}}, claude: &fakeClaude{answers: map[string][]string{}},
		gh: &fakeGH{}, now: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)}
	g.rn = g.runner(t.TempDir())
	return g
}

func (g *rig) runner(root string) *Runner {
	cfg, _ := LoadConfig(root)
	return &Runner{Cfg: cfg, Root: root, Git: g.git, GH: g.gh, Claude: g.claude,
		Now: func() time.Time { return g.now }, Log: &g.log}
}

// ask is /run on a home: a goal when there is text, and the label.
func (g *rig) ask(id, brief string) {
	h := g.d.homes[id]
	if h == nil {
		h = &fakeHome{workspace: g.t.TempDir(), lastPrompt: "add a median function", transcript: "user: add a median function\n"}
		g.d.homes[id] = h
	}
	if brief != "" {
		h.description = brief
	}
	h.labels = withRun(h.labels, LabelRequested)
}

// tick is one poll with one slot: advance, then start what fits. A run's
// reflection is finished at once, saving nothing, so a test about something
// else sees the run end; holdReflect leaves it for the test.
func (g *rig) tick() {
	g.t.Helper()
	for {
		if err := g.rn.Advance(context.Background(), g.d); err != nil {
			g.t.Fatalf("advance: %v\nlog:\n%s", err, g.log.String())
		}
		if free := g.rn.Cfg.MaxJobs - g.rn.Busy(); free > 0 {
			if _, err := g.rn.Start(context.Background(), g.d, free); err != nil {
				g.t.Fatalf("start: %v", err)
			}
		}
		if g.holdReflect || !g.reflecting() {
			return
		}
		g.finish(nil)
	}
}

// reflecting reports whether the newest session is a run's reflection, still
// working.
func (g *rig) reflecting() bool {
	if len(g.d.order) == 0 {
		return false
	}
	id, s := g.d.last()
	for _, r := range g.rn.runs {
		if r.Step == StepReflect && r.Session == id && s.state == protocol.StateRunning {
			return true
		}
	}
	return false
}

func (g *rig) run(id string) *Run { return g.rn.runs[id] }

// finish has the newest session write files, commit them, and end its turn.
func (g *rig) finish(files map[string]string) {
	g.t.Helper()
	_, s := g.d.last()
	var paths []string
	for p, text := range files {
		full := filepath.Join(s.workspace, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			g.t.Fatal(err)
		}
		paths = append(paths, p)
	}
	slices.Sort(paths)
	if len(paths) > 0 {
		g.git.commit("session: "+strings.Join(paths, ","), paths...)
	}
	s.say("assistant", "done")
	s.state = protocol.StateIdle
}

const (
	twoTasks  = "- [ ] Add Median\n  In stats.go.\n- [ ] Test Median\n  In stats_test.go.\n"
	doneTasks = "- [x] Add Median\n  In stats.go.\n- [x] Test Median\n  In stats_test.go.\n"
)

// started takes a run with a text brief as far as its session's first prompt.
func (g *rig) started(id string) *Run {
	g.t.Helper()
	g.ask(id, "Add a Median function to stats")
	g.tick()
	r := g.run(id)
	if r.Step != StepWork || r.Session == "" || !r.Prompted {
		g.t.Fatalf("after starting, the run is %+v", r)
	}
	return r
}

// doAll has the session plan, write its tasks, do them all, and end its turn.
func (g *rig) doAll(r *Run, plan string) {
	g.t.Helper()
	g.finish(map[string]string{r.File(PlanFile): plan, r.File(TasksFile): doneTasks, "stats.go": "x"})
}

// opened takes a run to its open PR, with whatever CI polls the test queued.
func (g *rig) opened(id string) *Run {
	g.t.Helper()
	r := g.started(id)
	g.doAll(r, "# Plan\n")
	g.tick()
	if r.PR == 0 {
		g.t.Fatalf("no PR: %+v\nlog:\n%s", r, g.log.String())
	}
	return r
}

// ---- tests -------------------------------------------------------------

// One session does the whole run: it is prompted once for the work, and once
// more for the reflection, and stopped when the run ends.
func TestAWholeRun(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.doAll(r, "# Plan\n")
	g.tick()

	if r.Step != StepDone || r.PRURL == "" {
		t.Fatalf("run ended at %q (%s)\nlog:\n%s", r.Step, r.Why, g.log.String())
	}
	want := []string{"run: brief", "session: " + strings.Join([]string{r.File(PlanFile), r.File(TasksFile), "stats.go"}, ",")}
	slices.Sort(want[1:])
	if got := g.git.messages(); !slices.Equal(got, want) {
		t.Errorf("commits =\n %q\nwant\n %q", got, want)
	}
	if len(g.d.order) != 1 {
		t.Fatalf("sessions = %d, want one for the whole run", len(g.d.order))
	}
	s := g.d.sessions["S1"]
	if s.parent != "H1" || s.workspace != r.Worktree || s.turns != 0 {
		t.Errorf("session: %+v", s)
	}
	if len(s.prompts) != 2 || !strings.Contains(s.prompts[0], "1. **Plan.**") || !strings.Contains(s.prompts[1], "How the run went") {
		t.Errorf("prompts = %q", s.prompts)
	}
	if len(s.goals) != 1 || !strings.Contains(s.goals[0], "every task in "+r.File(TasksFile)+" is ticked") {
		t.Errorf("goals = %q", s.goals)
	}
	if s.state != protocol.StateCompleted {
		t.Errorf("the session was left %s when the run ended", s.state)
	}
	if s.cleared != 1 || s.goalActive {
		t.Errorf("the work's goal should be cleared before the reflection: cleared %d, active %v", s.cleared, s.goalActive)
	}
	if !slices.Equal(g.claude.asked, []string{"final"}) {
		t.Errorf("claude was asked %q", g.claude.asked)
	}
	if len(g.gh.prs) != 1 || !strings.HasPrefix(g.gh.prs[0], "main|rho/"+r.Slug+"|Add a Median function to stats|rho|") ||
		!strings.Contains(g.gh.prs[0], "consider generics") || !strings.Contains(g.gh.prs[0], "<!-- rho -->") ||
		!strings.Contains(g.gh.prs[0], "Claude reviewed the finished work") {
		t.Errorf("pr = %q", g.gh.prs)
	}
	if !slices.Equal(g.git.pushed, []string{r.Branch}) {
		t.Errorf("pushed %q", g.git.pushed)
	}
	h := g.d.homes["H1"]
	if !slices.Equal(h.labels, []string{"run:done"}) {
		t.Errorf("home labels = %q", h.labels)
	}
	var steps []string
	for _, ls := range h.labelHistory {
		steps = append(steps, strings.Join(ls, ","))
	}
	for _, s := range []string{"run:setup", "run:work", "run:reflect", "run:done"} {
		if !slices.Contains(steps, s) {
			t.Errorf("the home was never labeled %s: %q", s, steps)
		}
	}
}

func TestAPlainRunWritesItsBrief(t *testing.T) {
	g := newRig(t)
	g.ask("H1", "")
	g.tick()
	r := g.run("H1")
	if r.Step != StepWork || !strings.HasPrefix(r.Slug, "add-a-median-function-") {
		t.Fatalf("run = %+v", r)
	}
	if p := g.d.sessions["S1"].prompts[0]; !strings.Contains(p, "user: add a median function") || !strings.Contains(p, "There is no brief yet") {
		t.Errorf("the work prompt lacks the conversation:\n%s", p)
	}
	g.finish(map[string]string{r.File(BriefFile): "Add a Median function.\n", r.File(PlanFile): "p", r.File(TasksFile): doneTasks, "stats.go": "x"})
	g.tick()
	if r.Step != StepDone || r.Brief != "Add a Median function." || g.d.homes["H1"].description != "Add a Median function." {
		t.Errorf("run %+v, home description %q", r, g.d.homes["H1"].description)
	}
}

// A brief given with the run is the session's to read, not to write.
func TestAGivenBriefIsNotWrittenAgain(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	if p := g.d.sessions["S1"].prompts[0]; !strings.Contains(p, "The brief is in "+r.File(BriefFile)) || strings.Contains(p, "## The conversation") {
		t.Errorf("work prompt:\n%s", p)
	}
}

// One session doing the whole run often ends its turn partway. It is told
// what is left, in the same session, and carries on.
func TestASessionThatStopsShortIsToldAndCarriesOn(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.finish(map[string]string{r.File(PlanFile): "p", r.File(TasksFile): twoTasks, "stats.go": "x"})
	g.tick()
	s := g.d.sessions["S1"]
	if len(s.prompts) != 2 || !strings.Contains(s.prompts[1], "2 of the 2 tasks in "+r.File(TasksFile)+" are not ticked") {
		t.Fatalf("prompts = %q", s.prompts)
	}
	if r.Step != StepWork || r.Attempt != 0 || r.Nudges != 1 || len(g.d.order) != 1 {
		t.Fatalf("a nudge is not a failure: %+v", r)
	}
	g.tick() // it has not answered the nudge yet: nothing happens
	if len(s.prompts) != 2 {
		t.Fatalf("after a quiet tick: %d prompts", len(s.prompts))
	}
	g.finish(map[string]string{r.File(TasksFile): doneTasks})
	g.tick()
	if r.Step != StepDone || len(g.d.order) != 1 {
		t.Errorf("run = %+v, sessions %d", r, len(g.d.order))
	}
}

// Past maxNudges it is a failed try, and the retry goes to the same session,
// saying what is still missing.
func TestNudgesAreCappedThenTheSessionIsAskedAgain(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	for range maxNudges + 1 {
		g.finish(nil)
		g.tick()
	}
	s := g.d.sessions["S1"]
	if r.Step != StepWork || r.Attempt != 1 || len(g.d.order) != 1 || r.Nudges != 0 {
		t.Fatalf("run = %+v, sessions %d", r, len(g.d.order))
	}
	last := s.prompts[len(s.prompts)-1]
	if len(s.prompts) != maxNudges+2 || !strings.HasPrefix(last, "The run is not done: ") || !strings.Contains(last, r.File(PlanFile)+" is not written") {
		t.Errorf("prompts = %q", s.prompts)
	}
	for range maxNudges + 1 {
		g.finish(nil)
		g.tick()
	}
	if r.Step != StepFailed || r.FailedAt != StepWork {
		t.Errorf("run = %+v", r)
	}
}

// Two nudges with the same text are two messages. Seen live: the second was
// taken for a resend of the first and dropped, and the runner waited for an
// answer to it for good.
func TestASecondIdenticalNudgeIsStillSent(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	s := g.d.sessions["S1"]
	g.finish(nil)
	g.tick()
	g.finish(nil)
	g.tick()
	if len(s.prompts) != 3 || s.prompts[1] != s.prompts[2] || r.Nudges != 2 {
		t.Fatalf("prompts = %q, run = %+v", s.prompts, r)
	}
	if s.state != protocol.StateRunning {
		t.Errorf("the second nudge did not reach the session: %s", s.state)
	}
}

// The same prompt sent again after a restart, before the run was saved,
// is still deduplicated.
func TestAPromptResentAfterARestartIsNotAppendedTwice(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	s := g.d.sessions["S1"]
	before := len(s.prompts)
	if err := g.d.SendPrompt(context.Background(), "S1", s.prompts[before-1], r.Sent-1); err != nil {
		t.Fatal(err)
	}
	if len(s.prompts) != before {
		t.Errorf("prompts = %q", s.prompts)
	}
}

func TestWorkLeftUncommittedIsAskedFor(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.doAll(r, "p")
	g.git.dirty["stats_test.go"] = true
	g.tick()
	s := g.d.sessions["S1"]
	if r.Step != StepWork || !strings.Contains(s.prompts[len(s.prompts)-1], "changes not committed: stats_test.go") {
		t.Fatalf("run = %+v, prompts %q", r, s.prompts)
	}
	g.finish(map[string]string{"stats_test.go": "x"})
	g.tick()
	if r.Step != StepDone {
		t.Errorf("run = %+v", r)
	}
}

// The run's own files are what it is judged on, so the runner commits them
// when the session forgets to.
func TestTheRunsFilesLeftUncommittedAreCommittedByTheRunner(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	_, s := g.d.last()
	full := filepath.Join(s.workspace, filepath.FromSlash(r.File(TasksFile)))
	if err := os.WriteFile(full, []byte(doneTasks), 0o644); err != nil {
		t.Fatal(err)
	}
	g.git.dirty[r.File(TasksFile)] = true
	g.finish(map[string]string{r.File(PlanFile): "p", "stats.go": "x"})
	g.tick()
	var got []string
	for _, c := range g.git.log {
		if c.msg == "run: work (committed by the runner)" {
			got = c.files
		}
	}
	if !slices.Equal(got, []string{r.File(TasksFile)}) || r.Step != StepDone {
		t.Errorf("runner's commit = %q, run = %+v\nlog:\n%s", got, r, g.log.String())
	}
}

// A session that ended some other way, stopped from outside or out of turns,
// keeps what it committed; a new session carries on from it.
func TestASessionThatEndsIsReplacedAndCarriesOn(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.git.commit("session: plan", r.File(PlanFile))
	head := g.git.log[len(g.git.log)-1].sha
	g.git.dirty["scratch.txt"] = true
	g.d.sessions["S1"].state = protocol.StateCompleted
	g.tick()
	if r.Step != StepWork || r.Attempt != 1 || len(g.d.order) != 2 || r.Session != "S2" {
		t.Fatalf("run = %+v, sessions %d\nlog:\n%s", r, len(g.d.order), g.log.String())
	}
	if g.git.log[len(g.git.log)-1].sha != head || len(g.git.dirty) != 0 {
		t.Errorf("the committed work should stay and the rest go: log %v, dirty %v", g.git.log, g.git.dirty)
	}
	if p := g.d.sessions["S2"].prompts[0]; !strings.Contains(p, "1. **Plan.**") || !strings.Contains(p, "carry on from the first unticked task") {
		t.Errorf("the new session should get the whole work prompt:\n%s", p)
	}
}

// Seen live: a daemon restart left a run prompted on a session the daemon no
// longer had. Every poll read the same id and got the same -32001, so the run
// never moved on and, still counted as busy, held its slot for four days.
func TestARunWhoseSessionNoLongerExistsIsNotRetried(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	delete(g.d.sessions, r.Session)
	if err := g.rn.Advance(context.Background(), g.d); err != nil {
		t.Fatalf("advance: %v\nlog:\n%s", err, g.log.String())
	}
	if r.Step != StepWork || !r.Waiting || r.Prompted || r.Attempt != 1 {
		t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	if g.rn.Busy() != 0 || g.rn.Waiting() != 1 {
		t.Errorf("busy %d, waiting %d: a run with no session to read holds no slot", g.rn.Busy(), g.rn.Waiting())
	}
	if n := strings.Count(g.log.String(), "the session is gone"); n != 1 {
		t.Errorf("the loss logged %d times, want once:\n%s", n, g.log.String())
	}
}

// It is judged as a session that ended is: what the lost one committed stays,
// the rest goes, and the new session carries on from it.
func TestARunWhoseSessionNoLongerExistsIsReplacedAndCarriesOn(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.git.commit("session: plan", r.File(PlanFile))
	head := g.git.log[len(g.git.log)-1].sha
	g.git.dirty["scratch.txt"] = true
	delete(g.d.sessions, "S1")
	g.tick()
	if r.Step != StepWork || r.Attempt != 1 || len(g.d.order) != 2 || r.Session != "S2" {
		t.Fatalf("run = %+v, sessions %d\nlog:\n%s", r, len(g.d.order), g.log.String())
	}
	if g.git.log[len(g.git.log)-1].sha != head || len(g.git.dirty) != 0 {
		t.Errorf("the committed work should stay and the rest go: log %v, dirty %v", g.git.log, g.git.dirty)
	}
	if p := g.d.sessions["S2"].prompts[0]; !strings.Contains(p, "1. **Plan.**") || !strings.Contains(p, "carry on from the first unticked task") {
		t.Errorf("the new session should get the whole work prompt:\n%s", p)
	}
	if !strings.Contains(g.log.String(), "session S1 cannot be prompted again") {
		t.Errorf("the new session is made without saying why:\n%s", g.log.String())
	}
}

// The slot is the point. With max_jobs 1 the stuck run held the only one, so
// the run asked for next never started. H1 keeps it here, being the older run,
// and H2 gets it as soon as H1's work ends.
func TestARunWhoseSessionIsGoneDoesNotHoldTheSlot(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.now = g.now.Add(time.Minute) // H2 queues behind H1, not ahead of it
	g.ask("H2", "Add a Mode function to stats")
	delete(g.d.sessions, r.Session)
	g.tick()
	if r.Session != "S2" || r.Step != StepWork || g.rn.Busy() != 1 {
		t.Fatalf("run H1 = %+v, busy %d\nlog:\n%s", r, g.rn.Busy(), g.log.String())
	}
	if h2 := g.run("H2"); h2.Session != "" || !h2.Waiting {
		t.Fatalf("run H2 = %+v: it holds no slot while H1 works", h2)
	}
	g.doAll(r, "# Plan\n")
	g.tick()
	if h1 := g.run("H1"); h1.Step != StepDone {
		t.Fatalf("run H1 = %+v\nlog:\n%s", h1, g.log.String())
	}
	if h2 := g.run("H2"); h2.Session == "" || !h2.Prompted || g.rn.Busy() != 1 {
		t.Errorf("run H2 = %+v, busy %d: H1's slot should have reached it\nlog:\n%s", h2, g.rn.Busy(), g.log.String())
	}
	if n := strings.Count(g.log.String(), "the session is gone"); n != 1 {
		t.Errorf("the loss logged %d times, want once:\n%s", n, g.log.String())
	}
}

// A session that is still on disk is not thrown away because one read failed.
// A daemon that is down, or restarting, answers with a transport error, and
// the next poll gets an answer; dropping the session then would lose one that
// is still working.
func TestAStateReadThatFailsForAnotherReasonKeepsTheRunAsItIs(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.d.stateErr = errors.New("connection refused")
	for i := range 2 {
		err := g.rn.Advance(context.Background(), g.d)
		if err == nil || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("advance %d = %v, want the daemon's own error\nlog:\n%s", i+1, err, g.log.String())
		}
		if r.Session != "S1" || !r.Prompted || r.Waiting || r.Attempt != 0 {
			t.Fatalf("advance %d: run = %+v: a session that is still there is kept", i+1, r)
		}
		if g.rn.Busy() != 1 || len(g.d.order) != 1 {
			t.Fatalf("advance %d: busy %d, sessions %d: the run keeps its slot and no new session is made", i+1, g.rn.Busy(), len(g.d.order))
		}
	}
	if strings.Contains(g.log.String(), "the session is gone") {
		t.Errorf("a read that failed for another reason was called a lost session:\n%s", g.log.String())
	}
}

// A session its stop gate held back is judged on what it left, as one that
// ended its turn is.
func TestABlockedSessionIsJudgedOnWhatItLeft(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.doAll(r, "p")
	g.d.sessions["S1"].state = protocol.StateBlocked
	g.tick()
	if r.Step != StepDone || len(g.d.order) != 1 {
		t.Errorf("run = %+v, sessions %d\nlog:\n%s", r, len(g.d.order), g.log.String())
	}
}

// Seen live: a file named nul, which git cannot delete on Windows, made every
// reset fail, so the run never recorded the failed session and reset again
// at every poll.
func TestAFileTheResetCannotRemoveDoesNotStopTheRetry(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.d.sessions["S1"].state = protocol.StateError
	g.git.cleanErr = &UncleanError{Err: errors.New("git clean -fd: warning: failed to remove nul: Permission denied")}
	g.tick()
	if r.Step != StepWork || r.Attempt != 1 || len(g.d.order) != 2 {
		t.Errorf("run = %+v, sessions %d", r, len(g.d.order))
	}
	if !strings.Contains(g.log.String(), "failed to remove nul") {
		t.Errorf("the file left behind is not logged:\n%s", g.log.String())
	}
}

// Any other reset failure still stops the step, to be tried at the next poll.
func TestAFailedResetIsNotRecordedAsDone(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.d.sessions["S1"].state = protocol.StateError
	g.git.cleanErr = errors.New("git reset --hard: fatal: index.lock exists")
	if err := g.rn.Advance(context.Background(), g.d); err == nil || !strings.Contains(err.Error(), "index.lock") {
		t.Errorf("advance = %v, want the reset's error", err)
	}
	if r.Attempt != 0 || len(g.d.order) != 1 {
		t.Errorf("run = %+v, sessions %d", r, len(g.d.order))
	}
}

func TestNoClaudeNoRun(t *testing.T) {
	g := newRig(t)
	g.claude.missing = true
	g.ask("H1", "Add x")
	g.tick()
	if g.run("H1") != nil || len(g.d.order) != 0 {
		t.Error("a run started without claude")
	}
	if !slices.Equal(g.d.homes["H1"].labels, []string{"run:failed"}) || !strings.Contains(g.log.String(), "claude CLI is not installed") {
		t.Errorf("labels %q, log %s", g.d.homes["H1"].labels, g.log.String())
	}
}

func TestClaudeFailuresAreRetriedAtTheNextPoll(t *testing.T) {
	g := newRig(t)
	// The final review errors, then gives an answer in no form, then passes:
	// one try per poll.
	g.claude.answers["final"] = []string{"ERROR", "Looks fine to me."}
	r := g.started("H1")
	g.doAll(r, "p")
	g.tick()
	if r.Step != StepFinalReview || r.Attempt != 1 {
		t.Fatalf("run = %+v", r)
	}
	g.tick()
	if r.Step != StepFinalReview || r.Attempt != 2 {
		t.Fatalf("run = %+v", r)
	}
	g.tick()
	if r.Step != StepDone {
		t.Errorf("run = %+v\nlog:\n%s", r, g.log.String())
	}
}

// limitReason is what the CLI says when the usage limit is reached.
const limitReason = "You've hit your weekly limit · resets 2pm"

// A gate Claude does not answer waits there, costing no try, for as long as
// it takes, and says why; the log says so once, not at every poll.
func TestAGateClaudeDoesNotAnswerParks(t *testing.T) {
	g := newRig(t)
	g.claude.answers["final"] = []string{"LIMIT", "LIMIT", "LIMIT", "LIMIT", "LIMIT"}
	r := g.started("H1")
	g.doAll(r, "p")
	for range 4 {
		g.tick()
	}
	if r.Step != StepFinalReview || r.Attempt != 0 || r.Parked != limitReason {
		t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	saved, err := LoadAll(g.rn.Root)
	if err != nil || len(saved) != 1 || saved[0].Parked != limitReason {
		t.Errorf("saved = %+v, %v", saved, err)
	}
	all := statuses(t, g.d.homes["H1"])
	if last := all[len(all)-1]; last.Step != StepFinalReview || last.Parked != limitReason {
		t.Errorf("status = %+v", last)
	}
	if n := strings.Count(g.log.String(), "waiting for Claude at final-review"); n != 1 {
		t.Errorf("parking logged %d times:\n%s", n, g.log.String())
	}
	g.tick() // the fifth refusal
	g.tick() // Claude answers
	if r.Step != StepDone || r.Parked != "" || !strings.Contains(g.log.String(), "Claude answered at final-review") {
		t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
	}
}

// The final review's blockers become tasks, and go back to the same session,
// which still has the work in its context. The review is asked once.
func TestBlockersGoBackToTheSameSession(t *testing.T) {
	g := newRig(t)
	g.claude.answers["final"] = []string{"```json\n{\"blockers\":[{\"title\":\"Median of an even count\",\"detail\":\"averages the middle two\"}],\"notes\":[]}\n```"}
	r := g.started("H1")
	g.doAll(r, "p")
	g.tick()
	if r.Step != StepWork || len(g.d.order) != 1 || len(r.Blockers) != 0 {
		t.Fatalf("blockers should send the run back to work in its session: %+v", r)
	}
	s := g.d.sessions["S1"]
	if p := s.prompts[len(s.prompts)-1]; !strings.Contains(p, "**Median of an even count**: averages the middle two") {
		t.Errorf("blockers prompt:\n%s", p)
	}
	tasks, _ := g.rn.tasks(r)
	if len(tasks) != 3 || tasks[2].Done || tasks[2].Title != "Median of an even count" {
		t.Fatalf("tasks = %+v", tasks)
	}
	g.finish(map[string]string{r.File(TasksFile): doneTasks + "- [x] Median of an even count\n", "stats.go": "y"})
	g.tick()
	if r.Step != StepDone || len(g.d.order) != 1 {
		t.Errorf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	if n := strings.Count(strings.Join(g.claude.asked, ","), "final"); n != 1 {
		t.Errorf("final review asked %d times", n)
	}
}

func TestARestartMidSessionCarriesOn(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.rn = g.runner(g.rn.Root) // a new process over the same state
	g.doAll(r, "p")
	g.tick()
	if got := g.run("H1"); got.Step != StepDone || len(g.d.order) != 1 {
		t.Errorf("after restart: %+v, sessions %d", got, len(g.d.order))
	}
}

// A restart between making the session and prompting it prompts it, rather
// than making another.
func TestARestartBeforeThePromptSendsIt(t *testing.T) {
	g := newRig(t)
	g.ask("H1", "Add a Median function")
	g.tick()
	r := g.run("H1")
	r.Prompted, r.Fresh = false, true
	s := g.d.sessions["S1"]
	s.prompts, s.goals, s.state = nil, nil, protocol.StateIdle
	if err := r.Save(g.rn.Root); err != nil {
		t.Fatal(err)
	}
	g.rn = g.runner(g.rn.Root)
	g.tick()
	if len(g.d.order) != 1 || len(s.prompts) != 1 || !strings.Contains(s.prompts[0], "1. **Plan.**") {
		t.Errorf("sessions %d, prompts %q", len(g.d.order), s.prompts)
	}
}

// A run saved by the runner before it was one session can be at a step that
// is gone: before its PR it picks up at work, in a new session, from what is
// on its branch; after, it watches CI.
func TestARunAtAGoneStepIsUpgraded(t *testing.T) {
	g := newRig(t)
	g.d.homes["H1"] = &fakeHome{workspace: t.TempDir(), description: "Add a Median function"}
	g.d.homes["H2"] = &fakeHome{workspace: t.TempDir(), description: "Add a Mode function"}
	old := Run{Home: "H1", Workspace: g.d.homes["H1"].workspace, Brief: "Add a Median function", Slug: "median", Branch: "rho/median",
		Base: "main", Worktree: filepath.Join(g.rn.Root, "runner", "worktrees", "median"), Step: "verify-review", Session: "OLD", Started: g.now}
	withPR := Run{Home: "H2", Workspace: g.d.homes["H2"].workspace, Brief: "Add a Mode function", Slug: "mode", Branch: "rho/mode",
		Base: "main", Worktree: filepath.Join(g.rn.Root, "runner", "worktrees", "mode"), Step: "check", PR: 9, Started: g.now}
	for _, r := range []Run{old, withPR} {
		if err := os.MkdirAll(r.Worktree, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := r.Save(g.rn.Root); err != nil {
			t.Fatal(err)
		}
	}
	g.git.log = []commit{{sha: "base"}}
	g.tick()
	if r := g.run("H1"); r.Step != StepWork || r.Session != "S1" {
		t.Errorf("old run = %+v", r)
	}
	if r := g.run("H2"); r.Step != StepDone && r.Step != StepReflect {
		t.Errorf("old run with a PR = %+v", r)
	}
}

// A run's session sits idle between its steps, holding no slot.
func TestARunWaitingOnCIHoldsNoSlot(t *testing.T) {
	g := newRig(t)
	g.gh.polls = []poll{pending}
	r := g.opened("H1")
	if r.Step != StepCI || r.Session == "" || g.rn.Busy() != 0 {
		t.Errorf("run = %+v, busy %d", r, g.rn.Busy())
	}
}

// The fake serves a head per poll, an empty log on demand and records
// reruns, so the starved-check and stale-check tests can drive the runner's
// CI logic against checks whose job never started.
func TestFakeGHServesHeadEmptyLogsAndReruns(t *testing.T) {
	g := &fakeGH{
		polls: []poll{{
			state: "OPEN", head: "abc123",
			checks: []Check{{Name: "gate (macos)", State: "CANCELLED", Link: "https://github.com/kyle/x/actions/runs/99/job/1"}},
		}},
		logTexts: map[string]string{"99": ""},
	}
	state, head, checks, err := g.PRChecks(context.Background(), "C:/w", 7)
	if err != nil || state != "OPEN" || head != "abc123" || len(checks) != 1 {
		t.Fatalf("PRChecks = %q, head %q, %+v, %v", state, head, checks, err)
	}
	if log, err := g.FailedLog(context.Background(), "C:/w", "99"); err != nil || log != "" {
		t.Errorf("empty log = %q, %v", log, err)
	}
	if err := g.Rerun(context.Background(), "C:/w", "99"); err != nil || !slices.Equal(g.reruns, []string{"99"}) {
		t.Errorf("rerun recorded %q, %v", g.reruns, err)
	}
}

// cancelledNoLog is a gate check queued, never given a runner, and cancelled
// with an empty log — run 01MAGF48X…, PR #209.
func cancelledNoLog(job int) poll {
	return poll{state: "OPEN", head: "h1", checks: []Check{
		{Name: "gate (macos)", State: "CANCELLED",
			Link: fmt.Sprintf("https://github.com/kyle/x/actions/runs/99/job/%d", job)}}}
}

// A check whose job never started is rerun and waited on, never sent to a
// ci-fix session that would have nothing to fix; after the bound the run is
// blocked at ci with a clear reason. Pending polls in between — a rerun that
// queued and was cancelled again — neither reset the count nor let the same
// cancellation count twice.
func TestACancelledCheckWithNoLogNeverStartsCiFix(t *testing.T) {
	g := newRig(t)
	g.gh.logTexts = map[string]string{"99": ""}
	for job := 1; job <= maxInfraWaits+1; job++ {
		g.gh.polls = append(g.gh.polls, cancelledNoLog(job), pending)
	}
	r := g.opened("H1") // the first cancellation: rerun asked for
	if r.Step != StepCI {
		t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	if r.CIFixes != 0 || len(g.gh.reruns) != 1 || r.InfraWaits != 1 {
		t.Fatalf("run = %+v, reruns %q", r, g.gh.reruns)
	}
	for range maxInfraWaits {
		g.tick() // the rerun queued: pending counts nothing
		if r.Step != StepCI {
			t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
		}
		g.now = g.now.Add(infraRetry)
		g.tick() // cancelled again, a new job link: counted, rerun asked
	}
	if len(g.gh.reruns) != maxInfraWaits {
		t.Errorf("reruns %q, want %d", g.gh.reruns, maxInfraWaits)
	}
	if r.Step != StepFailed || r.FailedAt != StepCI || r.CIFixes != 0 {
		t.Errorf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	if !strings.Contains(r.Why, "never started") || !strings.Contains(r.Why, "gate (macos)") {
		t.Errorf("why = %q", r.Why)
	}
}

// The same cancelled check, same link, in consecutive polls is counted once:
// GitHub shows it until a rerun replaces it, and counting every poll would
// end the run within three polls of the first cancellation.
func TestTheSameCancelledCheckIsCountedOnce(t *testing.T) {
	g := newRig(t)
	g.gh.logTexts = map[string]string{"99": ""}
	one := cancelledNoLog(1)
	for range maxInfraWaits + 2 {
		g.gh.polls = append(g.gh.polls, one)
	}
	r := g.opened("H1")
	g.tick()
	g.tick()
	if len(g.gh.reruns) != 1 || r.InfraWaits != 1 || r.Step != StepCI {
		t.Errorf("run = %+v, reruns %q", r, g.gh.reruns)
	}
	g.now = g.now.Add(infraRetry)
	g.tick()
	if len(g.gh.reruns) != 2 || r.InfraWaits != 2 {
		t.Errorf("run = %+v, reruns %q", r, g.gh.reruns)
	}
}

// A rerun GitHub refuses is logged and paced by infraRetry, and the bound
// still ends the run.
func TestARefusedRerunStillBlocks(t *testing.T) {
	g := newRig(t)
	g.gh.logTexts = map[string]string{"99": ""}
	g.gh.rerunErr = errors.New("could not rerun: run not completed")
	one := cancelledNoLog(1)
	for range maxInfraWaits + 1 {
		g.gh.polls = append(g.gh.polls, one)
	}
	r := g.opened("H1")
	if r.Step != StepCI {
		t.Fatalf("run = %+v", r)
	}
	for range maxInfraWaits {
		g.now = g.now.Add(infraRetry)
		g.tick()
	}
	if len(g.gh.reruns) != maxInfraWaits {
		t.Errorf("reruns %q, want %d", g.gh.reruns, maxInfraWaits)
	}
	if r.Step != StepFailed || r.FailedAt != StepCI || r.CIFixes != 0 {
		t.Errorf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	if !strings.Contains(g.log.String(), "could not rerun") {
		t.Errorf("the refusal was not logged:\n%s", g.log.String())
	}
}

// A rerun that gets the check started ends it: the run waits through the
// queue — which does not reset the count — and passes.
func TestARerunThatQueuesThenPassesEndsTheRun(t *testing.T) {
	g := newRig(t)
	g.gh.logTexts = map[string]string{"99": ""}
	g.gh.polls = []poll{cancelledNoLog(1), pending}
	r := g.opened("H1")
	if r.Step != StepCI || r.InfraWaits != 1 || len(g.gh.reruns) != 1 {
		t.Fatalf("run = %+v, reruns %q", r, g.gh.reruns)
	}
	g.tick()
	if r.Step != StepCI || r.InfraWaits != 1 {
		t.Errorf("a pending poll moved the run or the count: %+v", r)
	}
	g.tick() // nothing left to poll: the checks passed
	if r.Step != StepDone || r.InfraWaits != 0 {
		t.Errorf("run = %+v\nlog:\n%s", r, g.log.String())
	}
}

// The same failed checks on the same head sha are the checks already judged:
// a fix push that committed nothing must not re-enter ci-fix from them. A new
// run link is a new set, and is judged again.
func TestChecksAlreadyJudgedOnAnUnchangedHeadDoNotReenterCiFix(t *testing.T) {
	g := newRig(t)
	judged := poll{state: "OPEN", head: "h1", checks: []Check{
		{Name: "lint", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/42/job/1"},
		{Name: "build", State: "SUCCESS"}}}
	g.gh.polls = []poll{judged}
	r := g.opened("H1")
	if r.Step != StepCIFix || r.CIFixes != 1 {
		t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	g.gh.polls = []poll{judged}
	g.finish(nil) // the fix committed nothing
	g.tick()
	if r.Step != StepCI || r.CIFixes != 1 {
		t.Errorf("the stale checks judged again: run = %+v\nlog:\n%s", r, g.log.String())
	}
	if !strings.Contains(g.log.String(), "nothing new") {
		t.Errorf("the wait was not logged:\n%s", g.log.String())
	}
	// A new run link is a new set: judged, and the loop goes on.
	g.gh.polls = []poll{{state: "OPEN", head: "h1", checks: []Check{
		{Name: "lint", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/43/job/1"},
		{Name: "build", State: "SUCCESS"}}}}
	g.finish(map[string]string{"stats.go": "x"})
	g.tick()
	if r.Step != StepCIFix || r.CIFixes != 2 {
		t.Errorf("a new run link did not judge again: run = %+v\nlog:\n%s", r, g.log.String())
	}
}

// A pass is never gated by the previous fail's fingerprint: a rerun can
// legitimately pass on the head the fail was judged on.
func TestAPassOnTheJudgedHeadIsNotGated(t *testing.T) {
	g := newRig(t)
	g.gh.polls = []poll{{state: "OPEN", head: "h1", checks: []Check{
		{Name: "lint", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/42/job/1"}}}}
	r := g.opened("H1")
	if r.Step != StepCIFix {
		t.Fatalf("run = %+v", r)
	}
	g.finish(map[string]string{"stats.go": "fixed"})
	g.gh.polls = []poll{{state: "OPEN", head: "h1", checks: []Check{
		{Name: "lint", State: "SUCCESS"}}}}
	g.tick()
	if r.Step != StepDone {
		t.Errorf("the pass was gated: run = %+v\nlog:\n%s", r, g.log.String())
	}
}

// A fix session with nothing to fix commits nothing. The push still runs —
// skipping it would bypass the rejected-push reset path — but it does not
// claim a fix, and CI waits on the unchanged head instead of re-failing from
// the checks already judged on it.
func TestACiFixThatCommitsNothingDoesNotClaimAFix(t *testing.T) {
	g := newRig(t)
	g.gh.polls = []poll{pending}
	r := g.opened("H1")
	if r.Step != StepCI {
		t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	head, err := g.git.Head(context.Background(), r.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	failingOnHead := poll{state: "OPEN", head: head, checks: []Check{
		{Name: "lint", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/42/job/1"},
		{Name: "build", State: "SUCCESS"}}}
	g.gh.polls = []poll{failingOnHead, failingOnHead}
	g.tick()
	if r.Step != StepCIFix || r.CIFixes != 1 {
		t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	g.finish(nil) // the session commits nothing
	g.now = g.now.Add(time.Minute)
	g.tick()
	if r.Step != StepCI || r.CIFixes != 1 {
		t.Errorf("the unchanged head re-failed: run = %+v\nlog:\n%s", r, g.log.String())
	}
	log := g.log.String()
	if strings.Contains(log, "pushed a fix") {
		t.Errorf("a fix that committed nothing claimed to have pushed:\n%s", log)
	}
	if !strings.Contains(log, "made no new commits") {
		t.Errorf("the no-op push was not logged honestly:\n%s", log)
	}
	if !r.CISince.Equal(g.now) {
		t.Errorf("CISince = %v, want the push's %v", r.CISince, g.now)
	}
	// A changed check set judges again, and a fix that commits pushes and
	// claims it.
	g.gh.polls = []poll{{state: "OPEN", head: head, checks: []Check{
		{Name: "lint", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/43/job/1"},
		{Name: "build", State: "SUCCESS"}}}}
	g.finish(map[string]string{"stats.go": "x"})
	g.tick()
	if r.Step != StepCIFix || r.CIFixes != 2 {
		t.Errorf("a new run link did not judge again: run = %+v\nlog:\n%s", r, g.log.String())
	}
	g.finish(map[string]string{"stats.go": "y"})
	g.tick() // push, then the empty queue's check passes
	if !strings.Contains(g.log.String(), "pushed a fix") {
		t.Errorf("a fix that committed was not claimed:\n%s", g.log.String())
	}
	if r.Step != StepDone {
		t.Errorf("run = %+v\nlog:\n%s", r, g.log.String())
	}
}

func TestCIPendingThenPassing(t *testing.T) {
	g := newRig(t)
	g.gh.polls = []poll{pending, pending}
	r := g.opened("H1")
	if r.Step != StepCI || r.Attempt != 0 {
		t.Fatalf("run = %+v", r)
	}
	if !slices.Equal(g.d.homes["H1"].labels, []string{"run:ci"}) {
		t.Errorf("home labels = %q", g.d.homes["H1"].labels)
	}
	g.tick()
	if r.Step != StepCI {
		t.Fatalf("still pending, but the run is at %q", r.Step)
	}
	g.tick()
	if r.Step != StepDone {
		t.Errorf("run = %+v", r)
	}
}

func TestCIFailingIsFixedAndPushed(t *testing.T) {
	g := newRig(t)
	g.gh.polls = []poll{failing}
	r := g.opened("H1")
	if r.Step != StepCIFix || r.CIFixes != 1 || len(g.d.order) != 1 {
		t.Fatalf("run = %+v, sessions %d", r, len(g.d.order))
	}
	if !slices.Equal(g.d.homes["H1"].labels, []string{"run:ci-fix", "run:attempt:1/5"}) {
		t.Errorf("home labels = %q", g.d.homes["H1"].labels)
	}
	s := g.d.sessions["S1"]
	p := s.prompts[len(s.prompts)-1]
	for _, want := range []string{"### lint", "log of run 42: gofmt -l found stats.go", "### lint (windows)", "under another job of the same run"} {
		if !strings.Contains(p, want) {
			t.Errorf("ci-fix prompt lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "taking over") {
		t.Errorf("the run's own session was told it is new:\n%s", p)
	}
	if len(g.gh.logs) != 1 || len(s.goals) != 2 {
		t.Errorf("logs read %q, goals %q", g.gh.logs, s.goals)
	}
	g.finish(map[string]string{"stats.go": "gofmt'd"})
	g.tick() // push, ci passes
	if r.Step != StepDone || len(g.git.pushed) != 2 {
		t.Errorf("run = %+v, pushes %q\nlog:\n%s", r, g.git.pushed, g.log.String())
	}
}

// A ci-fix whose session has ended goes to a new one, told where the run
// stands first.
func TestACIFixInANewSessionIsToldWhereTheRunStands(t *testing.T) {
	g := newRig(t)
	g.gh.polls = []poll{pending, failing}
	r := g.opened("H1")
	g.d.sessions["S1"].state = protocol.StateCompleted
	g.tick()
	if r.Step != StepCIFix || r.Session != "S2" {
		t.Fatalf("run = %+v", r)
	}
	if p := g.d.sessions["S2"].prompts[0]; !strings.HasPrefix(p, "You are taking over an automated run") || !strings.Contains(p, "### lint") {
		t.Errorf("prompt:\n%s", p)
	}
}

func TestCIFixesAreCapped(t *testing.T) {
	g := newRig(t)
	for range MaxCIFixes + 1 {
		g.gh.polls = append(g.gh.polls, failing)
	}
	r := g.opened("H1")
	for range MaxCIFixes {
		g.finish(map[string]string{"stats.go": "again"})
		g.tick()
	}
	if r.Step != StepFailed || r.FailedAt != StepCIFix {
		t.Errorf("run = %+v", r)
	}
}

func TestCIMergedOrClosed(t *testing.T) {
	for state, want := range map[string]Step{"MERGED": StepDone, "CLOSED": StepFailed} {
		t.Run(state, func(t *testing.T) {
			g := newRig(t)
			g.gh.polls = []poll{{state: state, checks: failing.checks}}
			if r := g.opened("H1"); r.Step != want {
				t.Errorf("run = %+v", r)
			}
		})
	}
}

func TestNoChecksAtAllIsDoneAfterAWait(t *testing.T) {
	g := newRig(t)
	none := poll{state: "OPEN"}
	g.gh.polls = []poll{none, none}
	r := g.opened("H1")
	if r.Step != StepCI {
		t.Fatalf("run = %+v", r)
	}
	g.now = g.now.Add(noChecksWait + time.Second)
	g.tick()
	if r.Step != StepDone {
		t.Errorf("run = %+v", r)
	}
}

// A push the remote refuses means the branch moved under the run. The run
// takes the moved head and watches its checks.
func TestARejectedPushFollowsTheMovedBranch(t *testing.T) {
	g := newRig(t)
	g.gh.polls = []poll{failing}
	g.git.pushErrs = []error{nil, errors.New("! [rejected] rho/x -> rho/x (fetch first)")}
	r := g.opened("H1")
	g.finish(map[string]string{"stats.go": "fixed"})
	g.tick()
	if r.Step != StepDone || !slices.Contains(g.git.resets, "origin/"+r.Branch) || g.git.fetches < 2 {
		t.Errorf("run = %+v, resets %q, fetches %d", r, g.git.resets, g.git.fetches)
	}
	if !strings.Contains(g.log.String(), "moved while it was being fixed") {
		t.Errorf("log:\n%s", g.log.String())
	}
}

func TestACIPollThatErrorsIsRetried(t *testing.T) {
	g := newRig(t)
	g.gh.polls = []poll{{err: errors.New("gh: HTTP 502")}}
	r := g.opened("H1")
	if r.Step != StepCI || r.Attempt != 1 {
		t.Fatalf("run = %+v", r)
	}
	g.tick()
	if r.Step != StepDone {
		t.Errorf("run = %+v", r)
	}
}

// askIssue is what the watcher does for a labeled issue: a home with the
// brief as its description, labeled for the runner and with the issue.
func (g *rig) askIssue(id, brief string) {
	g.ask(id, brief)
	h := g.d.homes[id]
	h.labels = append(h.labels, "issue:kyle/x/12")
}

func TestAnIssueRun(t *testing.T) {
	g := newRig(t)
	g.askIssue("H1", "Add a Median function\n\nIt should return a float64.\n\n(From issue kyle/x#12.)")
	g.tick()
	r := g.run("H1")
	if r.Issue != 12 || !strings.HasPrefix(r.Slug, "issue-12-add-a-median-function-") {
		t.Fatalf("run = %+v", r)
	}
	g.doAll(r, "p")
	g.tick()
	if r.Step != StepDone {
		t.Fatalf("run = %+v\nlog:\n%s", r, g.log.String())
	}
	if !strings.Contains(g.gh.prs[0], "|rho|Closes #12\n\n") {
		t.Errorf("pr body does not close the issue: %q", g.gh.prs[0])
	}
	if len(g.gh.issueComments) != 1 || !strings.HasPrefix(g.gh.issueComments[0], "#12: ") ||
		!strings.Contains(g.gh.issueComments[0], r.PRURL) || !strings.HasSuffix(g.gh.issueComments[0], "<!-- rho -->") {
		t.Errorf("issue comments = %q", g.gh.issueComments)
	}
	g.tick()
	if len(g.gh.issueComments) != 1 {
		t.Error("the issue was told twice")
	}
}

func TestAFailedIssueRunSaysWhereAndResumesWithANewBrief(t *testing.T) {
	g := newRig(t)
	g.askIssue("H1", "Add a Median function")
	g.tick()
	r := g.run("H1")
	for range sessionTries * (maxNudges + 1) {
		g.finish(nil)
		g.tick()
	}
	if r.Step != StepFailed || len(g.gh.issueComments) != 1 || !strings.Contains(g.gh.issueComments[0], "at the `work` step") ||
		!strings.Contains(g.gh.issueComments[0], "Edit this issue, or comment on it") {
		t.Fatalf("run %+v, comments %q", r, g.gh.issueComments)
	}

	// The issue is edited; the watcher sets the new brief and asks again.
	g.d.homes["H1"].description = "Add a Median function, returning a float64."
	g.ask("H1", "")
	g.tick()
	if r.Step != StepWork || r.Brief != "Add a Median function, returning a float64." || r.Reported || r.Session != "S2" {
		t.Fatalf("resumed run = %+v", r)
	}
	if msgs := g.git.messages(); msgs[len(msgs)-1] != "run: brief updated from the issue" {
		t.Errorf("commits = %q", msgs)
	}
	if text, _ := g.rn.read(r, BriefFile); text != "Add a Median function, returning a float64.\n" {
		t.Errorf("brief.md = %q", text)
	}
}

func TestIssueOf(t *testing.T) {
	for _, tt := range []struct {
		labels []string
		want   int
	}{
		{nil, 0},
		{[]string{"run:requested"}, 0},
		{[]string{"run:requested", "issue:kyle/x/12"}, 12},
		{[]string{"issue:kyle/x/zero"}, 0},
	} {
		if got := IssueOf(tt.labels); got != tt.want {
			t.Errorf("IssueOf(%q) = %d, want %d", tt.labels, got, tt.want)
		}
	}
}

// Seen live: a session pushed its branch and opened its own PR, and the run's
// pr step failed on "a pull request already exists". The guard now stops a
// session doing that, but a PR open for the run's branch is the run's PR: it is
// taken over, with the run's title, body and label, and the run goes on.
func TestAnOpenPRForTheBranchIsTakenOver(t *testing.T) {
	g := newRig(t)
	g.gh.existing = 5
	r := g.opened("H1")
	if len(g.gh.prs) != 0 {
		t.Errorf("a second PR was opened: %q", g.gh.prs)
	}
	if len(g.gh.edits) != 1 || !strings.HasPrefix(g.gh.edits[0], "5|Add a Median function to stats|rho|") ||
		!strings.Contains(g.gh.edits[0], "<!-- rho -->") {
		t.Errorf("edits = %q", g.gh.edits)
	}
	if r.PR != 5 || r.PRURL != "https://github.com/kyle/x/pull/5" || r.Step != StepDone {
		t.Errorf("run = %+v", r)
	}
	if !strings.Contains(g.log.String(), "took over https://github.com/kyle/x/pull/5") {
		t.Errorf("log:\n%s", g.log.String())
	}
}

// A goal's run starts from the goal's branch, opens its PR against it with no
// label, and is merged into it once CI is green.
func TestAGoalsRunIsMergedIntoTheGoalBranch(t *testing.T) {
	g := newRig(t)
	g.d.homes["H1"] = &fakeHome{workspace: t.TempDir(), description: "Add a Median function to stats"}
	if err := g.rn.load(); err != nil {
		t.Fatal(err)
	}
	r := &Run{Home: "H1", Workspace: g.d.homes["H1"].workspace, Brief: "Add a Median function to stats", Slug: "median",
		Branch: "rho/median", Base: "rho/goal-stats", Goal: "G1", Worktree: filepath.Join(g.rn.Root, "runner", "worktrees", "median"),
		Step: StepSetup, Started: g.now}
	g.rn.runs["H1"] = r
	g.tick()
	g.doAll(r, "# Plan\n")
	g.tick()

	if r.Step != StepDone {
		t.Fatalf("run ended at %q (%s)\nlog:\n%s", r.Step, r.Why, g.log.String())
	}
	if !slices.Equal(g.git.from, []string{"rho/goal-stats"}) {
		t.Errorf("worktree from %q, want the goal branch", g.git.from)
	}
	if len(g.gh.prs) != 1 || !strings.HasPrefix(g.gh.prs[0], "rho/goal-stats|rho/median|Add a Median function to stats||") {
		t.Errorf("pr = %q, want against the goal branch with no label", g.gh.prs)
	}
	if !slices.Equal(g.gh.merged, []int{7}) {
		t.Errorf("merged %v", g.gh.merged)
	}
}

// A run with no goal is never merged.
func TestARunIsNeverMergedByTheRunner(t *testing.T) {
	g := newRig(t)
	if r := g.opened("H1"); r.Step != StepDone || len(g.gh.merged) != 0 {
		t.Errorf("run at %q, merged %v", r.Step, g.gh.merged)
	}
}

const decidedPlan = "# Plan\n\nSort, then sweep.\n\n## Decisions\n\n- Even-length input: the mean of the two middle values, as statistics users expect.\n"

// A run settles what the brief leaves open; the PR says what it chose, so the
// owner finds out from the description rather than from a bug.
func TestThePRReportsTheRunsDecisions(t *testing.T) {
	g := newRig(t)
	r := g.started("H1")
	g.doAll(r, decidedPlan)
	g.tick()
	if len(g.gh.prs) != 1 {
		t.Fatalf("prs = %q\nlog:\n%s", g.gh.prs, g.log.String())
	}
	body := g.gh.prs[0]
	decisions := strings.Index(body, "## Decisions this run made\n\n- Even-length input: the mean of the two middle values")
	notes := strings.Index(body, "## Notes from the final review")
	if decisions < 0 || notes < decisions || !strings.Contains(body, "To change one, say so in a comment on this PR.") {
		t.Errorf("body:\n%s", body)
	}
}

func TestAPlanWithNoDecisionsSaysSo(t *testing.T) {
	g := newRig(t)
	g.opened("H1")
	if !strings.Contains(g.gh.prs[0], "## Decisions this run made\n\nThe plan recorded no open decisions.\n") {
		t.Errorf("body:\n%s", g.gh.prs[0])
	}
}
