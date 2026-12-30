// Package guard is the tool gate policy: allow, deny or ask by command pattern, path
// and risk tier, honouring the session's permission_mode. It is always compiled in;
// disabling it appends a notice. Under auto mode, only mutations to system
// directories and recursive deletes outside the workspace ask for permission. A
// session its client labels guard:no-push may not push or post to GitHub in any
// mode: the runner and the GitHub watcher do that themselves.
package guard
