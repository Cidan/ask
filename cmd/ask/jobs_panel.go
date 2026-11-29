package main

// /jobs: the tab's background work in one list — its sub-agents (every one,
// where the sidebar shows at most a few) and the live shell jobs its own
// session started — each with what it is and what it is doing. Enter opens a
// sub-agent's view; k stops a sub-agent or kills a shell job. The panel
// replaces the chat body while it is up, like the workflow picker.

import (
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	lipgloss "charm.land/lipgloss/v2"
)

type jobsPanelState struct {
	cursor int
}

// jobsPanelItem is one row of /jobs: a sub-agent (label set) or a shell job.
type jobsPanelItem struct {
	label string
	agent subagentInfo
	job   bgTask
}

func (it jobsPanelItem) isAgent() bool { return it.label != "" }

func (m model) openJobsPanel() model {
	m.jobsPanel = &jobsPanelState{}
	return m
}

// jobsPanelItems is the panel's rows: sub-agents in start order, then shell
// jobs oldest first.
func (m model) jobsPanelItems() []jobsPanelItem {
	var out []jobsPanelItem
	for _, v := range m.subagents {
		out = append(out, jobsPanelItem{label: v.info.label, agent: v.info})
	}
	jobs := make([]bgTask, 0, len(m.bgTasks))
	for _, t := range m.bgTasks {
		jobs = append(jobs, t)
	}
	sort.Slice(jobs, func(a, b int) bool {
		if !jobs[a].started.Equal(jobs[b].started) {
			return jobs[a].started.Before(jobs[b].started)
		}
		return jobs[a].id < jobs[b].id
	})
	for _, j := range jobs {
		out = append(out, jobsPanelItem{job: j})
	}
	return out
}

func (m model) updateJobsPanel(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := m.jobsPanel
	items := m.jobsPanelItems()
	if p.cursor >= len(items) {
		p.cursor = max(len(items)-1, 0)
	}
	switch {
	case msg.Mod == tea.ModCtrl && msg.Code == 'c', msg.Code == tea.KeyEsc:
		m.jobsPanel = nil
		return m, nil
	case listNavPrev(msg):
		p.cursor = listNavWrap(p.cursor, -1, len(items))
		return m, nil
	case listNavNext(msg):
		p.cursor = listNavWrap(p.cursor, +1, len(items))
		return m, nil
	case msg.Code == tea.KeyEnter:
		if len(items) == 0 || !items[p.cursor].isAgent() {
			return m, nil
		}
		m.jobsPanel = nil
		return m.openSubagent(items[p.cursor].label)
	case msg.Mod == 0 && msg.Code == 'k':
		if len(items) == 0 {
			return m, nil
		}
		it := items[p.cursor]
		if it.isAgent() {
			if !it.agent.running() {
				return m, nil
			}
			tabID, label := m.id, it.label
			return m, func() tea.Msg { return subagentStopMsg{tabID: tabID, label: label} }
		}
		tabID, jobID := m.id, it.job.id
		return m, func() tea.Msg {
			if sess := globalCoordinator.GetSession(tabID); sess != nil && sess.env != nil {
				if job := sess.env.Jobs.Get(jobID); job != nil && job.Kill != nil {
					job.Kill()
				}
			}
			return nil
		}
	}
	return m, nil
}

// jobsPanelJobTail is a shell job's last line of output, read from the
// tab's session.
func (m model) jobsPanelJobTail(id string) string {
	sess := globalCoordinator.GetSession(m.id)
	if sess == nil || sess.env == nil || sess.env.Jobs == nil {
		return ""
	}
	job := sess.env.Jobs.Get(id)
	if job == nil {
		return ""
	}
	out, _, _, _ := job.Snapshot()
	out = strings.TrimRight(out, "\n")
	if i := strings.LastIndexByte(out, '\n'); i >= 0 {
		out = out[i+1:]
	}
	return strings.TrimSpace(out)
}

func (m model) renderJobsPanel() string {
	p := m.jobsPanel
	items := m.jobsPanelItems()
	width := min(100, m.width-6)
	if width < 40 {
		width = 40
	}
	inner := width - 6
	box := lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		BorderForeground(activeTheme.accent).
		Padding(1, 2)

	now := time.Now()
	var rows []string
	if len(items) == 0 {
		rows = append(rows, dimStyle.Render("no sub-agents or background shell jobs in this tab"))
	}
	section := ""
	for i, it := range items {
		heading := "tab sub-agents"
		if !it.isAgent() {
			heading = "background shell jobs"
		}
		if heading != section {
			if section != "" {
				rows = append(rows, "")
			}
			rows = append(rows, dimStyle.Render(heading))
			section = heading
		}
		var head, detail string
		if it.isAgent() {
			a := it.agent
			elapsed := ""
			if !a.started.IsZero() {
				end := now
				if !a.running() && !a.ended.IsZero() {
					end = a.ended
				}
				elapsed = " · " + watcherDuration(end.Sub(a.started))
			}
			head = subagentGlyph(a) + " " + a.label + " · " + string(a.state) + elapsed + " · " + toolCallsText(a.calls)
			detail = a.description
			if a.running() && a.activity != "" {
				detail = a.activity
			}
		} else {
			j := it.job
			head = "● " + j.id + " · " + nonEmpty(j.description, j.command) + " · " + watcherDuration(now.Sub(j.started))
			detail = "$ " + j.command
			if tail := m.jobsPanelJobTail(j.id); tail != "" {
				detail += "  › " + tail
			}
		}
		head = clipText(head, inner-2)
		if i == p.cursor {
			rows = append(rows, themePickerRowStyle.Render(padRight("▸ "+head, inner)))
		} else {
			rows = append(rows, "  "+head)
		}
		if detail != "" {
			rows = append(rows, dimStyle.Render("    "+clipText(detail, inner-4)))
		}
	}

	help := "enter open sub-agent view · k stop or kill · esc close panel"
	body := strings.Join([]string{
		configTitleStyle.Render("Sub-agents and shell jobs"),
		"",
		strings.Join(rows, "\n"),
		"",
		dimStyle.Render(help),
	}, "\n")
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box.Width(width).Render(body))
}
