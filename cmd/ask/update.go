package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/cursor"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/Cidan/ask/pkg/engine"
)

func (m model) Init() tea.Cmd {
	debugLog("Init provider=%s", m.provider.ID())
	// Skip ProbeInit when ask's cwd isn't a valid project root: it
	// would discover skills and slash commands relative to a subdir or
	// worktree. Startup itself stays silent — the user only sees the
	// chat-facing error when they type their first command.
	if invalid := validateAskCwd(m.cwd); invalid.Msg != "" {
		return cursor.Blink
	}
	cmds := []tea.Cmd{m.provider.ProbeInit(m.sessionArgs()), cursor.Blink}
	// `ask resume <vid>` pre-seeds m.virtualSessionID before the program
	// runs. Once Init fires we kick off the same resume the picker uses;
	// gating on empty m.sessionID keeps later Inits (Ctrl+T new tabs that
	// inherit a fresh state) from re-replaying.
	if m.virtualSessionID != "" && m.sessionID == "" {
		cmds = append(cmds, startupResumeCmd(m.id, m.virtualSessionID))
	}
	return tea.Batch(cmds...)
}

// startupResumeCmd returns a tea.Cmd that emits a startupResumeMsg
// targeted at tabID. Used by Init when `ask resume` seeded a vsID so the
// resume runs on the bubbletea event loop — model mutations inside
// resumeVirtualSession (history reset, busy flag, etc.) only land
// reliably when applied through Update.
func startupResumeCmd(tabID int, vsID string) tea.Cmd {
	return func() tea.Msg {
		return startupResumeMsg{tabID: tabID, vsID: vsID}
	}
}

func (m model) Update(msg tea.Msg) (newModel tea.Model, cmd tea.Cmd) {
	if debugOn {
		defer debugTrace(fmt.Sprintf("Update[%T]", msg), time.Now())
	}
	defer func() {
		if mm, ok := newModel.(model); ok {
			(&mm).layout()
			newModel = mm
		}
	}()
	defer func() {
		mm, ok := newModel.(model)
		if !ok || len(mm.pendingModals) == 0 || mm.modalOpen() {
			return
		}
		next := mm.pendingModals[0]
		mm.pendingModals = mm.pendingModals[1:]
		opened, openCmd := mm.Update(next)
		newModel = opened
		cmd = tea.Batch(cmd, openCmd)
	}()
	switch msg := msg.(type) {
	case issueLoadingTickMsg:
		// High-fps loader animation. Drop ticks aimed at a different
		// tab so a background tab's loader can't burn cycles on the
		// foreground. When loading flips false (first chunk arrival
		// or error dismissal) we stop scheduling further ticks; the
		// in-flight one is silently absorbed here.
		if msg.tabID != m.id {
			return m, nil
		}
		s := m.issueStateForScreen(msg.screen)
		if s == nil || !s.loading {
			return m, nil
		}
		s.loadingFrame++
		return m, issueLoadingTickCmd(m.id, msg.screen)

	case issuePageLoadedMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		s := m.issueStateForScreen(msg.screen)
		if s == nil {
			return m, nil
		}
		// Stale-gen drop: the user changed the query while this fetch
		// was in flight. Silently discard so the new query's data
		// can't be polluted by the old one.
		if msg.gen != s.queryGen {
			return m, nil
		}
		// requestedCursor=="" is the first-chunk sentinel; reading
		// it (not msg.page) means error paths still clear loading.
		isFirstChunk := msg.requestedCursor == ""
		if isFirstChunk {
			s.loading = false
		}
		if msg.err != nil {
			debugLog("%s page load (cursor=%q) err: %v", s.titleLower(), msg.requestedCursor, msg.err)
			// First-chunk error shows the modal; subsequent-chunk
			// errors are best-effort and just clear the fetching
			// marker so a retry can happen on the next scroll trigger
			// (or via Ctrl+R for a clean restart).
			if isFirstChunk {
				s.loadErr = msg.err
			}
			// Kanban tracks per-column fetching flags so a retry
			// can fire on the next scroll trigger.
			if kv, ok := s.view.(*kanbanIssueView); ok {
				if idx := kv.columnByQueryFingerprint(s, s.queryFingerprint(msg.query)); idx >= 0 {
					kv.columns[idx].fetching = false
				}
			}
			return m, nil
		}
		// No s.loadErr reset here: every new load clears it when it is
		// dispatched, so an error still set came from another column of
		// this same load, and it keeps the screen until dismissed or
		// retried.
		issues := append([]issue(nil), msg.page.Issues...)
		chunk := issuePageChunk{
			cursor:     msg.requestedCursor,
			nextCursor: msg.page.NextCursor,
			hasMore:    msg.page.HasMore,
			issues:     issues,
		}
		s.appendChunk(msg.query, chunk)
		// Kanban owns col.loaded / col.nextCursor / col.fetching as
		// per-column local state. The cache append above keeps a
		// view rebuild (Ctrl+R, search-box close) able to re-stitch
		// columns from the cache without re-fetching.
		if kv, ok := s.view.(*kanbanIssueView); ok {
			fp := s.queryFingerprint(msg.query)
			idx := kv.columnByQueryFingerprint(s, fp)
			if idx >= 0 {
				col := &kv.columns[idx]
				col.loaded = append(col.loaded, issues...)
				col.nextCursor = msg.page.NextCursor
				col.hasMore = msg.page.HasMore
				col.fetching = false
				if idx == kv.selColIdx {
					return m, kv.maybeFetchToFillViewport(s)
				}
			}
		}
		return m, nil

	case issueMoveDoneMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		if msg.err == nil {
			return m, nil
		}
		s := m.issueStateForScreen(msg.screen)
		if s == nil {
			return m, nil
		}
		kv, ok := s.view.(*kanbanIssueView)
		if !ok {
			return m, m.toast.show(s.titleLower() + ": move failed: " + msg.err.Error())
		}
		// Defensive rollback: locate the issue by number rather than
		// blindly indexing the target column. A reload between drop
		// and rollback wipes the cache + columns; in that case the
		// issue is no longer at the head of the target slice (or is
		// missing entirely) and we silently drop the rollback rather
		// than corrupting freshly-fetched state.
		if msg.targetColIdx >= 0 && msg.targetColIdx < len(kv.columns) {
			tcol := &kv.columns[msg.targetColIdx]
			for i := range tcol.loaded {
				if tcol.loaded[i].number == msg.issueNumber {
					tcol.loaded = append(tcol.loaded[:i], tcol.loaded[i+1:]...)
					break
				}
			}
			s.removeIssueFromCache(tcol.spec.Query, msg.issueNumber)
		}
		if msg.originColIdx >= 0 && msg.originColIdx < len(kv.columns) {
			ocol := &kv.columns[msg.originColIdx]
			alreadyPresent := false
			for _, it := range ocol.loaded {
				if it.number == msg.issueNumber {
					alreadyPresent = true
					break
				}
			}
			if !alreadyPresent {
				row := msg.originRowIdx
				if row < 0 {
					row = 0
				}
				if row > len(ocol.loaded) {
					row = len(ocol.loaded)
				}
				ocol.loaded = append(ocol.loaded[:row],
					append([]issue{msg.originSnap}, ocol.loaded[row:]...)...)
				s.insertIssueIntoCache(ocol.spec.Query, msg.originSnap, row)
			}
		}
		kv.clampSelection()
		return m, m.toast.show(s.titleLower() + ": move failed: " + msg.err.Error())

	case issueDetailLoadedMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		s := m.issueStateForScreen(msg.screen)
		if s == nil {
			return m, nil
		}
		s.finishIssueHydration(msg.number)
		if msg.err != nil {
			if dv, ok := s.view.(*issueDetailView); ok && dv.issue.number == msg.number {
				return m, m.toast.show("could not load " + s.titleLower() + " details: " + msg.err.Error())
			}
			return m, nil
		}
		s.replaceIssueSnapshots(msg.item)
		return m, nil

	case issueMergeCheckDoneMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		s := m.issueStateForScreen(msg.screen)
		if s == nil || !s.loading {
			return m, nil
		}
		s.loading = false
		if msg.err != nil {
			return m, m.toast.show("merge check failed: " + msg.err.Error())
		}
		if !msg.state.canMerge {
			reason := msg.state.reason
			if reason == "" {
				reason = "merge refused"
			}
			return m, m.toast.show(reason)
		}
		m.mergePRConfirming = true
		m.mergePRChoice = 0
		m.mergePRItem = msg.item
		m.mergePRReason = msg.state.reason
		return m, nil

	case issueMergeDoneMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		s := m.issueStateForScreen(msg.screen)
		if s == nil || !s.loading {
			return m, nil
		}
		s.loading = false
		if msg.err != nil {
			return m, m.toast.show("merge failed: " + msg.err.Error())
		}
		s.view = issueViewLayers[0].builder(s)
		reload := s.reloadCurrentQuery()
		toast := m.toast.show(fmt.Sprintf("%s #%d merged", s.mergeLabel(), msg.item.number))
		if reload != nil && toast != nil {
			return m, tea.Batch(reload, toast)
		}
		if reload != nil {
			return m, reload
		}
		return m, toast

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.input.SetWidth(msg.Width - 5)
		// We don't pre-walk m.history clearing rendered fields any
		// more — the chatView re-wraps lazily as entries enter the
		// visible window, so a 5000-entry resize stays fast even
		// before the first scroll. The wrap cache invalidates via
		// wrappedFor != width inside ensureEntryWrapped, which also
		// owns rebuilding m.renderer at the new width.
		m.lastContentFP = ""
		if isIssueScreen(m.screen) {
			s := m.activeIssueState()
			if s == nil {
				return m, nil
			}
			width := msg.Width
			height := msg.Height
			if width <= 0 {
				width = 80
			}
			if height <= 0 {
				height = 24
			}
			contentW := max(20, width-issueScreenIndent-1)
			contentH := max(4, height-issueScreenChromeHeight(s))
			s.view.resize(contentW, contentH)
			if kv, ok := s.view.(*kanbanIssueView); ok {
				return m, kv.maybeFetchToFillViewport(s)
			}
		}
		return m, nil

	case spinner.TickMsg:
		if !m.busy() {
			return m, nil
		}
		m.updateEQ()
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case streamStatusMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.statusRevertSeq++
		wasIdle := m.status == "" && !m.testBusy
		m.testBusy = true
		m.status = msg.status
		var cmds []tea.Cmd
		if wasIdle {
			cmds = append(cmds, m.spinner.Tick)
		}
		if len(cmds) == 0 {
			return m, nil
		}
		return m, tea.Batch(cmds...)

	case todoUpdatedMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		allDone := true
		for _, t := range msg.todos {
			if t.Status != "completed" {
				allDone = false
				break
			}
		}
		if len(msg.todos) == 0 || allDone {
			m.todos = nil
			m.taskListExpanded = false
		} else {
			m.todos = msg.todos
		}
		return m, nil

	case providerCwdMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		name := worktreeNameFromCwd(msg.cwd)
		if name != "" && name != m.worktreeName {
			lockWorktree(name)
		}
		m.worktreeName = name
		// A worktree created for a supplanting workflow run must survive the
		// restore, or the resumed chat would abandon the run's changes.
		if name != "" && m.workflowRun != nil && m.workflowRun.supplanted != nil {
			m.workflowRun.supplanted.worktreeName = name
		}
		// A pre-minted session was recorded at the project root before its
		// worktree existed; the session file lives under the worktree, so
		// the virtual session must point there before the first turn ends.
		if name != "" && m.sessionMinted && m.workflowRun == nil {
			m.recordVirtualSession(m.sessionID)
		}
		m.refreshLinked()
		m.refreshPrompt()
		m.lastContentFP = ""
		return m, nil

	case worktreeLinksChangedMsg:
		m.refreshLinked()
		return m, nil

	case providerModelMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.modelForContext = msg.model
		return m, nil

	case usageMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		// Context fullness is a latest snapshot, not a running sum. Streaming
		// providers (e.g. Gemini via Vertex) interleave metadata-only chunks
		// whose token counts are all zero; advancing the reading on those
		// would snap the meter back to 0% mid-stream and reset it between
		// turns. Only move it when the step reported real tokens.
		if msg.tokens > 0 {
			m.lastUsageTokens = msg.tokens
			m.usageWindow = int(msg.window)
			m.usageProvider, m.usageModel = msg.provider, msg.model
			m.usageEstimated = false
		}
		if msg.costKnown {
			m.sessionCostUSD += msg.costUSD
			m.sessionCostKnown = true
		}
		return m, nil

	case costMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.sessionCostUSD += msg.costUSD
		m.sessionCostKnown = true
		return m, nil

	case bgTaskStartedMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		if m.bgTasks == nil {
			m.bgTasks = map[string]string{}
		}
		m.bgTasks[msg.taskID] = msg.toolUseID
		debugLog("bgTaskStartedMsg tab=%d task_id=%s tool_use_id=%s bgTasks=%d",
			m.id, msg.taskID, msg.toolUseID, len(m.bgTasks))
		return m, nil

	case bgTaskEndedMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		delete(m.bgTasks, msg.taskID)
		return m, nil

	case subagentStartedMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		if m.activeSubagents == nil {
			m.activeSubagents = make(map[string]string)
		}
		desc := msg.description
		if desc == "" {
			desc = msg.agentType
		}
		if desc == "" {
			desc = "research subagent"
		}
		m.activeSubagents[msg.subagentID] = desc
		return m, nil

	case subagentEndedMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		if m.activeSubagents != nil {
			delete(m.activeSubagents, msg.subagentID)
		}
		return m, nil

	case hookSubagentStartMsg:
		// Observability only: SubagentStart fires for every Task-spawned
		// sub-agent, including foreground ones, so we can't use it as a
		// bgTasks increment without over-counting. The debug log is
		// useful for verifying whether agent_id correlates with the
		// task_id we get from the stream's task_started event.
		debugLog("hookSubagentStartMsg tab=%d agent_id=%s agent_type=%s bgTasks=%d",
			msg.tabID, msg.agentID, msg.agentType, len(m.bgTasks))
		return m, nil

	case hookSubagentStopMsg:
		// Authoritative cleanup. agent_id may be the task_id (direct
		// hit on the bgTasks key) or the spawning Task call's
		// tool_use_id (a provider may report either). Try both before
		// giving up.
		// Foreground sub-agents and unknown ids are no-ops.
		reaped := reapBgTaskByAgentID(m.bgTasks, msg.agentID)
		switch reaped {
		case "":
			debugLog("hookSubagentStopMsg tab=%d agent_id=%s agent_type=%s no match in bgTasks=%d",
				msg.tabID, msg.agentID, msg.agentType, len(m.bgTasks))
		default:
			debugLog("hookSubagentStopMsg reaping stuck bgTask tab=%d agent_id=%s task_id=%s bgTasks=%d→%d",
				msg.tabID, msg.agentID, reaped, len(m.bgTasks)+1, len(m.bgTasks))
		}
		return m, nil

	case toolDiffMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.responseActive = false
		// Workflow tabs render only the per-step summary list, never the
		// raw transcript. Every other tab records the diff unconditionally;
		// whether it shows is a projection decision (renderDiffs && !quiet).
		if m.workflowRun == nil {
			m.pushTranscript(transcriptItem{kind: trDiff, filePath: msg.filePath, hunks: msg.hunks})
		}
		return m, nil

	case toolCallMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.statusRevertSeq++
		m.responseActive = false
		if m.workflowRun == nil {
			m.pushTranscript(transcriptItem{
				kind:       trToolCall,
				toolName:   msg.name,
				toolInput:  msg.input,
				background: msg.background,
				nested:     msg.nested,
				inflight:   true,
			})
			// Count the call only when it produced a visible, animatable
			// header (quiet/off modes project no entry, so nothing pulses).
			if n := len(m.history); n > 0 && m.history[n-1].kind == histToolCall {
				m.inflightToolCount++
			}
		}
		return m, nil

	case toolResultMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.statusRevertSeq++
		seq := m.statusRevertSeq
		m.responseActive = false
		if m.workflowRun == nil {
			// Settle the matching in-flight call first (glyph stops pulsing,
			// lands accent/red) while it is still marked in flight, then
			// record the result itself.
			m.settleToolCall(msg.name, msg.isError)
			m.pushTranscript(transcriptItem{
				kind:        trToolResult,
				toolName:    msg.name,
				output:      msg.output,
				isError:     msg.isError,
				exitCode:    msg.exitCode,
				hasExitCode: msg.hasExitCode,
				background:  msg.background,
				nested:      msg.nested,
			})
		}
		return m, tea.Tick(500*time.Millisecond, func(t time.Time) tea.Msg {
			return statusRevertMsg{tabID: msg.tabID, seq: seq}
		})

	case statusRevertMsg:
		if msg.tabID != m.id || msg.seq != m.statusRevertSeq {
			return m, nil
		}
		if m.busy() {
			m.status = "Thinking…"
		}
		return m, nil

	case providerInitLoadedMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		if msg.err != nil {
			debugLog("providerInitLoadedMsg err: %v", msg.err)
			return m, nil
		}
		debugLog("providerInitLoadedMsg slashCmds=%d", len(msg.slashCmds))
		m.providerSlashCmds = msg.slashCmds
		return m, persistSlashCmdsCmd(m.provider, msg.slashCmds)

	case providerExitedMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.responseActive = false
		m.testBusy = false
		m.proc = nil
		m.streamCh = nil
		var stderrTail string
		if msg.proc != nil && msg.proc.stderr != nil {
			stderrTail = strings.TrimSpace(msg.proc.stderr.String())
		}
		debugLog("providerExitedMsg err=%v stderrLen=%d", msg.err, len(stderrTail))
		m.pendingWorkflow = nil
		m.status = ""
		m.todos = nil
		m.taskListExpanded = false
		m.activeSubagents = nil
		m.bgTasks = nil
		m.dismissCancelTurnConfirmIfIdle()
		if m.mode == modeApproval {
			// Unblock any approval responder still waiting on the
			// user so the goroutine can exit cleanly. The channel is
			// buffered, so a non-blocking send is safe.
			if m.approvalReply != nil {
				select {
				case m.approvalReply <- approvalReply{allow: false}:
				default:
				}
			}
			m = m.clearApproval()
		}
		if msg.err != nil || stderrTail != "" {
			out := m.provider.DisplayName() + " exited"
			if msg.err != nil {
				out += ": " + msg.err.Error()
			}
			if stderrTail != "" {
				out += "\n" + stderrTail
			}
			m.appendHistory(outputStyle.Render(errStyle.Render(out)))
		}
		return m, nil

	case providerDoneMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.responseActive = false
		m.testBusy = false
		debugLog("providerDoneMsg err=%v isError=%v resultLen=%d",
			msg.err, msg.res.IsError, len(msg.res.Result))
		m.dismissCancelTurnConfirmIfIdle()
		// Workflow tabs don't pin a virtual session — every step
		// is a fresh one-shot, so persisting native session ids
		// would just leak orphan VS rows.
		if msg.res.SessionID != "" && m.workflowRun == nil {
			m.sessionID = msg.res.SessionID
			m.recordVirtualSession(msg.res.SessionID)
		}
		switch {
		case msg.err != nil:
			out := errStyle.Render(fmt.Sprintf("error: %v", msg.err))
			if msg.raw != "" {
				out += "\n" + dimStyle.Render(msg.raw)
			}
			m.appendHistory(outputStyle.Render(out))
			m.status = ""
			m.pendingWorkflow = nil
			m.todos = nil
			m.taskListExpanded = false
			m.activeSubagents = nil
		case msg.res.IsError:
			m.appendHistory(outputStyle.Render(errStyle.Render("error: " + msg.res.Result)))
			m.status = ""
			m.pendingWorkflow = nil
			m.todos = nil
			m.taskListExpanded = false
			m.activeSubagents = nil
		}
		m.refreshPathMatches()
		return m, nil

	case assistantTextMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		// Workflow capture: feed the per-step output buffer so
		// step N+1's prompt can carry "Previous step output:". No-op
		// off a workflow tab.
		(&m).workflowAssistantText(msg.text)
		wasIdle := !m.busy()
		m.testBusy = true
		// Workflow tabs show the clean per-step summary list, not the raw
		// stream, so their assistant text is captured for the step log
		// above and dropped from the transcript here. Every other tab —
		// quiet or not — records the block; quiet differs only by hiding
		// tool items in the projection, so preamble and answer stay
		// separate instead of scrunching together.
		if m.workflowRun == nil {
			m.addAssistantDelta(msg.text)
		}
		var cmds []tea.Cmd
		if wasIdle {
			cmds = append(cmds, m.spinner.Tick)
		}
		if len(cmds) == 0 {
			return m, nil
		}
		return m, tea.Batch(cmds...)

	case queuedMessageDrainedMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		changed := false
		for i := len(m.transcript) - 1; i >= 0; i-- {
			if m.transcript[i].kind == trUserQueued {
				m.transcript[i].kind = trUser
				changed = true
			}
		}
		if changed {
			m.projectHistory()
		}
		return m, nil

	case contextCompactedMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.appendHistory(outputStyle.Render(dimStyle.Render("⟳ " + msg.summary)))
		return m, nil

	case agentReportsMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.appendHistory(outputStyle.Render(dimStyle.Render("● " + msg.summary)))
		return m, nil

	case turnCompleteMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		m.responseActive = false
		m.testBusy = false
		m.status = ""
		m.todos = nil
		m.taskListExpanded = false
		m.activeSubagents = nil
		m.dismissCancelTurnConfirmIfIdle()
		var pendingWFCmd tea.Cmd
		if m.pendingWorkflow != nil {
			pw := *m.pendingWorkflow
			m.pendingWorkflow = nil
			pendingWFCmd = func() tea.Msg { return pw }
		}
		return m, pendingWFCmd

	case WorkflowStartedMsg:
		if msg.TabID != m.id {
			return m, nil
		}
		m.todos = nil
		m.taskListExpanded = false
		var supplanted *workflowTabSnapshot
		if m.workflowRun != nil {
			supplanted = m.workflowRun.supplanted
		}
		m.workflowRun = &workflowRunState{
			Workflow:   msg.Workflow,
			Source:     msg.Source,
			startedAt:  time.Now().UTC(),
			StepIdx:    0,
			supplanted: supplanted,
		}
		return m, m.spinner.Tick

	case WorkflowStepStartedMsg:
		if msg.TabID != m.id {
			return m, nil
		}
		m.todos = nil
		m.taskListExpanded = false
		if m.workflowRun != nil {
			m.workflowRun.StepIdx = msg.StepIdx
			indent := "     "
			if m.workflowRun.Workflow.Steps[msg.StepIdx].IsLoop() {
				indent = "       "
			}
			header := indent + promptStyle.Render("▸ "+nonEmpty(msg.StepName, "step"))
			if meta := providerMeta(msg.Provider, msg.Model); meta != "" {
				header += dimStyle.Render(" (" + meta + ")")
			}
			m.appendHistory(header)
		}
		return m, m.spinner.Tick

	case WorkflowStepDoneMsg:
		if msg.TabID != m.id {
			return m, nil
		}
		m.todos = nil
		m.taskListExpanded = false
		if m.workflowRun != nil {
			step := m.workflowRun.Workflow.Steps[msg.StepIdx]
			indent := 0
			if step.IsLoop() {
				indent = 2
			}
			m.appendWorkflowStepDone(step.Name, step.Provider, step.Model, msg.Summary, indent)
		}
		return m, nil

	case WorkflowDoneMsg:
		if msg.TabID != m.id {
			return m, nil
		}
		m.todos = nil
		m.taskListExpanded = false
		if m.workflowRun != nil {
			m.workflowRun.done = true
			m.workflowRun.finishData = &finishWorkflowData{
				Description: msg.Description,
				Artifacts:   msg.Artifacts,
			}

			header := outputStyle.Render(promptStyle.Render("✓ workflow complete: " + m.workflowRun.Workflow.Name))
			var body strings.Builder
			if msg.Description != "" {
				body.WriteString("Outcome: " + msg.Description)
			}
			if len(msg.Artifacts) > 0 {
				if body.Len() > 0 {
					body.WriteString("\n\n")
				}
				body.WriteString("Artifacts:")
				for _, art := range msg.Artifacts {
					body.WriteString("\n• " + art)
				}
			}
			m.appendWorkflowDone(header, body.String(), 2)
		}
		return m, nil

	case WorkflowFailedMsg:
		if msg.TabID != m.id {
			return m, nil
		}
		if m.workflowRun != nil {
			m.workflowRun.failed = true
			m.workflowRun.failedReason = msg.Reason
			header := outputStyle.Render(errStyle.Render("✗ workflow failed: " + m.workflowRun.Workflow.Name))
			m.appendWorkflowDone(header, msg.Reason, 2)
		}
		return m, nil

	case ClearWorkflowStateMsg:
		if msg.TabID != m.id {
			return m, nil
		}
		if m.workflowRun != nil {
			m.workflowRun = nil
			m.status = ""
			m.lastContentFP = ""
			if m.fc != nil {
				m.fc.vpFP = ""
				m.fc.vbFP = ""
			}
			m.appendHistory(outputStyle.Render(dimStyle.Render("returned to chat")))
		}
		return m, nil

	case AppendHistoryMsg:
		if msg.TabID != m.id {
			return m, nil
		}
		m.appendHistory(msg.Text)
		return m, nil

	case historyLoadedMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		// Cross-provider translation loads a source provider's native
		// id while m.sessionID is still empty, so VS id is the only
		// reliable pairing; fall back to sessionID for untagged loads.
		if msg.virtualSessionID != "" {
			if msg.virtualSessionID != m.virtualSessionID {
				return m, nil
			}
		} else if msg.sessionID != m.sessionID {
			return m, nil
		}
		// A session recorded at its first message whose first start never
		// ran has no file yet; resuming it by id would fail, so the next
		// start creates it under the recorded id instead.
		if errors.Is(msg.err, engine.ErrSessionNotFound) && msg.sessionID == m.sessionID {
			m.sessionMinted = true
			if !msg.silent {
				m.appendHistory(outputStyle.Render(dimStyle.Render(
					fmt.Sprintf("resumed %s — no prior provider history to replay", short(nonEmpty(m.virtualSessionID, m.sessionID))))))
			}
			return m, nil
		}
		if msg.err != nil {
			if msg.silent {
				debugLog("silent history load err: %v", msg.err)
				return m, nil
			}
			m.appendHistory(outputStyle.Render(errStyle.Render(
				"could not load session history: " + msg.err.Error())))
			return m, nil
		}
		m.transcript = msg.transcript
		m.placeTranscriptImages()
		m.responseActive = false
		if msg.usage != nil {
			m.restoreUsage(*msg.usage)
		}
		if !msg.silent {
			m.transcript = append(m.transcript, transcriptItem{
				kind: trPrerendered,
				text: outputStyle.Render(promptStyle.Render(
					fmt.Sprintf("✓ resumed session %s", short(m.sessionID)))),
			})
		}
		m.projectHistory()
		m.layout()
		m.chat.GotoBottom()
		return m, nil

	case virtualSessionMaterializedMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		if msg.vsID != m.virtualSessionID {
			return m, nil
		}
		m.testBusy = false
		m.status = ""
		if msg.err != nil {
			if msg.transcript != nil {
				m.transcript = msg.transcript
				m.placeTranscriptImages()
				m.responseActive = false
				m.projectHistory()
			}
			m.appendHistory(outputStyle.Render(errStyle.Render(
				"translate: " + msg.err.Error())))
			return m, nil
		}
		m.sessionID = msg.nativeSessionID
		m.resumeCwd = msg.nativeCwd
		if msg.usage != nil {
			m.restoreUsage(*msg.usage)
		}
		if msg.transcript != nil {
			m.transcript = msg.transcript
			m.placeTranscriptImages()
			m.responseActive = false
			m.projectHistory()
			m.layout()
			m.chat.GotoBottom()
		}
		return m, nil

	case startupResumeMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		// Picker entries always carry id == virtualSessionID — same here.
		// resumeVirtualSession owns the load-vs / dispatch-history /
		// dispatch-translate decision tree, so a CLI resume goes through
		// exactly the same code path as Enter on the picker.
		return m.resumeVirtualSession(sessionEntry{
			id:               msg.vsID,
			virtualSessionID: msg.vsID,
		})

	case sessionsLoadedMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		if msg.err != nil {
			m.appendHistory(outputStyle.Render(errStyle.Render(fmt.Sprintf("could not load sessions: %v", msg.err))))
			return m, nil
		}
		if len(msg.sessions) == 0 {
			m.appendHistory(outputStyle.Render(dimStyle.Render("no prior sessions for this project")))
			return m, nil
		}
		if m.mode == modeSudoPassword {
			m.pendingModals = append(m.pendingModals, msg)
			return m, nil
		}
		m.sessions = msg.sessions
		m.pickerIdx = 0
		m.mode = modeSessionPicker
		return m, nil

	case askToolRequestMsg:
		debugLog("askToolRequestMsg questions=%d", len(msg.questions))
		if m.workflowRun != nil {
			// Workflow tabs run headless — no input affordance and no
			// user to answer. Reply with the headless signal so the
			// agent gets a clear "you are headless, proceed on your
			// own" notice (not a misleading "user cancelled" error) and
			// never sits waiting on an answer that will never come.
			if msg.reply != nil {
				msg.reply <- askReply{headless: true}
			}
			return m, nil
		}
		if m.mode == modeSudoPassword {
			m.pendingModals = append(m.pendingModals, msg)
			return m, nil
		}
		if m.mode == modeAskQuestion {
			msg.reply <- askReply{cancelled: true}
			return m, nil
		}
		m = m.startAsk(msg.questions)
		m.askReply = msg.reply
		return m, nil

	case finalizedPlanRequestMsg:
		debugLog("finalizedPlanRequestMsg plan len=%d", len(msg.plan))
		if m.workflowRun != nil {
			if msg.reply != nil {
				msg.reply <- finalizedPlanReply{headless: true}
			}
			return m, nil
		}
		if m.mode == modeSudoPassword {
			m.pendingModals = append(m.pendingModals, msg)
			return m, nil
		}
		if m.mode == modeFinalizedPlan {
			if msg.reply != nil {
				msg.reply <- finalizedPlanReply{cancelled: true}
			}
			return m, nil
		}
		m.mode = modeFinalizedPlan
		m.finalizedPlan = msg.plan
		m.finalizedPlanExplanation = msg.explanation
		m.finalizedPlanWorkflow = msg.defaultWorkflow
		m.finalizedPlanReply = msg.reply
		m.finalizedPlanCursor = 0
		m.finalizedPlanScrollY = 0
		m.finalizedPlanSelectingWorkflow = false
		m.finalizedPlanFocusBottom = true
		return m, nil

	case approvalRequestMsg:
		debugLog("approvalRequestMsg tool=%s id=%s", msg.toolName, msg.toolUseID)
		if m.workflowRun != nil {
			// Workflow tabs run with skip-permissions on, but if a
			// provider still routes an approval request through the
			// MCP bridge, auto-deny it so the chain doesn't stall.
			if msg.reply != nil {
				msg.reply <- approvalReply{allow: false}
			}
			return m, nil
		}
		if m.mode == modeSudoPassword || (m.mode == modeApproval && m.approvalWatcher != "") {
			// A watcher's approval borrowed this tab's modal; the tab's own
			// request waits behind it rather than being denied.
			m.pendingModals = append(m.pendingModals, msg)
			return m, nil
		}
		if m.mode == modeApproval || m.mode == modeAskQuestion {
			msg.reply <- approvalReply{allow: false}
			return m, nil
		}
		m = m.startApproval(msg)
		return m, nil

	case sudoPasswordRequestedMsg:
		if m.workflowRun != nil {
			if msg.reply != nil {
				msg.reply <- sudoPasswordReply{cancelled: true}
			}
			return m, nil
		}
		// The password prompt only opens on a tab with no modal up, so
		// keystrokes aimed at another modal never land in it.
		if m.modalOpen() {
			m.pendingModals = append(m.pendingModals, msg)
			return m, nil
		}
		m = m.startSudoPassword(msg)
		return m, nil

	case sudoPasswordDismissMsg:
		return m.dismissSudoPassword(msg.reply), nil

	case mcpAuthPromptRequestedMsg:
		if m.workflowRun != nil {
			if msg.reply != nil {
				msg.reply <- mcpAuthReply{cancelled: true}
			}
			return m, nil
		}
		if m.mode == modeSudoPassword {
			m.pendingModals = append(m.pendingModals, msg)
			return m, nil
		}
		m = m.startMCPAuth(msg)
		return m, nil

	case mcpAuthDismissMsg:
		// The loopback callback delivered the code; close the paste prompt
		// without answering it (the prompter already moved on).
		if m.mode == modeMCPAuth {
			m = m.clearMCPAuth()
			return m, nil
		}
		kept := make([]tea.Msg, 0, len(m.pendingModals))
		for _, queued := range m.pendingModals {
			if _, ok := queued.(mcpAuthPromptRequestedMsg); !ok {
				kept = append(kept, queued)
			}
		}
		m.pendingModals = kept
		return m, nil

	case modelCatalogLoadedMsg:
		if m.modelPicker != nil {
			m.modelPicker.loading = false
			cfg, _ := loadConfig()
			m.modelPicker.rebuild(cfg)
		}
		return m, nil

	case extensionsChangedMsg:
		// A skill/agent/plugin changed on disk (tool call, browser
		// action, another tab). Re-register slash commands so a new
		// skill is invocable right away, and rebuild an open browser.
		if m.skillsBrowser != nil {
			m.skillsBrowser.rebuild(m.cwd)
		}
		if m.provider == nil {
			return m, nil
		}
		return m, m.provider.ProbeInit(m.sessionArgs())

	case mcpServersChangedMsg:
		if m.skillsBrowser != nil {
			m.skillsBrowser.rebuild(m.cwd)
			(&m).seedBrowserMCPStatus()
		}
		if s := m.currentAgentSession(); s != nil {
			cfg, _ := loadConfig()
			s.reconcileMCP(cfg)
		}
		return m, nil

	case mcpStatusChangedMsg:
		if m.skillsBrowser != nil {
			(&m).seedBrowserMCPStatus()
		}
		return m, nil

	case skillsBrowserOpDoneMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		return m.finishSkillsBrowserOp(msg)

	case watchersChangedMsg:
		if m.screen == screenWatchers && m.watchers != nil {
			return m, m.watchers.refresh(m.id)
		}
		return m, nil

	case watcherTranscriptLoadedMsg:
		if msg.tabID != m.id || m.watchers == nil {
			return m, nil
		}
		m.watchers.transcriptLoaded(msg)
		return m, nil

	case watcherApprovalClosedMsg:
		if m.mode == modeApproval && m.approvalWatcher != "" {
			for _, relay := range msg.relays {
				if relay == m.approvalReply {
					return m.clearApproval(), nil
				}
			}
		}
		return m, nil

	case workflowStatusChangedMsg:
		// Status changed somewhere — invalidate cached frame so the
		// kanban (if visible) repaints with the new icon. The
		// kanban renderer reads from the workflow tracker on each
		// render, so no per-tab state mutation is needed.
		m.lastContentFP = ""
		if m.fc != nil {
			m.fc.vpFP = ""
			m.fc.vbFP = ""
		}
		return m, nil

	case submitPromptMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		m.recordInputHistory(msg.text)
		return m.sendToProvider(msg.text)

	case tabTitleMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		// The title call was billed regardless of whether its text is
		// usable — count it, and ledger it with the session, before any
		// early return.
		if msg.usage.CostKnown() {
			m.sessionCostUSD += msg.usage.CostUSD
			m.sessionCostKnown = true
		}
		var ledgerCmd tea.Cmd
		if m.provider != nil && m.sessionID != "" && (msg.usage.ContextTokens > 0 || msg.usage.CostKnown()) {
			ledgerCmd = appendSpendCmd(m.provider.ID(), m.sessionID, m.sessionArgs().Cwd, spendTitle, msg.usage)
		}
		// Empty title = generation failed; keep the first-prompt
		// fallback already seeded by maybeStartTabTitle. A /new or
		// /clear between dispatch and arrival cleared tabTitle, in
		// which case the stale title must not resurrect.
		if strings.TrimSpace(msg.title) == "" || m.tabTitle == "" {
			return m, ledgerCmd
		}
		m.tabTitle = msg.title
		// The title call's topic only seeds: a topic the session has
		// already inferred from recall wins.
		if msg.topic != "" && m.tabTopic == "" {
			m.tabTopic = msg.topic
			(&m).pushTopicToSession()
		}
		(&m).persistTabTitle()
		return m, ledgerCmd

	case tabTopicMsg:
		if !m.matchesTabID(msg.tabID, msg.proc) {
			return m, nil
		}
		if msg.topic == "" || m.tabTitle == "" {
			return m, nil
		}
		m.tabTopic = msg.topic
		(&m).persistTabTitle()
		return m, nil

	case imagePastedMsg:
		debugLog("imagePastedMsg bytes=%d mime=%q pngBytes=%d w=%d h=%d err=%v",
			len(msg.data), msg.mime, len(msg.pngForKitty), msg.width, msg.height, msg.err)
		if msg.err != nil {
			m.appendHistory(outputStyle.Render(errStyle.Render("paste: " + msg.err.Error())))
			return m, nil
		}
		att := pendingAttachment{data: msg.data, mime: msg.mime}
		if isKitty() && msg.pngForKitty != nil {
			id := (&m).nextKittyImageID()
			if err := kittyTransmitFn(id, msg.pngForKitty); err != nil {
				debugLog("kitty transmit err: %v", err)
			} else {
				att.imageID = id
				att.thumbCols, att.thumbRows = thumbnailGrid(msg.width, msg.height)
			}
		}
		m.pending = append(m.pending, att)
		return m, nil

	case tea.MouseWheelMsg:
		if m.mode == modeFinalizedPlan {
			return m.updateFinalizedPlanMouseWheel(msg)
		}
		if m.mode != modeInput {
			return m, nil
		}
		switch m.screen {
		case screenAsk:
			var cmd tea.Cmd
			m.chat, cmd = m.chat.Update(msg)
			m.lastContentFP = ""
			return m, cmd
		case screenIssues, screenPRs:
			return m.issuesHandleMouse(msg)
		}
		return m, nil

	case tea.MouseClickMsg:
		if m.mode != modeInput {
			return m, nil
		}
		if isIssueScreen(m.screen) {
			return m.issuesHandleMouse(msg)
		}
		if m.screen != screenAsk {
			return m, nil
		}
		vpH := m.chat.Height()
		inViewport := msg.Y >= 0 && msg.Y < vpH
		onScrollbar := inViewport && msg.X == m.width-1 && m.chat.TotalLineCount() > vpH
		switch msg.Button {
		case tea.MouseLeft:
			if onScrollbar {
				m.scrollbarDragging = true
				m.scrollViewportTo(msg.Y)
				return m, nil
			}
			if inViewport && msg.X >= 0 && msg.X < m.width-1 {
				m.clearSelection()
				if pos, ok := m.posAt(msg.X, msg.Y); ok {
					m.selAnchor = pos
					m.selFocus = pos
					m.selWidth = m.chat.contentWidth()
					m.selDragging = true
				}
				m.lastContentFP = ""
				return m, nil
			}
		case tea.MouseRight:
			if m.selActive {
				return m.copySelectionAndClear()
			}
		}
		return m, nil

	case tea.MouseMotionMsg:
		if isIssueScreen(m.screen) {
			return m.issuesHandleMouse(msg)
		}
		if m.scrollbarDragging {
			m.scrollViewportTo(msg.Y)
			return m, nil
		}
		if m.selDragging {
			x := max(0, min(m.width-2, msg.X))
			y := max(0, msg.Y)
			if y >= m.chat.Height() {
				// Below the chat: the selection runs through the end of
				// the last row it shows.
				x, y = m.width, m.chat.Height()-1
			}
			if pos, ok := m.posAt(x, y); ok {
				m.selFocus = pos
			}
			m.lastContentFP = ""
			return m, nil
		}
		return m, nil

	case tea.MouseReleaseMsg:
		if isIssueScreen(m.screen) {
			return m.issuesHandleMouse(msg)
		}
		if m.scrollbarDragging {
			m.scrollbarDragging = false
		}
		var copyCmd tea.Cmd
		if m.selDragging {
			switch {
			case m.selAnchor == m.selFocus:
				// Degenerate click — no selection, no clipboard write.
				m.clearSelection()
			case clipboardGOOS == "darwin":
				// iTerm2 and Terminal.app intercept Cmd+C and right-
				// click before the app sees them, so finishing a drag
				// copies the selected text. clearSelection must run after
				// buildCopyText, which reads the selection.
				if text := m.buildCopyText(); text != "" {
					copyCmd = copyTextSilentCmd(m.toast, text)
				}
				m.clearSelection()
			default:
				// Linux/BSD/etc.: terminals forward right-click to the
				// app, so the explicit right-click → copySelectionAndClear
				// path already works and shows a toast confirmation.
				// Preserve that flow: finalize the selection visibly and
				// let the user complete the copy with a right-click.
				m.selDragging = false
				m.selActive = true
			}
			m.lastContentFP = ""
		}
		return m, copyCmd

	case toastShowMsg, toastExpireMsg:
		if m.toast == nil {
			return m, nil
		}
		next, cmd := m.toast.Update(msg)
		m.toast = next
		return m, cmd

	case tea.PasteMsg:
		if m.mode == modeConfig {
			return m.applyConfigPaste(msg.Content)
		}
		if m.mode == modeModelPicker {
			return m.applyModelPickerPaste(msg.Content)
		}
		if m.mode == modeSkillsBrowser {
			return m.applySkillsBrowserPaste(msg.Content)
		}
		if m.mode == modeAskQuestion {
			return m.applyAskPaste(msg.Content)
		}
		if m.mode == modeMCPAuth {
			return m.applyMCPAuthPaste(msg.Content)
		}
		if m.mode == modeSudoPassword {
			return m.pasteSudoPassword(msg.Content)
		}
		if m.mode != modeInput {
			return m, nil
		}
		// Workflow tabs replace the composer with a status banner; a
		// forwarded paste would land in a hidden textarea with no way
		// to submit. Mirrors workflowTabHandleKey absorbing typed keys.
		if m.workflowRun != nil {
			return m, nil
		}
		// Inline confirms overlay the input area and intercept typed
		// keys so they don't bleed into the textarea — paste must
		// follow the same rule or it becomes a side-channel write.
		if m.cancelTurnConfirming || m.closeTabConfirming || m.mergePRConfirming {
			return m, nil
		}
		// No !m.busy() gate: typed keys, image pastes, and shell-mode
		// keystrokes all reach the textarea while a turn (or shell
		// command) is in flight so the user can stage a follow-up.
		// Bracketed paste is the same input modality and must match.
		return m, m.updateComposer(msg)

	case shellBatchMsg:
		if msg.tabID != m.id {
			return m, nil
		}
		if len(msg.lines) > 0 {
			parts := make([]string, 0, len(msg.lines))
			for _, l := range msg.lines {
				styled := l.text
				if l.err {
					styled = errStyle.Render(l.text)
				}
				parts = append(parts, outputStyle.Render(styled))
			}
			joined := strings.Join(parts, "\n")
			if m.shellOutIdx >= 0 && m.shellOutIdx < len(m.history) {
				e := &m.history[m.shellOutIdx]
				if e.text != "" {
					e.text += "\n"
				}
				e.text += joined
				invalidateEntryRender(e)
				// Keep the source-of-truth item in lockstep so a mode
				// reprojection mid-stream rebuilds the shell entry intact.
				if m.shellOutTrIdx >= 0 && m.shellOutTrIdx < len(m.transcript) {
					m.transcript[m.shellOutTrIdx].text = e.text
				}
			} else {
				m.appendHistory(joined)
				m.shellOutIdx = len(m.history) - 1
				m.shellOutTrIdx = len(m.transcript) - 1
			}
			m.lastContentFP = ""
		}
		if msg.done != nil {
			d := *msg.done
			m.shellOutIdx = -1
			m.shellOutTrIdx = -1
			m.shellCh = nil
			m.shellProc = nil
			var rel string
			inside := false
			wt := m.shellWorktree()
			if wt != "" && d.newCwd != "" {
				rel, inside = relInside(d.newCwd, wt)
			}
			if inside {
				m.shellCwd = filepath.Join(wt, rel)
			} else if d.newCwd != "" && d.newCwd != m.cwd {
				if err := os.Chdir(d.newCwd); err == nil {
					m.cwd = d.newCwd
					// The live session keeps its worktree; only the
					// flag for the next fresh session follows the cwd.
					cfg, _ := loadConfig()
					m.worktree = worktreeEnabled(cfg, m.cwd)
					m.refreshPrompt()
					m.pending = nil
					m.refreshPathMatches()
				}
			}
			if d.err != nil {
				debugLog("shell cmd %q err: %v", d.input, d.err)
				m.appendHistory(outputStyle.Render(errStyle.Render(d.err.Error())))
			}
			return m, nil
		}
		if m.shellCh != nil {
			return m, nextShellStreamCmd(m.shellCh, m.id)
		}
		return m, nil

	case tea.KeyPressMsg:
		// Lock-state modifiers (CapsLock/NumLock/ScrollLock) are reported
		// on every keypress under the Kitty keyboard protocol. Treating
		// them as real modifiers would silently break `Mod == 0` gates on
		// arrow keys, Esc, Enter, etc., so strip them before dispatch.
		msg = normalizeKeyPressMsg(msg)
		// Modal/picker dispatch comes first: anything modal-shaped owns
		// the keyboard until it dismisses, regardless of which screen is
		// underneath. Screen-switching is gated against the same
		// modalOpen() check below so this ordering is consistent.
		switch m.mode {
		case modeSessionPicker:
			return m.updatePicker(msg)
		case modeAskQuestion:
			return m.updateAsk(msg)
		case modeApproval:
			return m.updateApproval(msg)
		case modeConfig:
			return m.updateConfigModal(msg)
		case modeModelPicker:
			return m.updateModelPicker(msg)
		case modeSkillsBrowser:
			return m.updateSkillsBrowser(msg)
		case modeSavings:
			return m.updateSavings(msg)
		case modeMemory:
			return m.updateMemoryBrowser(msg)
		case modeFinalizedPlan:
			return m.updateFinalizedPlan(msg)
		case modeSudoPassword:
			return m.updateSudoPassword(msg)
		case modeMCPAuth:
			return m.updateMCPAuth(msg)
		}
		// Workflow tabs are read-only: the input area is replaced
		// with a status banner and the user has no way to type a
		// turn into the chain. We allow only Ctrl+D (close tab),
		// Ctrl+C (cancel — drops the proc, marks failed, stays open
		// for the user to read), and viewport scroll keys so the
		// user can read the streaming output. Screen-switching is
		// blocked too — leaving a half-finished workflow behind on
		// another screen would be confusing.
		if m.workflowRun != nil {
			return m.workflowTabHandleKey(msg)
		}
		if m.mergePRConfirming {
			return m.updateMergePRConfirm(msg)
		}
		// Screen-switching keys (Ctrl+I → issues, Ctrl+R → PRs,
		// Ctrl+O → ask) are
		// global within a tab but blocked while a modal/confirm overlay
		// is up. They must run before the active screen's updateKey so a
		// screen handler can't shadow them by accident. Background work
		// keeps streaming into the active tab regardless of which screen
		// the user is looking at — message routing is by message type at
		// the model layer, not by screen focus.
		//
		// An issue screen's own key pressed while on it toggles back to
		// ask, leaving the same way ActionScreenAsk does.
		km := currentKeyMap()
		// Ctrl+P / Ctrl+N are popup list-navigation keys; a visible
		// popover gets first claim on them even when a user rebinds a
		// screen-switch action onto one of them.
		deferToPopover := (listNavPrev(msg) || listNavNext(msg)) && m.popoverOpen()
		if km.Matches(ActionScreenIssues, msg) && !m.modalOpen() && !deferToPopover {
			if m.screen == screenIssues {
				m.discardIssueScreenState(screenIssues)
				return m.switchScreen(screenAsk), nil
			}
			// Hard-gate the screen-switch on a configured provider:
			// if the project has no provider (or the configured one
			// can't dispatch), refuse the transition entirely and
			// surface the toast. Letting the user land on issues with
			// nothing to look at would be a worse UX than staying put
			// and seeing why.
			cfg, _ := loadConfig()
			provider, pc := activeIssueProvider(cfg, m.cwd)
			if !provider.Configured(pc, m.cwd) {
				return m, m.toast.show(
					"Issues not configured for this project: " + shortCwdOf(projectKey(m.cwd)))
			}
			return m.enterIssueScreen(screenIssues, provider, pc)
		}
		if km.Matches(ActionScreenPRs, msg) && !m.modalOpen() && !deferToPopover {
			if m.screen == screenPRs {
				m.discardIssueScreenState(screenPRs)
				return m.switchScreen(screenAsk), nil
			}
			cfg, _ := loadConfig()
			provider, pc := activePRProvider(cfg, m.cwd)
			if !provider.Configured(pc, m.cwd) {
				return m, m.toast.show(
					"Pull requests not configured for this project: " + shortCwdOf(projectKey(m.cwd)))
			}
			return m.enterIssueScreen(screenPRs, provider, pc)
		}
		if km.Matches(ActionScreenWorkflows, msg) && !m.modalOpen() && !deferToPopover {
			// Workflows screen: drop issue-screen cache on the way
			// out mirrors Ctrl+I's "cancel in-flight" hygiene so a
			// later return to issues re-fetches cleanly.
			if isIssueScreen(m.screen) {
				m.discardIssueScreenState(m.screen)
			}
			m = m.switchScreen(screenWorkflows)
			if m.workflowsBuilder == nil {
				m.workflowsBuilder = newWorkflowsBuilderState(m.cwd)
			} else {
				m.workflowsBuilder.refreshItems()
			}
			// The builder's step model picker reads the same catalog cache.
			return m, modelCatalogRefreshCmd(false)
		}
		if km.Matches(ActionScreenWatchers, msg) && !m.modalOpen() && !deferToPopover {
			return m.enterWatchersScreen()
		}
		if km.Matches(ActionScreenAsk, msg) && !m.modalOpen() && !deferToPopover {
			// Leaving issues: drop cache + cancel in-flight so re-entry
			// doesn't stack duplicate chunks onto the chain. Carry
			// state lives on the kanban view, so we re-insert the
			// in-flight card before discardOnLeave wipes the cache —
			// otherwise the row would silently disappear next entry.
			if isIssueScreen(m.screen) {
				m.discardIssueScreenState(m.screen)
			}
			return m.switchScreen(screenAsk), nil
		}

		newM, cmd, _ := m.activeScreen().updateKey(m, msg)
		return newM, cmd

	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
}

func (m model) updateInput(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.workflowPicker != nil {
		return m.updateWorkflowPicker(msg)
	}
	if m.shellMode {
		return m.updateShellInput(msg)
	}
	if msg.Text == "!" && m.input.Value() == "" && len(m.pending) == 0 && !m.busy() {
		m.shellMode = true
		m.shellBsArmed = false
		m.resetHistoryNav()
		m.refreshPathMatches()
		return m, nil
	}
	if m.cancelTurnConfirming {
		return m.updateCancelTurnConfirm(msg)
	}
	if m.closeTabConfirming {
		return m.updateCloseTabConfirm(msg)
	}
	if m.mergePRConfirming {
		return m.updateMergePRConfirm(msg)
	}
	isCtrlC := msg.Mod == tea.ModCtrl && msg.Code == 'c'
	isCtrlD := currentKeyMap().Matches(ActionTabClose, msg)
	isExitKey := isCtrlC || (isCtrlD && m.input.Value() == "" && len(m.pending) == 0)
	if !isExitKey {
		m.exitArmed = false
	}
	if isExitKey {
		if isCtrlC && m.busy() {
			m.cancelTurnConfirming = true
			m.cancelTurnChoice = 0
			return m, nil
		}
		if m.input.Value() == "" && len(m.pending) == 0 {
			if m.exitArmed {
				return m, closeTabCmd(m.id)
			}
			m.exitArmed = true
			hint := "Press ctrl+c again to exit"
			if isCtrlD {
				hint = "Press ctrl+d again to exit"
			}
			m.appendHistory(outputStyle.Render(dimStyle.Render(hint)))
			return m, nil
		}
		if isCtrlC {
			m.input.Reset()
			m.pending = nil
			m.resetHistoryNav()
			m.refreshPathMatches()
			return m, nil
		}
	}
	if msg.Mod == tea.ModCtrl && msg.Code == 'v' {
		return m, pasteImageCmd()
	}
	km := currentKeyMap()
	if km.Matches(ActionTaskListToggle, msg) {
		if len(m.todos) > 0 || len(m.activeSubagents) > 0 {
			m.taskListExpanded = !m.taskListExpanded
			return m, nil
		}
	}
	if km.Matches(ActionWorktreeLink, msg) {
		return m.toggleWorktreeLink()
	}
	if km.Matches(ActionProviderSwitch, msg) {
		if m.busy() {
			// Don't allow swapping mid-turn — the stream reader is
			// tied to the current proc and the session id is about to
			// be wiped.
			return m, nil
		}
		// A model pick ends up calling ProbeInit on the new provider.
		// Refuse the same way as a regular send when ask's cwd isn't a
		// valid checkout root.
		if invalid := validateAskCwd(m.cwd); invalid.Msg != "" {
			m.appendHistory(outputStyle.Render(errStyle.Render(invalid.Msg)))
			return m, nil
		}
		m = m.openModelPicker()
		return m, m.modelPickerLoadCmd(false)
	}
	if km.Matches(ActionSkillsBrowser, msg) {
		if m.pathPickerActive() || len(m.filterSlashCmds()) > 0 {
			return m, nil
		}
		return m.openSkillsBrowser(), nil
	}
	if km.Matches(ActionChatWorkflow, msg) {
		// Path-picker / slash popover are mid-edit affordances; let
		// them keep the keypress so the chat-workflow trigger doesn't
		// yank the user out of an in-flight completion.
		if m.pathPickerActive() || len(m.filterSlashCmds()) > 0 {
			return m, nil
		}
		return m.dispatchChatWorkflow()
	}
	if msg.Mod == 0 && msg.Code == tea.KeyEsc {
		if m.busy() {
			m.cancelTurnConfirming = true
			m.cancelTurnChoice = 0
			return m, nil
		}
		if len(m.pending) > 0 {
			m.pending = nil
			return m, nil
		}
		if m.input.Value() == "" {
			m.closeTabConfirming = true
			m.closeTabChoice = 0
			return m, nil
		}
		return m, nil
	}

	items := m.filterSlashCmds()
	menuOpen := !m.busy() && m.historyIdx < 0 && len(items) > 0
	pickOpen := !m.busy() && m.pathPickerActive() && len(m.pathMatches) > 0

	if (pickOpen || menuOpen) && isCtrlListNav(msg) {
		if pickOpen {
			switch {
			case listNavPrev(msg):
				m.pathIdx = listNavWrap(m.pathIdx, -1, len(m.pathMatches))
			case listNavNext(msg):
				m.pathIdx = listNavWrap(m.pathIdx, +1, len(m.pathMatches))
			}
			return m, nil
		}
		switch {
		case listNavPrev(msg):
			m.menuIdx = listNavWrap(m.menuIdx, -1, len(items))
		case listNavNext(msg):
			m.menuIdx = listNavWrap(m.menuIdx, +1, len(items))
		}
		return m, nil
	}

	if msg.Mod == 0 {
		switch msg.Code {
		case tea.KeyUp:
			if pickOpen {
				m.pathIdx = listNavWrap(m.pathIdx, -1, len(m.pathMatches))
				return m, nil
			}
			if menuOpen {
				m.menuIdx = listNavWrap(m.menuIdx, -1, len(items))
				return m, nil
			}
			if m.historyIdx >= 0 || m.input.Line() == 0 {
				if m.historyPrev() {
					return m, nil
				}
			}
		case tea.KeyDown:
			if pickOpen {
				m.pathIdx = listNavWrap(m.pathIdx, +1, len(m.pathMatches))
				return m, nil
			}
			if menuOpen {
				m.menuIdx = listNavWrap(m.menuIdx, +1, len(items))
				return m, nil
			}
			if m.historyIdx >= 0 {
				m.historyNext()
				return m, nil
			}
		case tea.KeyTab:
			if pickOpen {
				pick := m.pathMatches[m.pathIdx]
				m.input.SetValue(m.pathPickerCmd() + " " + pick + "/")
				m.resetHistoryNav()
				m.refreshPathMatches()
				return m, nil
			}
			if menuOpen {
				pick := items[m.menuIdx].name
				m.input.SetValue(pick)
				m.menuIdx = 0
				m.resetHistoryNav()
				return m, nil
			}
		case tea.KeyPgUp:
			m.chat.ScrollUp(m.chat.Height() / 2)
			m.lastContentFP = ""
			return m, nil
		case tea.KeyPgDown:
			m.chat.ScrollDown(m.chat.Height() / 2)
			m.lastContentFP = ""
			return m, nil
		case tea.KeyEnter:
			val := m.input.Value()
			line := strings.TrimSpace(val)
			debugLog("Enter line=%q valLen=%d busy=%v pending=%d pathCmd=%q bare=%q",
				line, len(val), m.busy(), len(m.pending), m.pathPickerCmd(), bareCommand(line))
			// Slash menu open + the typed value is not yet a registered
			// command exactly: Enter completes the highlighted entry
			// instead of submitting (mirrors Tab). When the value IS an
			// exact match — even with longer commands also matching the
			// prefix (e.g. "/omc" alongside "/omc-ab") — fall through to
			// the regular submit path so the user can run the short one.
			if menuOpen && !slashCmdsContain(items, val) {
				pick := items[m.menuIdx].name
				m.input.SetValue(pick)
				m.menuIdx = 0
				m.resetHistoryNav()
				return m, nil
			}
			if line == "" && len(m.pending) == 0 {
				return m, nil
			}
			if m.busy() && (strings.HasPrefix(line, "/") || m.pathPickerCmd() != "" || bareCommand(line) != "") {
				return m, nil
			}
			m.recordInputHistory(val)
			if cmd := m.pathPickerCmd(); cmd != "" {
				target := strings.TrimSpace(m.pathQuery())
				if len(m.pathMatches) > 0 {
					target = m.pathMatches[m.pathIdx]
				}
				m.input.Reset()
				m.refreshPathMatches()
				return m.runPathCommand(cmd, target)
			}
			if cmd := bareCommand(line); cmd != "" {
				m.input.Reset()
				return m.runPathCommand(cmd, "")
			}
			m.input.Reset()
			m.menuIdx = 0
			if strings.HasPrefix(line, "/") {
				return m.handleCommand(line)
			}
			return m.sendToProvider(val)
		}
	}

	return m, m.updateComposer(msg)
}

func (m *model) updateComposer(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.historyIdx >= 0 && m.historyIdx < len(m.inputHistory) &&
		m.input.Value() != m.inputHistory[m.historyIdx] {
		m.resetHistoryNav()
	}
	if items := m.filterSlashCmds(); m.menuIdx >= len(items) {
		m.menuIdx = 0
	}
	if !m.busy() {
		m.refreshPathMatches()
	} else {
		m.pathMatches = nil
		m.pathIdx = 0
	}
	return cmd
}

func (m model) updateShellInput(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	running := m.shellCh != nil
	isCtrlC := msg.Mod == tea.ModCtrl && msg.Code == 'c'
	isEsc := msg.Mod == 0 && msg.Code == tea.KeyEsc

	if isCtrlC {
		if running {
			m.killShellProc()
			return m, nil
		}
		m = m.exitShellMode()
		return m, nil
	}
	if isEsc {
		if running {
			return m, nil
		}
		m = m.exitShellMode()
		return m, nil
	}
	if currentKeyMap().Matches(ActionWorktreeLink, msg) {
		return m.toggleWorktreeLink()
	}
	if running {
		if msg.Mod == 0 && msg.Code == tea.KeyEnter {
			return m, nil
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
	isBackspace := msg.Mod == 0 && msg.Code == tea.KeyBackspace
	if isBackspace && m.input.Value() == "" {
		if m.shellBsArmed {
			m = m.exitShellMode()
			return m, nil
		}
		m.shellBsArmed = true
		return m, nil
	}
	m.shellBsArmed = false

	if msg.Mod == 0 {
		switch msg.Code {
		case tea.KeyUp:
			if m.shellHistoryIdx >= 0 || m.input.Line() == 0 {
				if m.shellHistoryPrev() {
					return m, nil
				}
			}
		case tea.KeyDown:
			if m.shellHistoryIdx >= 0 {
				m.shellHistoryNext()
				return m, nil
			}
		case tea.KeyEnter:
			val := m.input.Value()
			if strings.TrimSpace(val) == "" {
				return m, nil
			}
			m.recordShellHistory(val)
			m.input.Reset()
			m.appendUser(val)
			cmd := m.startShellCmd(val)
			return m, cmd
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.shellHistoryIdx >= 0 && m.input.Value() != m.shellHistory[m.shellHistoryIdx] {
		m.resetShellHistoryNav()
	}
	return m, cmd
}

func (m model) exitShellMode() model {
	m.shellMode = false
	m.shellBsArmed = false
	m.input.Reset()
	m.resetShellHistoryNav()
	m.refreshPathMatches()
	return m
}

func (m *model) recordShellHistory(val string) {
	m.resetShellHistoryNav()
	if val == "" {
		return
	}
	if n := len(m.shellHistory); n > 0 && m.shellHistory[n-1] == val {
		return
	}
	m.shellHistory = append(m.shellHistory, val)
}

func (m *model) resetShellHistoryNav() {
	m.shellHistoryIdx = -1
	m.shellHistoryDraft = ""
}

func (m *model) shellHistoryPrev() bool {
	if len(m.shellHistory) == 0 {
		return false
	}
	if m.shellHistoryIdx == -1 {
		m.shellHistoryDraft = m.input.Value()
		m.shellHistoryIdx = len(m.shellHistory) - 1
	} else if m.shellHistoryIdx > 0 {
		m.shellHistoryIdx--
	} else {
		return true
	}
	m.input.SetValue(m.shellHistory[m.shellHistoryIdx])
	m.input.CursorEnd()
	return true
}

func (m *model) shellHistoryNext() {
	if m.shellHistoryIdx == -1 {
		return
	}
	m.shellHistoryIdx++
	if m.shellHistoryIdx >= len(m.shellHistory) {
		draft := m.shellHistoryDraft
		m.shellHistoryIdx = -1
		m.shellHistoryDraft = ""
		if draft != "" {
			m.input.SetValue(draft)
			m.input.CursorEnd()
		} else {
			m.input.Reset()
		}
	} else {
		m.input.SetValue(m.shellHistory[m.shellHistoryIdx])
		m.input.CursorEnd()
	}
}

func (m model) updateCancelTurnConfirm(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.Mod == tea.ModCtrl && msg.Code == 'c':
		return m.applyCancelTurnConfirm()
	case msg.Code == tea.KeyEsc, msg.Code == 'n' && msg.Mod == 0:
		m.cancelTurnConfirming = false
		m.cancelTurnChoice = 0
		return m, nil
	case msg.Code == 'y' && msg.Mod == 0:
		return m.applyCancelTurnConfirm()
	case msg.Code == tea.KeyLeft, msg.Code == 'h' && msg.Mod == 0:
		m.cancelTurnChoice = 0
		return m, nil
	case msg.Code == tea.KeyRight, msg.Code == 'l' && msg.Mod == 0:
		m.cancelTurnChoice = 1
		return m, nil
	case msg.Code == tea.KeyTab:
		m.cancelTurnChoice = 1 - m.cancelTurnChoice
		return m, nil
	case msg.Code == tea.KeyEnter:
		if m.cancelTurnChoice == 1 {
			return m.applyCancelTurnConfirm()
		}
		m.cancelTurnConfirming = false
		m.cancelTurnChoice = 0
		return m, nil
	}
	return m, nil
}

func (m model) applyCancelTurnConfirm() (tea.Model, tea.Cmd) {
	m.cancelTurnConfirming = false
	m.cancelTurnChoice = 0
	mm, cmd := m.cancelTurn()
	return mm, cmd
}

func (m model) cancelTurn() (model, tea.Cmd) {
	if !m.busy() {
		return m, nil
	}
	m.responseActive = false
	globalCoordinator.CancelWorkflow(m.id)
	m.appendHistory(outputStyle.Render(dimStyle.Render("✗ cancelled")))
	return m, nil
}

func (m *model) dismissCancelTurnConfirmIfIdle() {
	if !m.busy() {
		m.cancelTurnConfirming = false
		m.cancelTurnChoice = 0
	}
}

func (m model) updateCloseTabConfirm(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case currentKeyMap().Matches(ActionTabClose, msg):
		m.closeTabConfirming = false
		return m, closeTabCmd(m.id)
	case msg.Mod == tea.ModCtrl && msg.Code == 'c':
		m.closeTabConfirming = false
		m.closeTabChoice = 0
		return m, nil
	case msg.Code == tea.KeyEsc, msg.Code == 'n' && msg.Mod == 0:
		m.closeTabConfirming = false
		m.closeTabChoice = 0
		return m, nil
	case msg.Code == 'y' && msg.Mod == 0:
		m.closeTabConfirming = false
		return m, closeTabCmd(m.id)
	case msg.Code == tea.KeyLeft, msg.Code == 'h' && msg.Mod == 0:
		m.closeTabChoice = 0
		return m, nil
	case msg.Code == tea.KeyRight, msg.Code == 'l' && msg.Mod == 0:
		m.closeTabChoice = 1
		return m, nil
	case msg.Code == tea.KeyTab:
		m.closeTabChoice = 1 - m.closeTabChoice
		return m, nil
	case msg.Code == tea.KeyEnter:
		if m.closeTabChoice == 1 {
			m.closeTabConfirming = false
			return m, closeTabCmd(m.id)
		}
		m.closeTabConfirming = false
		m.closeTabChoice = 0
		return m, nil
	}
	return m, nil
}

func (m model) updateMergePRConfirm(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.Code == tea.KeyEsc, msg.Code == 'n' && msg.Mod == 0:
		m.mergePRConfirming = false
		m.mergePRChoice = 0
		m.mergePRReason = ""
		m.mergePRItem = issue{}
		return m, nil
	case msg.Code == 'y' && msg.Mod == 0:
		return m.applyPRMergeConfirm()
	case msg.Code == tea.KeyLeft, msg.Code == 'h' && msg.Mod == 0:
		m.mergePRChoice = 0
		return m, nil
	case msg.Code == tea.KeyRight, msg.Code == 'l' && msg.Mod == 0:
		m.mergePRChoice = 1
		return m, nil
	case msg.Code == tea.KeyTab:
		m.mergePRChoice = 1 - m.mergePRChoice
		return m, nil
	case msg.Code == tea.KeyEnter:
		if m.mergePRChoice == 1 {
			return m.applyPRMergeConfirm()
		}
		m.mergePRConfirming = false
		m.mergePRChoice = 0
		m.mergePRReason = ""
		m.mergePRItem = issue{}
		return m, nil
	}
	return m, nil
}

func (m model) applyPRMergeConfirm() (tea.Model, tea.Cmd) {
	s := m.issueStateForScreen(screenPRs)
	m.mergePRConfirming = false
	m.mergePRChoice = 0
	reason := m.mergePRReason
	m.mergePRReason = ""
	it := m.mergePRItem
	m.mergePRItem = issue{}
	if s == nil {
		return m, nil
	}
	merger, ok := s.provider.(IssueMerger)
	if !ok {
		return m, m.toast.show("merge not supported for this provider")
	}
	_ = reason
	ctx := s.beginLoad()
	s.loading = true
	s.loadingMessage = fmt.Sprintf("Merging %s #%d...", s.mergeLabel(), it.number)
	s.loadingFrame = 0
	s.loadErr = nil
	cmd := func() tea.Msg {
		err := merger.Merge(ctx, s.projectCfg, s.cwd, it)
		return issueMergeDoneMsg{
			tabID:  m.id,
			screen: s.screen,
			item:   it,
			err:    err,
		}
	}
	return m, tea.Batch(issueLoadingTickCmd(m.id, s.screen), cmd)
}

func (m model) updatePicker(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if currentKeyMap().Matches(ActionTabClose, msg) {
		return m, closeTabCmd(m.id)
	}
	if msg.Mod == tea.ModCtrl && msg.Code == 'c' {
		m.mode = modeInput
		return m, nil
	}
	switch {
	case msg.Code == tea.KeyEsc:
		m.mode = modeInput
		return m, nil
	case listNavPrev(msg):
		m.pickerIdx = listNavWrap(m.pickerIdx, -1, len(m.sessions))
	case listNavNext(msg):
		m.pickerIdx = listNavWrap(m.pickerIdx, +1, len(m.sessions))
	case msg.Code == tea.KeyEnter:
		if len(m.sessions) > 0 {
			return m.resumeVirtualSession(m.sessions[m.pickerIdx])
		}
	}
	return m, nil
}

// resumeVirtualSession wires the picker's selection into the tab.
// Every entry is a VirtualSession id; the current tab's provider
// decides which native session to load:
//
//   - the VS already has a mapping for this provider → resume that
//     native id directly (m.sessionID set, provider.LoadHistory runs)
//   - the VS has no mapping for this provider → render history via
//     a source provider that does have a mapping (so the user sees
//     the conversation), but leave m.sessionID empty so the next
//     user turn starts a fresh native session on the current
//     provider. providerDoneMsg's upsert then records the fresh
//     native id under the same VS id.
func (m model) resumeVirtualSession(entry sessionEntry) (tea.Model, tea.Cmd) {
	m.killProc()
	store, err := loadVirtualSessions()
	if err != nil {
		m.appendHistory(outputStyle.Render(errStyle.Render(
			"could not load sessions.json: " + err.Error())))
		m.mode = modeInput
		return m, nil
	}
	vs := store.findByID(entry.virtualSessionID)
	if vs == nil {
		m.appendHistory(outputStyle.Render(errStyle.Render(
			"virtual session " + short(entry.virtualSessionID) + " not found")))
		m.mode = modeInput
		return m, nil
	}
	m.virtualSessionID = vs.ID
	m.mode = modeInput
	m.history = nil
	m.transcript = nil
	m.responseActive = false
	m.addedDirs = append([]string(nil), vs.AddedDirs...)
	// The tab now hosts a different conversation: clear the meters. The
	// history load that follows restores them from the session's usage
	// records.
	m.clearUsage()
	// Rehydrate the sidebar-card title: the persisted LLM title when
	// one was generated, else the recorded first-prompt preview.
	m.tabTitle = vs.Title
	if m.tabTitle == "" && vs.Preview != "" {
		m.tabTitle = fallbackTabTitle(vs.Preview)
	}
	m.tabTopic = vs.Topic

	providerID := m.provider.ID()
	// Reuse the cached native id only when the current provider was
	// also the last writer (or no last-writer recorded, treated as
	// benign). A stale mapping — one provider's id cached before
	// another provider took subsequent turns — would strand the newer
	// turns on the other provider's file; translating from
	// VS.LastProvider is the only way to pick up the canonical state.
	if ref, ok := vs.ProviderSessions[providerID]; ok && ref.SessionID != "" &&
		(vs.LastProvider == "" || vs.LastProvider == providerID) {
		m.sessionID = ref.SessionID
		m.sessionMinted = false
		m.resumeCwd = ref.Cwd
		// Realign m.worktreeName with the resumed ref's cwd so a
		// subsequent swap-before-first-fork (Ctrl+M) doesn’t translate
		// at the wrong cwd. Worktree refs hand over their name; project
		// -root refs clear any stale name carried over from whatever
		// the tab held before /resume.
		m.worktreeName = worktreeNameFromCwd(ref.Cwd)
		m.appendHistory(outputStyle.Render(dimStyle.Render(
			fmt.Sprintf("loading session %s…", short(vs.ID)))))
		return m, loadHistoryCmd(m.id, m.provider, ref.SessionID, vs.ID, false)
	}

	// Translate from VS.LastProvider (or a registry-order fallback
	// when LastProvider isn't registered): materialize a fresh
	// native session on the current provider with the last-writer's
	// turns, then resume that. The mapping for the current provider
	// is overwritten so the next swap picks up from here.
	m.sessionID = ""
	m.sessionMinted = false
	m.resumeCwd = ""
	sourceProv, sourceRef, ok := pickSourceProvider(vs)
	if !ok {
		m.appendHistory(outputStyle.Render(dimStyle.Render(
			fmt.Sprintf("resumed %s — no prior provider history to replay", short(vs.ID)))))
		return m, nil
	}
	// Recover a worktree name from the source provider's ref so the
	// materialized native session for the current provider lands where
	// the canonical conversation already lived. Only fall back to
	// another provider's worktree when the source ref has lost its cwd
	// entirely; an explicit project-root source must stay project-root.
	worktreeName := worktreeNameFromCwd(sourceRef.Cwd)
	if worktreeName == "" && sourceRef.Cwd == "" {
		worktreeName = worktreeNameFromVS(vs, sourceProv.ID())
	}
	m.worktreeName = worktreeName
	m.testBusy = true
	m.status = "translating session…"
	m.appendHistory(outputStyle.Render(dimStyle.Render(
		fmt.Sprintf("translating %s from %s → %s…",
			short(vs.ID), sourceProv.DisplayName(), m.provider.DisplayName()))))
	return m, translateVSCmd(translateVSReq{
		tabID:           m.id,
		target:          m.provider,
		vsID:            vs.ID,
		workspace:       m.cwd,
		nativeCwd:       nativeCwdForUpsert(m.cwd, worktreeName),
		source:          sourceProv,
		sourceSessionID: sourceRef.SessionID,
	})
}

// pickSourceProvider returns a registered provider that has a native
// session recorded on the VS, preferring LastProvider and falling
// back to registry order. ok=false means no registered provider has
// a mapping on this VS (empty or stranded-by-provider-unregister).
func pickSourceProvider(vs *VirtualSession) (Provider, ProviderSessionRef, bool) {
	if vs == nil {
		return nil, ProviderSessionRef{}, false
	}
	tryID := func(id string) (Provider, ProviderSessionRef, bool) {
		ref, ok := vs.ProviderSessions[id]
		if !ok || ref.SessionID == "" {
			return nil, ProviderSessionRef{}, false
		}
		for _, p := range providerRegistry {
			if p.ID() == id {
				return p, ref, true
			}
		}
		return nil, ProviderSessionRef{}, false
	}
	if p, ref, ok := tryID(vs.LastProvider); ok {
		return p, ref, true
	}
	for _, p := range providerRegistry {
		if p, ref, ok := tryID(p.ID()); ok {
			return p, ref, true
		}
	}
	return nil, ProviderSessionRef{}, false
}

func (m model) handleCommand(line string) (tea.Model, tea.Cmd) {
	cmd, _, _ := strings.Cut(line, " ")
	if invalid := validateAskCwd(m.cwd); invalid.Msg != "" {
		switch cmd {
		case "/resume", "/new", "/clear", "/effort", "/config", "/workflows", "/watchers", "/skills", "/savings", "/memory", "/quit":
			// Pure UI commands are still safe to run when ask's cwd
			// is invalid — they don't start a session. Blocking them
			// would also strand the user without a way to fix things
			// (e.g. /config to flip worktree off). /resume is the
			// only exception: it pulls a session list scoped to cwd
			// and the user could pick something that triggers a
			// resume-and-send sequence we'd then have to refuse
			// asymmetrically. Easier to just block /resume here.
			if cmd == "/resume" {
				m.appendHistory(outputStyle.Render(errStyle.Render(invalid.Msg)))
				return m, nil
			}
		default:
			// Provider slash commands (or unknown ones) end up
			// dispatched via sendToProvider → start a session, which
			// we must refuse the same way as a plain user message.
			// sendToProvider has its own gate, but inserting the
			// error here keeps the message ordering clean (no leaked
			// "user typed X" entry for slash dispatches that would
			// be immediately followed by the error).
			m.appendHistory(outputStyle.Render(errStyle.Render(invalid.Msg)))
			return m, nil
		}
	}
	switch cmd {
	case "/resume":
		return m, loadSessionsCmd(m.id, m.cwd)
	case "/new", "/clear":
		m.killProc()
		m.sessionID = ""
		m.sessionMinted = false
		m.resumeCwd = ""
		m.worktreeName = ""
		m.virtualSessionID = ""
		m.history = nil
		m.transcript = nil
		m.responseActive = false
		m.addedDirs = nil
		m.pendingWorkflow = nil
		m.tabTitle = ""
		m.tabTopic = ""
		m.clearUsage()
		(&m).clearSelection()
		m.appendHistory(outputStyle.Render(promptStyle.Render("✓ new session")))
		return m, nil
	case "/add-dir":
		// Bare /add-dir from the slash menu (no path). Arg-supplied
		// runs go through the path picker, which dispatches to doAddDir
		// before handleCommand sees the line.
		m.appendHistory(outputStyle.Render(errStyle.Render(
			"/add-dir: missing directory argument")))
		return m, nil
	case "/effort":
		m = m.startEffortPicker()
		return m, nil
	case "/config":
		m = m.startConfigModal()
		return m, nil
	case "/skills":
		_, args, _ := strings.Cut(line, " ")
		return m.handleSkillsCommand(strings.TrimSpace(args))
	case "/savings":
		return m.openSavings(), nil
	case "/memory":
		return m.openMemoryBrowser()
	case "/workflows":
		// /workflows opens the builder. Same flow as Ctrl+W: drop
		// any in-flight issues query so re-entry to the issues
		// screen later doesn't stack chunks.
		if isIssueScreen(m.screen) {
			m.discardIssueScreenState(m.screen)
		}
		m = m.switchScreen(screenWorkflows)
		if m.workflowsBuilder == nil {
			m.workflowsBuilder = newWorkflowsBuilderState(m.cwd)
		} else {
			m.workflowsBuilder.refreshItems()
		}
		return m, modelCatalogRefreshCmd(false)
	case "/watchers":
		return m.enterWatchersScreen()
	case "/quit":
		return m, func() tea.Msg { return quitAppMsg{} }
	}
	bare := strings.TrimPrefix(cmd, "/")
	for _, e := range m.providerSlashCmds {
		if e.Name == bare {
			return m.sendToProvider(line)
		}
	}
	m.appendHistory(outputStyle.Render(errStyle.Render("unknown command: " + cmd)))
	return m, nil
}

func persistSlashCmdsCmd(p Provider, cmds []providerSlashEntry) tea.Cmd {
	return func() tea.Msg {
		settings := p.LoadSettings()
		settings.SlashCommands = cmds
		if err := p.SaveSettings(settings); err != nil {
			debugLog("SaveSettings err: %v", err)
		}
		return nil
	}
}

func (m *model) recordInputHistory(val string) {
	m.resetHistoryNav()
	if val == "" {
		return
	}
	if n := len(m.inputHistory); n > 0 && m.inputHistory[n-1] == val {
		return
	}
	m.inputHistory = append(m.inputHistory, val)
}

func (m *model) resetHistoryNav() {
	m.historyIdx = -1
	m.historyDraft = ""
}

func (m *model) historyPrev() bool {
	if len(m.inputHistory) == 0 {
		return false
	}
	if m.historyIdx == -1 {
		m.historyDraft = m.input.Value()
		m.historyIdx = len(m.inputHistory) - 1
	} else if m.historyIdx > 0 {
		m.historyIdx--
	} else {
		return true
	}
	m.input.SetValue(m.inputHistory[m.historyIdx])
	m.input.CursorEnd()
	return true
}

func (m *model) historyNext() {
	if m.historyIdx == -1 {
		return
	}
	m.historyIdx++
	if m.historyIdx >= len(m.inputHistory) {
		draft := m.historyDraft
		m.historyIdx = -1
		m.historyDraft = ""
		if draft != "" {
			m.input.SetValue(draft)
			m.input.CursorEnd()
		} else {
			m.input.Reset()
		}
	} else {
		m.input.SetValue(m.inputHistory[m.historyIdx])
		m.input.CursorEnd()
	}
}

// slashCmdsContain reports whether typed exactly matches one of items'
// command names. Enter uses it to decide between autocomplete (no
// exact match) and submit (exact match) when the typed value is also
// a strict prefix of longer registered commands. typed must be the
// raw input.Value() so the comparand stays aligned with how
// filterSlashCmds populated items in the first place.
func slashCmdsContain(items []slashCmd, typed string) bool {
	for _, c := range items {
		if c.name == typed {
			return true
		}
	}
	return false
}

func (m model) filterSlashCmds() []slashCmd {
	val := m.input.Value()
	if !strings.HasPrefix(val, "/") {
		return nil
	}
	builtins := append(m.provider.BaseSlashCommands(), appBuiltinSlashCmds...)
	seen := make(map[string]bool, len(builtins))
	var out []slashCmd
	for _, c := range builtins {
		if seen[c.name] {
			continue
		}
		seen[c.name] = true
		if strings.HasPrefix(c.name, val) {
			out = append(out, c)
		}
	}
	for _, e := range m.providerSlashCmds {
		full := "/" + e.Name
		if seen[full] {
			continue
		}
		if strings.HasPrefix(full, val) {
			out = append(out, slashCmd{name: full, desc: e.Description})
		}
	}
	return out
}

// reapBgTaskByAgentID drops the bgTasks entry whose key (task_id) or
// stored value (the spawning Task call's tool_use_id) equals agentID.
// Returns the removed task_id, or "" when nothing matched. Tolerates a
// nil map — late hook deliveries after killProc/providerExitedMsg
// reset bgTasks to nil routinely.
func reapBgTaskByAgentID(bgTasks map[string]string, agentID string) string {
	if agentID == "" || len(bgTasks) == 0 {
		return ""
	}
	if _, ok := bgTasks[agentID]; ok {
		delete(bgTasks, agentID)
		return agentID
	}
	for taskID, toolUseID := range bgTasks {
		if toolUseID != "" && toolUseID == agentID {
			delete(bgTasks, taskID)
			return taskID
		}
	}
	return ""
}

func (m model) sendToProvider(line string) (tea.Model, tea.Cmd) {
	titleCmd := (&m).maybeStartTabTitle(line)
	newM, cmd := m.dispatchProviderTurn(line)
	if titleCmd == nil {
		return newM, cmd
	}
	if cmd == nil {
		return newM, titleCmd
	}
	return newM, tea.Batch(cmd, titleCmd)
}

func (m model) dispatchProviderTurn(line string) (tea.Model, tea.Cmd) {
	images := (&m).sentImages()
	(&m).clearSelection()

	if m.busy() {
		m.appendUserQueued(line, images...)
		args := m.sessionArgs()
		p := m.provider
		pending := append([]pendingAttachment(nil), m.pending...)
		m.pending = nil
		cmd := func() tea.Msg {
			err := globalCoordinator.Dispatch(m.id, p, args, line, pending)
			if err != nil {
				return providerDoneMsg{
					tabID: m.id,
					err:   err,
				}
			}
			return nil
		}
		return m, tea.Batch(cmd, m.spinner.Tick)
	}

	m.responseActive = false
	if m.workflowRun == nil {
		m.appendUser(line, images...)
	}
	if invalid := validateAskCwd(m.cwd); invalid.Msg != "" {
		m.pending = nil
		m.appendHistory(outputStyle.Render(errStyle.Render(invalid.Msg)))
		return m, nil
	}

	// The session id and its virtual session exist from the first message,
	// so a quit before the first turn finishes still saves the tab's
	// conversation.
	if m.workflowRun == nil {
		(&m).preMintNativeSessionIfNeeded()
	}
	// Production: Coordinator background Dispatch!
	args := m.sessionArgs()
	p := m.provider
	pending := append([]pendingAttachment(nil), m.pending...)
	m.pending = nil

	cmd := func() tea.Msg {
		err := globalCoordinator.Dispatch(m.id, p, args, line, pending)
		if err != nil {
			return providerDoneMsg{
				tabID: m.id,
				err:   err,
			}
		}
		return nil
	}

	return m, tea.Batch(cmd, m.spinner.Tick)
}

func (m *model) updateEQ() {
	m.updateEQAt(float64(time.Now().UnixNano()) / 1e9)
}

func (m *model) updateEQAt(t float64) {
	m.eqFrame++

	// 120 BPM in 4/4 time: 1 beat = 0.5s (500ms).
	const beatDuration = 0.5
	beatIndex := int64(math.Floor(t / beatDuration))
	beatPhase := (t - float64(beatIndex)*beatDuration) / beatDuration
	if beatPhase < 0 {
		beatPhase = 0
	} else if beatPhase >= 1.0 {
		beatPhase = math.Mod(beatPhase, 1.0)
	}

	// Pulse envelope:
	// 0.00 - 0.30 (0 - 150ms): Fast rise (attack) using cubic ease-out to peak.
	// 0.30 - 0.85 (150 - 425ms): Slower downfall (decay) using cubic decay to 0.
	// 0.85 - 1.00 (425 - 500ms): Bottomed-out rest at 0 before next pulse.
	var envelope float64
	switch {
	case beatPhase < 0.30:
		r := beatPhase / 0.30
		envelope = 1.0 - math.Pow(1.0-r, 3)
	case beatPhase < 0.85:
		f := (beatPhase - 0.30) / 0.55
		envelope = math.Pow(1.0-f, 3)
	default:
		envelope = 0.0
	}

	for i := 0; i < len(m.eqHeights); i++ {
		// Deterministic pseudo-random peak in [0.50, 1.00] (50% to 100% height) per bar per beat
		seed := uint64(beatIndex*7 + int64(i)*31 + 1337)
		seed = (seed ^ (seed >> 30)) * 0xbf58476d1ce4e5b9
		seed = (seed ^ (seed >> 27)) * 0x94d049bb133111eb
		seed = seed ^ (seed >> 31)
		peak := 0.50 + 0.50*(float64(seed%1000)/1000.0)

		val := int(math.Round(envelope * peak * 7.0))
		if val < 0 {
			val = 0
		} else if val > 7 {
			val = 7
		}
		m.eqHeights[i] = val
	}
}
