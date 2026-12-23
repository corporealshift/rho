package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/corporealshift/rho/clients/github"
	"github.com/corporealshift/rho/protocol"
)

// Runner drives every run. It is asked to Advance each tick, which does all
// the work that needs no model, and to Start sessions when the shared
// admission has slots for them.
type Runner struct {
	Cfg    Config
	Root   string
	Git    Git
	GH     GH
	Claude Claude
	Now    func() time.Time
	Log    io.Writer

	runs  map[string]*Run
	goals map[string]*Goal
}

func (rn *Runner) logf(format string, args ...any) {
	if rn.Log != nil {
		fmt.Fprintf(rn.Log, "runner: "+format+"\n", args...)
	}
}

func (rn *Runner) load() error {
	if rn.runs != nil {
		return nil
	}
	all, err := LoadAll(rn.Root)
	if err != nil {
		return err
	}
	goals, err := LoadGoals(rn.Root)
	if err != nil {
		return err
	}
	rn.runs = map[string]*Run{}
	for i := range all {
		all[i] = upgrade(all[i])
		rn.runs[all[i].Home] = &all[i]
	}
	rn.goals = map[string]*Goal{}
	for i := range goals {
		rn.goals[goals[i].Home] = &goals[i]
	}
	return nil
}

func (rn *Runner) save(r *Run) error {
	r.Updated = rn.Now()
	if key := string(r.Step); key != r.SinceKey {
		r.Since, r.SinceKey = r.Updated, key
	}
	return r.Save(rn.Root)
}

// Active is how many runs and goals have not finished. A blocked goal has:
// it waits for Kyle, not for the runner.
func (rn *Runner) Active() int {
	n := 0
	for _, r := range rn.runs {
		if !r.Step.Over() {
			n++
		}
	}
	for _, g := range rn.goals {
		if !g.Step.Over() {
			n++
		}
	}
	return n
}

// Busy is how many runs have their session working on a step: the slots they
// hold. A run's session sits idle between its steps, and holds none then.
func (rn *Runner) Busy() int {
	n := 0
	for _, r := range rn.runs {
		if !r.Step.Over() && r.Step.Session() && !r.Waiting {
			n++
		}
	}
	return n
}

// Waiting is how many runs need a session and have no slot yet.
func (rn *Runner) Waiting() int {
	n := 0
	for _, r := range rn.runs {
		if !r.Step.Over() && r.Waiting {
			n++
		}
	}
	return n
}

// Advance picks up runs and goals asked for since the last tick, then moves
// every goal and every run as far as it can go without a new session:
// observing sessions, and doing the mechanical steps and Claude's gates.
// Goals go first, so a run a goal starts moves in the same tick.
func (rn *Runner) Advance(ctx context.Context, d Daemon) error {
	if err := rn.load(); err != nil {
		return err
	}
	var errs []error
	if err := rn.pickUp(ctx, d); err != nil {
		errs = append(errs, err)
	}
	if err := rn.pickUpSkips(ctx, d); err != nil {
		errs = append(errs, err)
	}
	if err := rn.pickUpGoals(ctx, d); err != nil {
		errs = append(errs, err)
	}
	if err := rn.pickUpGoalSkips(ctx, d); err != nil {
		errs = append(errs, err)
	}
	if err := rn.advanceGoals(ctx, d); err != nil {
		errs = append(errs, err)
	}
	homes := make([]string, 0, len(rn.runs))
	for h := range rn.runs {
		homes = append(homes, h)
	}
	sort.Strings(homes)
	for _, h := range homes {
		if err := rn.advance(ctx, d, rn.runs[h]); err != nil {
			errs = append(errs, fmt.Errorf("runner: run %s: %w", h, err))
		}
	}
	return errors.Join(errs...)
}

// pickUp turns each home labeled run:requested into a run, or resumes the
// failed run it already has.
func (rn *Runner) pickUp(ctx context.Context, d Daemon) error {
	homes, err := d.Requested(ctx, LabelRequested)
	if err != nil {
		return err
	}
	for _, h := range homes {
		r, known := rn.runs[h.ID]
		switch {
		case known && r.Step == StepFailed:
			*r = Resume(*r)
			r.Reported = false
			if err := rn.rebrief(ctx, d, r); err != nil {
				return err
			}
			rn.logf("run %s resumed at %s", h.ID, r.Step)
		case known && r.Step == StepDone:
			rn.logf("run %s is already done (%s); /run on a finished run does nothing", h.ID, r.PRURL)
		case known:
			// Asked again while it runs: nothing to do but relabel.
		case !rn.Claude.Available():
			// No run is made: there is nothing to resume, and a later /run,
			// once claude is installed, starts it properly.
			rn.logf("run %s not started: the claude CLI is not installed, and a run never skips its reviews", h.ID)
			if err := d.SetLabels(ctx, h.ID, withRun(h.Labels, "run:failed")); err != nil {
				return err
			}
			continue
		default:
			full, err := d.Home(ctx, h.ID)
			if err != nil {
				return err
			}
			name := full.Brief
			if name == "" {
				name = full.LastPrompt
			}
			issue := IssueOf(full.Labels)
			if issue != 0 {
				name = fmt.Sprintf("issue %d %s", issue, firstLine(name))
			}
			slug := Slug(firstLine(name), h.ID)
			r = &Run{Home: h.ID, Workspace: full.Workspace, Brief: full.Brief, Slug: slug, Branch: "rho/" + slug,
				Worktree: filepath.Join(rn.Root, "runner", "worktrees", slug), Step: StepSetup, Started: rn.Now(), Issue: issue}
			rn.runs[h.ID] = r
			rn.logf("run %s: %s", h.ID, r.Branch)
		}
		r.Labelled = "" // the home was relabeled by /run, so label it again
		if err := rn.save(r); err != nil {
			return err
		}
		if err := rn.label(ctx, d, r, h.Labels); err != nil {
			return err
		}
	}
	return nil
}

// pickUpSkips takes each home labeled run:skip: the owner passing the Claude
// gate its run is at without asking Claude
// (docs/specs/2026-10-13-claude-park-and-skip-design.md). A skip given
// anywhere else does nothing, so it never skips a gate the owner has not seen.
func (rn *Runner) pickUpSkips(ctx context.Context, d Daemon) error {
	homes, err := d.Requested(ctx, LabelSkip)
	if err != nil {
		return err
	}
	for _, h := range homes {
		r, known := rn.runs[h.ID]
		if !known {
			rn.logf("run %s: skip asked for, but there is no run", h.ID)
			if err := d.SetLabels(ctx, h.ID, withPrefix(h.Labels, LabelSkip)); err != nil {
				return err
			}
			continue
		}
		if r.Step.Claude() {
			r.Skip = true
			rn.logf("run %s: the owner skips Claude at %s", h.ID, r.Step)
		} else {
			rn.logf("run %s: skip asked for at %s, which is not one of Claude's gates; nothing skipped", h.ID, r.Step)
		}
		r.Labelled = "" // the home was relabeled by /skip, so label it again
		if err := rn.save(r); err != nil {
			return err
		}
		if err := rn.label(ctx, d, r, h.Labels); err != nil {
			return err
		}
	}
	return nil
}

// label puts the run's step on its home, keeping the home's other labels.
func (rn *Runner) label(ctx context.Context, d Daemon, r *Run, current []string) error {
	want := "run:" + string(r.Step)
	attempt := ""
	if r.Step == StepCIFix {
		attempt = fmt.Sprintf("run:attempt:%d/%d", r.CIFixes, MaxCIFixes)
	}
	key := want + " " + attempt
	if r.Labelled == key {
		return nil
	}
	if current == nil {
		h, err := d.Home(ctx, r.Home)
		if err != nil {
			return err
		}
		current = h.Labels
	}
	labels := withRun(current, want)
	if attempt != "" {
		labels = append(labels, attempt)
	}
	if err := d.SetLabels(ctx, r.Home, labels); err != nil {
		return err
	}
	r.Labelled = key
	return rn.save(r)
}

// withRun is a home's labels with every run:* label replaced by one.
func withRun(current []string, label string) []string {
	out := []string{}
	for _, l := range current {
		if !strings.HasPrefix(l, "run:") {
			out = append(out, l)
		}
	}
	return append(out, label)
}

// maxSteps bounds how far one run moves in one tick, so a bug in the
// workflow cannot spin forever.
const maxSteps = 20

func (rn *Runner) advance(ctx context.Context, d Daemon, r *Run) error {
	defer rn.show(ctx, d, r)
	for range maxSteps {
		if r.Step.Over() || r.Waiting {
			return rn.label(ctx, d, r, nil)
		}
		var o Outcome
		var done bool
		var err error
		if r.Step.Session() {
			o, done, err = rn.observe(ctx, d, r)
		} else {
			o, err = rn.perform(ctx, d, r)
			done = true
		}
		if err != nil || !done || o.Wait {
			// A session still working, checks still running, or Claude not
			// answering: nothing to do until the next poll.
			if err == nil && done {
				err = rn.wait(r, o)
			}
			return errors.Join(err, rn.label(ctx, d, r, nil))
		}
		from, failedBefore, parked := r.Step, r.FailedAt, r.Parked
		rn.record(r, o)
		*r = Transition(*r, o)
		if parked != "" && !o.Skipped {
			rn.logf("run %s: Claude answered at %s", r.Home, from)
		}
		if !o.OK {
			rn.logf("run %s: %s did not work: %s", r.Home, from, o.Why)
		}
		// Said when it fails, not after the reflection that follows.
		if r.FailedAt != "" && failedBefore == "" {
			rn.logf("run %s failed at %s: %s; worktree %s", r.Home, r.FailedAt, r.Why, r.Worktree)
		}
		if r.Step.Over() && r.Session != "" {
			// The run's session has nothing left to do.
			if err := d.Stop(ctx, r.Session); err != nil {
				rn.logf("run %s: stopping session %s: %v", r.Home, r.Session, err)
			}
		}
		if r.Step.Over() && r.Issue != 0 && !r.Reported {
			if err := rn.report(ctx, r); err != nil {
				rn.logf("run %s: telling issue #%d: %v", r.Home, r.Issue, err)
			} else {
				r.Reported = true
			}
		}
		if err := rn.save(r); err != nil {
			return err
		}
		if err := rn.label(ctx, d, r, nil); err != nil {
			return err
		}
		if !o.OK {
			// A failed step is tried again at the next poll, not at once:
			// Claude timing out or git failing is rarely fixed in a second.
			return nil
		}
	}
	return nil
}

// wait takes a step that has nothing to do yet. A wait is saved only when it
// parks the run or ends a park, so a poll that finds CI still running writes
// nothing, and the log says once that Claude is not answering, not at every
// poll.
func (rn *Runner) wait(r *Run, o Outcome) error {
	before := r.Parked
	*r = Transition(*r, o)
	if r.Parked == before {
		return nil
	}
	if r.Parked != "" {
		rn.logf("run %s: waiting for Claude at %s: %s", r.Home, r.Step, r.Parked)
	}
	return rn.save(r)
}

// skipped passes the Claude gate a run is at without asking Claude, as the
// owner asked: the run's work stands as it is.
func (rn *Runner) skipped(r *Run) Outcome {
	if !slices.Contains(r.Skipped, r.Step) {
		r.Skipped = append(r.Skipped, r.Step)
	}
	rn.logf("run %s: %s skipped by the owner", r.Home, r.Step)
	return Outcome{OK: true, Skipped: true}
}

// claudeFailed is a gate's outcome when its question got no answer: a wait
// while Claude is not answering, which costs no try, and a failed try
// otherwise.
func claudeFailed(err error) Outcome {
	var un ClaudeUnavailable
	if errors.As(err, &un) {
		return Outcome{Wait: true, Parked: un.Reason}
	}
	return Outcome{Why: err.Error()}
}

// record adds the step just finished to the run's history, before Transition
// moves on and forgets its session.
func (rn *Runner) record(r *Run, o Outcome) {
	rec := Record{Step: r.Step, OK: o.OK, Why: o.Why, Note: o.Note, At: rn.Now()}
	if r.Step.Session() {
		rec.Session = r.Session
	}
	switch {
	case !o.OK:
	case o.Skipped:
		rec.Result = "skipped by the owner"
	case r.Step == StepFinalReview:
		rec.Result = fmt.Sprintf("%d blockers", o.Blockers)
	case r.Step == StepCI:
		rec.Result = o.CI
	}
	r.History = append(r.History, rec.cut())
	if len(r.History) > maxHistory {
		r.History = r.History[len(r.History)-maxHistory:]
	}
}

// Start begins up to n waiting sessions, oldest run first, and says how many
// it started.
func (rn *Runner) Start(ctx context.Context, d Daemon, n int) (int, error) {
	if err := rn.load(); err != nil {
		return 0, err
	}
	var waiting []*Run
	for _, r := range rn.runs {
		if !r.Step.Over() && r.Waiting {
			waiting = append(waiting, r)
		}
	}
	sort.Slice(waiting, func(i, j int) bool { return waiting[i].Started.Before(waiting[j].Started) })
	started := 0
	var errs []error
	for _, r := range waiting {
		if started >= n {
			break
		}
		if err := rn.begin(ctx, d, r); err != nil {
			errs = append(errs, fmt.Errorf("runner: run %s: %w", r.Home, err))
			continue
		}
		rn.show(ctx, d, r)
		started++
	}
	return started, errors.Join(errs...)
}

// settingsOf is a home's context size and effort, for a session made under it
// to copy. A home that cannot be read gives neither, which the daemon takes as
// its defaults: the step goes on rather than failing over a setting.
func (rn *Runner) settingsOf(ctx context.Context, d Daemon, home string) Settings {
	h, err := d.Home(ctx, home)
	if err != nil {
		rn.logf("home %s: context size and effort unknown, so the defaults: %v", home, err)
		return Settings{}
	}
	return Settings{Context: h.Context, Effort: h.Effort}
}

// begin sends the current step's prompt to the run's session, making the
// session first when the run has none, or its last one has ended. The
// session id is saved before the prompt is sent, so a restart in between
// sends it, and never makes a second session.
func (rn *Runner) begin(ctx context.Context, d Daemon, r *Run) error {
	var err error
	if r.Start, err = rn.Git.Head(ctx, r.Worktree); err != nil {
		return err
	}
	if r.Session != "" {
		st, err := d.State(ctx, r.Session)
		if err != nil || !promptable(st.State) {
			why := "it is " + string(st.State)
			if err != nil {
				why = err.Error()
			}
			rn.logf("run %s: session %s cannot be prompted again (%s); making a new one", r.Home, r.Session, why)
			r.Session = ""
		}
	}
	if r.Session == "" {
		// Anything the last session left uncommitted goes: the new one
		// carries on from what is committed.
		if err := rn.resetHard(ctx, r.Worktree, r.Start); err != nil {
			return err
		}
		set := rn.settingsOf(ctx, d, r.Home)
		if set.Effort == "" {
			// The home's own effort wins, so a person can turn one run up or down.
			set.Effort = rn.Cfg.Effort
		}
		id, err := d.Create(ctx, r.Worktree, r.Home, rn.Cfg.Turns, set)
		if err != nil {
			return err
		}
		r.Session, r.Fresh = id, true
		rn.logf("run %s: session %s", r.Home, id)
	}
	r.Waiting = false
	if err := rn.save(r); err != nil {
		return err
	}
	prompt, goal, err := rn.prompt(ctx, d, r)
	if err != nil {
		return err
	}
	if err := rn.send(ctx, d, r, prompt, goal); err != nil {
		return err
	}
	rn.logf("run %s: %s, in session %s", r.Home, r.Step, r.Session)
	return nil
}

// activeGoal reports whether a session's goal still drives it
// (protocol/spec.md, the goal event).
func activeGoal(g *protocol.GoalData) bool {
	if g == nil {
		return false
	}
	switch g.State {
	case "met", "impossible", "cleared":
		return false
	}
	return true
}

// promptable reports whether a session in a state can be sent another
// prompt.
func promptable(s protocol.SessionState) bool {
	return s == protocol.StateIdle || s == protocol.StateBlocked
}

// send gives the session its goal and prompt, and records that it has them.
// A prompt with no goal, the reflection's, first ends any goal an earlier step
// left active, so the goal's judge does not send the session back to that
// step's work.
func (rn *Runner) send(ctx context.Context, d Daemon, r *Run, prompt, goal string) error {
	if goal != "" {
		if err := d.SetGoal(ctx, r.Session, goal); err != nil {
			return err
		}
	} else {
		st, err := d.State(ctx, r.Session)
		if err != nil {
			return err
		}
		if activeGoal(st.Goal) {
			if err := d.ClearGoal(ctx, r.Session); err != nil {
				return err
			}
		}
	}
	if err := d.SendPrompt(ctx, r.Session, prompt, r.Sent); err != nil {
		return err
	}
	r.Prompted, r.Fresh, r.Sent = true, false, r.Sent+1
	if r.Step == StepWork {
		r.Blockers = nil // they have been passed on
	}
	return rn.save(r)
}

// prompt is the current step's prompt for the run's session, and its goal. A
// session new to the run has nothing of it in its context: at work it gets
// the whole work prompt, which says where to find what is already done, and
// at ci-fix it is told where the run stands first.
func (rn *Runner) prompt(ctx context.Context, d Daemon, r *Run) (string, string, error) {
	switch r.Step {
	case StepWork:
		switch {
		case r.Fresh:
		case len(r.Blockers) > 0:
			p, g := BlockersPrompt(*r, r.Blockers)
			return p, g, nil
		case r.Attempt > 0:
			missing, err := rn.missing(ctx, r)
			if err != nil {
				return "", "", err
			}
			if missing == "" {
				missing = "the last try at it did not finish."
			}
			p, g := ContinuePrompt(*r, missing)
			return p, g, nil
		}
		return rn.workPrompt(ctx, d, r)
	case StepCIFix:
		p, g := CIFixPrompt(*r, r.Output)
		if r.Fresh {
			p = NewSessionNote(*r) + p
		}
		return p, g, nil
	case StepReflect:
		return ReflectPrompt(*r, rn.digest(ctx, d, r)), "", nil
	}
	return "", "", fmt.Errorf("%s has no session", r.Step)
}

// workPrompt is the whole work prompt, with the home's conversation when the
// run has no brief yet.
func (rn *Runner) workPrompt(ctx context.Context, d Daemon, r *Run) (string, string, error) {
	var transcript string
	if r.Brief == "" {
		t, err := d.Transcript(ctx, r.Home)
		if err != nil {
			return "", "", err
		}
		transcript = t
	}
	p, g := WorkPrompt(*r, transcript)
	return p, g, nil
}

// digest is the run's Digest, from its files and its sessions' logs. A log
// that cannot be read is left out, rather than holding up the run's end.
func (rn *Runner) digest(ctx context.Context, d Daemon, r *Run) string {
	run := *r
	if run.Brief == "" {
		run.Brief, _ = rn.read(r, BriefFile)
	}
	tasks, _ := rn.read(r, TasksFile)
	logs := map[string][]protocol.Event{}
	for _, rec := range r.History {
		if rec.Session == "" {
			continue
		}
		if _, ok := logs[rec.Session]; ok {
			continue
		}
		events, err := d.Events(ctx, rec.Session)
		if err != nil {
			rn.logf("run %s: the reflection goes without session %s: %v", r.Home, rec.Session, err)
			continue
		}
		logs[rec.Session] = events
	}
	return Digest(run, tasks, logs)
}

func (rn *Runner) path(r *Run, name string) string {
	return filepath.Join(r.Worktree, filepath.FromSlash(r.File(name)))
}

func (rn *Runner) read(r *Run, name string) (string, bool) {
	b, err := os.ReadFile(rn.path(r, name))
	if err != nil {
		return "", false
	}
	return string(b), true
}

func (rn *Runner) tasks(r *Run) ([]Task, error) {
	md, ok := rn.read(r, TasksFile)
	if !ok {
		return nil, errors.New("tasks.md is missing")
	}
	return ParseTasks(md), nil
}

// tasksLeft is how many tasks are unchecked, for Transition.
func (rn *Runner) tasksLeft(r *Run) int {
	tasks, err := rn.tasks(r)
	if err != nil {
		return 0
	}
	_, left := NextTask(tasks)
	return left
}

// write replaces one of the run's files and commits it, if it changed.
func (rn *Runner) write(ctx context.Context, r *Run, name, text, msg string) error {
	if old, ok := rn.read(r, name); ok && old == text {
		return nil
	}
	p := rn.path(r, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		return err
	}
	return rn.Git.Commit(ctx, r.Worktree, msg, r.File(name))
}

// maxNudges is how many times, in one step, a session that ended its turn
// short of what the step asks is told so and left to carry on, before that
// counts as a failed try. One session does all of a run's work, so stopping
// halfway through the tasks is the common case, not a failure.
const maxNudges = 3

// observe checks on the run's session at the current step. done is false
// while it is still working.
func (rn *Runner) observe(ctx context.Context, d Daemon, r *Run) (Outcome, bool, error) {
	if !r.Prompted {
		// A restart between saving the session and prompting it.
		prompt, goal, err := rn.prompt(ctx, d, r)
		if err != nil {
			return Outcome{}, false, err
		}
		return Outcome{}, false, rn.send(ctx, d, r, prompt, goal)
	}
	st, err := d.State(ctx, r.Session)
	if err != nil {
		if sessionGone(err) {
			// The daemon no longer has it, so no poll will. It is judged as a
			// session that ended is: what it committed stays, the step is
			// recorded as not done, and the run waits for a new session.
			return Outcome{Why: fmt.Sprintf("the session is gone (%v)", err)}, true, nil
		}
		return Outcome{}, false, err
	}
	switch st.State {
	case protocol.StateRunning:
		return Outcome{}, false, nil
	case protocol.StateIdle, protocol.StateBlocked:
		if !r.Stopped {
			events, err := d.Events(ctx, r.Session)
			if err != nil {
				return Outcome{}, false, err
			}
			if !answeredAfter(events, r.NudgedAt) {
				// Not started on the prompt yet, or not yet answered the nudge.
				return Outcome{}, false, nil
			}
			if r.Step != StepReflect && r.Nudges < maxNudges {
				if err := rn.commitRunFiles(ctx, r); err != nil {
					return Outcome{}, false, err
				}
				missing, err := rn.missing(ctx, r)
				if err != nil {
					return Outcome{}, false, err
				}
				if missing != "" {
					if err := d.SendPrompt(ctx, r.Session, "You ended your turn, but "+missing+" Carry on until it is done.", r.Sent); err != nil {
						return Outcome{}, false, err
					}
					r.NudgedAt, r.Nudges, r.Sent = len(events), r.Nudges+1, r.Sent+1
					rn.logf("run %s: session %s stopped short at %s (%s); told it so", r.Home, r.Session, r.Step, missing)
					return Outcome{}, false, rn.save(r)
				}
			}
			r.Stopped = true
			if err := rn.save(r); err != nil {
				return Outcome{}, false, err
			}
		}
	default:
		// Stopped from outside, out of budget, or broken: what it committed
		// stays, and a retry makes a new session to carry on from it.
		if r.Step == StepReflect {
			return Outcome{OK: true}, true, rn.resetHard(ctx, r.Worktree, r.Start)
		}
		return Outcome{Why: fmt.Sprintf("the session ended %s (session %s)", st.State, r.Session)}, true, rn.resetHard(ctx, r.Worktree, "HEAD")
	}
	o, err := rn.produced(ctx, d, r)
	return o, true, err
}

// resetHard is Git.ResetHard, except that a file left behind is logged rather
// than returned. Seen live: a session's shell made a file named nul, which
// git cannot delete on Windows, and the run reset and failed on every poll
// for hours. The tracked files are back where they should be; one stray
// file is not worth stopping a run for.
func (rn *Runner) resetHard(ctx context.Context, dir, sha string) error {
	err := rn.Git.ResetHard(ctx, dir, sha)
	var unclean *UncleanError
	if errors.As(err, &unclean) {
		rn.logf("worktree %s: %v; carrying on", dir, err)
		return nil
	}
	return err
}

// missing is what the session still owes the current step, as the end of a
// sentence that says so, or "" when it owes nothing the runner can see.
func (rn *Runner) missing(ctx context.Context, r *Run) (string, error) {
	var owed []string
	if r.Step == StepWork {
		if r.Brief == "" {
			if text, ok := rn.read(r, BriefFile); !ok || strings.TrimSpace(text) == "" {
				owed = append(owed, r.File(BriefFile)+" is not written")
			}
		}
		if text, ok := rn.read(r, PlanFile); !ok || strings.TrimSpace(text) == "" {
			owed = append(owed, r.File(PlanFile)+" is not written")
		}
		tasks, err := rn.tasks(r)
		switch {
		case err != nil || len(tasks) == 0:
			owed = append(owed, r.File(TasksFile)+" has no checkbox tasks")
		default:
			if _, left := NextTask(tasks); left > 0 {
				owed = append(owed, fmt.Sprintf("%d of the %d tasks in %s are not ticked", left, len(tasks), r.File(TasksFile)))
			}
		}
	}
	dirty, err := rn.Git.Dirty(ctx, r.Worktree)
	if err != nil {
		return "", err
	}
	if len(dirty) > 0 {
		owed = append(owed, "these files have changes not committed: "+strings.Join(dirty, ", "))
	}
	if len(owed) == 0 {
		return "", nil
	}
	return joinAnd(owed) + ".", nil
}

// answeredAfter reports whether the model has said anything since the log
// had n events.
func answeredAfter(events []protocol.Event, n int) bool {
	if n > len(events) {
		return false
	}
	return answered(events[n:])
}

func answered(events []protocol.Event) bool {
	for _, e := range events {
		if e.Type != protocol.EventMessage {
			continue
		}
		var m protocol.MessageData
		if json.Unmarshal(e.Data, &m) == nil && m.Role == "assistant" {
			return true
		}
	}
	return false
}

// commitRunFiles commits the run's own files when the session left them
// uncommitted: they are what the step is judged on, and a session forgets.
func (rn *Runner) commitRunFiles(ctx context.Context, r *Run) error {
	dirty, err := rn.Git.Dirty(ctx, r.Worktree)
	if err != nil {
		return err
	}
	var left []string
	for _, f := range []string{r.File(BriefFile), r.File(PlanFile), r.File(TasksFile)} {
		if slices.Contains(dirty, f) {
			left = append(left, f)
		}
	}
	if len(left) == 0 {
		return nil
	}
	return rn.Git.Commit(ctx, r.Worktree, "run: "+string(r.Step)+" (committed by the runner)", left...)
}

// produced judges what the session left behind once it ended its turn for
// good, which is what the step is judged on, never what the session said.
func (rn *Runner) produced(ctx context.Context, d Daemon, r *Run) (Outcome, error) {
	if r.Step == StepReflect {
		// A reflection saves memories, which live outside the worktree, so
		// whatever it changed here goes.
		if err := rn.resetHard(ctx, r.Worktree, r.Start); err != nil {
			return Outcome{}, err
		}
		return Outcome{OK: true}, nil
	}
	if err := rn.commitRunFiles(ctx, r); err != nil {
		return Outcome{}, err
	}
	missing, err := rn.missing(ctx, r)
	if err != nil {
		return Outcome{}, err
	}
	if missing != "" {
		// Uncommitted work is not the PR's, so it goes; the retry carries on
		// from what was committed.
		if err := rn.resetHard(ctx, r.Worktree, "HEAD"); err != nil {
			return Outcome{}, err
		}
		return Outcome{Why: fmt.Sprintf("the session ended its turn, but %s (session %s)", missing, r.Session)}, nil
	}
	if r.Step == StepWork && r.Brief == "" {
		text, _ := rn.read(r, BriefFile)
		r.Brief = strings.TrimSpace(text)
		// The home carries the brief as its description. Never as its goal,
		// which would start the home working on it in the checkout.
		if err := d.SetDescription(ctx, r.Home, r.Brief); err != nil {
			return Outcome{}, err
		}
	}
	return Outcome{OK: true}, nil
}

// perform does a step that needs no session.
func (rn *Runner) perform(ctx context.Context, d Daemon, r *Run) (Outcome, error) {
	switch r.Step {
	case StepSetup:
		return rn.setup(ctx, r), nil
	case StepFinalReview:
		if r.Skip {
			return rn.skipped(r), nil
		}
		changed, err := rn.Git.Diffed(ctx, r.Worktree, r.Base)
		if err != nil {
			return Outcome{}, err
		}
		answer, err := rn.Claude.Ask(ctx, r.Worktree, FinalReviewPrompt(*r, changed))
		if err != nil {
			return claudeFailed(err), nil
		}
		blockers, notes, ok := ParseFinal(answer)
		if !ok {
			return Outcome{Why: "claude's final review was not in the form asked for"}, nil
		}
		r.Notes, r.Blockers = notes, blockers
		var note []string
		if len(blockers) > 0 {
			md, _ := rn.read(r, TasksFile)
			if err := rn.write(ctx, r, TasksFile, AppendTasks(md, blockers), "run: blockers from the final review"); err != nil {
				return Outcome{}, err
			}
			rn.logf("run %s: the final review found %d blockers", r.Home, len(blockers))
			for _, b := range blockers {
				note = append(note, "- "+b.Title+": "+b.Detail)
			}
		}
		return Outcome{OK: true, Blockers: len(blockers), Note: strings.Join(note, "\n")}, nil
	case StepPR:
		if err := rn.Git.Push(ctx, r.Worktree, r.Branch); err != nil {
			return Outcome{Why: err.Error()}, nil
		}
		// A PR for the branch may be open already: a session got one up
		// before the guard stopped that, or this step opened it and failed
		// before recording it. It is the run's branch, so it is the run's PR;
		// it gets the run's title, body and label rather than a failure.
		title, body := prTitle(r.Brief), rn.prBody(r)
		// A goal's run gets no label: it is merged into the goal's branch as
		// soon as it is green, so a review or a comments job on it would be
		// work nobody reads. The goal's own PR carries the label.
		label := rn.Cfg.Label
		if r.Goal != "" {
			label = ""
		}
		n, url, found, err := rn.GH.OpenPRFor(ctx, r.Worktree, r.Branch)
		if err != nil {
			return Outcome{Why: err.Error()}, nil
		}
		if found {
			if err := rn.GH.EditPR(ctx, r.Worktree, n, title, body, label); err != nil {
				return Outcome{Why: err.Error()}, nil
			}
			rn.logf("run %s: took over %s, already open for %s", r.Home, url, r.Branch)
		} else {
			if n, url, err = rn.GH.CreatePR(ctx, r.Worktree, r.Base, r.Branch, title, body, label); err != nil {
				return Outcome{Why: err.Error()}, nil
			}
			rn.logf("run %s: opened %s", r.Home, url)
		}
		r.PR, r.PRURL, r.CISince = n, url, rn.Now()
		return Outcome{OK: true}, nil
	case StepCI:
		return rn.ci(ctx, r), nil
	case StepMerge:
		// Only ever into a goal's branch: Transition sends no other run here.
		if err := rn.GH.MergePR(ctx, r.Worktree, r.PR); err != nil {
			return Outcome{Why: err.Error()}, nil
		}
		rn.logf("run %s: merged %s into %s", r.Home, r.PRURL, r.Base)
		return Outcome{OK: true}, nil
	case StepPush:
		head, err := rn.Git.Head(ctx, r.Worktree)
		if err != nil {
			return Outcome{Why: err.Error()}, nil
		}
		err = rn.Git.Push(ctx, r.Worktree, r.Branch)
		if err == nil {
			// A new head deserves the same patience for its checks to
			// register as the PR's first did; without this a head more than
			// noChecksWait after the PR opened reads as a repository with no
			// CI, and passes.
			r.CISince = rn.Now()
			if r.JudgedHead != "" && head == r.JudgedHead {
				rn.logf("run %s: the fix made no new commits to %s", r.Home, r.Branch)
			} else {
				rn.logf("run %s: pushed a fix to %s", r.Home, r.Branch)
			}
			return Outcome{OK: true}, nil
		}
		if !rejected(err) {
			return Outcome{Why: err.Error()}, nil
		}
		// The branch moved under the run: the comments job, or Kyle, pushed
		// to it. The fix is dropped, and the moved head's own checks decide
		// what happens next.
		if err := rn.Git.Fetch(ctx, r.Worktree); err != nil {
			return Outcome{Why: err.Error()}, nil
		}
		if err := rn.resetHard(ctx, r.Worktree, "origin/"+r.Branch); err != nil {
			return Outcome{Why: err.Error()}, nil
		}
		r.CISince = rn.Now()
		rn.logf("run %s: %s moved while it was being fixed; watching its new head", r.Home, r.Branch)
		return Outcome{OK: true}, nil
	}
	return Outcome{}, fmt.Errorf("%s is not a step the runner performs", r.Step)
}

// noChecksWait is how long a run waits for a PR's first check before
// deciding the repository has no CI.
const noChecksWait = 10 * time.Minute

// maxInfraWaits is how many times a check whose job never got a runner is
// counted and rerun before the run is blocked as starved.
const maxInfraWaits = 3

// infraRetry is how long a set of never-started checks must stay unchanged
// before the next detection counts again: the same cancellation is counted
// once, but a cancelled check that stays cancelled, or a rerun GitHub
// refuses, is counted again at this pace until the bound ends the run.
const infraRetry = 10 * time.Minute

// ci polls the PR's checks once.
func (rn *Runner) ci(ctx context.Context, r *Run) Outcome {
	result, head, failed, err := rn.pollCI(ctx, r.Worktree, r.PR, r.CISince)
	switch {
	case err != nil:
		return Outcome{Why: err.Error()}
	case result == CIPending:
		return Outcome{Wait: true}
	case result == CIFail:
		fp := checkFingerprint(failed)
		if o, starved := rn.starved(ctx, r, failed, fp); starved {
			return o
		}
		r.InfraWaits, r.InfraSeen, r.InfraAt = 0, "", time.Time{}
		// Checks already judged on an unchanged head are not new: a no-op
		// fix push left them exactly as they were, and judging them again is
		// the loop that burned five fix sessions on PR #209.
		if head != "" && head == r.JudgedHead && fp == r.JudgedFailed {
			if !r.Stale {
				r.Stale = true
				rn.logf("run %s: CI has nothing new since it was last judged; waiting", r.Home)
			}
			return Outcome{Wait: true}
		}
		r.JudgedHead, r.JudgedFailed, r.Stale = head, fp, false
		r.Output = rn.failures(ctx, r.Worktree, failed)
		rn.logf("run %s: CI failed", r.Home)
		return Outcome{OK: true, CI: result, Note: r.Output}
	case result == CIPass:
		// A pass is never gated: a rerun can legitimately pass on the head
		// a fail was judged on.
		r.InfraWaits, r.InfraSeen, r.InfraAt = 0, "", time.Time{}
		rn.logf("run %s: CI passed", r.Home)
	}
	return Outcome{OK: true, CI: result}
}

// starved judges a failed set of checks whose jobs may never have started:
// every one in an infra state, and every one showing no log content. When
// they are, the run does not go to ci-fix — the fix would have nothing to
// fix. The first detection asks GitHub to rerun each Actions run behind the
// checks and waits; the same set is not counted again until infraRetry has
// passed; at maxInfraWaits the run is blocked at ci as starved. The bool
// says whether the outcome is starved's and not the caller's.
func (rn *Runner) starved(ctx context.Context, r *Run, failed []Check, fp string) (Outcome, bool) {
	for _, c := range failed {
		if !infraFailed(c) {
			return Outcome{}, false
		}
	}
	if fp == r.InfraSeen && rn.Now().Sub(r.InfraAt) < infraRetry {
		return Outcome{Wait: true}, true
	}
	var ids []string
	seen := map[string]bool{}
	for _, c := range failed {
		if id := RunID(c.Link); id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	// A log with content says a job did start, so this is a failure of the
	// code's, however the check is concluded. An error counts as empty: the
	// log cannot say the job ran either.
	for _, id := range ids {
		log, err := rn.GH.FailedLog(ctx, r.Worktree, id)
		if err == nil && strings.TrimSpace(log) != "" {
			return Outcome{}, false
		}
	}
	if r.InfraWaits >= maxInfraWaits {
		names := make([]string, 0, len(failed))
		for _, c := range failed {
			names = append(names, c.Name+" ("+strings.ToUpper(c.State)+")")
		}
		return Outcome{OK: true, CI: CIStarved,
			Why: fmt.Sprintf("runner starved: %s never started after %d reruns",
				strings.Join(names, ", "), r.InfraWaits)}, true
	}
	for _, id := range ids {
		if err := rn.GH.Rerun(ctx, r.Worktree, id); err != nil {
			rn.logf("run %s: rerunning %s: %v", r.Home, id, err)
		}
	}
	r.InfraWaits++
	r.InfraSeen, r.InfraAt = fp, rn.Now()
	rn.logf("run %s: %d of %d: the checks' jobs never got a runner; rerun asked for, waiting",
		r.Home, r.InfraWaits, maxInfraWaits)
	// A wait is not saved otherwise, and the count must outlive this poll.
	if err := rn.save(r); err != nil {
		return Outcome{Why: err.Error()}, true
	}
	return Outcome{Wait: true}, true
}

// pollCI reads a PR's state and checks once: merged, closed, pending, failed
// with the checks that failed, or passed. It also returns the PR's head sha,
// the commit its checks belong to. A PR with no checks is pending until
// noChecksWait after since, and then passed: the repository has no CI.
func (rn *Runner) pollCI(ctx context.Context, dir string, n int, since time.Time) (string, string, []Check, error) {
	state, head, checks, err := rn.GH.PRChecks(ctx, dir, n)
	if err != nil {
		return "", "", nil, err
	}
	switch strings.ToUpper(state) {
	case "MERGED":
		return CIMerged, head, nil, nil
	case "CLOSED":
		return CIClosed, head, nil, nil
	}
	switch Classify(checks) {
	case CIPending:
		return CIPending, head, nil, nil
	case CINone:
		if rn.Now().Sub(since) < noChecksWait {
			return CIPending, head, nil, nil
		}
		rn.logf("PR %d: no checks reported in %s; taken as passed", n, noChecksWait)
		return CIPass, head, nil, nil
	case CIFail:
		return CIFail, head, Failed(checks), nil
	}
	return CIPass, head, nil, nil
}

// failures is each failed check, with the end of its Actions log when it has
// one. Jobs of one Actions run share a log, so each run is read once.
func (rn *Runner) failures(ctx context.Context, dir string, failed []Check) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, c := range failed {
		fmt.Fprintf(&b, "### %s\n\n%s\n\n", c.Name, c.Link)
		id := RunID(c.Link)
		switch {
		case id == "":
			b.WriteString("(not an Actions run, so there is no log to show)\n\n")
		case seen[id]:
			b.WriteString("(the log is above, under another job of the same run)\n\n")
		default:
			seen[id] = true
			log, err := rn.GH.FailedLog(ctx, dir, id)
			if err != nil {
				fmt.Fprintf(&b, "(the log was not available: %v)\n\n", err)
				continue
			}
			fmt.Fprintf(&b, "~~~\n%s\n~~~\n\n", strings.TrimSpace(log))
		}
	}
	return b.String()
}

// rejected reports whether a push failed because the branch moved.
func rejected(err error) bool {
	msg := err.Error()
	for _, s := range []string{"rejected", "non-fast-forward", "fetch first"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// setup makes the run's branch and worktree, and commits the brief if the
// run was given one.
func (rn *Runner) setup(ctx context.Context, r *Run) Outcome {
	if err := rn.Git.Fetch(ctx, r.Workspace); err != nil {
		return Outcome{Why: err.Error()}
	}
	// A goal's run has its base already: the goal's branch.
	if r.Base == "" {
		base, err := rn.Git.DefaultBranch(ctx, r.Workspace)
		if err != nil {
			return Outcome{Why: err.Error()}
		}
		r.Base = base
	}
	if _, err := os.Stat(r.Worktree); err != nil {
		if err := rn.Git.AddBranchWorktree(ctx, r.Workspace, r.Worktree, r.Branch, r.Base); err != nil {
			return Outcome{Why: err.Error()}
		}
	}
	if r.Brief != "" {
		if err := rn.write(ctx, r, BriefFile, strings.TrimSpace(r.Brief)+"\n", "run: brief"); err != nil {
			return Outcome{Why: err.Error()}
		}
	}
	return Outcome{OK: true}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(strings.TrimLeft(s, "# "))
}

// maxTitle is how long a PR title runs.
const maxTitle = 70

func prTitle(brief string) string {
	t := firstLine(brief)
	if len(t) > maxTitle {
		t = strings.TrimSpace(t[:maxTitle-1]) + "…"
	}
	if t == "" {
		t = "rho run"
	}
	return t
}

func (rn *Runner) prBody(r *Run) string {
	var b strings.Builder
	if r.Issue != 0 {
		fmt.Fprintf(&b, "Closes #%d\n\n", r.Issue)
	}
	fmt.Fprintf(&b, "%s opened this from an orchestrated run.\n\n## Brief\n\n%s\n\n", github.Signature, strings.TrimSpace(r.Brief))
	fmt.Fprintf(&b, "The plan is `%s` and the tasks are `%s`.", r.File(PlanFile), r.File(TasksFile))
	if slices.Contains(r.Skipped, StepFinalReview) {
		b.WriteString(" The owner skipped Claude's final review, so Claude did not review this work.\n")
	} else {
		b.WriteString(" Claude reviewed the finished work; any blockers it found were fixed before this PR.\n")
	}
	plan, _ := rn.read(r, PlanFile)
	b.WriteString(decisionsForPR(plan, r.File(PlanFile)))
	if len(r.Notes) > 0 {
		b.WriteString("\n## Notes from the final review\n\n")
		for _, n := range r.Notes {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(n))
		}
	}
	b.WriteString("\n" + github.Marker + "\n")
	return b.String()
}

// joinAnd joins items as a sentence does: "a", "a and b", "a, b and c".
func joinAnd(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// IssueOf is the issue number in a home's issue:<owner>/<repo>/<n> label, or
// zero when the run was not asked for by an issue.
func IssueOf(labels []string) int {
	for _, l := range labels {
		rest, ok := strings.CutPrefix(l, "issue:")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(rest[strings.LastIndex(rest, "/")+1:]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// rebrief takes up a changed brief when a run is resumed: the issue it came
// from was edited or commented on, which is what resumed it.
func (rn *Runner) rebrief(ctx context.Context, d Daemon, r *Run) error {
	full, err := d.Home(ctx, r.Home)
	if err != nil {
		return err
	}
	if full.Brief == "" || full.Brief == r.Brief {
		return nil
	}
	r.Brief = full.Brief
	if _, err := os.Stat(r.Worktree); err != nil {
		return nil // setup has not run; it will write the new brief
	}
	return rn.write(ctx, r, BriefFile, strings.TrimSpace(r.Brief)+"\n", "run: brief updated from the issue")
}

// report tells the run's issue how the run ended.
func (rn *Runner) report(ctx context.Context, r *Run) error {
	var body string
	if r.Step == StepDone {
		body = fmt.Sprintf("%s finished a run for this issue: %s", github.Signature, r.PRURL)
	} else {
		body = fmt.Sprintf("%s stopped working on this issue at the `%s` step: %s\n\nEdit this issue, or comment on it, to start again from there.",
			github.Signature, r.FailedAt, r.Why)
	}
	dir := r.Worktree
	if _, err := os.Stat(dir); err != nil {
		dir = r.Workspace
	}
	return rn.GH.CommentIssue(ctx, dir, r.Issue, body+"\n\n"+github.Marker)
}
