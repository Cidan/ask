package main

import (
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func renderedLineCount(s string) int {
	if s == "" {
		return 1
	}
	return strings.Count(s, "\n") + 1
}

func testAppWithTwoTabs(t *testing.T) app {
	t.Helper()
	first := newTestModel(t, newFakeProvider())
	second := newTestModel(t, newFakeProvider())
	second.id = 2
	return app{
		tabs:   []*model{&first, &second},
		active: 1,
		nextID: 3,
		width:  first.width,
		height: first.height,
	}
}

// openPromptTabMsg opens a new tab in the requested cwd, bound to the
// issue, and sends the prompt there as its first turn in the background:
// the originating tab stays on screen and untouched.
func TestApp_OpenPromptTabSendsTheFirstTurn(t *testing.T) {
	isolateHome(t)
	t.Chdir(t.TempDir())
	withRegisteredProviders(t, newFakeProvider())
	a := testAppWithTwoTabs(t)
	originItems := len(a.tabs[1].transcript)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	issue := &triageIssue{ref: issueRef{Provider: "linear", Project: "ENG", Number: 42, Separator: "-"}, title: "Crash"}

	newA, _ := a.Update(openPromptTabMsg{cwd: dir, prompt: "triage ENG-42", originTabID: 2, issue: issue})
	a2 := newA.(app)

	if len(a2.tabs) != 3 || a2.active != 1 || a2.tabs[2].id != 3 {
		t.Fatalf("tabs=%d active=%d: want a third tab, id 3, with the origin still active", len(a2.tabs), a2.active)
	}
	tab := a2.tabs[2]
	if got, _ := filepath.EvalSymlinks(tab.cwd); got != dir {
		t.Errorf("new tab cwd=%q want %q", tab.cwd, dir)
	}
	if tab.triageIssue != issue {
		t.Errorf("new tab triageIssue=%+v, want the requested issue", tab.triageIssue)
	}
	if n := len(tab.transcript); n == 0 || tab.transcript[n-1].kind != trUser || tab.transcript[n-1].text != "triage ENG-42" {
		t.Errorf("new tab transcript=%+v: want the prompt sent as its user turn", tab.transcript)
	}
	if len(a2.tabs[1].transcript) != originItems {
		t.Errorf("the originating tab's transcript changed: %+v", a2.tabs[1].transcript)
	}
	if a2.tabs[1].triageIssue != nil {
		t.Error("the originating tab must stay unbound")
	}
}

// A second request for an issue that already has a triage tab focuses that
// tab and opens nothing; once /new unbinds the tab, the issue gets a new one.
func TestApp_OpenPromptTabFocusesTheIssuesTriageTab(t *testing.T) {
	isolateHome(t)
	t.Chdir(t.TempDir())
	withRegisteredProviders(t, newFakeProvider())
	a := testAppWithTwoTabs(t)
	dir := t.TempDir()
	ref := issueRef{Provider: "github", Project: "o/r", Number: 7}
	req := openPromptTabMsg{cwd: dir, prompt: "triage #7", originTabID: 2, issue: &triageIssue{ref: ref, title: "Bug"}}

	next, _ := a.Update(req)
	a = next.(app)
	sent := len(a.tabs[2].transcript)

	req.issue = &triageIssue{ref: ref, title: "Bug"}
	next, _ = a.Update(req)
	a = next.(app)
	if len(a.tabs) != 3 || a.active != 2 {
		t.Fatalf("tabs=%d active=%d: want the existing triage tab focused, no new tab", len(a.tabs), a.active)
	}
	if len(a.tabs[2].transcript) != sent {
		t.Errorf("focusing the triage tab must not resend the prompt: %+v", a.tabs[2].transcript)
	}

	cleared, _ := a.tabs[2].handleCommand("/new")
	*a.tabs[2] = cleared.(model)
	if a.tabs[2].triageIssue != nil {
		t.Fatal("/new must unbind the triage tab")
	}
	next, _ = a.Update(req)
	if a = next.(app); len(a.tabs) != 4 || a.tabs[3].triageIssue == nil {
		t.Errorf("tabs=%d: an unbound issue must get a new triage tab", len(a.tabs))
	}
}

// A draft openPromptTabMsg opens the same new tab but leaves the prompt in
// its composer, unsent, with typing continuing after it, and the new tab
// takes the screen.
func TestApp_OpenPromptTabDraftFillsTheComposer(t *testing.T) {
	isolateHome(t)
	t.Chdir(t.TempDir())
	withRegisteredProviders(t, newFakeProvider())
	a := testAppWithTwoTabs(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	newA, _ := a.Update(openPromptTabMsg{cwd: dir, prompt: "triage ENG-42\n\n", draft: true, originTabID: 2})
	a2 := newA.(app)

	if len(a2.tabs) != 3 || a2.active != 2 || a2.tabs[2].id != 3 {
		t.Fatalf("tabs=%d active=%d: want a third tab, id 3, made active", len(a2.tabs), a2.active)
	}
	tab := a2.tabs[2]
	if got, _ := filepath.EvalSymlinks(tab.cwd); got != dir {
		t.Errorf("new tab cwd=%q want %q", tab.cwd, dir)
	}
	for _, it := range tab.transcript {
		if it.kind == trUser {
			t.Errorf("a draft must not be sent: transcript=%+v", tab.transcript)
		}
	}
	if len(tab.inputHistory) != 0 {
		t.Errorf("an unsent draft must not enter the prompt history: %q", tab.inputHistory)
	}

	newA, _ = a2.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	if got := newA.(app).tabs[2].input.Value(); got != "triage ENG-42\n\nx" {
		t.Errorf("composer=%q: want the draft with typing appended at its end", got)
	}
}

func TestSubmitPromptMsg_IgnoresOtherTabs(t *testing.T) {
	m := newTestModel(t, newFakeProvider())
	before := len(m.transcript)
	m, cmd := runUpdate(t, m, submitPromptMsg{tabID: m.id + 1, text: "not mine"})
	if cmd != nil || len(m.transcript) != before {
		t.Errorf("a prompt for another tab must be ignored: cmd=%v transcript=%+v", cmd != nil, m.transcript)
	}
}

func TestDraftPromptMsg_IgnoresOtherTabs(t *testing.T) {
	m := newTestModel(t, newFakeProvider())
	m.input.SetValue("mine")
	m, _ = runUpdate(t, m, draftPromptMsg{tabID: m.id + 1, text: "not mine"})
	if got := m.input.Value(); got != "mine" {
		t.Errorf("a draft for another tab must leave the composer alone: %q", got)
	}
}

func TestApp_SessionsLoadedStaysOnOwningTab(t *testing.T) {
	a := testAppWithTwoTabs(t)

	newA, _ := a.Update(sessionsLoadedMsg{
		tabID:    a.tabs[0].id,
		sessions: []sessionEntry{{id: "A"}, {id: "B"}},
	})
	a2 := newA.(app)

	if a2.tabs[0].mode != modeSessionPicker {
		t.Errorf("tab 1 mode=%v want modeSessionPicker", a2.tabs[0].mode)
	}
	if a2.tabs[1].mode != modeInput {
		t.Errorf("tab 2 mode=%v want modeInput", a2.tabs[1].mode)
	}
}

func TestApp_HistoryLoadedStaysOnOwningTab(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs[0].sessionID = "shared"
	a.tabs[0].virtualSessionID = "vs-shared"
	a.tabs[1].sessionID = "shared"
	a.tabs[1].virtualSessionID = "vs-shared"
	a.tabs[1].history = []historyEntry{{kind: histUser, text: "keep"}}

	newA, _ := a.Update(historyLoadedMsg{
		tabID:            a.tabs[0].id,
		sessionID:        "shared",
		virtualSessionID: "vs-shared",
		transcript:       []transcriptItem{{kind: trUser, text: "owner-only"}},
		silent:           true,
	})
	a2 := newA.(app)

	if len(a2.tabs[0].history) != 1 || a2.tabs[0].history[0].text != "owner-only" {
		t.Errorf("tab 1 history=%+v want owner-only payload", a2.tabs[0].history)
	}
	if len(a2.tabs[1].history) != 1 || a2.tabs[1].history[0].text != "keep" {
		t.Errorf("tab 2 history=%+v want unchanged history", a2.tabs[1].history)
	}
}

func TestApp_ProviderInitLoadedStaysOnOwningTab(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs[0].providerSlashCmds = []providerSlashEntry{{Name: "one"}}
	a.tabs[1].providerSlashCmds = []providerSlashEntry{{Name: "two"}}

	newA, _ := a.Update(providerInitLoadedMsg{
		tabID:     a.tabs[0].id,
		slashCmds: []providerSlashEntry{{Name: "resume"}, {Name: "config"}},
	})
	a2 := newA.(app)

	if len(a2.tabs[0].providerSlashCmds) != 2 {
		t.Errorf("tab 1 slash cmds=%+v want updated entries", a2.tabs[0].providerSlashCmds)
	}
	if len(a2.tabs[1].providerSlashCmds) != 1 || a2.tabs[1].providerSlashCmds[0].Name != "two" {
		t.Errorf("tab 2 slash cmds=%+v want unchanged entries", a2.tabs[1].providerSlashCmds)
	}
}

func TestApp_CtrlZSuspendsAndRendersInlineBackgroundedMessage(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs[0].input.SetValue("inactive draft")
	a.tabs[1].input.SetValue("active draft")

	newA, cmd := a.Update(tea.KeyPressMsg{Code: 'z', Mod: tea.ModCtrl})
	a2, ok := newA.(app)
	if !ok {
		t.Fatalf("Update returned %T, want app", newA)
	}

	if cmd == nil {
		t.Fatal("Ctrl+Z must return tea.Suspend; got nil cmd")
	}
	if msg := cmd(); msg != (tea.SuspendMsg{}) {
		t.Errorf("cmd should yield tea.SuspendMsg{}, got %T %+v", msg, msg)
	}
	if !a2.suspending {
		t.Error("app.suspending must be true between Ctrl+Z and ResumeMsg")
	}

	// View while suspending must render *inline* (no altscreen), so
	// the message lands in the user's terminal scrollback once
	// bubbletea exits altscreen and SIGTSTP fires.
	view := a2.View()
	if view.AltScreen {
		t.Error("suspending View must have AltScreen=false to print to the host terminal")
	}
	if !strings.Contains(view.Content, "backgrounded") {
		t.Errorf("suspending View content=%q must mention 'backgrounded'", view.Content)
	}
	if !strings.Contains(view.Content, "fg") {
		t.Errorf("suspending View content=%q should hint at `fg` resume", view.Content)
	}

	// Neither tab's history should be touched — the message lives in
	// the shell, not in ask.
	for i, tb := range a2.tabs {
		if len(tb.history) != 0 {
			t.Errorf("tab %d history must stay empty; got %+v", i, tb.history)
		}
	}

	// The keypress must be consumed by the app, not forwarded to the
	// active tab's textarea — otherwise a stray 'z' would land in the
	// input on every suspend.
	active := a2.tabs[a2.active]
	inactive := a2.tabs[1-a2.active]
	if got := active.input.Value(); got != "active draft" {
		t.Errorf("active tab input mutated by Ctrl+Z: got %q want %q", got, "active draft")
	}
	if got := inactive.input.Value(); got != "inactive draft" {
		t.Errorf("inactive tab input mutated by Ctrl+Z: got %q want %q", got, "inactive draft")
	}
}

// Ctrl+Z must suspend even when the active tab is in a non-input mode
// (modal, picker, shell). We exercise the modal path here as a stand-in
// for "any non-input mode" — the dispatch happens at the app layer
// before mode-specific routing, so all of them share the same gate.
func TestApp_CtrlZSuspendsInModalMode(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs[a.active].mode = modeAskQuestion

	_, cmd := a.Update(tea.KeyPressMsg{Code: 'z', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("Ctrl+Z in modal mode must still return tea.Suspend")
	}
	if msg := cmd(); msg != (tea.SuspendMsg{}) {
		t.Errorf("cmd should yield tea.SuspendMsg{}, got %T", msg)
	}
}

// ResumeMsg (delivered by bubbletea after SIGCONT) must clear the
// suspending flag so the next View re-enters altscreen and renders
// the live TUI instead of the inline backgrounded message.
func TestApp_ResumeMsgClearsSuspendingAndReturnsToAltScreen(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.suspending = true

	newA, _ := a.Update(tea.ResumeMsg{})
	a2, ok := newA.(app)
	if !ok {
		t.Fatalf("Update returned %T, want app", newA)
	}
	if a2.suspending {
		t.Error("ResumeMsg must clear suspending")
	}
	view := a2.View()
	if !view.AltScreen {
		t.Error("post-resume View must re-enter altscreen")
	}
	if strings.Contains(view.Content, "backgrounded") {
		t.Errorf("post-resume View should not show backgrounded message; content=%q", view.Content)
	}
}

func TestApp_ViewPinsSidebarToRightOnIssuesScreen(t *testing.T) {
	a := testAppWithTwoTabs(t)
	active := enterIssuesScreen(t)
	active.id = a.tabs[a.active].id
	active.height = a.height
	a.tabs[a.active] = &active
	a.width = active.width
	a.height = active.height

	view := a.View()

	if got, want := renderedLineCount(view.Content), a.height; got != want {
		t.Fatalf("rendered line count=%d want app height=%d\n%s", got, want, view.Content)
	}
	if !strings.Contains(view.Content, "tabs") {
		t.Fatal("sidebar header missing from view")
	}
}

func TestApp_ViewPinsSidebarToRightDuringIssuesLoad(t *testing.T) {
	a := testAppWithTwoTabs(t)
	active := enterIssuesScreen(t)
	active.id = a.tabs[a.active].id
	active.height = a.height
	active.issues.loading = true
	active.issues.loadingMessage = "Reticulating splines..."
	a.tabs[a.active] = &active
	a.width = active.width
	a.height = active.height

	view := a.View()

	if got, want := renderedLineCount(view.Content), a.height; got != want {
		t.Fatalf("rendered line count=%d want app height=%d\n%s", got, want, view.Content)
	}
	if !strings.Contains(view.Content, "tabs") {
		t.Fatal("sidebar header missing from view")
	}
}

func TestApp_VirtualSessionMaterializedStaysOnOwningTab(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs[0].virtualSessionID = "vs-shared"
	a.tabs[0].testBusy = true
	a.tabs[1].virtualSessionID = "vs-shared"
	a.tabs[1].testBusy = true
	a.tabs[1].sessionID = "keep"

	newA, _ := a.Update(virtualSessionMaterializedMsg{
		tabID:           a.tabs[0].id,
		vsID:            "vs-shared",
		nativeSessionID: "owner-session",
		nativeCwd:       "/owner",
		transcript:      []transcriptItem{{kind: trUser, text: "translated"}},
	})
	a2 := newA.(app)

	if a2.tabs[0].sessionID != "owner-session" || a2.tabs[0].resumeCwd != "/owner" || a2.tabs[0].busy() {
		t.Errorf("tab 1 translate state=%+v want owner session applied and busy cleared", *a2.tabs[0])
	}
	if a2.tabs[1].sessionID != "keep" || !a2.tabs[1].busy() {
		t.Errorf("tab 2 state mutated unexpectedly: session=%q busy=%v", a2.tabs[1].sessionID, a2.tabs[1].busy())
	}
}

func TestCloseTab_QuittingVIDUsesSupplantedVS(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs = a.tabs[:1]
	a.active = 0

	a.tabs[0].virtualSessionID = "vs-workflow"
	a.tabs[0].workflowRun = &workflowRunState{
		supplanted: &workflowTabSnapshot{virtualSessionID: "vs-parent"},
	}

	newA, cmd := a.closeTab(a.tabs[0].id)
	if cmd == nil || cmd() != (tea.QuitMsg{}) {
		t.Fatal("expected QuitMsg")
	}
	a2 := newA.(app)
	if !a2.quitting || a2.quittingVID != "vs-parent" {
		t.Errorf("quittingVID wrong: %v %v", a2.quitting, a2.quittingVID)
	}
}

func TestCloseTab_QuittingVIDFallsBackToTabVS(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs = a.tabs[:1]
	a.active = 0

	a.tabs[0].virtualSessionID = "vs-tab"

	newA, cmd := a.closeTab(a.tabs[0].id)
	if cmd == nil || cmd() != (tea.QuitMsg{}) {
		t.Fatal("expected QuitMsg")
	}
	a2 := newA.(app)
	if !a2.quitting || a2.quittingVID != "vs-tab" {
		t.Errorf("quittingVID wrong: %v %v", a2.quitting, a2.quittingVID)
	}
}
