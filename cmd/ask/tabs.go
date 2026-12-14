package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	xansi "github.com/charmbracelet/x/ansi"
)

type app struct {
	tabs   []*model
	active int
	nextID int
	width  int
	height int

	// suspending flips on for the single render between Ctrl+Z and the
	// SIGTSTP that tea.Suspend issues. While true, View renders an
	// inline (non-altscreen) message that survives in the user's
	// terminal scrollback once altscreen is exited, so the shell shows
	// "ask backgrounded — type `fg` …" before the prompt comes back.
	// tea.ResumeMsg clears it; the next render re-enters altscreen.
	suspending bool

	// quitting flips on for the single render between the quit (the last
	// tab closing, or /quit) and the QuitMsg that tea.Quit produces. While
	// true, View renders inline (non-altscreen) lines — "last session:
	// <vsID>", and how many saved tabs the next ask reopens — so they end
	// up in the host shell's scrollback after altscreen is torn down;
	// printing from main after p.Run() returns is too late because the
	// shell prompt redraws over wherever altscreen left the cursor.
	// quittingVID is the active tab's resumable session and quittingTabs
	// the number of tabs saved; with neither, quitting stays off so users
	// who never started a session don't see a stray banner.
	quitting     bool
	quittingVID  string
	quittingTabs int

	// sidebarFocus is true while the sidebar tab list owns the
	// keyboard. The list cursor is a.active — there is deliberately
	// no separate selection state.
	sidebarFocus bool

	notifyMode      notifyMode
	notifyCaps      notifyCaps
	notifySeq       *atomic.Uint64
	terminalBlurred bool
}

// newApp wraps the startup tabs — the first tab, or the saved tabs
// restoreSavedTabs reopened — in the app struct. Config is deliberately
// not cached here — openTab reloads from disk so /config toggles made
// between tabs (including the default provider) take effect on the
// very next Ctrl+T.
func newApp(tabs []*model, active int) app {
	nextID := 1
	for _, t := range tabs {
		nextID = max(nextID, t.id+1)
	}
	return app{
		tabs:       tabs,
		active:     active,
		nextID:     nextID,
		width:      tabs[0].width,
		height:     tabs[0].height,
		notifyMode: notifyModeAuto,
		notifySeq:  &atomic.Uint64{},
	}
}

func closeTabCmd(tabID int) tea.Cmd {
	return func() tea.Msg { return closeTabMsg{tabID: tabID} }
}

// suspendApp flips the suspending flag and returns tea.Suspend. The
// flag drives a single non-altscreen frame so the user sees the
// "backgrounded" line in their actual terminal (not buried in ask's
// history), then SIGTSTP fires and the shell prompt comes back. The
// process group also pauses any child processes (shell jobs, stdio
// MCP servers) along with ask; SIGCONT (the shell's `fg`) wakes them,
// ResumeMsg clears the flag,
// and the next render re-enters altscreen.
func (a app) suspendApp() (tea.Model, tea.Cmd) {
	a.suspending = true
	globalWatcherHub.suspend()
	return a, tea.Suspend
}

func (a app) activeTab() *model { return a.tabs[a.active] }

// tabBarHeight always returns 0 — the sidebar is the only tab
// presentation and there is no bottom bar.
func (a app) tabBarHeight() int { return 0 }

func (a app) bodyHeight() int {
	if a.height < 1 {
		return 1
	}
	return a.height
}

func (a app) Init() tea.Cmd {
	cmds := make([]tea.Cmd, 0, len(a.tabs)+2)
	for _, t := range a.tabs {
		cmds = append(cmds, t.Init())
	}
	// Keep subscription plan usage limits in the sidebar current: arm the
	// refresh tick, and poll immediately for every open PlanUsageProvider so
	// the footer appears without waiting a full interval.
	cmds = append(cmds, planUsageTickCmd())
	cmds = append(cmds, a.planUsageFetchCmds()...)
	cmds = append(cmds, watcherTickCmd(), watcherPollCmd(globalWatcherHub))
	cmds = append(cmds, notifyProbeCmd())
	return tea.Batch(cmds...)
}

func (a app) Update(msg tea.Msg) (next tea.Model, cmd tea.Cmd) {
	if herdrPane != nil {
		defer func() {
			if na, ok := next.(app); ok {
				herdrPane.Report(na.herdrStatus())
			}
		}()
	}
	if tabStore != nil {
		defer func() {
			if na, ok := next.(app); ok {
				tabStore.save(na.snapshotTabs())
			}
		}()
	}
	// Registered last so it runs first: the saved tabs record the
	// settled unread state.
	defer func() {
		if na, ok := next.(app); ok {
			na.trackAttention()
		}
	}()
	switch m := msg.(type) {
	case closeTabMsg:
		return a.closeTab(m.tabID)
	case quitAppMsg:
		return a.quitApp()

	case tea.FocusMsg:
		a.notifyCaps.focusReporting = true
		a.terminalBlurred = false
		return a, nil
	case tea.BlurMsg:
		a.notifyCaps.focusReporting = true
		a.terminalBlurred = true
		return a, nil
	case tea.ModeReportMsg:
		if m.Mode == xansi.ModeFocusEvent && (m.Value.IsSet() || m.Value.IsReset()) {
			a.notifyCaps.focusReporting = true
		}
		return a, nil
	case uv.UnknownOscEvent:
		if detectOSC99Support(string(m)) {
			a.notifyCaps.osc99 = true
		}
		return a, nil
	case notifyModeChangedMsg:
		a.notifyMode = m.mode
		return a, nil

	case tea.ResumeMsg:
		a.suspending = false
		// herdr dropped ask from the pane while its shell prompt was back.
		herdrPane.Reclaim()
		globalWatcherHub.resume()
		return a, notifyProbeCmd()

	case watcherTickMsg:
		return a, tea.Batch(watcherTickCmd(), watcherPollCmd(globalWatcherHub))
	case watchersChangedMsg:
		// The sidebar redraws from the hub on its own; the active tab hears
		// it so an open /watchers screen can refresh what it loaded.
		return a.dispatchActive(m)
	case watcherApprovalClosedMsg:
		return a.broadcast(m)
	case continueWatcherRunMsg:
		return a.continueWatcherRun(m)

	case tea.WindowSizeMsg:
		a.width = m.Width
		a.height = m.Height
		return a.broadcastResize()

	case tea.KeyPressMsg:
		m = normalizeKeyPressMsg(m)
		km := currentKeyMap()
		switch {
		case km.Matches(ActionAppSuspend, m):
			return a.suspendApp()
		case km.Matches(ActionTabNew, m):
			a.sidebarFocus = false
			return a.openTab()
		case km.Matches(ActionTabPrev, m):
			return a.switchTab(a.active - 1)
		case km.Matches(ActionTabNext, m):
			return a.switchTab(a.active + 1)
		case km.Matches(ActionTabPrevAlt, m):
			return a.switchTab(a.active - 1)
		case km.Matches(ActionTabNextAlt, m):
			return a.switchTab(a.active + 1)
		case km.Matches(ActionTabNextAttention, m):
			return a.focusNextAttention()
		}
		if a.sidebarVisible() {
			if nm, cmd, handled := a.handleSidebarKey(m); handled {
				return nm, cmd
			}
		}
		return a.dispatchActive(msg)

	case tea.MouseClickMsg:
		// Left clicks landing on the sidebar column switch to the card
		// under the cursor; chrome rows absorb. Right clicks (and macOS
		// Ctrl+left clicks) still go to the active tab so copying a
		// selection works even when the pointer rests over the sidebar.
		if a.sidebarVisible() && m.X >= a.bodyWidth() && m.Button == tea.MouseLeft && m.Mod&tea.ModCtrl == 0 {
			if a.sidebarWatchersAt(m.Y) {
				a.sidebarFocus = false
				t := a.activeTab()
				if t.modalOpen() {
					return a, nil
				}
				nm, cmd := t.enterWatchersScreen()
				*a.tabs[a.active] = nm
				return a, cmd
			}
			if idx, label, more := a.sidebarEntryAt(m.Y); idx >= 0 {
				if idx != a.active {
					a.activeTab().closeSubagentView()
				}
				newA, _ := a.focusTab(idx)
				t := newA.tabs[idx]
				switch {
				case label != "":
					nm, cmd := t.openSubagent(label)
					*t = nm
					return newA, cmd
				case more:
					t.closeSubagentView()
					*t = t.openJobsPanel()
					return newA, nil
				}
				t.closeSubagentView()
				return newA, nil
			}
			return a, nil
		}
		return a.dispatchActive(msg)

	case tea.MouseWheelMsg:
		// Wheel events over the sidebar must not scroll the chat
		// underneath — absorb them.
		if a.sidebarVisible() && m.X >= a.bodyWidth() {
			return a, nil
		}
		return a.dispatchActive(msg)

	case tea.MouseMotionMsg, tea.MouseReleaseMsg,
		tea.PasteMsg, imagePastedMsg:
		return a.dispatchActive(msg)

	case spawnWorkflowTabMsg:
		return a.supplantWorkflow(m)
	case openPromptTabMsg:
		return a.openPromptTab(m)
	case focusTabMsg:
		idx := a.indexOfTab(m.tabID)
		if idx < 0 {
			return a, nil
		}
		newA, _ := a.focusTab(idx)
		return newA, nil
	case workflowRunStartStepMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case workflowRunStepDoneMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case workflowStatusChangedMsg:
		return a.broadcast(msg)
	case extensionsChangedMsg:
		// Skills/agents/plugins changed on disk: every tab re-registers
		// its slash commands and an open browser rebuilds.
		return a.broadcast(msg)
	case mcpServersChangedMsg:
		return a.broadcast(msg)
	case mcpStatusChangedMsg:
		return a.broadcast(msg)
	case skillsBrowserOpDoneMsg:
		return a.dispatchByTabID(m.tabID, msg)

	case askToolRequestMsg:
		return a.dispatchModalRequest(m.tabID, msg, modeAskQuestion, "Answer required")
	case finalizedPlanRequestMsg:
		return a.dispatchModalRequest(m.tabID, msg, modeFinalizedPlan, "Plan prepared for review")
	case approvalRequestMsg:
		if name, parked := globalWatcherHub.parkApprovalNamed(m); parked {
			isActive := a.activeTab().screen == screenWatchers
			return a, a.notifyTabCmd(notifyAwaitingInput, isActive, watcherNotificationTitle(name), approvalNotificationBody(m.toolName), true)
		}
		return a.dispatchModalRequest(m.tabID, msg, modeApproval, approvalNotificationBody(m.toolName))
	case sudoPasswordRequestedMsg:
		return a.dispatchModalRequest(m.tabID, msg, modeSudoPassword, "Password required for sudo")
	case sudoPasswordDismissMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case mcpAuthPromptRequestedMsg:
		return a.dispatchModalRequest(m.tabID, msg, modeMCPAuth, mcpAuthNotificationBody(m.serverName))
	case mcpAuthDismissMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case turnCompleteMsg:
		return a.handleTurnComplete(m)
	case WorkflowDoneMsg:
		return a.handleWorkflowFinished(m.TabID, msg, false)
	case WorkflowFailedMsg:
		return a.handleWorkflowFinished(m.TabID, msg, true)
	case shellBatchMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case providerInitLoadedMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case sessionsLoadedMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case startupResumeMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case historyLoadedMsg:
		return a.dispatchByTabID(m.tabID, msg)
	case virtualSessionMaterializedMsg:
		return a.dispatchByTabID(m.tabID, msg)

	case toastShowMsg:
		return a.dispatchToast(m.id, msg)
	case toastExpireMsg:
		return a.dispatchToast(m.id, msg)

	case planUsageTickMsg:
		// Re-arm the tick unconditionally so a subscription-provider tab opened
		// later starts refreshing within one interval; only poll providers that
		// have at least one open tab.
		cmds := append([]tea.Cmd{planUsageTickCmd()}, a.planUsageFetchCmds()...)
		return a, tea.Batch(cmds...)
	case planUsageRefreshedMsg:
		// The fetch already updated the providers cache; returning re-renders
		// the sidebar footer from it.
		return a, nil

	default:
		// proc-tagged messages (streamStatusMsg, providerDoneMsg, etc.) and
		// other broadcast candidates: let every tab filter by its own proc.
		return a.broadcast(msg)
	}
}

func (a app) View() tea.View {
	if a.suspending {
		// Render inline (no altscreen) so the message survives in the
		// shell's scrollback after SIGTSTP releases the terminal.
		return tea.View{Content: "ask backgrounded — type `fg` to bring it back\n"}
	}
	if a.quitting {
		// Same trick as suspending: AltScreen=false on the last frame
		// before QuitMsg fires, so cursed_renderer.close exits altscreen
		// and the inline content lands in the host terminal scrollback.
		return tea.View{Content: a.quitBanner()}
	}
	v := a.activeTab().View()
	body := bodyContentAtHeight(v.Content, a.height)
	v.Content = joinBodySidebar(body, a.renderSidebar(), a.bodyWidth())
	if overlay := a.activeTab().modelPickerOverlay(a.width, a.height); overlay != "" {
		// The picker is the one overlay that covers the whole frame,
		// sidebar included, so it is drawn here rather than in the tab.
		v.Content = drawOverlayCentered(v.Content, overlay, a.width, a.height)
		v.Cursor = nil
	}
	if overlay := a.activeTab().skillsBrowserOverlay(a.width, a.height); overlay != "" {
		v.Content = drawOverlayCentered(v.Content, overlay, a.width, a.height)
		v.Cursor = nil
	}
	if overlay := a.activeTab().savingsOverlay(a.width, a.height); overlay != "" {
		v.Content = drawOverlayCentered(v.Content, overlay, a.width, a.height)
		v.Cursor = nil
	}
	if overlay := a.activeTab().memoryOverlay(a.width, a.height); overlay != "" {
		v.Content = drawOverlayCentered(v.Content, overlay, a.width, a.height)
		v.Cursor = nil
	}
	if overlay := a.activeTab().configOverlay(a.width, a.height); overlay != "" {
		v.Content = drawOverlayCentered(v.Content, overlay, a.width, a.height)
		v.Cursor = nil
	}
	if a.sidebarFocus {
		// The list owns the keyboard; a blinking caret in the
		// input would claim otherwise.
		v.Cursor = nil
	}
	return v
}

func bodyContentAtHeight(content string, height int) string {
	if height < 1 {
		height = 1
	}
	content = strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(content, "\n")
	switch {
	case len(lines) > height:
		lines = lines[:height]
	case len(lines) < height:
		lines = append(lines, make([]string, height-len(lines))...)
	}
	return strings.Join(lines, "\n")
}

// dispatchActive forwards a message to the currently active tab only.
func (a app) dispatchActive(msg tea.Msg) (tea.Model, tea.Cmd) {
	newM, cmd := a.activeTab().Update(msg)
	if mm, ok := newM.(model); ok {
		*a.tabs[a.active] = mm
	}
	return a, cmd
}

// dispatchByTabID forwards a message to the tab with the matching id.
// Messages aimed at a tab that no longer exists are silently dropped — the
// reply channels on the sender will time out / be closed by the bridge.
func (a app) dispatchByTabID(tabID int, msg tea.Msg) (tea.Model, tea.Cmd) {
	idx := a.indexOfTab(tabID)
	if idx < 0 {
		// If an ask/approval request targets a dead tab, respond so the
		// blocked MCP call unwinds cleanly.
		switch m := msg.(type) {
		case askToolRequestMsg:
			if m.reply != nil {
				m.reply <- askReply{cancelled: true}
			}
		case finalizedPlanRequestMsg:
			if m.reply != nil {
				m.reply <- finalizedPlanReply{cancelled: true}
			}
		case approvalRequestMsg:
			if m.reply != nil {
				m.reply <- approvalReply{allow: false}
			}
		case sudoPasswordRequestedMsg:
			if m.reply != nil {
				m.reply <- sudoPasswordReply{cancelled: true}
			}
		case mcpAuthPromptRequestedMsg:
			if m.reply != nil {
				m.reply <- mcpAuthReply{cancelled: true}
			}
		}
		return a, nil
	}
	// MCP requests park on the target tab's modal state — the ⚠ badge
	// on the sidebar card tells the user to switch. Focus theft is
	// hostile, so the request waits for the user to switch tabs.
	newM, cmd := a.tabs[idx].Update(msg)
	if mm, ok := newM.(model); ok {
		*a.tabs[idx] = mm
	}
	return a, cmd
}

// shouldNotify reports whether an event should emit a desktop notification
// and whether the terminal should be instructed to present it even when
// focused (used for background tabs awaiting input).
func (a app) shouldNotify(kind notifyKind, isActiveTab bool) (send bool, forceShow bool) {
	if a.notifyMode == notifyModeOff {
		return false, false
	}
	if kind == notifyAwaitingInput && !isActiveTab {
		return true, true
	}
	if a.notifyCaps.focusReporting && !a.terminalBlurred {
		return false, false
	}
	return true, false
}

func (a app) notifyTabCmd(kind notifyKind, isActiveTab bool, title, body string, urgent bool) tea.Cmd {
	send, forceShow := a.shouldNotify(kind, isActiveTab)
	if !send {
		return nil
	}
	n := desktopNotification{
		Title:     title,
		Body:      body,
		Urgent:    urgent,
		ForceShow: forceShow,
	}
	return selectNotifier(
		a.notifyMode,
		a.notifyCaps,
		forceShow,
		notifyGOOS,
		notifyGetenv,
		notifyLookPath,
		notifyRun,
		a.notifySeq,
	).Send(n)
}

func approvalNotificationBody(toolName string) string {
	if toolName == "" {
		return "Tool call approval required"
	}
	return "Tool approval required: " + toolName
}

func mcpAuthNotificationBody(serverName string) string {
	if serverName == "" {
		return "MCP server authorization required"
	}
	return "Authorization required: " + serverName
}

func (a app) dispatchModalRequest(tabID int, msg tea.Msg, wantMode viewMode, body string) (tea.Model, tea.Cmd) {
	idx := a.indexOfTab(tabID)
	var prevMode viewMode
	var prevPending int
	if idx >= 0 {
		prevMode = a.tabs[idx].mode
		prevPending = len(a.tabs[idx].pendingModals)
	}
	next, cmd := a.dispatchByTabID(tabID, msg)
	na, ok := next.(app)
	if !ok || idx < 0 || idx >= len(na.tabs) {
		return next, cmd
	}
	t := na.tabs[idx]
	accepted := t.workflowRun == nil &&
		((t.mode == wantMode && prevMode != wantMode) || len(t.pendingModals) > prevPending)
	if !accepted {
		return na, cmd
	}
	nc := na.notifyTabCmd(notifyAwaitingInput, idx == na.active, notificationTitle(t.sidebarTitle()), body, true)
	if nc == nil {
		return na, cmd
	}
	return na, tea.Batch(cmd, nc)
}

func (a app) handleTurnComplete(msg turnCompleteMsg) (tea.Model, tea.Cmd) {
	type doneTab struct {
		idx    int
		failed bool
	}
	var done []doneTab
	for i, t := range a.tabs {
		if t.matchesTabID(msg.tabID, msg.proc) && t.workflowRun == nil && t.pendingWorkflow == nil && !t.lastTurnCancelled {
			done = append(done, doneTab{idx: i, failed: t.lastTurnFailed})
		}
	}
	next, cmd := a.broadcast(msg)
	na, ok := next.(app)
	if !ok || len(done) == 0 {
		return next, cmd
	}
	var cmds []tea.Cmd
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	for _, d := range done {
		if d.idx >= len(na.tabs) {
			continue
		}
		body := "Turn completed"
		if d.failed {
			body = "Turn failed"
		}
		if nc := na.notifyTabCmd(notifyDone, d.idx == na.active, notificationTitle(na.tabs[d.idx].sidebarTitle()), body, d.failed); nc != nil {
			cmds = append(cmds, nc)
		}
	}
	if len(cmds) == 0 {
		return na, nil
	}
	return na, tea.Batch(cmds...)
}

func (a app) handleWorkflowFinished(tabID int, msg tea.Msg, failed bool) (tea.Model, tea.Cmd) {
	idx := a.indexOfTab(tabID)
	var wfName string
	hadRun := false
	if idx >= 0 && a.tabs[idx].workflowRun != nil {
		hadRun = true
		wfName = a.tabs[idx].workflowRun.Workflow.Name
	}
	next, cmd := a.broadcast(msg)
	na, ok := next.(app)
	if !ok || !hadRun || idx < 0 || idx >= len(na.tabs) {
		return next, cmd
	}
	body := "Workflow completed"
	if failed {
		body = "Workflow failed"
	}
	if wfName != "" {
		body += ": " + wfName
	}
	nc := na.notifyTabCmd(notifyDone, idx == na.active, notificationTitle(na.tabs[idx].sidebarTitle()), body, failed)
	if nc == nil {
		return na, cmd
	}
	return na, tea.Batch(cmd, nc)
}

// dispatchToast forwards a toast message to the tab (or sub-agent child) that
// owns the toast with that id. A toast from a closed tab is dropped.
func (a app) dispatchToast(toastID int, msg tea.Msg) (tea.Model, tea.Cmd) {
	for _, t := range a.tabs {
		if t.toast != nil && t.toast.id == toastID {
			return a.dispatchByTabID(t.id, msg)
		}
		for _, sa := range t.subagents {
			if sa.child != nil && sa.child.toast != nil && sa.child.toast.id == toastID {
				return a, updateChild(sa.child, msg)
			}
		}
	}
	return a, nil
}

// broadcast forwards a message to every tab; each tab's Update filters by
// proc pointer (or similar) so off-target messages are no-ops.
func (a app) broadcast(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmds := make([]tea.Cmd, 0, len(a.tabs))
	for i := range a.tabs {
		newM, cmd := a.tabs[i].Update(msg)
		if mm, ok := newM.(model); ok {
			*a.tabs[i] = mm
		}
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return a, tea.Batch(cmds...)
}

// broadcastResize tells every tab the current body dimensions so their
// viewports, input widths and modal layouts stay consistent as the terminal
// resizes or tabs open/close. The body width excludes the sidebar column so
// tab layout never draws underneath it.
func (a app) broadcastResize() (tea.Model, tea.Cmd) {
	resized := tea.WindowSizeMsg{Width: a.bodyWidth(), Height: a.bodyHeight()}
	return a.broadcast(resized)
}

func (a app) indexOfTab(tabID int) int {
	for i, t := range a.tabs {
		if t.id == tabID {
			return i
		}
	}
	return -1
}

// openTab spawns a fresh tab inheriting the active tab's cwd, appends it,
// makes it active, kicks its Init cmds and re-broadcasts size so all tabs
// know their new body height.
func (a app) openTab() (tea.Model, tea.Cmd) {
	// Always load the on-disk config so a new tab picks up any
	// /config changes made since startup (default provider, theme,
	// toggles, etc.). Caching at app-startup would silently strand
	// the old values in every subsequent tab.
	cfg, _ := loadConfig()
	t, err := newTab(a.nextID, cfg)
	if err != nil {
		active := a.activeTab()
		active.appendHistory(outputStyle.Render(errStyle.Render(
			"could not open tab: " + err.Error())))
		return a, nil
	}
	a.nextID++
	a.tabs = append(a.tabs, t)
	a.active = len(a.tabs) - 1
	// Make the os cwd match the new tab (inherits from previous active).
	if t.cwd != "" {
		_ = os.Chdir(t.cwd)
	}
	initCmd := t.Init()
	var usageCmd tea.Cmd
	if t.provider != nil {
		usageCmd = planUsageFetchCmd(t.provider.ID())
	}
	// bodyHeight depends on len(a.tabs) which just changed, so broadcast
	// fresh dimensions before running the tab's init.
	modAny, resizeCmd := a.broadcastResize()
	a2 := modAny.(app)
	return a2, tea.Batch(resizeCmd, initCmd, usageCmd)
}

// openPromptTab opens a tab in req.cwd, as Ctrl+T would from there, bound
// to req.issue, and sends req.prompt as its first turn with the origin tab
// back on screen, or with req.draft types it into the new tab's composer
// unsent and leaves the new tab on screen. A tab already bound to
// req.issue is focused instead.
func (a app) openPromptTab(req openPromptTabMsg) (tea.Model, tea.Cmd) {
	if req.issue != nil {
		if idx := a.triageTabFor(req.issue.ref.Key()); idx >= 0 {
			na, _ := a.focusTab(idx)
			return na, nil
		}
	}
	if req.cwd != "" {
		_ = os.Chdir(req.cwd)
	}
	id := a.nextID
	opened, openCmd := a.openTab()
	na := opened.(app)
	idx := na.indexOfTab(id)
	if idx < 0 {
		return na, openCmd
	}
	na.tabs[idx].triageIssue = req.issue
	var first tea.Msg = submitPromptMsg{tabID: id, text: req.prompt}
	if req.draft {
		first = draftPromptMsg{tabID: id, text: req.prompt}
	}
	sent, sendCmd := na.dispatchByTabID(id, first)
	na = sent.(app)
	if !req.draft {
		if origin := na.indexOfTab(req.originTabID); origin >= 0 {
			na, _ = na.focusTab(origin)
		}
	}
	return na, tea.Batch(openCmd, sendCmd)
}

// triageTabFor is the index of the tab bound to the issue with key, or -1.
func (a app) triageTabFor(key string) int {
	for i, t := range a.tabs {
		if t.triageIssue != nil && t.triageIssue.ref.Key() == key {
			return i
		}
	}
	return -1
}

// supplantWorkflow runs a workflow *inside* the originating tab
// instead of spawning a dedicated one. The tab's
// provider/session state is snapshotted onto the run
// (workflowTabSnapshot) so Enter on the finished banner restores the
// conversation; the step summaries appended during the run stay in
// the transcript as a permanent record. A tab that is mid-turn (or
// already hosting a run, or streaming a shell command) refuses with a
// toast — supplanting it would kill live work.
func (a app) supplantWorkflow(req spawnWorkflowTabMsg) (tea.Model, tea.Cmd) {
	idx := a.indexOfTab(req.OriginTabID)
	if idx < 0 {
		idx = a.active
	}
	t := a.tabs[idx]
	if t.workflowRun != nil || t.shellProc != nil {
		return a, a.activeTab().toast.show(
			"workflow not started: tab is busy — let the current work finish first")
	}
	if warn := workflowProviderWarnings(req.Workflow); len(warn) > 0 {
		return a, a.activeTab().toast.show("workflow not started: " + warn[0])
	}
	// Mid-turn (busy or procStarting): register the intent so the
	// workflow launches when this turn completes, rather than failing
	// with a toast the agent can't act on.
	if t.busy() {
		t.pendingWorkflow = &req
		return a, nil
	}
	// An idle provider session may still be live; the steps must not
	// Send into it (each step is a fresh one-shot). The snapshot keeps
	// sessionID so the restored chat resumes seamlessly on next turn.
	t.drainPendingReplies()
	globalCoordinator.Kill(t.id)
	t.workflowRun = &workflowRunState{
		Workflow:  req.Workflow,
		Source:    req.Source,
		runID:     newUUIDv4(),
		startedAt: time.Now().UTC(),
		StepIdx:   0,
		supplanted: &workflowTabSnapshot{
			provider:           t.provider,
			providerModel:      t.providerModel,
			providerEffort:     t.providerEffort,
			providerSlashCmds:  t.providerSlashCmds,
			sessionID:          t.sessionID,
			sessionMinted:      t.sessionMinted,
			virtualSessionID:   t.virtualSessionID,
			resumeCwd:          t.resumeCwd,
			worktreeName:       t.worktreeName,
			skipAllPermissions: t.skipAllPermissions,
			screen:             t.screen,
		},
	}
	// Same contract as a dedicated workflow tab: skip-permissions on,
	// no modals. Any idle overlay (config modal, session picker,
	// model picker) is dismissed — the banner owns the tab now.
	t.skipAllPermissions = true
	t.screen = screenAsk
	t.mode = modeInput
	t.modelPicker = nil
	t.skillsBrowser = nil
	t.workflowPicker = nil
	t.config = nil
	t.lastContentFP = ""
	if t.fc != nil {
		t.fc.vpFP = ""
		t.fc.vbFP = ""
	}
	a.sidebarFocus = false
	workflowTracker().MarkWorking(req.Cwd, req.Source.Key(), req.Workflow.Name, t.id)
	if idx != a.active {
		if tm, ok := a.focusTab(idx); ok {
			a = tm
		}
	}
	wt := workflowWorktree{root: projectRoot(t.cwd), name: t.worktreeName, on: t.worktree}
	runWF := func() tea.Msg {
		go func() {
			_, _ = globalCoordinator.RunWorkflow(context.Background(), t.id, wt, req.Workflow, req.Source)
		}()
		return nil
	}
	return a, runWF
}

func (a app) switchTab(idx int) (tea.Model, tea.Cmd) {
	if len(a.tabs) <= 1 {
		return a, nil
	}
	if idx < 0 {
		idx = len(a.tabs) - 1
	}
	if idx >= len(a.tabs) {
		idx = 0
	}
	if idx == a.active {
		return a, nil
	}
	newA, _ := a.focusTab(idx)
	return newA, nil
}

// focusTab makes idx the active tab and syncs the os cwd to match it so
// things that read os.Getwd (session paths, path completion) see the tab's
// own working directory.
func (a app) focusTab(idx int) (app, bool) {
	if idx < 0 || idx >= len(a.tabs) || idx == a.active {
		return a, false
	}
	a.active = idx
	t := a.tabs[idx]
	if t.cwd != "" {
		if cur, err := os.Getwd(); err != nil || cur != t.cwd {
			_ = os.Chdir(t.cwd)
		}
	}
	// Drop cached frame so the next render reflects the switch.
	if t.fc != nil {
		t.fc.vpFP = ""
		t.fc.vbFP = ""
	}
	t.lastContentFP = ""
	return a, true
}

// closeTab tears down the matching tab (kills procs, stops bridge) and
// either focuses a neighbour or quits if it was the last one.
func (a app) closeTab(tabID int) (tea.Model, tea.Cmd) {
	idx := a.indexOfTab(tabID)
	if idx < 0 {
		return a, nil
	}
	t := a.tabs[idx]
	t.teardown()
	if len(a.tabs) == 1 {
		// The tab stays in a.tabs: closing the last tab is a quit, and
		// the saved tabs include it.
		a.armQuitBanner()
		return a, tea.Quit
	}
	a.tabs = append(a.tabs[:idx], a.tabs[idx+1:]...)
	if a.active > idx {
		a.active--
	} else if a.active == idx {
		if a.active >= len(a.tabs) {
			a.active = len(a.tabs) - 1
		}
	}
	// After the close, sync cwd to the new active tab and re-broadcast size.
	newT := a.tabs[a.active]
	if newT.cwd != "" {
		if cur, err := os.Getwd(); err != nil || cur != newT.cwd {
			_ = os.Chdir(newT.cwd)
		}
	}
	if newT.fc != nil {
		newT.fc.vpFP = ""
		newT.fc.vbFP = ""
	}
	newT.lastContentFP = ""
	return a.broadcastResize()
}

// quitApp is /quit: every tab is torn down and the program quits with all
// of them still in a.tabs, so the saved tabs are the ones that were open.
func (a app) quitApp() (tea.Model, tea.Cmd) {
	for _, t := range a.tabs {
		t.teardown()
	}
	a.sidebarFocus = false
	a.armQuitBanner()
	return a, tea.Quit
}

// armQuitBanner captures what the final inline frame prints: the active
// tab's resumable session, and how many tabs the next ask reopens when
// this process saves them. With neither, quitting stays off.
func (a *app) armQuitBanner() {
	a.quittingVID = a.activeTab().resumableSessionID()
	a.quittingTabs = 0
	if st := a.snapshotTabs(); tabStore != nil && st.restorable() {
		a.quittingTabs = len(st.Tabs)
	}
	a.quitting = a.quittingVID != "" || a.quittingTabs > 0
}

func (a app) quitBanner() string {
	var b strings.Builder
	if a.quittingVID != "" {
		b.WriteString("last session: " + a.quittingVID + "\n")
	}
	switch {
	case a.quittingTabs == 1:
		b.WriteString("saved tabs: 1; run ask to reopen the tab\n")
	case a.quittingTabs > 1:
		fmt.Fprintf(&b, "saved tabs: %d; run ask to reopen the tabs\n", a.quittingTabs)
	}
	return b.String()
}

// teardown stops everything a closing tab runs. A workflow still working
// counts as failed — the chain didn't reach a terminal state on its own —
// and the verdict is persisted so the kanban shows the failed icon next
// time the user looks; a run that already finalised (workflowRun.done /
// .failed) leaves the disk record alone.
func (m *model) teardown() {
	if m.workflowRun != nil && !m.workflowRun.done && !m.workflowRun.failed {
		workflowTracker().MarkFinal(
			m.cwd,
			m.workflowRun.Source.Key(),
			m.workflowRun.Workflow.Name,
			workflowStatusFailed,
			m.workflowRun.StepIdx,
		)
	}
	m.drainPendingReplies()
	m.killProc()
	m.killShellProc()
}

// shutdown is called from main() once the tea.Program has stopped
// running. Sessions (and their MCP managers + background jobs) are
// torn down before closeMemoryService so an in-flight native memory
// recall never races the sqlite-vec db being closed.
func (a app) shutdown() {
	globalWatcherHub.close()
	for _, t := range a.tabs {
		t.drainPendingReplies()
		t.killProc()
		t.killShellProc()
	}
}
