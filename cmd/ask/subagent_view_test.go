package main

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

func subMsg(m model, info subagentInfo, inner tea.Msg, proc *providerProc) subagentMsg {
	return subagentMsg{tabID: m.id, info: info, inner: inner, sessProc: proc}
}

func transcriptHas(items []transcriptItem, kind transcriptKind, text string) bool {
	for _, it := range items {
		if it.kind == kind && strings.Contains(it.text, text) {
			return true
		}
	}
	return false
}

// A sub-agent the tab sees start gets a row and a view that streams its
// whole conversation, starting with its task; when its run ends the tab's
// own transcript says how.
func TestSubagentView_StreamsFromStart(t *testing.T) {
	m := newTestModel(t, newFakeProvider())
	subProc := &providerProc{}
	info := subagentInfo{label: "db", description: "db scan", prompt: "scan the db layer", provider: "vertex", state: subagentRunning, started: time.Now()}

	m, _ = runUpdate(t, m, subMsg(m, info, nil, subProc))
	v := m.subagentView("db")
	if v == nil || v.child == nil {
		t.Fatal("a sub-agent seen from its start gets a view")
	}
	if c := v.child; c.subagentLink == nil || c.subagentLink.parentTabID != m.id || !transcriptHas(c.transcript, trUser, "scan the db layer") {
		t.Fatalf("the view opens with the task: %+v", c.transcript)
	}
	if len(m.runningSubagents()) != 1 || !v.child.busy() {
		t.Error("a running sub-agent counts as running, and its view as busy")
	}

	info.activity = "Reading store.go"
	m, _ = runUpdate(t, m, subMsg(m, info, assistantTextMsg{text: "looking at the store", proc: subProc}, subProc))
	if !transcriptHas(v.child.transcript, trAssistant, "looking at the store") {
		t.Errorf("the sub-agent's stream reaches its view: %+v", v.child.transcript)
	}
	if transcriptHas(m.transcript, trAssistant, "looking at the store") {
		t.Error("the sub-agent's stream stays out of the tab's own transcript")
	}
	if got := subagentRowText(m.subagentView("db").info); got != "db · Reading store.go" {
		t.Errorf("row text = %q", got)
	}

	info.state, info.ended, info.calls = subagentFinished, info.started.Add(75*time.Second), 9
	m, _ = runUpdate(t, m, subMsg(m, info, nil, subProc))
	if !transcriptHas(m.transcript, trPrerendered, "✓ finished · sub-agent db · 1m15s · 9 tool calls") {
		t.Errorf("the tab notes the run's end: %+v", m.transcript)
	}
	if v.child.busy() || len(m.runningSubagents()) != 0 {
		t.Error("a finished sub-agent is not running")
	}

	m, _ = runUpdate(t, m, subagentNoteMsg{tabID: m.id, text: "db → parent: which schema?"})
	if !transcriptHas(m.transcript, trPrerendered, "db → parent: which schema?") {
		t.Error("a message between agents shows in the tab")
	}

	other := subagentMsg{tabID: m.id + 1, info: subagentInfo{label: "elsewhere", state: subagentRunning}}
	if m2, _ := runUpdate(t, m, other); m2.subagentView("elsewhere") != nil {
		t.Error("another tab's sub-agent is not this tab's")
	}
}

// While a view is open the keys, mouse, and paste go to it; Esc returns
// to the tab's chat. What the user types is shown in the view and sent to
// the sub-agent through the parent tab; Ctrl+C stops it after the confirm.
func TestSubagentView_InputRoutesToTheSubagent(t *testing.T) {
	m := newTestModel(t, newFakeProvider())
	subProc := &providerProc{}
	info := subagentInfo{label: "api", prompt: "review the api", state: subagentRunning}
	m, _ = runUpdate(t, m, subMsg(m, info, nil, subProc))
	m, _ = m.openSubagent("api")
	if m.viewingChild() == nil {
		t.Fatal("openSubagent shows the view")
	}

	for _, r := range "hi" {
		m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if got := m.viewingChild().input.Value(); got != "hi" {
		t.Fatalf("typing goes to the view: %q (tab input %q)", got, m.input.Value())
	}
	if m.input.Value() != "" {
		t.Error("typing in the view leaves the tab's input alone")
	}
	m, cmd := runUpdate(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	send := findMsg[subagentUserSendMsg](t, cmd)
	if send.tabID != m.id || send.label != "api" || send.text != "hi" {
		t.Fatalf("Enter sends the line to the sub-agent through the tab: %+v", send)
	}
	if c := m.viewingChild(); !transcriptHas(c.transcript, trUserQueued, "hi") && !transcriptHas(c.transcript, trUser, "hi") {
		t.Errorf("the view shows what the user sent: %+v", c.transcript)
	}

	m, _ = runUpdate(t, m, tea.KeyPressMsg{Mod: tea.ModCtrl, Code: 'c'})
	if !m.viewingChild().cancelTurnConfirming {
		t.Fatal("Ctrl+C on a running sub-agent asks first")
	}
	m, cmd = runUpdate(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if stop := findMsg[subagentStopMsg](t, cmd); stop.label != "api" || stop.tabID != m.id {
		t.Fatalf("confirming stops the sub-agent: %+v", stop)
	}

	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.viewingSubagent != "" || m.viewingChild() != nil {
		t.Error("Esc returns to the tab's chat")
	}
	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if m.input.Value() != "x" {
		t.Errorf("with the view closed, typing is the tab's: %q", m.input.Value())
	}

	// A view never records itself as a resumable session of its own.
	c := m.subagentView("api").child
	updateChild(c, providerDoneMsg{res: providerResult{SessionID: "sub-session"}, proc: subProc})
	if c.sessionID != "" || c.virtualSessionID != "" {
		t.Errorf("a sub-agent's view keeps no session of its own: %q %q", c.sessionID, c.virtualSessionID)
	}
}

// A resumed tab lists the sub-agents its session had; opening one that was
// not live reads its transcript from disk into a fresh view.
func TestSubagentView_RestoredOpensFromDisk(t *testing.T) {
	m := newTestModel(t, newFakeProvider())
	m.sessionID = "S-1"
	m, _ = runUpdate(t, m, historyLoadedMsg{tabID: m.id, sessionID: "S-1", silent: true, subagents: []subagentRecord{
		{Label: "store", Prompt: "map the store", Provider: "vertex", SessionID: "sub-1", State: subagentFinished},
		{Label: "ghost", Prompt: "x", Provider: "vertex", SessionID: "sub-2", State: subagentRunning},
	}})
	if len(m.subagents) != 2 || m.subagentView("ghost").info.state != subagentInterrupted {
		t.Fatalf("restored rows = %+v", m.subagents)
	}
	m, cmd := m.openSubagent("store")
	v := m.subagentView("store")
	if v.child == nil || !v.loading || cmd == nil {
		t.Fatal("opening a restored sub-agent builds its view and reads its transcript")
	}
	loaded := findMsg[subagentTranscriptLoadedMsg](t, cmd)
	if loaded.label != "store" {
		t.Fatalf("load for %q", loaded.label)
	}
	loaded.err = nil
	loaded.items = []transcriptItem{{kind: trUser, text: "map the store"}, {kind: trAssistant, text: "the store is in pkg/engine"}}
	m, _ = runUpdate(t, m, loaded)
	if v.loading || !transcriptHas(v.child.transcript, trAssistant, "the store is in pkg/engine") {
		t.Errorf("the stored transcript fills the view: %+v", v.child.transcript)
	}

	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	m.clearSubagents()
	if len(m.subagents) != 0 || m.viewingSubagent != "" {
		t.Error("clearSubagents forgets them")
	}
}

// A card lists every sub-agent when they fit, else the running ones and the
// latest to end; the rows grow the card, clicks on them open their views,
// and the focused list's cursor steps through them.
func TestSidebar_SubagentRows(t *testing.T) {
	a := newSidebarTestApp(t, 2)
	now := time.Now()
	t0 := a.tabs[0]
	for i, st := range []subagentState{subagentFinished, subagentRunning, subagentFinished, subagentFailed, subagentRunning, subagentStopped} {
		t0.subagents = append(t0.subagents, &subagentView{info: subagentInfo{
			label: string(rune('a' + i)), state: st, ended: now.Add(time.Duration(i) * time.Minute),
		}})
	}
	rows, more := t0.sidebarSubagentRows()
	var labels []string
	for _, r := range rows {
		labels = append(labels, r.label)
	}
	if strings.Join(labels, ",") != "b,e,f" || more != 3 {
		t.Fatalf("rows = %v more = %d, want the running ones and the latest to end", labels, more)
	}
	if h := a.sidebarCardHeightAt(0); h != sidebarCardHeight+4 {
		t.Errorf("card height = %d, want the fixed rows plus three sub-agents and the more row", h)
	}
	if h := a.sidebarCardHeightAt(1); h != sidebarCardHeight {
		t.Errorf("a card without sub-agents keeps its height: %d", h)
	}
	if got := len(a.sidebarCardLines(0, 40)); got != a.sidebarCardHeightAt(0) {
		t.Errorf("card lines = %d, want %d", got, a.sidebarCardHeightAt(0))
	}

	firstRow := sidebarHeaderHeight + sidebarCardHeight - 1
	if idx, label, _ := a.sidebarEntryAt(firstRow); idx != 0 || label != "b" {
		t.Errorf("first sub-agent row maps to %d %q", idx, label)
	}
	if idx, label, more := a.sidebarEntryAt(firstRow + 3); idx != 0 || label != "" || !more {
		t.Errorf("the more row maps to %d %q %v", idx, label, more)
	}
	if idx := a.sidebarCardAt(sidebarHeaderHeight + a.sidebarCardHeightAt(0)); idx != 1 {
		t.Errorf("the next card starts after the rows: %d", idx)
	}

	a.sidebarFocus = true
	step := func(code rune) {
		t.Helper()
		nm, _, handled := a.handleSidebarKey(tea.KeyPressMsg{Code: code})
		if !handled {
			t.Fatal("the focused list handles arrows")
		}
		a = nm.(app)
	}
	step(tea.KeyDown)
	if a.active != 0 || a.tabs[0].viewingSubagent != "b" {
		t.Fatalf("Down from a card enters its first sub-agent row: active=%d viewing=%q", a.active, a.tabs[0].viewingSubagent)
	}
	step(tea.KeyDown)
	step(tea.KeyDown)
	step(tea.KeyDown)
	if a.active != 1 || a.tabs[0].viewingSubagent != "" {
		t.Errorf("past the last row comes the next card, and the left tab shows its chat: active=%d viewing=%q", a.active, a.tabs[0].viewingSubagent)
	}
	step(tea.KeyUp)
	if a.active != 0 || a.tabs[0].viewingSubagent != "f" {
		t.Errorf("Up returns to the last row: active=%d viewing=%q", a.active, a.tabs[0].viewingSubagent)
	}
}

// /jobs lists every sub-agent and the tab's live shell jobs; Enter opens a
// sub-agent's view, k stops a running one, Esc closes.
func TestJobsPanel(t *testing.T) {
	m := newTestModel(t, newFakeProvider())
	m.subagents = []*subagentView{
		{info: subagentInfo{label: "api", state: subagentRunning}},
		{info: subagentInfo{label: "old", state: subagentFinished}},
	}
	now := time.Now()
	m.bgTasks = map[string]bgTask{
		"job-2": {id: "job-2", command: "make watch", started: now},
		"job-1": {id: "job-1", description: "Run the dev server", command: "npm run dev", started: now.Add(-time.Minute)},
	}
	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: '/', Text: "/"})
	m.input.SetValue("/jobs")
	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.jobsPanel == nil {
		t.Fatal("/jobs opens the panel")
	}
	var order []string
	for _, it := range m.jobsPanelItems() {
		order = append(order, it.label+it.job.id)
	}
	if strings.Join(order, ",") != "api,old,job-1,job-2" {
		t.Fatalf("items = %v", order)
	}
	_, cmd := runUpdate(t, m, tea.KeyPressMsg{Code: 'k', Text: "k"})
	if stop := findMsg[subagentStopMsg](t, cmd); stop.label != "api" {
		t.Errorf("k stops the running sub-agent: %+v", stop)
	}
	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if _, cmd := runUpdate(t, m, tea.KeyPressMsg{Code: 'k', Text: "k"}); cmd != nil {
		t.Error("a finished sub-agent has nothing to stop")
	}
	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.jobsPanel != nil || m.viewingSubagent != "old" {
		t.Errorf("Enter opens the sub-agent's view: panel=%v viewing=%q", m.jobsPanel != nil, m.viewingSubagent)
	}
	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	m = m.openJobsPanel()
	m, _ = runUpdate(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.jobsPanel != nil {
		t.Error("Esc closes the panel")
	}
}

// A sub-agent's view names itself in the status row, and a tab with
// sub-agents at work says how many.
func TestSubagentView_StatusRow(t *testing.T) {
	m := newTestModel(t, newFakeProvider())
	start := time.Now().Add(-90 * time.Second)
	m, _ = runUpdate(t, m, subMsg(m, subagentInfo{label: "db", agent: "auditor", state: subagentRunning, started: start, calls: 4, prompt: "p"}, nil, &providerProc{}))
	c := m.subagentView("db").child
	got := c.subagentChipLabel()
	if !strings.HasPrefix(got, "[sub-agent db (auditor): running · 1m3") || !strings.Contains(got, "4 tool calls") || c.statusChipHeight() != 1 {
		t.Errorf("view chip = %q", got)
	}
	if m.subagentChipLabel() != "" || m.statusChipHeight() != 1 {
		t.Error("the tab's own row counts its running sub-agents, without a view banner")
	}
}

// findMsg runs cmd (and the batches it returns) and returns the first
// message of type T.
func findMsg[T any](t *testing.T, cmd tea.Cmd) T {
	t.Helper()
	var zero T
	var walk func(tea.Cmd) (T, bool)
	walk = func(c tea.Cmd) (T, bool) {
		if c == nil {
			return zero, false
		}
		switch v := c().(type) {
		case T:
			return v, true
		case tea.BatchMsg:
			for _, sub := range v {
				if got, ok := walk(sub); ok {
					return got, true
				}
			}
		}
		return zero, false
	}
	got, ok := walk(cmd)
	if !ok {
		t.Fatalf("no %T among the command's messages", zero)
	}
	return got
}
