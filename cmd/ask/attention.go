package main

// Tab attention: which tabs need the user, in what order, and what the
// issue board shows for each triage tab. app.Update runs trackAttention
// after every message; ActionTabNextAttention walks the resulting queue.

import (
	"maps"
	"time"

	tea "charm.land/bubbletea/v2"
)

// triageIdleGlyph marks an issue whose triage tab has nothing to flag.
const triageIdleGlyph = "›"

// trackAttention settles every tab's attention state after a message:
// inputWaitSince follows needsUserInput, and the tab on screen has nothing
// unread and has its wait seen. The active tab's issue board receives the
// state of every triage tab.
func (a app) trackAttention() {
	now := time.Now()
	for i, t := range a.tabs {
		switch {
		case !t.needsUserInput():
			t.inputWaitSince = time.Time{}
			t.inputWaitSeen = false
		case t.inputWaitSince.IsZero():
			t.inputWaitSince = now
		}
		if i == a.active {
			t.unreadAt = time.Time{}
			t.inputWaitSeen = !t.inputWaitSince.IsZero()
		}
	}
	t := a.activeTab()
	if t.issues == nil {
		return
	}
	if marks := a.triageMarks(); !maps.Equal(marks, t.issues.triageMarks) {
		t.issues.triageMarks = marks
		t.lastContentFP = ""
		if t.fc != nil {
			t.fc.vpFP = ""
			t.fc.vbFP = ""
		}
	}
}

// triageMarks maps the issue key of every triage tab to the tab's
// attentionGlyph, triageIdleGlyph when it has nothing to flag. nil when no
// tab is bound to an issue.
func (a app) triageMarks() map[string]string {
	var marks map[string]string
	for _, t := range a.tabs {
		if t.triageIssue == nil {
			continue
		}
		if marks == nil {
			marks = map[string]string{}
		}
		g := t.attentionGlyph()
		if g == "" {
			g = triageIdleGlyph
		}
		marks[t.triageIssue.ref.Key()] = g
	}
	return marks
}

// needsAttention reports whether the tab waits on the user: a request is
// up or queued, or a turn ended that the user has not seen.
func (m *model) needsAttention() bool {
	return m.needsUserInput() || !m.unreadAt.IsZero()
}

// attentionRank orders the attention queue: a tab blocked on input the
// user has not seen (0), then an unread result (1), then a blocked tab the
// user has seen and left (2), so a request left waiting cannot hold the
// queue on itself.
func (m *model) attentionRank() int {
	switch {
	case m.needsUserInput() && !m.inputWaitSeen:
		return 0
	case !m.unreadAt.IsZero():
		return 1
	}
	return 2
}

// attentionPrecedes reports whether tab x comes before tab y in the
// attention queue: the lower attentionRank, then the one waiting longer.
func attentionPrecedes(x, y *model) bool {
	rx, ry := x.attentionRank(), y.attentionRank()
	if rx != ry {
		return rx < ry
	}
	if rx == 1 {
		return x.unreadAt.Before(y.unreadAt)
	}
	return x.inputWaitSince.Before(y.inputWaitSince)
}

// focusNextAttention switches to the head of the attention queue, sidebar
// order breaking a tie. The tab on screen is never a candidate; with no
// candidate the active tab shows a toast.
func (a app) focusNextAttention() (tea.Model, tea.Cmd) {
	best := -1
	for i, t := range a.tabs {
		if i == a.active || !t.needsAttention() {
			continue
		}
		if best < 0 || attentionPrecedes(t, a.tabs[best]) {
			best = i
		}
	}
	if best < 0 {
		return a, a.activeTab().toast.show("no other tab requires action")
	}
	na, _ := a.focusTab(best)
	return na, nil
}
