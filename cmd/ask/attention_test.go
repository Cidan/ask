package main

import (
	"maps"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

var nextAttentionKey = tea.KeyPressMsg{Mod: tea.ModCtrl, Code: 'q'}

// A turn that ends on a background tab leaves it unread until the user
// switches to it; a turn that ends on the tab on screen is never unread.
func TestAttention_TurnEndOffScreenIsUnreadUntilSeen(t *testing.T) {
	a := newSidebarTestApp(t, 2)
	for _, tab := range a.tabs {
		tab.proc = &providerProc{}
		tab.testBusy = true
	}

	next, _ := a.Update(turnCompleteMsg{proc: a.tabs[0].proc})
	a = asApp(t, next)
	if !a.tabs[0].unreadAt.IsZero() {
		t.Error("a turn that ended on screen must not leave its tab unread")
	}

	next, _ = a.Update(turnCompleteMsg{proc: a.tabs[1].proc})
	a = asApp(t, next)
	if a.tabs[1].unreadAt.IsZero() || !a.tabs[1].needsAttention() {
		t.Fatal("a turn that ended off screen must leave its tab unread")
	}
	if g := a.tabs[1].attentionGlyph(); g != "✓" {
		t.Errorf("unread tab glyph = %q, want ✓", g)
	}

	next, _ = a.Update(tea.KeyPressMsg{Mod: tea.ModCtrl, Code: tea.KeyDown})
	a = asApp(t, next)
	if a.active != 1 || !a.tabs[1].unreadAt.IsZero() {
		t.Errorf("active=%d unread=%v: switching to the tab must mark it seen", a.active, a.tabs[1].unreadAt)
	}
}

// inputWaitSince starts when a request parks on a tab and stays put while
// it waits; the wait counts as seen once the tab is on screen, and
// answering the request clears both.
func TestAttention_InputWaitFollowsParkedRequests(t *testing.T) {
	a := newSidebarTestApp(t, 2)
	a.tabs[1].mode = modeApproval
	a.trackAttention()
	since := a.tabs[1].inputWaitSince
	if since.IsZero() || a.tabs[1].inputWaitSeen {
		t.Fatalf("since=%v seen=%v: a request parked off screen must stamp an unseen wait", since, a.tabs[1].inputWaitSeen)
	}
	a.active = 1
	a.trackAttention()
	if !a.tabs[1].inputWaitSince.Equal(since) || !a.tabs[1].inputWaitSeen {
		t.Errorf("since=%v seen=%v: on screen the wait keeps its start and counts as seen",
			a.tabs[1].inputWaitSince, a.tabs[1].inputWaitSeen)
	}
	a.active = 0
	a.tabs[1].mode = modeInput
	a.trackAttention()
	if !a.tabs[1].inputWaitSince.IsZero() || a.tabs[1].inputWaitSeen {
		t.Error("an answered request must clear the wait")
	}
}

// The next-attention key walks blocked tabs before unread ones, the one
// waiting longest first, then returns to the blocked tabs the user saw and
// left; it never lands on the tab on screen, and toasts when no tab needs
// the user.
func TestAttention_NextAttentionKeyWalksTheQueue(t *testing.T) {
	a := newSidebarTestApp(t, 5)
	for _, tab := range a.tabs {
		tab.toast = NewToastModel(40, time.Second)
	}
	now := time.Now()
	a.tabs[1].unreadAt = now.Add(-time.Minute)
	a.tabs[2].unreadAt = now.Add(-2 * time.Minute)
	a.tabs[3].mode = modeAskQuestion
	a.tabs[3].inputWaitSince = now.Add(-time.Second)
	a.tabs[4].mode = modeApproval
	a.tabs[4].inputWaitSince = now.Add(-time.Hour)

	press := func() (app, tea.Cmd) {
		t.Helper()
		next, cmd := a.Update(nextAttentionKey)
		return asApp(t, next), cmd
	}
	for _, want := range []int{4, 3, 2, 1, 4, 3, 4} {
		a, _ = press()
		if a.active != want {
			t.Fatalf("next-attention focused tab %d, want %d", a.active, want)
		}
	}

	a.tabs[3].mode = modeInput
	a.tabs[4].mode = modeInput
	before := a.active
	a, cmd := press()
	if a.active != before {
		t.Errorf("with nothing waiting the key moved to tab %d", a.active)
	}
	if got := toastText(drainBatch(t, cmd)); got != "no other tab requires action" {
		t.Errorf("toast = %q, want the empty-queue notice", got)
	}
}

// The active tab's board receives every triage tab's state, keyed by issue,
// and follows each tab as its state changes.
func TestAttention_ActiveBoardReceivesTriageTabStates(t *testing.T) {
	a := newSidebarTestApp(t, 3)
	a.tabs[0].issues = newIssuesState()
	one := issueRef{Provider: "github", Project: "o/r", Number: 1}
	two := issueRef{Provider: "github", Project: "o/r", Number: 2}
	a.tabs[1].triageIssue = &triageIssue{ref: one}
	a.tabs[1].testBusy = true
	a.tabs[2].triageIssue = &triageIssue{ref: two}

	a.trackAttention()
	want := map[string]string{one.Key(): "●", two.Key(): triageIdleGlyph}
	if got := a.tabs[0].issues.triageMarks; !maps.Equal(got, want) {
		t.Errorf("marks = %v, want %v", got, want)
	}

	a.tabs[1].testBusy = false
	a.tabs[1].mode = modeApproval
	a.tabs[2].unreadAt = time.Now()
	a.trackAttention()
	want = map[string]string{one.Key(): "⚠", two.Key(): "✓"}
	if got := a.tabs[0].issues.triageMarks; !maps.Equal(got, want) {
		t.Errorf("marks = %v, want %v", got, want)
	}

	s := a.tabs[0].issues
	prefix := "github:o/r#"
	if triageGlyphForIssue(s, prefix, true, 1) == "" || triageGlyphForIssue(s, prefix, true, 3) != "" {
		t.Error("only issues with a triage tab carry a triage glyph")
	}
	if triageGlyphForIssue(s, prefix, false, 1) != "" {
		t.Error("an unresolved key prefix carries no triage glyph")
	}
}
