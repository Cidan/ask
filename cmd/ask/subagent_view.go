package main

// The tab side of sub-agents (subagents.go owns the runtime). A tab keeps
// one subagentView per sub-agent of its session, in start order, fed by the
// subagentMsg stream: what each one is doing for the sidebar rows and the
// task block, and its own view — a chat model the tab holds, linked to the
// sub-agent (subagentLink) instead of to a session of its own. While the
// user has one open (viewingSubagent), the tab's body shows that view, and
// keys, mouse, and paste go to it; Esc returns to the tab's own chat. A
// view streams its sub-agent live from the first turn when the tab saw it
// start, and is read from disk when the user opens one that was not.

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
)

// subagentLink makes a model a sub-agent's view inside its parent tab.
type subagentLink struct {
	parentTabID int
	label       string
	info        subagentInfo
}

type subagentView struct {
	info  subagentInfo
	child *model
	// loading is set while the sub-agent's stored transcript is read.
	loading bool
}

// subagentUserSendMsg is the user's message to a sub-agent, typed in its
// view; the parent tab delivers it through its session.
type subagentUserSendMsg struct {
	tabID       int
	label       string
	text        string
	attachments []pendingAttachment
}

// subagentStopMsg asks the parent tab to stop a sub-agent.
type subagentStopMsg struct {
	tabID int
	label string
}

type subagentSendFailedMsg struct {
	tabID int
	label string
	err   error
}

type subagentTranscriptLoadedMsg struct {
	tabID int
	label string
	items []transcriptItem
	err   error
}

// subagentInboundMsg shows, in a sub-agent's view, a message the sub-agent
// received from the parent agent or from another sub-agent.
type subagentInboundMsg struct {
	from string
	text string
}

// subagentChildSeq numbers the views' model ids below every tab's.
var subagentChildSeq atomic.Int64

func (m *model) subagentView(label string) *subagentView {
	for _, v := range m.subagents {
		if v.info.label == label {
			return v
		}
	}
	return nil
}

// viewingChild is the sub-agent view the body shows, or nil.
func (m *model) viewingChild() *model {
	if m.viewingSubagent == "" {
		return nil
	}
	if v := m.subagentView(m.viewingSubagent); v != nil {
		return v.child
	}
	return nil
}

// runningSubagents is the tab's sub-agents that are working, in start order.
func (m *model) runningSubagents() []subagentInfo {
	var out []subagentInfo
	for _, v := range m.subagents {
		if v.info.running() {
			out = append(out, v.info)
		}
	}
	return out
}

// newSubagentChild builds the view of one of m's sub-agents.
func newSubagentChild(m *model, info subagentInfo) *model {
	cfg, _ := loadConfig()
	c, err := newTab(int(-subagentChildSeq.Add(1)), cfg)
	if err != nil {
		debugLog("sub-agent view %s: %v", info.label, err)
		return nil
	}
	c.cwd = m.cwd
	if p := providerByID(info.provider); p != nil {
		c.provider = p
	}
	c.providerModel = info.model
	if info.effort != "" {
		c.providerEffort = info.effort
	}
	c.tabTitle = info.label
	c.toast = m.toast
	c.subagentLink = &subagentLink{parentTabID: m.id, label: info.label, info: info}
	c.input.Placeholder = "send a message to sub-agent " + info.label + " · press esc for main chat"
	sized, _ := c.Update(tea.WindowSizeMsg{Width: m.width, Height: m.height})
	*c = sized.(model)
	return c
}

// openSubagent shows label's view in the body, building it and reading the
// stored transcript when the tab never streamed it.
func (m model) openSubagent(label string) (model, tea.Cmd) {
	v := m.subagentView(label)
	if v == nil {
		return m, nil
	}
	m.viewingSubagent = label
	m.invalidateFrame()
	if v.child != nil {
		return m, nil
	}
	v.child = newSubagentChild(&m, v.info)
	if v.child == nil || v.info.sessionID == "" {
		return m, nil
	}
	v.loading = true
	tabID, provider, sessionID := m.id, v.info.provider, v.info.sessionID
	return m, func() tea.Msg {
		items, err := (&agentSessionStore{provider: provider}).loadTranscript(sessionID)
		prepareTranscriptImages(items)
		return subagentTranscriptLoadedMsg{tabID: tabID, label: label, items: items, err: err}
	}
}

// closeSubagentView returns the body to the tab's own chat.
func (m *model) closeSubagentView() {
	m.viewingSubagent = ""
	m.invalidateFrame()
}

func (m *model) invalidateFrame() {
	m.lastContentFP = ""
	if m.fc != nil {
		m.fc.vpFP = ""
		m.fc.vbFP = ""
	}
}

// clearSubagents forgets the tab's sub-agents: its session now holds a
// different conversation.
func (m *model) clearSubagents() {
	m.subagents = nil
	m.viewingSubagent = ""
}

// restoreSubagents shows the sub-agents a resumed session had.
func (m *model) restoreSubagents(recs []subagentRecord) {
	m.clearSubagents()
	for _, rec := range recs {
		m.subagents = append(m.subagents, &subagentView{info: subagentInfoFromRecord(rec)})
	}
}

// updateChild runs msg through child and stores the result.
func updateChild(child *model, msg tea.Msg) tea.Cmd {
	nm, cmd := child.Update(msg)
	if mm, ok := nm.(model); ok {
		*child = mm
	}
	return cmd
}

// forwardToChildren hands msg to every sub-agent view: the size and the
// spinner frames, which each view needs whether it is open or not.
func (m *model) forwardToChildren(msg tea.Msg) tea.Cmd {
	var cmds []tea.Cmd
	for _, v := range m.subagents {
		if v.child != nil {
			cmds = append(cmds, updateChild(v.child, msg))
		}
	}
	return tea.Batch(cmds...)
}

// routeSubagents handles the messages that belong to the tab's sub-agents,
// and the input the open view owns. handled=false leaves msg to the tab.
func (m model) routeSubagents(msg tea.Msg) (model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case subagentMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil, true
		}
		nm, cmd := m.applySubagentMsg(msg)
		return nm, cmd, true
	case subagentNoteMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil, true
		}
		m.appendHistory(outputStyle.Render(dimStyle.Render("› " + msg.text)))
		return m, nil, true
	case subagentUserSendMsg:
		if msg.tabID != m.id {
			return m, nil, true
		}
		return m, m.deliverUserToSubagent(msg), true
	case subagentStopMsg:
		if msg.tabID != m.id {
			return m, nil, true
		}
		tabID, label := m.id, msg.label
		return m, func() tea.Msg {
			if sess := globalCoordinator.GetSession(tabID); sess != nil && sess.subagents != nil {
				if a := sess.subagents.get(label); a != nil {
					a.stop()
				}
			}
			return nil
		}, true
	case subagentSendFailedMsg:
		if msg.tabID != m.id {
			return m, nil, true
		}
		if v := m.subagentView(msg.label); v != nil && v.child != nil {
			v.child.appendHistory(outputStyle.Render(errStyle.Render("failed to deliver message: " + msg.err.Error())))
		}
		return m, nil, true
	case subagentTranscriptLoadedMsg:
		if msg.tabID != m.id {
			return m, nil, true
		}
		v := m.subagentView(msg.label)
		if v == nil || v.child == nil {
			return m, nil, true
		}
		v.loading = false
		c := v.child
		if msg.err != nil {
			c.appendHistory(outputStyle.Render(errStyle.Render("failed to read sub-agent transcript: " + msg.err.Error())))
			return m, nil, true
		}
		c.transcript = append(msg.items, c.transcript...)
		c.placeTranscriptImages()
		c.responseActive = false
		c.projectHistory()
		c.layout()
		c.chat.GotoBottom()
		return m, nil, true
	case subagentInboundMsg:
		if m.subagentLink != nil {
			m.appendUser("message from " + msg.from + ":\n\n" + msg.text)
		}
		return m, nil, true
	case statusRevertMsg:
		for _, v := range m.subagents {
			if v.child != nil && v.child.id == msg.tabID {
				return m, updateChild(v.child, msg), true
			}
		}
		return m, nil, false
	}
	child := m.viewingChild()
	if child == nil || m.modalOpen() {
		return m, nil, false
	}
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if msg.Mod == 0 && msg.Code == tea.KeyEsc && child.mode == modeInput && !child.modalOpen() &&
			!child.cancelTurnConfirming && !child.shellMode {
			m.closeSubagentView()
			return m, nil, true
		}
		return m, updateChild(child, msg), true
	case tea.MouseClickMsg, tea.MouseMotionMsg, tea.MouseReleaseMsg, tea.MouseWheelMsg, tea.PasteMsg, imagePastedMsg:
		return m, updateChild(child, msg), true
	}
	return m, nil, false
}

// applySubagentMsg folds one sub-agent's state into the tab and hands its
// stream to its view.
func (m model) applySubagentMsg(msg subagentMsg) (model, tea.Cmd) {
	v := m.subagentView(msg.info.label)
	if v == nil {
		v = &subagentView{info: msg.info}
		m.subagents = append(m.subagents, v)
		// Seen from its start: the view streams the whole conversation,
		// beginning with the task it was given.
		if msg.info.running() && msg.inner == nil {
			if v.child = newSubagentChild(&m, msg.info); v.child != nil {
				v.child.appendUser(msg.info.prompt)
			}
		}
	}
	prev := v.info
	v.info = msg.info
	var cmd tea.Cmd
	if c := v.child; c != nil {
		c.subagentLink.info = msg.info
		c.providerModel = msg.info.model
		if msg.info.effort != "" {
			c.providerEffort = msg.info.effort
		}
		if msg.sessProc != nil {
			c.proc = msg.sessProc
		}
		if msg.inner != nil {
			cmd = updateChild(c, msg.inner)
		}
	}
	if prev.running() && !msg.info.running() {
		m.appendHistory(outputStyle.Render(dimStyle.Render(subagentSettledLine(msg.info))))
	}
	return m, cmd
}

// subagentSettledLine is the tab's note that a sub-agent's run ended.
func subagentSettledLine(i subagentInfo) string {
	took := ""
	if !i.started.IsZero() && !i.ended.IsZero() {
		took = " · " + watcherDuration(i.ended.Sub(i.started))
	}
	calls := " · " + toolCallsText(i.calls)
	switch i.state {
	case subagentFinished:
		return "✓ finished · sub-agent " + i.label + took + calls
	case subagentFailed:
		return "✗ failed · sub-agent " + i.label + took + calls
	case subagentStopped:
		return "● stopped · sub-agent " + i.label + took
	default:
		return "● " + string(i.state) + " · sub-agent " + i.label
	}
}

// toolCallsText counts tool calls: "1 tool call", "4 tool calls".
func toolCallsText(n int) string {
	if n == 1 {
		return "1 tool call"
	}
	return fmt.Sprintf("%d tool calls", n)
}

// deliverUserToSubagent hands the user's message to the sub-agent through
// the tab's session, starting the session when the tab has none live (a
// resumed tab whose first message is this one).
func (m model) deliverUserToSubagent(msg subagentUserSendMsg) tea.Cmd {
	tabID, p, args := m.id, m.provider, m.sessionArgs()
	return func() tea.Msg {
		sess, err := globalCoordinator.EnsureSession(tabID, p, args)
		if err == nil && sess.subagents == nil {
			err = errors.New("sub-agents are unavailable in the session for this tab")
		}
		if err == nil {
			var files = attachmentFileParts(msg.attachments)
			err = sess.subagents.userSend(msg.label, msg.text, files)
		}
		if err != nil {
			return subagentSendFailedMsg{tabID: tabID, label: msg.label, err: err}
		}
		return nil
	}
}

// sendToSubagent is a sub-agent view's submit: the line shows in the view
// as the user's, and goes to the sub-agent through the parent tab.
func (m model) sendToSubagent(line string) (tea.Model, tea.Cmd) {
	images := (&m).sentImages()
	(&m).clearSelection()
	if m.busy() {
		m.appendUserQueued(line, images...)
	} else {
		m.responseActive = false
		m.appendUser(line, images...)
	}
	link := *m.subagentLink
	pending := append([]pendingAttachment(nil), m.pending...)
	m.pending = nil
	send := func() tea.Msg {
		return subagentUserSendMsg{tabID: link.parentTabID, label: link.label, text: line, attachments: pending}
	}
	return m, tea.Batch(send, m.spinner.Tick)
}

// stopSubagentCmd is a sub-agent view's cancel: the parent tab stops it.
func (m model) stopSubagentCmd() tea.Cmd {
	link := *m.subagentLink
	return func() tea.Msg { return subagentStopMsg{tabID: link.parentTabID, label: link.label} }
}

// subagentChipLabel is a sub-agent view's status row: which sub-agent it
// is, of which tab, and where Esc goes.
func (m model) subagentChipLabel() string {
	l := m.subagentLink
	if l == nil {
		return ""
	}
	parts := "sub-agent " + l.label
	if l.info.agent != "" {
		parts += " (" + l.info.agent + ")"
	}
	parts += ": " + string(l.info.state)
	if !l.info.started.IsZero() {
		end := time.Now()
		if !l.info.running() && !l.info.ended.IsZero() {
			end = l.info.ended
		}
		parts += " · " + watcherDuration(end.Sub(l.info.started))
	}
	parts += " · " + toolCallsText(l.info.calls)
	return "[" + parts + "] · esc for main chat"
}

// subagentRowText is one sub-agent's line as the task block and the
// sidebar show it: its label and what it is doing, or how it ended.
func subagentRowText(i subagentInfo) string {
	if i.running() {
		return i.label + " · " + nonEmpty(i.activity, nonEmpty(i.description, "starting"))
	}
	return i.label + " · " + string(i.state)
}

// subagentGlyph is the state mark of a sub-agent row.
func subagentGlyph(i subagentInfo) string {
	switch i.state {
	case subagentRunning:
		return "●"
	case subagentFinished:
		return "✓"
	case subagentFailed:
		return "✗"
	default:
		return "›"
	}
}
