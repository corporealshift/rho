package tui

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/corporealshift/rho/clients/goclient"
	"github.com/corporealshift/rho/daemon/modules/artifact"
	"github.com/corporealshift/rho/protocol"
)

// connState is what the client is doing about its connection.
type connState int

const (
	connecting connState = iota
	connected
	disconnected
)

// prompt is a permission request waiting on the human.
type prompt struct {
	id  any // the JSON-RPC id to answer with
	req goclient.PermissionRequest
	// scroll is how far down a summary too long for the screen has been read.
	scroll int
}

// model is the whole TUI state. It holds no session state of its own: the
// daemon owns the log and this renders from events. What lives here is only
// what is on screen.
type model struct {
	sessionID string

	// transcript is the rendered log, one line per entry, with a blank entry
	// between blocks.
	transcript []entry
	viewport   pane
	ready      bool

	// wrapped is the transcript broken to wrappedWidth, one screen line per
	// element, covering the first wrappedN entries. Only entries added since
	// are wrapped on a refresh: re-wrapping two thousand events for every
	// streamed token is what made a long session unresponsive (issue 82).
	wrapped      []string
	wrappedWidth int
	wrappedN     int

	// lastEventID is the cursor. A reconnect fetches from here, so a dropped
	// connection costs nothing but the gap.
	lastEventID string

	// streaming is the assistant text accumulated from deltas for the current
	// turn. It is shown live and replaced by the final message event, so the
	// text never appears twice.
	streaming string

	// thoughts maps a transcript slot to the reasoning written there, so
	// showing or hiding thinking rewrites that slot rather than the list.
	thoughts     map[int]string
	showThinking bool
	thinkingNow  string
	thinkingTurn string
	turnID       string

	// pending is the prompt on screen; queued are the ones behind it. The
	// daemon can ask about several calls, and answering the wrong one would
	// approve something the human never saw.
	pending *prompt
	queued  []prompt

	// asking is the question the agent put to the human, if any. One at a
	// time: the agent is blocked until it is answered, so it cannot ask a
	// second thing while waiting.
	asking *question

	conn        connState
	connNote    string
	state       protocol.SessionState
	turns       int
	lastError   string
	lastEventAt time.Time

	// compactingSince is when a requested compaction was sent, and zero when
	// none is in flight. The session is idle while one runs, so without this
	// the TUI would say nothing is happening and refuse ctrl+x for minutes.
	compactingSince time.Time

	// runningSince is when the current turn began, so the working indicator
	// reports how long the model has actually been thinking rather than how
	// long the program has been open. Zero when not running.
	runningSince time.Time
	// spinner advances on every tick, so a screen with no new output is still
	// visibly alive.
	spinner int

	// contextWindow and lastInput are the denominator and numerator of how
	// full the context is. The window comes from the session event, the usage
	// from the last assistant message: a sum would be wrong, since each
	// request carries the whole conversation again.
	contextWindow int
	lastInput     int

	// tasks and goal are what the agent believes it is doing. They come from
	// events but never reach the transcript: re-rendering a task list inline
	// on every update would drown the conversation.
	tasks []protocol.Task
	goal  *protocol.GoalData

	// workspace is the session's project directory, from its first event.
	// Starting a new session from the picker creates it in the same place.
	workspace string

	// parent and labels are the session's options (spec 3.1). A step of a
	// run points at the run's home; the home's labels say how far it is.
	parent string
	labels []string
	// contextSize is the session's context option: "" in a log from before
	// it, which is normal.
	contextSize string
	// effort is the session's effort option: "" when unset.
	effort string

	// artifacts are the pages the agent made, latest version of each by name,
	// and lastArtifact the most recent: what o opens.
	artifacts    map[string]artifact.Args
	lastArtifact string

	// hideTasks folds the task pane away, for the reader who wants the width
	// (issue 75). The status line still counts them.
	hideTasks bool

	// composer
	composing bool
	input     string

	// stats is the /stats panel on screen, or nil.
	stats *statsView

	// showKeys is the ? panel: every key.
	showKeys bool

	// picker
	picking bool
	// all is the whole list, grouped by parent; sessions is what shows of it,
	// with only the children of expanded sessions (issue 135). The cursor
	// walks sessions.
	all      []goclient.SessionSummary
	sessions []goclient.SessionSummary
	expanded map[string]bool
	cursorAt int
	// pickingArchived is the picker showing the archive rather than the
	// sessions in use.
	pickingArchived bool

	width, height int
	quitting      bool

	// actions carries what the human asked for out to the connection
	// goroutine. Update is pure, so it cannot touch the network itself; it
	// sends here and the goroutine that owns the socket does the work.
	actions chan<- action
}

// Default dimensions until the terminal reports its own. Waiting for a size
// message before rendering anything leaves the screen blank if one is slow or
// never comes, which is what happens when output is not a terminal.
const (
	defaultWidth  = 80
	defaultHeight = 24
)

func newModel(sessionID string, actions chan<- action) model {
	m := model{
		sessionID: sessionID,
		conn:      connecting,
		state:     protocol.StateIdle,
		actions:   actions,
		width:     defaultWidth,
		height:    defaultHeight,
	}
	m.viewport = newPane(defaultWidth, defaultHeight-2)
	m.ready = true
	return m
}

// entry is one transcript line. aside is set right-aligned beside it, which can
// only be done once the width is known: a prompt's timestamp.
type entry struct {
	text, aside string
}

// plain makes entries of lines that carry nothing beside them.
func plain(lines []string) []entry {
	out := make([]entry, len(lines))
	for i, l := range lines {
		out[i] = entry{text: l}
	}
	return out
}

// startBlock separates what is about to be added from what came before, so a
// turn, a tool call and a note each stand on their own.
func (m *model) startBlock() {
	if len(m.transcript) > 0 {
		m.transcript = append(m.transcript, entry{})
	}
}

// appendEvent renders an event into the transcript and advances the cursor.
// A duplicate arriving from both the live stream and a replay is ignored,
// because the cursor only ever moves forward.
func (m *model) appendEvent(ev protocol.Event) {
	m.appendEvents([]protocol.Event{ev})
}

// appendEvents applies a replay batch and refreshes the viewport once. Rebuilding
// the viewport for each event makes attaching to a long session quadratic.
func (m *model) appendEvents(events []protocol.Event) {
	for _, ev := range events {
		m.appendEventWithoutRefresh(ev)
	}
	m.refresh()
}

func (m *model) appendEventWithoutRefresh(ev protocol.Event) {
	if ev.ID != "" && ev.ID <= m.lastEventID {
		return
	}
	if ev.ID != "" {
		m.lastEventID = ev.ID
	}
	if !ev.Timestamp.IsZero() {
		m.lastEventAt = ev.Timestamp
	}

	// The final message supersedes every delta of its turn.
	if ev.Type == protocol.EventMessage {
		m.streaming = ""
		m.turnID = ""
	}
	if ev.Type == protocol.EventStateChange {
		if st, ok := stateOf(ev); ok {
			m.setState(st)
		}
	}
	if ev.Type == protocol.EventSession {
		var d protocol.SessionData
		if unmarshal(ev, &d) == nil {
			m.contextWindow = d.ContextWindow
			m.workspace = d.Workspace
			m.parent, m.labels = d.Options.Parent, d.Options.Labels
			m.contextSize = d.Options.Context
			m.effort = d.Options.Effort
		}
	}
	if ev.Type == protocol.EventOptionsChange {
		var d protocol.OptionsChangeData
		if unmarshal(ev, &d) == nil && d.Key == "labels" {
			var labels []string
			if json.Unmarshal(d.To, &labels) == nil {
				m.labels = labels
			}
		}
		if unmarshal(ev, &d) == nil && d.Key == "context" {
			var size string
			if json.Unmarshal(d.To, &size) == nil {
				m.contextSize = size
			}
		}
		if unmarshal(ev, &d) == nil && d.Key == "effort" {
			var effort string
			if json.Unmarshal(d.To, &effort) == nil {
				m.effort = effort
			}
		}
	}
	if ev.Type == protocol.EventMessage {
		var d protocol.MessageData
		if unmarshal(ev, &d) == nil && d.Role == "assistant" && d.Usage != nil {
			m.lastInput = d.Usage.InputTokens
		}
	}
	if ev.Type == protocol.EventToolCall {
		m.rememberArtifact(ev)
	}
	if ev.Type == protocol.EventTasks {
		var d protocol.TasksData
		if unmarshal(ev, &d) == nil {
			m.tasks = d.Tasks
		}
	}
	if ev.Type == protocol.EventGoal {
		var d protocol.GoalData
		if unmarshal(ev, &d) == nil {
			if d.State == "cleared" {
				m.goal = nil
			} else {
				m.goal = &d
			}
		}
	}
	// The thinking event supersedes the stream it was assembled from.
	if ev.Type == protocol.EventThinking {
		m.thinkingNow, m.thinkingTurn = "", ""
		m.rememberThought(ev)
		return
	}
	lines := renderEvent(ev)
	if len(lines) == 0 {
		return
	}
	// A result sits under its call: the daemon runs calls one at a time, so
	// the call is what came just before it.
	if ev.Type != protocol.EventToolResult {
		m.startBlock()
	}
	entries := plain(lines)
	entries[0].aside = promptStamp(ev)
	m.transcript = append(m.transcript, entries...)
}

// setState records a state change and starts or stops the turn clock. The
// clock runs from the transition into running, not from the prompt, so a
// session that waited its turn does not appear to have been working the whole
// time.
func (m *model) setState(st protocol.SessionState) {
	if st == protocol.StateRunning && m.state != protocol.StateRunning {
		m.runningSince = time.Now()
	}
	if st != protocol.StateRunning {
		m.runningSince = time.Time{}
	}
	m.state = st
}

// working reports whether the agent is mid-turn, which is what the indicator
// answers.
func (m model) working() bool {
	return m.state == protocol.StateRunning
}

// compacting reports whether a compaction this client asked for is in flight.
func (m model) compacting() bool {
	return !m.compactingSince.IsZero()
}

// elapsed is how long the current turn has run.
func (m model) elapsed() time.Duration {
	if m.runningSince.IsZero() {
		return 0
	}
	return time.Since(m.runningSince).Truncate(time.Second)
}

// reset clears everything belonging to one session, in one operation. Doing it
// field by field is how a transcript ends up under the wrong session's id.
func (m *model) reset(sessionID string) {
	m.sessionID = sessionID
	m.transcript = nil
	m.invalidateWrap()
	m.lastEventID = ""
	m.streaming = ""
	m.turnID = ""
	m.tasks = nil
	m.goal = nil
	m.parent, m.labels = "", nil
	m.workspace = ""
	m.contextSize = ""
	m.effort = ""
	m.artifacts, m.lastArtifact = nil, ""
	m.contextWindow = 0
	m.lastInput = 0
	m.pending = nil
	m.queued = nil
	m.asking = nil
	m.state = protocol.StateIdle
	m.runningSince = time.Time{}
	m.compactingSince = time.Time{}
	m.lastEventAt = time.Time{}
	m.refresh()
}

// note adds a line that did not come from the log: a connection change, or a
// local error. The daemon never sees these.
func (m *model) note(line string) {
	m.startBlock()
	m.transcript = append(m.transcript, entry{text: dim.Render(line)})
	m.refresh()
}

// addDelta accumulates streaming text for the live preview.
func (m *model) addDelta(d goclient.SessionDelta) {
	if d.TurnID != m.turnID {
		m.turnID = d.TurnID
		m.streaming = ""
	}
	m.streaming += d.Text
	m.refresh()
}

// enqueue adds a permission request, showing it if nothing else is on screen.
func (m *model) enqueue(p prompt) {
	// The daemon sends what is still open to a client that subscribes, so a
	// reconnect brings back a request already on screen.
	if m.holdsPrompt(p.req.RequestID) {
		return
	}
	if m.pending == nil {
		m.pending = &p
		return
	}
	m.queued = append(m.queued, p)
}

// holdsPrompt reports whether a permission request is showing or queued.
func (m *model) holdsPrompt(requestID string) bool {
	if requestID == "" {
		return false
	}
	if m.pending != nil && m.pending.req.RequestID == requestID {
		return true
	}
	for _, q := range m.queued {
		if q.req.RequestID == requestID {
			return true
		}
	}
	return false
}

// resolve dismisses the current prompt and promotes the next.
func (m *model) resolve() {
	m.pending = nil
	if len(m.queued) > 0 {
		next := m.queued[0]
		m.queued = m.queued[1:]
		m.pending = &next
	}
}

// dropPrompt removes a request by id wherever it is, for one the daemon has
// already resolved elsewhere.
func (m *model) dropPrompt(requestID string) bool {
	if m.pending != nil && m.pending.req.RequestID == requestID {
		m.resolve()
		return true
	}
	for i, q := range m.queued {
		if q.req.RequestID == requestID {
			m.queued = append(m.queued[:i], m.queued[i+1:]...)
			return true
		}
	}
	return false
}

// taskPaneWidth is the right-hand column. Below minWideTerminal the pane is
// hidden instead of squeezed: two columns in eighty make both unreadable.
const (
	taskPaneWidth   = 34
	minWideTerminal = 100
	taskPanePad     = 2
	// taskTitleRoom is what a title gets once the margin, border, padding and
	// the mark take their share, with a column left for truncate's ellipsis.
	taskTitleRoom = taskPaneWidth - 2 - taskPanePad - 2 - 1
)

// showTasks reports whether there is something to show, room to show it, and
// the reader has not put it away.
func (m model) showTasks() bool {
	return len(m.tasks) > 0 && m.width >= minWideTerminal && !m.hideTasks
}

// transcriptWidth is what the transcript gets once the task pane has its share.
func (m model) transcriptWidth() int {
	if m.showTasks() {
		return m.width - taskPaneWidth
	}
	return m.width
}

// body is the transcript plus the live streaming preview.
func (m model) body() string {
	return strings.Join(m.screenLines(), "\n")
}

// screenLines is the transcript wrapped to the pane, then the live preview.
//
// Wrapped here rather than when the event was rendered: the width is not known
// then, and it changes when the terminal does. What the cache already holds is
// reused; only entries it has not seen are wrapped.
func (m model) screenLines() []string {
	width := m.transcriptWidth()
	cached, from := m.wrapped, m.wrappedN
	if m.wrappedWidth != width || from > len(m.transcript) {
		cached, from = nil, 0
	}
	tail := wrapAll(m.transcript[from:], width)
	tail = append(tail, wrapAll(m.preview(), width)...)
	// A fresh slice every time: models are values, and appending to a backing
	// array another copy still reads would rewrite that copy's screen.
	out := make([]string, 0, len(cached)+len(tail))
	return append(append(out, cached...), tail...)
}

// preview is what is arriving but not yet logged: reasoning, when thinking is
// shown, then the reply. Each is a block of its own, as it will be once logged.
func (m model) preview() []entry {
	var out []entry
	add := func(text string) {
		if len(m.transcript) > 0 || len(out) > 0 {
			out = append(out, entry{})
		}
		out = append(out, plain(strings.Split(text, "\n"))...)
	}
	if m.showThinking && m.thinkingNow != "" {
		add(thinkingLine(m.thinkingNow, true))
	}
	if m.streaming != "" {
		add(m.streaming)
	}
	return out
}

// updateWrap brings the wrap cache up to the current transcript and width.
func (m *model) updateWrap() {
	width := m.transcriptWidth()
	if m.wrappedWidth != width || m.wrappedN > len(m.transcript) {
		m.invalidateWrap()
		m.wrappedWidth = width
	}
	if m.wrappedN == len(m.transcript) {
		return
	}
	next := make([]string, len(m.wrapped), len(m.wrapped)+2*(len(m.transcript)-m.wrappedN))
	copy(next, m.wrapped)
	next = append(next, wrapAll(m.transcript[m.wrappedN:], width)...)
	m.wrapped, m.wrappedN = next, len(m.transcript)
}

// invalidateWrap drops the cache, for a change that rewrites entries already
// wrapped rather than adding new ones.
func (m *model) invalidateWrap() {
	m.wrapped, m.wrappedN = nil, 0
}

// refresh puts the current lines in the pane and follows the tail, which is
// what a live transcript should do.
func (m *model) refresh() {
	if !m.ready {
		return
	}
	// Whether the task pane shows can change with any event, and the
	// transcript's width with it. Without this the first task list drew the
	// pane beside a transcript still as wide as the terminal. Laid out first,
	// so the wrap below is to the width that will be drawn.
	m.relayout()
	m.updateWrap()
	atBottom := m.viewport.AtBottom()
	m.viewport.SetLines(m.screenLines())
	if atBottom {
		m.viewport.GotoBottom()
	}
}

// stateOf reads the destination state out of a state_change event.
func stateOf(ev protocol.Event) (protocol.SessionState, bool) {
	var d protocol.StateChangeData
	if unmarshal(ev, &d) != nil {
		return "", false
	}
	return d.To, true
}

// terminal reports whether a state ends the run.
func terminal(s protocol.SessionState) bool {
	switch s {
	case protocol.StateCompleted, protocol.StateBlocked,
		protocol.StatePaused, protocol.StateError:
		return true
	}
	return false
}
