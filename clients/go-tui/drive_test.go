package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/corporealshift/rho/clients/goclient"
	"github.com/corporealshift/rho/protocol"
)

// running puts the model into a running turn.
func running(t *testing.T, m model) model {
	t.Helper()
	from := protocol.StateIdle
	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventStateChange,
		protocol.StateChangeData{From: &from, To: protocol.StateRunning})})
	return m
}

// typeIn feeds text to the composer one key at a time.
func typeIn(m model, text string) model {
	for _, r := range text {
		if r == ' ' {
			m, _ = send(m, tea.KeyMsg{Type: tea.KeySpace})
			continue
		}
		m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return m
}

// ---------------------------------------------------------------------------
// The working indicator

// A screen that has stopped changing is indistinguishable from a hang, and a
// local turn can take minutes before its first token.
func TestWorkingIndicatorOnlyWhileRunning(t *testing.T) {
	m := running(t, sized(t, nil))
	if !strings.Contains(m.status(), "working") {
		t.Fatalf("a running session must say so, got %q", m.status())
	}

	m, _ = send(m, eventMsg{ev: event("e2", protocol.EventStateChange,
		protocol.StateChangeData{To: protocol.StateIdle})})
	if strings.Contains(m.status(), "working") {
		t.Errorf("a finished session must not claim to be working, got %q", m.status())
	}
}

func TestSpinnerAdvancesOnTick(t *testing.T) {
	m := running(t, sized(t, nil))
	first := m.workingIndicator()
	m, _ = send(m, tickMsg(time.Now()))
	if second := m.workingIndicator(); second == first {
		t.Error("the spinner should advance, or a still screen looks dead")
	}
}

// The clock runs from the turn starting, not from the program opening.
func TestElapsedMeasuresTheTurn(t *testing.T) {
	m := sized(t, nil)
	if m.elapsed() != 0 {
		t.Error("an idle session has no elapsed turn")
	}
	m = running(t, m)
	if m.runningSince.IsZero() {
		t.Fatal("entering running should start the clock")
	}
	m, _ = send(m, eventMsg{ev: event("e2", protocol.EventStateChange,
		protocol.StateChangeData{To: protocol.StateIdle})})
	if !m.runningSince.IsZero() {
		t.Error("leaving running should stop the clock")
	}
}

// A turn that has started producing text is still working.
func TestIndicatorSurvivesTheFirstDelta(t *testing.T) {
	m := running(t, sized(t, nil))
	m, _ = send(m, deltaMsg{d: goclient.SessionDelta{TurnID: "t1", Text: "thinking"}})
	if !strings.Contains(m.status(), "working") {
		t.Error("the indicator should stay once tokens start arriving")
	}
}

func TestTickWithNoRunningSessionChangesNothing(t *testing.T) {
	m := sized(t, nil)
	before := m.status()
	m, _ = send(m, tickMsg(time.Now()))
	if m.status() != before {
		t.Error("a tick on an idle session should change nothing visible")
	}
}

// ---------------------------------------------------------------------------
// Interrupt

func TestInterruptWhileRunning(t *testing.T) {
	actions := make(chan action, 2)
	m := running(t, sized(t, actions))

	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyCtrlX})
	if cmd == nil {
		t.Fatal("ctrl+x should produce an action")
	}
	cmd()
	a := <-actions
	if a.kind != actInterrupt {
		t.Errorf("kind: got %v, want interrupt", a.kind)
	}
	if m.quitting {
		t.Error("interrupting must not quit")
	}
	if !strings.Contains(m.body(), "interrupting") {
		t.Error("the transcript should record the interrupt")
	}
}

func TestInterruptWhenIdleDoesNothing(t *testing.T) {
	actions := make(chan action, 2)
	m := sized(t, actions)
	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyCtrlX})
	if cmd != nil {
		cmd()
	}
	select {
	case a := <-actions:
		t.Fatalf("nothing should be sent when idle, got %v", a.kind)
	default:
	}
	if !strings.Contains(m.body(), "nothing to interrupt") {
		t.Error("a keypress that does nothing should say so")
	}
}

// ---------------------------------------------------------------------------
// The composer

func TestComposerSendsAPrompt(t *testing.T) {
	actions := make(chan action, 2)
	m := sized(t, actions)

	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	if !m.composing {
		t.Fatal("i should open the composer")
	}
	m = typeIn(m, "fix the build")
	if m.input != "fix the build" {
		t.Fatalf("input: got %q", m.input)
	}

	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyEnter})
	cmd()
	a := <-actions
	if a.kind != actPrompt || a.text != "fix the build" {
		t.Fatalf("action: %+v", a)
	}
	if m.composing {
		t.Error("submitting should close the composer")
	}
}

// While the composer is open, q is a letter.
func TestComposerCapturesLetters(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	m = typeIn(m, "q")
	if m.quitting {
		t.Fatal("q must not quit while typing")
	}
	if m.input != "q" {
		t.Errorf("input: got %q, want %q", m.input, "q")
	}
}

func TestComposerBackspaceAndCancel(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	m = typeIn(m, "abc")
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyBackspace})
	if m.input != "ab" {
		t.Errorf("after backspace: got %q", m.input)
	}
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.composing || m.input != "" {
		t.Error("esc should close and discard")
	}
}

func TestEmptyComposerSendsNothing(t *testing.T) {
	actions := make(chan action, 1)
	m := sized(t, actions)
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	m = typeIn(m, "   ")
	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		cmd()
	}
	select {
	case a := <-actions:
		t.Fatalf("whitespace should send nothing, got %v", a.kind)
	default:
	}
	if m.composing {
		t.Error("the composer should close")
	}
}

// A permission prompt takes precedence over everything.
func TestPromptBlocksTheComposer(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, promptMsg{p: prompt{id: "r1", req: goclient.PermissionRequest{RequestID: "r1", Summary: "x"}}})
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	if m.composing {
		t.Error("the composer must not open while a permission prompt is up")
	}
}

// Spec 7: send_prompt does not queue, so steering a running session is allowed.
func TestPromptCanBeSentWhileRunning(t *testing.T) {
	actions := make(chan action, 2)
	m := running(t, sized(t, actions))
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	m = typeIn(m, "actually do it differently")
	_, cmd := send(m, tea.KeyMsg{Type: tea.KeyEnter})
	cmd()
	if a := <-actions; a.kind != actPrompt {
		t.Errorf("steering a running session should send a prompt, got %v", a.kind)
	}
}

// ---------------------------------------------------------------------------
// The session picker

func TestPickerAttachesAndResets(t *testing.T) {
	actions := make(chan action, 2)
	m := sized(t, actions)
	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventMessage,
		protocol.MessageData{Role: "user", Content: "old session text"})})

	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", State: "idle", Workspace: "/a"},
		{SessionID: "01BRZ3NDEKTSV4RRFFQ69G5FAV", State: "running", Workspace: "/b"},
	}})
	if !m.picking {
		t.Fatal("the picker should open")
	}

	m, _ = send(m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursorAt != 1 {
		t.Fatalf("cursor: got %d, want 1", m.cursorAt)
	}
	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyEnter})
	cmd()

	a := <-actions
	if a.kind != actAttach || a.sessionID != "01BRZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("action: %+v", a)
	}
	if strings.Contains(m.body(), "old session text") {
		t.Error("switching sessions must clear the previous transcript")
	}
	if m.lastEventID != "" {
		t.Error("switching sessions must reset the cursor")
	}
	if m.picking {
		t.Error("the picker should close")
	}
}

// Re-attaching the session already attached would clear the view for nothing.
func TestPickingTheCurrentSessionIsANoOp(t *testing.T) {
	actions := make(chan action, 1)
	m := sized(t, actions)
	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventMessage,
		protocol.MessageData{Role: "user", Content: "keep me"})})
	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: m.sessionID, State: "idle", Workspace: "/a"},
	}})
	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		cmd()
	}
	select {
	case a := <-actions:
		t.Fatalf("no action expected, got %v", a.kind)
	default:
	}
	if !strings.Contains(m.body(), "keep me") {
		t.Error("the transcript should be untouched")
	}
}

func TestPickerCursorStopsAtTheEnds(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: "a"}, {SessionID: "b"},
	}})
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyUp})
	if m.cursorAt != 0 {
		t.Errorf("cursor should stop at the top, got %d", m.cursorAt)
	}
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyDown})
	m, _ = send(m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursorAt != 1 {
		t.Errorf("cursor should stop at the bottom, got %d", m.cursorAt)
	}
}

func TestEmptyPickerSaysSo(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, sessionsMsg{sessions: nil})
	if !strings.Contains(m.View(), "no sessions") {
		t.Error("an empty list should say so rather than show an empty box")
	}
}

// withWorkspace gives the model the session event it would get from a real
// log, so its workspace is the one the daemon recorded.
func withWorkspace(t *testing.T, m model, ws string) model {
	t.Helper()
	sess, err := json.Marshal(protocol.SessionData{Workspace: ws, WorkspaceKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	next, _ := send(m, eventMsg{ev: protocol.Event{ID: "e0", Type: protocol.EventSession, Data: sess}})
	return next
}

// The picker could switch and archive but never create (issue 205): n starts
// a new session in the workspace the current one lives in.
func TestPickerNewSessionActionCarriesTheWorkspace(t *testing.T) {
	actions := make(chan action, 2)
	m := withWorkspace(t, sized(t, actions), "/home/k/code/rho")
	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", State: "idle", Workspace: "/home/k/code/rho"},
	}})

	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	if cmd == nil {
		t.Fatal("n should produce an action")
	}
	cmd()
	a := <-actions
	if a.kind != actNew {
		t.Fatalf("action: %+v, want actNew", a)
	}
	if a.workspace != "/home/k/code/rho" {
		t.Errorf("workspace: got %q, want the current session's", a.workspace)
	}
	if m.picking {
		t.Error("the picker should close once a new session is under way")
	}
}

// Starting a session from the archive view would be a surprise: the archive
// is for reading old sessions, and n stays off there.
func TestPickerNewSessionIsOffInTheArchive(t *testing.T) {
	actions := make(chan action, 1)
	m := withWorkspace(t, sized(t, actions), "/w")
	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", State: "archived", Workspace: "/w"},
	}, archived: true})

	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	if cmd != nil {
		cmd()
	}
	select {
	case a := <-actions:
		t.Fatalf("nothing should be sent from the archive, got %v", a.kind)
	default:
	}
	if !m.picking {
		t.Error("the archive view should stay open")
	}
}

// A new session's id is only known once the daemon has made it, so the reset
// happens when switchedMsg arrives, not on the keypress.
func TestSwitchedMsgAttachesTheNewSession(t *testing.T) {
	actions := make(chan action, 2)
	m := withWorkspace(t, sized(t, actions), "/home/k/code/rho")
	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventMessage,
		protocol.MessageData{Role: "user", Content: "old session text"})})
	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", State: "idle", Workspace: "/home/k/code/rho"},
	}})
	if !m.picking {
		t.Fatal("the picker should be open")
	}

	m, _ = send(m, switchedMsg{sessionID: "01CRZ3NDEKTSV4RRFFQ69G5FAV"})
	if m.sessionID != "01CRZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("sessionID: got %q", m.sessionID)
	}
	if m.lastEventID != "" {
		t.Errorf("the cursor should be reset, got %q", m.lastEventID)
	}
	if m.workspace != "" {
		t.Errorf("the workspace should be reset, got %q", m.workspace)
	}
	if m.picking {
		t.Error("the picker should close")
	}
	body := stripANSI(m.body())
	if strings.Contains(body, "old session text") {
		t.Error("the old transcript must be gone")
	}
	if !strings.Contains(body, "now in session") {
		t.Errorf("the new session should be noted:\n%s", body)
	}
}

// Attach and restore reset on the keypress, so a switchedMsg for the session
// already on screen must not clear it.
func TestSwitchedMsgToTheCurrentSessionKeepsTheView(t *testing.T) {
	actions := make(chan action, 1)
	m := sized(t, actions)
	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventMessage,
		protocol.MessageData{Role: "user", Content: "keep me"})})

	m, _ = send(m, switchedMsg{sessionID: m.sessionID})
	if !strings.Contains(stripANSI(m.body()), "keep me") {
		t.Error("switching to the current session must not clear the view")
	}
}

func TestPickerHelpAdvertisesTheNewKey(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", State: "idle", Workspace: "/w"},
	}})
	if view := stripANSI(m.picker()); !strings.Contains(view, "n new") {
		t.Errorf("the picker's help should list the new key:\n%s", view)
	}
}

// A row of ids and states told nobody which session was which (issue 101).
// Like the phone, the picker leads with what was last asked, then the project.
func TestPickerShowsWhatEachSessionIsAbout(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", State: "idle", Workspace: `C:\code\rho`,
			LastPrompt: "fix the flaky\nattach test", UpdatedAt: time.Now().Add(-3 * time.Hour)},
		{SessionID: "01BRZ3NDEKTSV4RRFFQ69G5FAV", State: "running", Workspace: "/home/k/scratch"},
	}})
	view := stripANSI(m.View())

	for _, want := range []string{
		"fix the flaky attach test", // one line, however it was typed
		"rho · idle · 3 hours ago",
		"nothing asked yet",
		"scratch · running",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("picker should show %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "FAV") || strings.Contains(view, `C:\code`) {
		t.Errorf("ids and full paths are noise when there is a name:\n%s", view)
	}
}

// Two lines a session fills a terminal fast; the cursor must stay on screen.
func TestPickerScrollsToKeepTheCursorInView(t *testing.T) {
	m := sized(t, nil)
	var sessions []goclient.SessionSummary
	for i := range 30 {
		sessions = append(sessions, goclient.SessionSummary{
			SessionID: fmt.Sprintf("s%02d", i), State: "idle", LastPrompt: fmt.Sprintf("prompt %02d", i),
		})
	}
	m, _ = send(m, sessionsMsg{sessions: sessions})
	for range 29 {
		m, _ = send(m, tea.KeyMsg{Type: tea.KeyDown})
	}
	view := stripANSI(m.View())
	if !strings.Contains(view, "› prompt 29") {
		t.Errorf("the selected session should be on screen:\n%s", view)
	}
	if strings.Contains(view, "prompt 00") {
		t.Errorf("the top of a long list should scroll away:\n%s", view)
	}
	if !strings.Contains(view, "of 30") {
		t.Errorf("a scrolled list should say how much there is:\n%s", view)
	}
	if lines := strings.Count(view, "\n") + 1; lines > 24 {
		t.Errorf("the picker overflows the terminal: %d lines", lines)
	}
}

// ---------------------------------------------------------------------------
// Tasks and the goal

func TestTasksUpdateThePaneNotTheTranscript(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, tea.WindowSizeMsg{Width: 120, Height: 30})
	before := len(m.transcript)

	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventTasks,
		protocol.TasksData{Tasks: []protocol.Task{
			{ID: "t1", Title: "write the test", Status: protocol.TaskDone},
			{ID: "t2", Title: "make it pass", Status: protocol.TaskInProgress},
		}})})

	if len(m.tasks) != 2 {
		t.Fatalf("tasks: got %d, want 2", len(m.tasks))
	}
	if len(m.transcript) != before {
		t.Error("a tasks event must not add transcript lines")
	}
	pane := m.taskPane()
	if !strings.Contains(pane, "write the test") || !strings.Contains(pane, "make it pass") {
		t.Error("the pane should list the tasks")
	}
}

// Two columns in eighty make both unreadable.
func TestTaskPaneHiddenOnANarrowTerminal(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventTasks,
		protocol.TasksData{Tasks: []protocol.Task{{ID: "t1", Title: "x", Status: protocol.TaskDone}}})})

	m, _ = send(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	if m.showTasks() {
		t.Error("the pane should be hidden at 80 columns")
	}
	m, _ = send(m, tea.WindowSizeMsg{Width: 120, Height: 24})
	if !m.showTasks() {
		t.Error("the pane should show at 120 columns")
	}
}

func TestTaskPaneHiddenWithNoTasks(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, tea.WindowSizeMsg{Width: 200, Height: 40})
	if m.showTasks() {
		t.Error("no tasks means no pane, however wide the terminal")
	}
}

// Marks differ in shape, not only colour, so the pane reads without it.
func TestTaskMarksAreDistinct(t *testing.T) {
	seen := map[string]bool{}
	for _, st := range []protocol.TaskStatus{
		protocol.TaskPending, protocol.TaskInProgress,
		protocol.TaskDone, protocol.TaskBlocked, protocol.TaskFailed,
	} {
		line := taskLine(protocol.Task{ID: "t", Title: "x", Status: st})
		mark := strings.Fields(stripANSI(line))
		key := ""
		if len(mark) > 0 && mark[0] != "x" {
			key = mark[0]
		}
		if seen[key] {
			t.Errorf("status %q reuses the mark %q", st, key)
		}
		seen[key] = true
	}
}

func TestGoalBadge(t *testing.T) {
	m := sized(t, nil)
	if m.goalBadge() != "" {
		t.Error("no goal means no badge")
	}

	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventGoal,
		protocol.GoalData{Condition: "the gate is green", State: "set"})})
	if !strings.Contains(m.status(), "goal") {
		t.Error("a set goal should appear in the status bar")
	}

	m, _ = send(m, eventMsg{ev: event("e2", protocol.EventGoal,
		protocol.GoalData{Condition: "the gate is green", State: "unmet"})})
	if !strings.Contains(m.goalBadge(), "unmet") {
		t.Error("an unmet goal is the interesting one and must be visible")
	}

	m, _ = send(m, eventMsg{ev: event("e3", protocol.EventGoal,
		protocol.GoalData{Condition: "the gate is green", State: "cleared"})})
	if m.goalBadge() != "" {
		t.Error("a cleared goal should remove the badge")
	}
}

// Issue 56: sessions can be put away from the picker and brought back.
func TestThePickerArchivesAndRestores(t *testing.T) {
	actions := make(chan action, 4)
	m := sized(t, actions)
	m, _ = send(m, sessionsMsg{sessions: []goclient.SessionSummary{
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FAA", State: "idle"},
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FBB", State: "completed"},
	}})

	m, _ = send(m, tea.KeyMsg{Type: tea.KeyDown})
	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	cmd()
	if a := <-actions; a.kind != actArchive || a.sessionID != "01ARZ3NDEKTSV4RRFFQ69G5FBB" {
		t.Fatalf("a should archive the highlighted session, got %+v", a)
	}

	m, cmd = send(m, tea.KeyMsg{Type: tea.KeyTab})
	cmd()
	if a := <-actions; a.kind != actListArchived {
		t.Fatalf("tab should ask for the archive, got %v", a.kind)
	}
	m, _ = send(m, sessionsMsg{archived: true, sessions: []goclient.SessionSummary{
		{SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FCC", State: "idle"},
	}})
	if !strings.Contains(stripANSI(m.View()), "Archived sessions") {
		t.Fatalf("the picker should say it is showing the archive:\n%s", stripANSI(m.View()))
	}

	m, cmd = send(m, tea.KeyMsg{Type: tea.KeyEnter})
	cmd()
	if a := <-actions; a.kind != actRestore || a.sessionID != "01ARZ3NDEKTSV4RRFFQ69G5FCC" {
		t.Fatalf("enter in the archive should restore, got %+v", a)
	}
	if m.sessionID != "01ARZ3NDEKTSV4RRFFQ69G5FCC" || m.picking {
		t.Errorf("restoring should attach to it and close the picker")
	}

	if res := parseCommand("/archive"); res.act == nil || res.act.kind != actArchive {
		t.Errorf("/archive should archive the current session, got %+v", res)
	}
}

// Issue 75: the task list takes room the transcript wants. p puts the pane
// away and brings it back; while it is away the status line keeps the count.
func TestTheTaskPaneCanBePutAway(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, tea.WindowSizeMsg{Width: 140, Height: 30})
	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventTasks,
		protocol.TasksData{Tasks: []protocol.Task{
			{ID: "t1", Title: "read", Status: protocol.TaskDone},
			{ID: "t2", Title: "port the engine", Status: protocol.TaskInProgress},
		}})})
	if !m.showTasks() {
		t.Fatal("with room and tasks, the pane shows")
	}
	wide := m.viewport.Width

	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'p'}})
	if m.showTasks() {
		t.Fatal("p should put the pane away")
	}
	if m.viewport.Width <= wide {
		t.Errorf("the transcript should take the pane's width back: %d, was %d", m.viewport.Width, wide)
	}
	if !strings.Contains(stripANSI(m.status()), "tasks 1/2") {
		t.Errorf("the status line should still count the tasks, got %q", stripANSI(m.status()))
	}

	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'p'}})
	if !m.showTasks() {
		t.Fatal("p again should bring it back")
	}
}

// The first task list arrived without anything laying the screen out again,
// so the pane was drawn beside a transcript still as wide as the terminal.
func TestTheFirstTaskListMakesRoomForItsPane(t *testing.T) {
	m := sized(t, nil)
	m, _ = send(m, tea.WindowSizeMsg{Width: 140, Height: 30})
	m, _ = send(m, eventMsg{ev: event("e1", protocol.EventTasks,
		protocol.TasksData{Tasks: []protocol.Task{{ID: "t1", Title: "read", Status: protocol.TaskPending}}})})

	if got, want := m.viewport.Width, 140-taskPaneWidth; got != want {
		t.Fatalf("transcript width = %d, want %d beside the pane", got, want)
	}
}

// ---------------------------------------------------------------------------
// Compaction

// A requested compaction runs while the session is idle, and on a local model
// it takes minutes (issue 87). The TUI has to say it is happening, and ctrl+x
// has to reach it: "nothing to interrupt" would be false for the whole time.
func TestACompactionInFlightCanBeSeenAndStopped(t *testing.T) {
	actions := make(chan action, 4)
	m := sized(t, actions)

	m, _ = send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	m = typeIn(m, "/compact")
	m, cmd := send(m, tea.KeyMsg{Type: tea.KeyEnter})
	cmd()
	if a := <-actions; a.kind != actCompact {
		t.Fatalf("kind: got %v, want compact", a.kind)
	}
	if !strings.Contains(stripANSI(m.status()), "summarising") {
		t.Fatalf("the status should say a summary is being written, got %q", stripANSI(m.status()))
	}

	m, cmd = send(m, tea.KeyMsg{Type: tea.KeyCtrlX})
	if cmd == nil {
		t.Fatal("ctrl+x must reach a compaction in flight")
	}
	cmd()
	if a := <-actions; a.kind != actInterrupt {
		t.Fatalf("kind: got %v, want interrupt", a.kind)
	}

	m, _ = send(m, compactedMsg{err: "compaction was interrupted; the history is unchanged"})
	if strings.Contains(stripANSI(m.status()), "summarising") {
		t.Error("the indicator must stop when the compaction does")
	}
	if !strings.Contains(m.body(), "history is unchanged") {
		t.Error("the reason the compaction ended belongs in the transcript")
	}
}
