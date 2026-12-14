package main

// Sidebar: the only presentation of open tabs — a permanent right-hand
// column of task cards. Each card shows what the tab's agent is doing —
// a short LLM-generated title (tab_title.go), the provider/model, the
// session's accumulated dollar spend (usage.go), and a live activity
// line (current in_progress todo / stream status / workflow step) —
// plus attention badges so the user can see at a glance when a
// background tab needs input or finished.
//
// When the active tab runs a PlanUsageProvider (Claude Code or Antigravity),
// a usage footer pins to the bottom of the column (plan_usage.go): the
// account's quota percentages and reset countdowns. Its rows are reserved out
// of the card count via sidebarUsageFooterHeight so cards never draw over it.
//
// Geometry: the sidebar claims ~1/5 of the terminal (clamped to
// [sidebarMinWidth, sidebarMaxWidth]). The active tab's body is laid
// out at bodyWidth() and joined line-by-line with the rendered column
// (joinBodySidebar).
//
// Focus model: the sidebar list cursor IS app.active — selection has
// no view-local state, so the column is a pure projection of a.tabs.
// ActionSidebarFocus (default Tab) moves keyboard focus between the
// typing area and the list when the active tab has no local use for
// the key (model.wantsTabKey); while the list is focused, Up/Down
// switch tabs immediately (no Enter), typing any printable character
// bounces focus back to the input and forwards the keystroke, and
// Esc/Enter/Tab return without side effects. ActionTabPrevAlt /
// ActionTabNextAlt (Ctrl+Up / Ctrl+Down) switch tabs from anywhere.

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	lipgloss "charm.land/lipgloss/v2"
	"github.com/Cidan/ask/pkg/providers"
)

const (
	// sidebarMinWidth is the narrowest useful card column: enough for
	// "▸ <title>" plus a badge without truncating every word.
	sidebarMinWidth = 30
	// sidebarMaxWidth caps the column so huge terminals don't waste
	// a quarter of the screen on chrome.
	sidebarMaxWidth = 48

	// sidebarCardHeight is the fixed per-card footprint: title, meta,
	// cost, activity, separator blank.
	sidebarCardHeight = 5
	// sidebarHeaderHeight is the "tabs N/M" header plus its blank.
	sidebarHeaderHeight = 2
)

// sidebarVisible always returns true — the sidebar is the only tab
// presentation mode and is always rendered.
func (a app) sidebarVisible() bool { return true }

// sidebarWidth is the rendered column width: ~1/5 of the terminal,
// clamped. Zero when the sidebar isn't visible.
func (a app) sidebarWidth() int {
	if !a.sidebarVisible() {
		return 0
	}
	w := a.width / 5
	if w < sidebarMinWidth {
		w = sidebarMinWidth
	}
	if w > sidebarMaxWidth {
		w = sidebarMaxWidth
	}
	return w
}

// bodyWidth is what tabs get to lay out in: full terminal width
// minus the sidebar column.
func (a app) bodyWidth() int {
	w := a.width - a.sidebarWidth()
	if w < 1 {
		w = 1
	}
	return w
}

// sidebarCardRows is the rows the cards may use: below the header, above
// the watcher block and the usage footer (when shown).
func (a app) sidebarCardRows() int {
	return a.height - sidebarHeaderHeight - a.sidebarWatcherFooterHeight() - a.sidebarUsageFooterHeight()
}

// sidebarCardHeightAt is tab i's card height: the fixed rows plus one per
// sub-agent row it lists.
func (a app) sidebarCardHeightAt(i int) int {
	if i < 0 || i >= len(a.tabs) {
		return sidebarCardHeight
	}
	rows, more := a.tabs[i].sidebarSubagentRows()
	n := len(rows)
	if more > 0 {
		n++
	}
	return sidebarCardHeight + n
}

// sidebarCardsFitting is how many whole cards fit from card offset on; past
// the last tab it counts cards of the fixed height.
func (a app) sidebarCardsFitting(offset int) int {
	rows := a.sidebarCardRows()
	n, used := 0, 0
	for i := offset; ; i++ {
		h := a.sidebarCardHeightAt(i)
		if used+h > rows {
			break
		}
		used += h
		n++
	}
	return max(n, 1)
}

// sidebarVisibleCards returns how many whole cards fit below the
// header and above the watcher block and the usage footer (when shown).
func (a app) sidebarVisibleCards() int {
	return a.sidebarCardsFitting(a.sidebarScrollOffset())
}

// sidebarScrollOffset keeps the active card inside the visible window:
// the first card from which it still fits. Stateless on purpose — derived
// from a.active so the column stays a pure projection (no view-local
// scroll state to drift).
func (a app) sidebarScrollOffset() int {
	for off := 0; off < a.active; off++ {
		if a.active < off+a.sidebarCardsFitting(off) {
			return off
		}
	}
	return max(a.active, 0)
}

// sidebarWatchersAt reports whether a screen row falls on the watcher
// block.
func (a app) sidebarWatchersAt(y int) bool {
	h := a.sidebarWatcherFooterHeight()
	if h == 0 {
		return false
	}
	top := a.height - a.sidebarUsageFooterHeight() - h
	return y > top && y < top+h
}

// sidebarCardAt maps a screen row (within the sidebar region) to the
// tab index of the card rendered there, or -1 for chrome rows.
func (a app) sidebarCardAt(y int) int {
	idx, _, _ := a.sidebarEntryAt(y)
	return idx
}

// sidebarEntryAt maps a screen row to the card drawn there and, on one of
// its sub-agent rows, that sub-agent's label; more is the "+N more" row.
func (a app) sidebarEntryAt(y int) (idx int, label string, more bool) {
	if y < sidebarHeaderHeight || y >= a.height {
		return -1, "", false
	}
	offset := a.sidebarScrollOffset()
	top := sidebarHeaderHeight
	for i := offset; i < offset+a.sidebarCardsFitting(offset) && i < len(a.tabs); i++ {
		h := a.sidebarCardHeightAt(i)
		if y < top+h {
			rows, extra := a.tabs[i].sidebarSubagentRows()
			r := y - top - (sidebarCardHeight - 1)
			switch {
			case r >= 0 && r < len(rows):
				return i, rows[r].label, false
			case r == len(rows) && extra > 0:
				return i, "", true
			}
			return i, "", false
		}
		top += h
	}
	return -1, "", false
}

// sidebarMaxSubagentRows caps the sub-agent rows under one card.
const sidebarMaxSubagentRows = 4

// sidebarSubagentRows is what a tab's card lists of its sub-agents: every
// one when they fit, else the running ones and then the latest to end, in
// start order, with how many it left out (the /jobs panel lists them all).
func (m *model) sidebarSubagentRows() ([]subagentInfo, int) {
	if len(m.subagents) <= sidebarMaxSubagentRows {
		out := make([]subagentInfo, 0, len(m.subagents))
		for _, v := range m.subagents {
			out = append(out, v.info)
		}
		return out, 0
	}
	keep := sidebarMaxSubagentRows - 1
	picked := make([]bool, len(m.subagents))
	for i, v := range m.subagents {
		if keep > 0 && v.info.running() {
			picked[i] = true
			keep--
		}
	}
	for keep > 0 {
		best := -1
		for i, v := range m.subagents {
			if !picked[i] && (best < 0 || v.info.ended.After(m.subagents[best].info.ended)) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		picked[best] = true
		keep--
	}
	var out []subagentInfo
	for i, v := range m.subagents {
		if picked[i] {
			out = append(out, v.info)
		}
	}
	return out, len(m.subagents) - len(out)
}

// sidebarSubagentLines renders a card's sub-agent rows: the state glyph,
// the label, and what it is doing; ▸ marks the one whose view is open on the
// active tab.
func (m *model) sidebarSubagentLines(inner int, selected bool) []string {
	rows, more := m.sidebarSubagentRows()
	lines := make([]string, 0, len(rows)+1)
	for _, r := range rows {
		marker := "  › "
		if selected && r.label == m.viewingSubagent {
			marker = "  ▸ "
		}
		text := clipText(marker+subagentGlyph(r)+" "+subagentRowText(r), inner)
		switch {
		case selected && r.label == m.viewingSubagent:
			lines = append(lines, selectedStyle.Render(text))
		case r.state == subagentFailed:
			lines = append(lines, errStyle.Render(text))
		case r.running():
			lines = append(lines, todoProgressStyle.Render(text))
		default:
			lines = append(lines, dimStyle.Render(text))
		}
	}
	if more > 0 {
		lines = append(lines, dimStyle.Render(clipText(fmt.Sprintf("  › %d more · open /jobs", more), inner)))
	}
	return lines
}

// sidebarEntry is one stop of the focused list's cursor: a tab's card, or
// one of its sub-agent rows.
type sidebarEntry struct {
	tab   int
	label string
}

func (a app) sidebarEntries() []sidebarEntry {
	var out []sidebarEntry
	for i, t := range a.tabs {
		out = append(out, sidebarEntry{tab: i})
		rows, _ := t.sidebarSubagentRows()
		for _, r := range rows {
			out = append(out, sidebarEntry{tab: i, label: r.label})
		}
	}
	return out
}

// moveSidebarCursor moves the focused list's cursor by delta over cards and
// sub-agent rows, wrapping: a card shows its tab's chat, a row that
// sub-agent's view. Leaving a tab returns it to its own chat.
func (a app) moveSidebarCursor(delta int) (tea.Model, tea.Cmd) {
	entries := a.sidebarEntries()
	if len(entries) == 0 {
		return a, nil
	}
	cur := 0
	want := sidebarEntry{tab: a.active, label: a.activeTab().viewingSubagent}
	for i, e := range entries {
		if e == want {
			cur = i
			break
		}
		if e.tab == a.active && e.label == "" {
			cur = i
		}
	}
	next := entries[(cur+delta+len(entries))%len(entries)]
	if next.tab != a.active {
		a.activeTab().closeSubagentView()
		if na, ok := a.focusTab(next.tab); ok {
			a = na
		}
	}
	t := a.tabs[next.tab]
	if next.label == "" {
		t.closeSubagentView()
		return a, nil
	}
	nm, cmd := t.openSubagent(next.label)
	*t = nm
	return a, cmd
}

// renderSidebar produces the full-height column: exactly a.height
// lines, each exactly sidebarWidth() cells wide, with a two-space
// gutter separating the cards from the chat body.
func (a app) renderSidebar() string {
	w := a.sidebarWidth()
	inner := w - 2 // left gutter
	if inner < 1 {
		inner = 1
	}

	headStyle := lipgloss.NewStyle().Foreground(activeTheme.dim)
	if a.sidebarFocus {
		headStyle = lipgloss.NewStyle().Foreground(activeTheme.accent).Bold(true)
	}

	lines := make([]string, 0, a.height)
	lines = append(lines,
		headStyle.Render(clipText(fmt.Sprintf("tabs %d/%d", a.active+1, len(a.tabs)), inner)),
		"")

	visible := a.sidebarVisibleCards()
	offset := a.sidebarScrollOffset()
	for i := offset; i < offset+visible && i < len(a.tabs); i++ {
		lines = append(lines, a.sidebarCardLines(i, inner)...)
	}

	// The watcher block and the plan usage footer pin to the bottom of
	// the column: pad the cards up to their reserved rows, then append them.
	footer := append(a.sidebarWatcherFooterLines(inner), a.sidebarUsageFooterLines(inner)...)
	bodyRows := a.height - len(footer)
	if bodyRows < 0 {
		bodyRows = 0
	}
	for len(lines) < bodyRows {
		lines = append(lines, "")
	}
	lines = lines[:bodyRows]
	lines = append(lines, footer...)
	if len(lines) > a.height {
		lines = lines[:a.height]
	}

	var b strings.Builder
	for i, ln := range lines {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("  ")
		b.WriteString(padRight(ln, inner))
	}
	return b.String()
}

// sidebarCardLines renders one tab's card: title row (selection
// marker + badge), provider/model meta row, live activity row, and a
// blank separator. Exactly sidebarCardHeight lines.
func (a app) sidebarCardLines(i, inner int) []string {
	t := a.tabs[i]
	selected := i == a.active

	badge, badgeStyle := t.sidebarBadge()
	marker := "  "
	if selected {
		marker = "▸ "
	}
	titleW := inner - len(marker)
	if badge != "" {
		titleW -= lipgloss.Width(badge) + 1
	}
	title := marker + clipText(t.sidebarTitle(), titleW)
	var titleLine string
	switch {
	case selected && a.sidebarFocus:
		row := title
		if badge != "" {
			row += " " + badge
		}
		titleLine = themePickerRowStyle.Render(padRight(row, inner))
	case selected:
		titleLine = selectedStyle.Render(title)
		if badge != "" {
			titleLine += " " + badgeStyle.Render(badge)
		}
	default:
		titleLine = title
		if badge != "" {
			titleLine += " " + badgeStyle.Render(badge)
		}
	}

	meta := dimStyle.Render(clipText("  "+t.sidebarMeta(), inner))

	cost := dimStyle.Render(clipText("  "+t.sidebarCost(), inner))

	activity, activityStyle := t.sidebarActivity()
	activityLine := activityStyle.Render(clipText("  "+activity, inner))

	lines := []string{titleLine, meta, cost, activityLine}
	lines = append(lines, t.sidebarSubagentLines(inner, selected)...)
	return append(lines, "")
}

// sidebarTitle is the card headline: the issue of a triage tab, else the
// generated/seeded tab title when one exists, the shortened cwd otherwise.
func (m *model) sidebarTitle() string {
	if ti := m.triageIssue; ti != nil {
		if ti.title != "" {
			return ti.ref.Short() + " · " + ti.title
		}
		return ti.ref.Short()
	}
	if m.tabTitle != "" {
		if m.tabTopic != "" {
			return m.tabTitle + " · " + m.tabTopic
		}
		return m.tabTitle
	}
	if label := shortCwdOf(m.cwd); label != "" {
		return label
	}
	return "?"
}

// sidebarMeta is the dim second row: provider/model.
func (m *model) sidebarMeta() string {
	if m.provider == nil {
		return ""
	}
	return providerMeta(m.provider.ID(), m.providerModel)
}

// sidebarCost is the dim third row: the session's context usage percentage
// and accumulated API spend in dollars and cents (e.g. "7%/$0.00" or "7%").
func (m *model) sidebarCost() string {
	ctxPct := contextPercent(m.lastUsageTokens, m.contextLimit())
	pctStr := fmt.Sprintf("%d%%", ctxPct)
	if m.usageEstimated {
		pctStr = "~" + pctStr
	}

	cost := ""
	if m.sessionCostKnown {
		cost = formatUSD(m.sessionCostUSD)
	} else if m.provider != nil && costKnownUpfront(m.provider.ID(), m.effectiveModelID()) {
		cost = formatUSD(0)
	}

	if cost != "" {
		return pctStr + "/" + cost
	}
	return pctStr
}

// effectiveModelID resolves the model the next turn would actually
// run: the tab's explicit pick, else the provider's default.
func (m *model) effectiveModelID() string {
	if m.providerModel != "" {
		return m.providerModel
	}
	if m.provider != nil {
		if p, ok := providers.Get(m.provider.ID()); ok {
			return p.DefaultModel()
		}
	}
	return ""
}

// needsUserInput reports whether the tab is blocked on a human — a modal
// request is up or queued behind another modal. These never steal focus
// (see dispatchByTabID); the badge is how the user finds them.
func (m *model) needsUserInput() bool {
	return m.mode == modeAskQuestion || m.mode == modeApproval || m.mode == modeFinalizedPlan ||
		m.mode == modeSudoPassword || m.mode == modeMCPAuth || len(m.pendingModals) > 0
}

// sidebarBadge returns the attention glyph for the card's title row
// and the style to draw it with. Empty when there is nothing to
// flag.
func (m *model) sidebarBadge() (string, lipgloss.Style) {
	g := m.attentionGlyph()
	return g, attentionGlyphStyle(g)
}

// attentionGlyph is the tab's state as one glyph: ⚠ blocked on the user,
// ✗/✓ its workflow failed/done, ● busy, ✓ a turn ended the user has not
// seen, "" for nothing to flag.
func (m *model) attentionGlyph() string {
	switch {
	case m.needsUserInput():
		return "⚠"
	case m.workflowRun != nil && m.workflowRun.failed:
		return "✗"
	case m.workflowRun != nil && m.workflowRun.done:
		return "✓"
	case m.busy():
		return "●"
	case !m.unreadAt.IsZero():
		return "✓"
	}
	return ""
}

// attentionGlyphStyle is the style an attentionGlyph is drawn with on the
// sidebar card and the kanban card; any other glyph is dim.
func attentionGlyphStyle(glyph string) lipgloss.Style {
	switch glyph {
	case "⚠":
		return lipgloss.NewStyle().Foreground(activeTheme.warn).Bold(true)
	case "✗":
		return errStyle
	case "✓":
		return lipgloss.NewStyle().Foreground(activeTheme.success)
	case "●":
		return lipgloss.NewStyle().Foreground(activeTheme.accentAlt)
	}
	return dimStyle
}

// sidebarActivity is the card's live third row: what the tab's agent
// is doing right now. Workflow runs report their step cursor; busy
// chat turns surface the agent's own in_progress todo (the freshest
// LLM-authored description of the work), falling back to the stream
// status; blocked tabs say so; idle tabs say idle.
func (m *model) sidebarActivity() (string, lipgloss.Style) {
	warnStyle := lipgloss.NewStyle().Foreground(activeTheme.warn)
	successStyle := lipgloss.NewStyle().Foreground(activeTheme.success)
	if r := m.workflowRun; r != nil {
		switch {
		case r.failed:
			return "✗ workflow failed", errStyle
		case r.done:
			if r.supplanted != nil {
				return "✓ done · enter returns", successStyle
			}
			return "✓ workflow done", successStyle
		default:
			return fmt.Sprintf("⟳ %s · step %d/%d",
				r.Workflow.Name, r.StepIdx+1, len(r.Workflow.Steps)), todoProgressStyle
		}
	}
	if m.needsUserInput() {
		return "⚠ waiting for your input", warnStyle
	}
	if m.busy() {
		for _, t := range m.todos {
			if t.Status == "in_progress" {
				return "▸ " + nonEmpty(t.ActiveForm, t.Content), todoProgressStyle
			}
		}
		if m.status != "" {
			return m.status, dimStyle
		}
		return "working…", dimStyle
	}
	if !m.unreadAt.IsZero() {
		return "✓ unviewed output", successStyle
	}
	switch n := len(m.runningSubagents()); {
	case n == 1:
		return "⟳ 1 running sub-agent", todoProgressStyle
	case n > 1:
		return fmt.Sprintf("⟳ %d running sub-agents", n), todoProgressStyle
	}
	return "idle", dimStyle
}

// wantsTabKey reports whether the active tab has a local meaning for
// the bare Tab keypress, in which case the app layer must NOT
// intercept it for sidebar focus. True for every modal/picker, every
// non-chat screen (issues kanban, workflows builder, both use Tab
// for their own navigation), and the chat input while a completion
// popover (path picker / slash menu) is open.
func (m *model) wantsTabKey() bool {
	if m.workflowRun != nil {
		// Workflow tabs absorb all typing — Tab is free.
		return false
	}
	if m.mode != modeInput {
		return true
	}
	if m.screen != screenAsk {
		return true
	}
	if m.workflowPicker != nil || m.cancelTurnConfirming || m.closeTabConfirming || m.mergePRConfirming {
		return true
	}
	if !m.busy() && m.pathPickerActive() && len(m.pathMatches) > 0 {
		return true
	}
	if !m.busy() && m.historyIdx < 0 && len(m.filterSlashCmds()) > 0 {
		return true
	}
	return false
}

// handleSidebarKey processes a keypress at the app layer when the
// sidebar is visible. handled=false means the key falls through to
// the active tab as usual.
func (a app) handleSidebarKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	km := currentKeyMap()
	if !a.sidebarFocus {
		if km.Matches(ActionSidebarFocus, msg) && !a.activeTab().wantsTabKey() {
			a.sidebarFocus = true
			return a, nil, true
		}
		return a, nil, false
	}
	if a.activeTab().modalOpen() {
		// A modal that opened while the list had focus (an approval or
		// sudo prompt from the running turn) owns every keystroke.
		a.sidebarFocus = false
		nm, cmd := a.dispatchActive(msg)
		return nm, cmd, true
	}
	switch {
	case km.Matches(ActionSidebarFocus, msg),
		msg.Mod == 0 && msg.Code == tea.KeyEsc,
		msg.Mod == 0 && msg.Code == tea.KeyEnter:
		a.sidebarFocus = false
		return a, nil, true
	case msg.Mod == 0 && (msg.Code == tea.KeyUp || msg.Code == 'k'):
		nm, cmd := a.moveSidebarCursor(-1)
		return nm, cmd, true
	case msg.Mod == 0 && (msg.Code == tea.KeyDown || msg.Code == 'j'):
		nm, cmd := a.moveSidebarCursor(1)
		return nm, cmd, true
	case km.Matches(ActionTabClose, msg):
		nm, cmd := a.closeTab(a.activeTab().id)
		return nm, cmd, true
	}
	// Type-to-return: any printable character bounces focus back to
	// the typing area and lands in the input, so starting to type is
	// never a wasted keystroke. j/k are list nav above, matching the
	// kanban convention.
	if msg.Text != "" && msg.Mod&^tea.ModShift == 0 {
		a.sidebarFocus = false
		nm, cmd := a.dispatchActive(msg)
		return nm, cmd, true
	}
	// Everything else is absorbed while the list owns the keyboard.
	return a, nil, true
}

// joinBodySidebar composes the active tab's body (laid out at bodyW)
// with the rendered sidebar column, line by line. Both inputs are
// expected at equal heights; the shorter side pads with blanks.
func joinBodySidebar(body, sidebar string, bodyW int) string {
	bl := strings.Split(body, "\n")
	sl := strings.Split(sidebar, "\n")
	n := len(bl)
	if len(sl) > n {
		n = len(sl)
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		var b, s string
		if i < len(bl) {
			b = bl[i]
		}
		if i < len(sl) {
			s = sl[i]
		}
		out = append(out, padRight(b, bodyW)+s)
	}
	return strings.Join(out, "\n")
}

// clipText hard-truncates s to at most w cells, appending an
// ellipsis when something was cut. ANSI-free input expected (style
// is applied after clipping).
func clipText(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		if used+rw > w-1 {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	return b.String() + "…"
}
