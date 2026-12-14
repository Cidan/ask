package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	lipgloss "charm.land/lipgloss/v2"
	"github.com/Cidan/ask/pkg/providers"
)

// Subscription plan usage limits (Claude Code's 5h/weekly/Opus/Sonnet buckets,
// Antigravity's Gemini and 3P 5h/weekly pools) are account-global, so ask polls
// each open PlanUsageProvider in the background and renders the active tab's
// plan usage in a footer pinned to the bottom of the sidebar.

// planUsageRefreshInterval is how often ask checks whether open plan-usage
// providers need a refresh. Each provider's cache enforces its own network or
// subprocess TTL, so this tick keeps reset countdowns accurate without
// over-polling.
const planUsageRefreshInterval = 60 * time.Second

// planUsageTickMsg drives periodic plan-usage refreshes. app.Init schedules the
// first tick and app.Update re-arms it unconditionally.
type planUsageTickMsg struct{}

// planUsageRefreshedMsg wakes the render loop after a background refresh
// finishes updating the providers cache.
type planUsageRefreshedMsg struct{}

// planUsageProvider reads a provider's cached plan usage without blocking.
// Swappable in tests.
var planUsageProvider = providers.CachedPlanUsage

// planUsageRefreshFn refreshes a provider's cached plan usage off the UI
// thread. Swappable in tests.
var planUsageRefreshFn = func(ctx context.Context, providerID string) {
	cfg, _ := loadConfig()
	if err := providers.RefreshPlanUsage(ctx, providerID, cfg.ProviderConfig(providerID)); err != nil {
		debugLog("planUsage refresh provider=%s err=%v", providerID, err)
	}
}

func planUsageTickCmd() tea.Cmd {
	return tea.Tick(planUsageRefreshInterval, func(time.Time) tea.Msg {
		return planUsageTickMsg{}
	})
}

// planUsageFetchCmd refreshes providerID's usage cache off the UI thread and
// returns planUsageRefreshedMsg when done. Returns nil when providerID does not
// implement PlanUsageProvider.
func planUsageFetchCmd(providerID string) tea.Cmd {
	if !providers.SupportsPlanUsage(providerID) {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		planUsageRefreshFn(ctx, providerID)
		return planUsageRefreshedMsg{}
	}
}

// planUsageProviderIDs returns the deduplicated list of open tab providers that
// implement PlanUsageProvider, preserving tab order.
func (a app) planUsageProviderIDs() []string {
	var ids []string
	seen := make(map[string]bool)
	for _, t := range a.tabs {
		if t == nil || t.provider == nil {
			continue
		}
		id := t.provider.ID()
		if seen[id] || !providers.SupportsPlanUsage(id) {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// planUsageFetchCmds returns one background refresh command per open
// PlanUsageProvider.
func (a app) planUsageFetchCmds() []tea.Cmd {
	ids := a.planUsageProviderIDs()
	if len(ids) == 0 {
		return nil
	}
	cmds := make([]tea.Cmd, 0, len(ids))
	for _, id := range ids {
		if cmd := planUsageFetchCmd(id); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return cmds
}

// activePlanUsage returns the cached plan usage for the active tab's provider,
// or ok=false when the active tab has no plan usage or no snapshot is cached.
func (a app) activePlanUsage() (providerID, modelID string, u providers.PlanUsage, ok bool) {
	if len(a.tabs) == 0 || a.active < 0 || a.active >= len(a.tabs) {
		return "", "", providers.PlanUsage{}, false
	}
	t := a.tabs[a.active]
	if t == nil || t.provider == nil {
		return "", "", providers.PlanUsage{}, false
	}
	pid := t.provider.ID()
	if !providers.SupportsPlanUsage(pid) {
		return "", "", providers.PlanUsage{}, false
	}
	u, ok = planUsageProvider(pid)
	if !ok || u.Empty() {
		return "", "", providers.PlanUsage{}, false
	}
	mdl := t.modelForContext
	if mdl == "" {
		mdl = t.effectiveModelID()
	}
	return pid, mdl, u, true
}

func planUsageIsMultiGroup(u providers.PlanUsage) bool {
	if len(u.Groups) > 1 {
		return true
	}
	return len(u.Groups) == 1 && u.Groups[0].Kind != ""
}

func planUsageActiveGroupKind(providerID, modelID string) string {
	if providerID == providers.AntigravityProviderID {
		return providers.AntigravityUsageGroupKind(modelID)
	}
	return ""
}

// sidebarUsageFooterHeight is the exact number of sidebar rows reserved for the
// plan usage footer: 0 when hidden, 3 for single-pool plans (Claude Code), and
// 1 + len(groups) + optional detail row for multi-pool plans (Antigravity).
func (a app) sidebarUsageFooterHeight() int {
	pid, mdl, u, ok := a.activePlanUsage()
	if !ok {
		return 0
	}
	if !planUsageIsMultiGroup(u) {
		return 3
	}
	rows := 1 + len(u.Groups)
	if planUsageMultiGroupHasDetail(u, planUsageActiveGroupKind(pid, mdl)) {
		rows++
	}
	return rows
}

// sidebarUsageFooterLines renders the plan usage footer pinned to the sidebar
// bottom. Returns nil when there is nothing to display. Every line is
// pre-styled and bounded to inner cells so renderSidebar's padRight leaves it
// intact, and len(lines) always matches sidebarUsageFooterHeight().
func (a app) sidebarUsageFooterLines(inner int) []string {
	pid, mdl, u, ok := a.activePlanUsage()
	if !ok {
		return nil
	}
	if !planUsageIsMultiGroup(u) {
		return renderSingleGroupPlanUsage(u, inner)
	}
	return renderMultiGroupPlanUsage(u, planUsageActiveGroupKind(pid, mdl), inner)
}

func renderSingleGroupPlanUsage(u providers.PlanUsage, inner int) []string {
	var buckets []providers.PlanUsageBucket
	if len(u.Groups) > 0 {
		buckets = u.Groups[0].Buckets
	}

	segs := make([]planUsageSeg, 0, len(buckets))
	for _, b := range buckets {
		segs = append(segs, planUsageSeg{
			text:  fmt.Sprintf("%s %d%%", planUsageWindowLabel(b.Window), pctRound(b.Utilization)),
			style: planUsageColor(b.Utilization),
		})
	}
	windowsLine := renderPlanUsageSegs(segs, "  ", inner)

	var detail []planUsageSeg
	emittedReset := false
	if b, ok := findPlanUsageBucket(buckets, "5h"); ok && !b.ResetsAt.IsZero() {
		detail = append(detail, planUsageSeg{"⟳ 5h " + formatDurShort(time.Until(b.ResetsAt)), dimStyle})
		emittedReset = true
	}
	if budget := planUsageBudget(u.Budget); budget != "" {
		detail = append(detail, planUsageSeg{budget, dimStyle})
	}
	if b, ok := findPlanUsageBucket(buckets, "weekly"); ok && !b.ResetsAt.IsZero() {
		prefix := "wk "
		if !emittedReset {
			prefix = "⟳ wk "
		}
		detail = append(detail, planUsageSeg{prefix + formatDurShort(time.Until(b.ResetsAt)), dimStyle})
	}
	detailLine := renderPlanUsageSegs(detail, " · ", inner)

	return []string{"", windowsLine, detailLine}
}

func renderMultiGroupPlanUsage(u providers.PlanUsage, activeKind string, inner int) []string {
	activeIdx := 0
	if activeKind != "" {
		for i, g := range u.Groups {
			if g.Kind == activeKind {
				activeIdx = i
				break
			}
		}
	}

	labelW := 0
	for _, g := range u.Groups {
		if w := lipgloss.Width(planUsageGroupLabel(g)); w > labelW {
			labelW = w
		}
	}

	lines := make([]string, 0, 1+len(u.Groups)+1)
	lines = append(lines, "")

	for i, g := range u.Groups {
		labelStyle := dimStyle
		if i == activeIdx {
			labelStyle = lipgloss.NewStyle()
		}
		segs := make([]planUsageSeg, 0, 1+len(g.Buckets))
		segs = append(segs, planUsageSeg{
			text:  padRight(planUsageGroupLabel(g), labelW),
			style: labelStyle,
		})
		for _, b := range g.Buckets {
			segs = append(segs, planUsageSeg{
				text:  fmt.Sprintf("%s %d%%", planUsageWindowLabel(b.Window), pctRound(b.Utilization)),
				style: planUsageColor(b.Utilization),
			})
		}
		lines = append(lines, renderPlanUsageSegs(segs, "  ", inner))
	}

	if planUsageMultiGroupHasDetail(u, activeKind) {
		var detail []planUsageSeg
		if rg, ok := planUsageResetGroup(u.Groups, activeKind); ok {
			tag := planUsageGroupLabel(rg)
			emittedReset := false
			if b, ok := findPlanUsageBucket(rg.Buckets, "5h"); ok && !b.ResetsAt.IsZero() {
				detail = append(detail, planUsageSeg{"⟳ " + tag + " 5h " + formatDurShort(time.Until(b.ResetsAt)), dimStyle})
				emittedReset = true
			}
			if budget := planUsageBudget(u.Budget); budget != "" {
				detail = append(detail, planUsageSeg{budget, dimStyle})
			}
			if b, ok := findPlanUsageBucket(rg.Buckets, "weekly"); ok && !b.ResetsAt.IsZero() {
				prefix := "wk "
				if !emittedReset {
					prefix = "⟳ " + tag + " wk "
				}
				detail = append(detail, planUsageSeg{prefix + formatDurShort(time.Until(b.ResetsAt)), dimStyle})
				emittedReset = true
			}
			if !emittedReset {
				for _, b := range rg.Buckets {
					if !b.ResetsAt.IsZero() {
						detail = append(detail, planUsageSeg{
							"⟳ " + tag + " " + planUsageWindowLabel(b.Window) + " " + formatDurShort(time.Until(b.ResetsAt)),
							dimStyle,
						})
						break
					}
				}
			}
		} else if budget := planUsageBudget(u.Budget); budget != "" {
			detail = append(detail, planUsageSeg{budget, dimStyle})
		}
		lines = append(lines, renderPlanUsageSegs(detail, " · ", inner))
	}

	return lines
}

func planUsageMultiGroupHasDetail(u providers.PlanUsage, activeKind string) bool {
	if planUsageBudget(u.Budget) != "" {
		return true
	}
	_, ok := planUsageResetGroup(u.Groups, activeKind)
	return ok
}

// planUsageResetGroup selects the group whose reset countdowns are shown: the
// active model's group when it carries any reset timestamp, otherwise the first
// group in order that carries one.
func planUsageResetGroup(groups []providers.PlanUsageGroup, activeKind string) (providers.PlanUsageGroup, bool) {
	if activeKind != "" {
		for _, g := range groups {
			if g.Kind == activeKind && planUsageGroupHasReset(g) {
				return g, true
			}
		}
	}
	for _, g := range groups {
		if planUsageGroupHasReset(g) {
			return g, true
		}
	}
	return providers.PlanUsageGroup{}, false
}

func planUsageGroupHasReset(g providers.PlanUsageGroup) bool {
	for _, b := range g.Buckets {
		if !b.ResetsAt.IsZero() {
			return true
		}
	}
	return false
}

func findPlanUsageBucket(buckets []providers.PlanUsageBucket, window string) (providers.PlanUsageBucket, bool) {
	for _, b := range buckets {
		if b.Window == window {
			return b, true
		}
	}
	return providers.PlanUsageBucket{}, false
}

func planUsageWindowLabel(window string) string {
	switch window {
	case "5h":
		return "5h"
	case "weekly":
		return "wk"
	case "opus":
		return "op"
	case "sonnet":
		return "sn"
	default:
		return window
	}
}

func planUsageGroupLabel(g providers.PlanUsageGroup) string {
	switch g.Kind {
	case "gemini":
		return "gem"
	case "3p":
		return "3p"
	default:
		s := strings.TrimSpace(g.Kind)
		if s == "" {
			s = strings.ToLower(strings.TrimSpace(g.Name))
		}
		if fields := strings.Fields(s); len(fields) > 0 {
			s = fields[0]
		}
		runes := []rune(s)
		if len(runes) > 4 {
			return string(runes[:4])
		}
		return s
	}
}

func planUsageBudget(b *providers.PlanUsageBudget) string {
	if b == nil || b.Limit <= 0 {
		return ""
	}
	return fmt.Sprintf("$%s/$%s", trimFloat(b.Used), trimFloat(b.Limit))
}

// planUsageSeg is one styled token on a usage footer line.
type planUsageSeg struct {
	text  string
	style lipgloss.Style
}

// renderPlanUsageSegs joins styled segments with sep, dropping trailing
// segments that would overflow inner cells so pre-styled lines pad cleanly.
func renderPlanUsageSegs(segs []planUsageSeg, sep string, inner int) string {
	var b strings.Builder
	used := 0
	for _, s := range segs {
		add := lipgloss.Width(s.text)
		if b.Len() > 0 {
			add += lipgloss.Width(sep)
		}
		if used+add > inner {
			break
		}
		if b.Len() > 0 {
			b.WriteString(sep)
		}
		b.WriteString(s.style.Render(s.text))
		used += add
	}
	return b.String()
}

// planUsageColor grades a utilization percentage: green under 50%, yellow to
// 80%, red at or above 80%.
func planUsageColor(pct float64) lipgloss.Style {
	switch {
	case pct >= 80:
		return errStyle
	case pct >= 50:
		return lipgloss.NewStyle().Foreground(activeTheme.warn)
	default:
		return successStyle
	}
}

// pctRound rounds a utilization to the nearest whole percent, clamped to
// [0, 100].
func pctRound(p float64) int {
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return int(p + 0.5)
}

// formatDurShort renders a countdown compactly: "now", "45m", "2h30m", "5d3h".
func formatDurShort(d time.Duration) string {
	if d <= 0 {
		return "now"
	}
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		h := int(d.Hours())
		m := int(d.Minutes()) % 60
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%02dm", h, m)
	default:
		days := int(d.Hours()) / 24
		h := int(d.Hours()) % 24
		if h == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd%dh", days, h)
	}
}

// trimFloat formats a dollar amount without trailing zeros ("12.5", "100").
func trimFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "" {
		return "0"
	}
	return s
}
