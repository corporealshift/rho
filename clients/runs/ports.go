package runs

import (
	"context"
	"encoding/json"

	"github.com/corporealshift/rho/protocol"
)

// Home is a run's home session, as the runner needs it.
type Home struct {
	ID        string
	Workspace string
	// Brief is the home's description: the brief, when /run was given one.
	Brief  string
	Labels []string
	// LastPrompt names the run when there is no brief yet.
	LastPrompt string
	// Context is the home's context size, which every session the runner
	// makes under it copies (docs/specs/2026-10-08-context-size-design.md).
	Context string
	// Effort is the home's effort, which every session made under it copies
	// over the runner's own (docs/specs/2026-10-16-session-effort-design.md).
	Effort string
}

// Settings are what a session the runner makes takes from its home: "" in
// either leaves the daemon's default.
type Settings struct {
	Context, Effort string
}

// Daemon is the part of the protocol the runner uses. Like the watcher, it
// never subscribes: with nobody subscribed a permission request is refused
// at once, so a run's session that reaches for the network finds out.
type Daemon interface {
	// Requested is every session carrying a label: run:requested, or
	// goal:requested.
	Requested(ctx context.Context, label string) ([]Home, error)
	Home(ctx context.Context, id string) (Home, error)
	// Transcript is a home's conversation, for writing the brief from.
	Transcript(ctx context.Context, id string) (string, error)
	SetLabels(ctx context.Context, id string, labels []string) error
	// SetDescription sets a session's description, which starts nothing.
	SetDescription(ctx context.Context, id, text string) error
	SetGoal(ctx context.Context, id, condition string) error
	// ClearGoal ends a session's active goal.
	ClearGoal(ctx context.Context, id string) error
	// Create makes a step's session with the given settings.
	Create(ctx context.Context, workspace, parent string, maxTurns int, set Settings) (string, error)
	// CreateHome makes a run's home under a goal's: a session that is never
	// prompted, with the brief as its description.
	CreateHome(ctx context.Context, workspace, parent, description string, set Settings) (string, error)
	// UpdateTasks replaces a session's task list, which is how a goal's
	// home shows its roadmap.
	UpdateTasks(ctx context.Context, id string, tasks []protocol.Task) error
	// SetStatus sets a home's status: the run's or goal's snapshot, encoded.
	SetStatus(ctx context.Context, id, kind string, data json.RawMessage) error
	// SendPrompt sends text as the n-th prompt the run has sent. The same
	// text and n are one message however often they are sent.
	SendPrompt(ctx context.Context, id, text string, n int) error
	State(ctx context.Context, id string) (protocol.State, error)
	Events(ctx context.Context, id string) ([]protocol.Event, error)
	// EventsAfter is the events after the one with id after, or all of
	// them when after is "".
	EventsAfter(ctx context.Context, id, after string) ([]protocol.Event, error)
	Stop(ctx context.Context, id string) error
	Close()
}

// Git is what the runner does with git: in Kyle's clone only to fetch and to
// add the run's worktree, and everything else in that worktree.
type Git interface {
	DefaultBranch(ctx context.Context, clone string) (string, error)
	Fetch(ctx context.Context, clone string) error
	// AddBranchWorktree makes a worktree on a new branch from origin/<from>.
	AddBranchWorktree(ctx context.Context, clone, path, branch, from string) error
	Head(ctx context.Context, dir string) (string, error)
	// Changed is every file the commits since from touched.
	Changed(ctx context.Context, dir, from string) ([]string, error)
	// Dirty is every file with changes not committed.
	Dirty(ctx context.Context, dir string) ([]string, error)
	// ResetHard puts a worktree back at a commit, untracked files and all.
	// When the reset worked but an untracked file could not be removed, the
	// error is an *UncleanError.
	ResetHard(ctx context.Context, dir, sha string) error
	Commit(ctx context.Context, dir, msg string, paths ...string) error
	// Remove deletes a file in a commit of its own.
	Remove(ctx context.Context, dir, msg, path string) error
	Push(ctx context.Context, dir, branch string) error
	// Diffed is every file the branch changed since it left origin/<base>.
	Diffed(ctx context.Context, dir, base string) ([]string, error)
}

// GH opens the run's pull request and watches its checks.
type GH interface {
	CreatePR(ctx context.Context, dir, base, head, title, body, label string) (number int, url string, err error)
	// OpenPRFor is the open PR whose head is a branch, if there is one.
	OpenPRFor(ctx context.Context, dir, head string) (number int, url string, found bool, err error)
	// EditPR sets a PR's title and body and adds a label. An empty label
	// adds none, as it does for CreatePR.
	EditPR(ctx context.Context, dir string, n int, title, body, label string) error
	// MergePR squash-merges a PR. Only a goal's runs are merged, and only
	// into the goal's branch.
	MergePR(ctx context.Context, dir string, n int) error
	// PRChecks is the PR's state (OPEN, MERGED or CLOSED), the head sha its
	// checks belong to, and its checks.
	PRChecks(ctx context.Context, dir string, n int) (state string, head string, checks []Check, err error)
	// FailedLog is the end of a failed Actions run's log.
	FailedLog(ctx context.Context, dir, runID string) (string, error)
	// Rerun reruns the failed jobs of an Actions run, for a check whose job
	// never got one.
	Rerun(ctx context.Context, dir, runID string) error
	// CommentIssue posts on an issue.
	CommentIssue(ctx context.Context, dir string, n int, body string) error
}

// Claude is the reviewer at the run's gates: the Claude Code CLI, read-only.
type Claude interface {
	// Available reports whether the CLI is there. A run never starts
	// without it: the gates are the point.
	Available() bool
	Ask(ctx context.Context, dir, prompt string) (string, error)
}

// UncleanError is a reset that put the tracked files back but left an
// untracked file it could not remove: on Windows, one named for a device,
// such as nul, which a model's shell redirect can create.
type UncleanError struct{ Err error }

func (e *UncleanError) Error() string { return "reset, but not cleaned: " + e.Err.Error() }
func (e *UncleanError) Unwrap() error { return e.Err }
