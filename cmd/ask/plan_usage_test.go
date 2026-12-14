package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Cidan/ask/pkg/providers"
)

// newUsageTestApp builds an app whose tabs run the given provider id, at a
// comfortable size.
func newUsageTestApp(t *testing.T, providerID string, n int) app {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = providerID
	}
	return newMixedUsageTestApp(t, ids...)
}

func newMixedUsageTestApp(t *testing.T, providerIDs ...string) app {
	t.Helper()
	t.Chdir(t.TempDir())
	setKeyMapForTesting(DefaultKeyMap())
	t.Cleanup(invalidateKeyMapCache)
	tabs := make([]*model, 0, len(providerIDs))
	for i, id := range providerIDs {
		prov := newFakeProvider()
		prov.id = id
		m := newTestModel(t, prov)
		m.id = i + 1
		mm := m
		tabs = append(tabs, &mm)
	}
	return app{tabs: tabs, active: 0, nextID: len(providerIDs) + 1, width: 120, height: 40}
}

func sampleClaudePlanUsage() providers.PlanUsage {
	return providers.ClaudeUsageToPlanUsage(providers.ClaudeUsage{
		FiveHour:       &providers.ClaudeUsageWindow{Utilization: 35, ResetsAt: time.Now().Add(2*time.Hour + 30*time.Minute)},
		SevenDay:       &providers.ClaudeUsageWindow{Utilization: 17, ResetsAt: time.Now().Add(5 * 24 * time.Hour)},
		SevenDaySonnet: &providers.ClaudeUsageWindow{Utilization: 1, ResetsAt: time.Now().Add(3 * 24 * time.Hour)},
		Extra:          providers.ClaudeExtraUsage{IsEnabled: true, HasLimit: true, MonthlyLimit: 100, UsedCredits: 12.5},
	})
}

func sampleAntigravityPlanUsage() providers.PlanUsage {
	return providers.PlanUsage{
		Groups: []providers.PlanUsageGroup{
			{
				Kind: "gemini",
				Name: "Gemini Models",
				Buckets: []providers.PlanUsageBucket{
					{ID: "gemini-5h", Window: "5h", Utilization: 17, ResetsAt: time.Now().Add(4*time.Hour + 5*time.Minute)},
					{ID: "gemini-weekly", Window: "weekly", Utilization: 5, ResetsAt: time.Now().Add(6*24*time.Hour + 23*time.Hour)},
				},
			},
			{
				Kind: "3p",
				Name: "Claude and GPT models",
				Buckets: []providers.PlanUsageBucket{
					{ID: "3p-5h", Window: "5h", Utilization: 0},
					{ID: "3p-weekly", Window: "weekly", Utilization: 0},
				},
			},
		},
	}
}

func withPlanUsageSnapshots(t *testing.T, snaps map[string]providers.PlanUsage) {
	t.Helper()
	prev := planUsageProvider
	t.Cleanup(func() { planUsageProvider = prev })
	planUsageProvider = func(id string) (providers.PlanUsage, bool) {
		u, ok := snaps[id]
		return u, ok
	}
}

func TestSidebarUsageFooterHiddenWithoutPlanUsageTab(t *testing.T) {
	a := newUsageTestApp(t, "fake", 2)
	withPlanUsageSnapshots(t, map[string]providers.PlanUsage{
		providers.ClaudeCodeProviderID:  sampleClaudePlanUsage(),
		providers.AntigravityProviderID: sampleAntigravityPlanUsage(),
	})

	if h := a.sidebarUsageFooterHeight(); h != 0 {
		t.Fatalf("footer height = %d, want 0 without a plan-usage tab", h)
	}
	if strings.Contains(a.renderSidebar(), "5h ") {
		t.Error("sidebar must not show usage limits without an active plan-usage tab")
	}
}

func TestSidebarUsageFooterShownForClaudeTab(t *testing.T) {
	a := newUsageTestApp(t, providers.ClaudeCodeProviderID, 2)
	withPlanUsageSnapshots(t, map[string]providers.PlanUsage{
		providers.ClaudeCodeProviderID: sampleClaudePlanUsage(),
	})

	if h := a.sidebarUsageFooterHeight(); h != 3 {
		t.Fatalf("footer height = %d, want 3", h)
	}
	out := a.renderSidebar()
	for _, want := range []string{"5h 35%", "wk 17%", "sn 1%", "⟳", "$12.5/$100"} {
		if !strings.Contains(out, want) {
			t.Errorf("sidebar missing %q\n%s", want, out)
		}
	}
	lines := strings.Split(out, "\n")
	if len(lines) != a.height {
		t.Fatalf("sidebar has %d lines, want %d", len(lines), a.height)
	}
	tail := strings.Join(lines[a.height-3:], "\n")
	if !strings.Contains(tail, "5h 35%") {
		t.Errorf("usage line not pinned to bottom rows\n%s", tail)
	}
}

func TestSidebarUsageFooterShowsWindowDollarBudget(t *testing.T) {
	a := newUsageTestApp(t, providers.ClaudeCodeProviderID, 1)
	withPlanUsageSnapshots(t, map[string]providers.PlanUsage{
		providers.ClaudeCodeProviderID: providers.ClaudeUsageToPlanUsage(providers.ClaudeUsage{
			FiveHour: &providers.ClaudeUsageWindow{
				Utilization: 42, ResetsAt: time.Now().Add(90 * time.Minute),
				HasDollars: true, UsedDollars: 18.5, LimitDollars: 100, RemainingDollars: 81.5,
			},
		}),
	})
	out := a.renderSidebar()
	if !strings.Contains(out, "5h 42%") {
		t.Errorf("missing 5h window percent\n%s", out)
	}
	if !strings.Contains(out, "$18.5/$100") {
		t.Errorf("missing enterprise dollar budget\n%s", out)
	}
}

func TestSidebarUsageFooterShownForAntigravityTab(t *testing.T) {
	a := newUsageTestApp(t, providers.AntigravityProviderID, 2)
	a.tabs[0].providerModel = "gemini-4-neon"
	withPlanUsageSnapshots(t, map[string]providers.PlanUsage{
		providers.AntigravityProviderID: sampleAntigravityPlanUsage(),
	})

	if h := a.sidebarUsageFooterHeight(); h != 4 {
		t.Fatalf("footer height = %d, want 4 (blank + gem + 3p + resets)", h)
	}
	if got := len(a.sidebarUsageFooterLines(a.sidebarWidth() - 2)); got != 4 {
		t.Fatalf("footer lines = %d, want 4", got)
	}
	out := a.renderSidebar()
	for _, want := range []string{"gem", "5h 17%", "wk 5%", "3p", "5h 0%", "wk 0%", "⟳ gem 5h"} {
		if !strings.Contains(out, want) {
			t.Errorf("sidebar missing %q\n%s", want, out)
		}
	}
	lines := strings.Split(out, "\n")
	if len(lines) != a.height {
		t.Fatalf("sidebar has %d lines, want %d", len(lines), a.height)
	}
	tail := strings.Join(lines[a.height-4:], "\n")
	if !strings.Contains(tail, "gem") || !strings.Contains(tail, "3p") {
		t.Errorf("antigravity usage footer not pinned to bottom rows\n%s", tail)
	}
}

func TestSidebarUsageFooterAntigravity3PResetSelectionAndNoResets(t *testing.T) {
	a := newUsageTestApp(t, providers.AntigravityProviderID, 1)
	a.tabs[0].providerModel = "claude-opus-5-5"

	// When the active 3P group has reset times, show 3p's reset countdown.
	bothResets := sampleAntigravityPlanUsage()
	bothResets.Groups[1].Buckets[0].Utilization = 28
	bothResets.Groups[1].Buckets[0].ResetsAt = time.Now().Add(2 * time.Hour)
	withPlanUsageSnapshots(t, map[string]providers.PlanUsage{
		providers.AntigravityProviderID: bothResets,
	})
	out := a.renderSidebar()
	if !strings.Contains(out, "⟳ 3p 5h") {
		t.Errorf("expected 3p reset countdown when active model is claude-opus-5-5\n%s", out)
	}

	// When 3P has no reset times yet, fall back to Gemini's reset explicitly labeled gem.
	withPlanUsageSnapshots(t, map[string]providers.PlanUsage{
		providers.AntigravityProviderID: sampleAntigravityPlanUsage(),
	})
	out = a.renderSidebar()
	if !strings.Contains(out, "⟳ gem 5h") {
		t.Errorf("expected labeled gem fallback reset countdown when 3p has no resets\n%s", out)
	}

	// When no group carries a reset timestamp, omit the detail line so height is 3.
	noResets := sampleAntigravityPlanUsage()
	noResets.Groups[0].Buckets[0].ResetsAt = time.Time{}
	noResets.Groups[0].Buckets[1].ResetsAt = time.Time{}
	withPlanUsageSnapshots(t, map[string]providers.PlanUsage{
		providers.AntigravityProviderID: noResets,
	})
	if h := a.sidebarUsageFooterHeight(); h != 3 {
		t.Fatalf("footer height without resets = %d, want 3", h)
	}
	if got := len(a.sidebarUsageFooterLines(a.sidebarWidth() - 2)); got != 3 {
		t.Fatalf("footer lines without resets = %d, want 3", got)
	}
}

func TestSidebarUsageFooterFollowsActiveTabProvider(t *testing.T) {
	a := newMixedUsageTestApp(t,
		providers.ClaudeCodeProviderID,
		providers.AntigravityProviderID,
		providers.VertexProviderID,
	)
	withPlanUsageSnapshots(t, map[string]providers.PlanUsage{
		providers.ClaudeCodeProviderID:  sampleClaudePlanUsage(),
		providers.AntigravityProviderID: sampleAntigravityPlanUsage(),
	})

	// Tab 0 (claude-code): Claude footer.
	a.active = 0
	if h := a.sidebarUsageFooterHeight(); h != 3 {
		t.Fatalf("claude tab footer height = %d, want 3", h)
	}
	if out := a.renderSidebar(); !strings.Contains(out, "5h 35%") || strings.Contains(out, "gem") {
		t.Errorf("claude tab should show Claude usage only\n%s", out)
	}

	// Tab 1 (antigravity): Antigravity footer.
	a.active = 1
	if h := a.sidebarUsageFooterHeight(); h != 4 {
		t.Fatalf("antigravity tab footer height = %d, want 4", h)
	}
	if out := a.renderSidebar(); !strings.Contains(out, "gem") || !strings.Contains(out, "5h 17%") || strings.Contains(out, "$12.5/$100") {
		t.Errorf("antigravity tab should show Antigravity usage only\n%s", out)
	}

	// Tab 2 (vertex): hidden even though Claude and Antigravity tabs are open.
	a.active = 2
	if h := a.sidebarUsageFooterHeight(); h != 0 {
		t.Fatalf("vertex tab footer height = %d, want 0", h)
	}
	if out := a.renderSidebar(); strings.Contains(out, "5h ") {
		t.Errorf("vertex tab should hide plan usage footer\n%s", out)
	}
}

func TestSidebarUsageFooterHiddenWhenNoData(t *testing.T) {
	for _, id := range []string{providers.ClaudeCodeProviderID, providers.AntigravityProviderID} {
		a := newUsageTestApp(t, id, 1)
		withPlanUsageSnapshots(t, nil)
		if h := a.sidebarUsageFooterHeight(); h != 0 {
			t.Fatalf("%s footer height = %d, want 0 before any successful fetch", id, h)
		}
	}
}

func TestSidebarUsageFooterReducesVisibleCards(t *testing.T) {
	for _, tc := range []struct {
		id     string
		snap   providers.PlanUsage
		height int
		rows   int
	}{
		{providers.ClaudeCodeProviderID, sampleClaudePlanUsage(), 42, 3},
		{providers.AntigravityProviderID, sampleAntigravityPlanUsage(), 42, 4},
	} {
		base := newUsageTestApp(t, tc.id, 8)
		base.height = tc.height

		withPlanUsageSnapshots(t, nil)
		without := base.sidebarVisibleCards()

		withPlanUsageSnapshots(t, map[string]providers.PlanUsage{tc.id: tc.snap})
		with := base.sidebarVisibleCards()

		if with >= without {
			t.Errorf("%s: footer should reduce visible cards: with=%d without=%d", tc.id, with, without)
		}
		if want := (base.height - sidebarHeaderHeight - tc.rows) / sidebarCardHeight; with != want {
			t.Errorf("%s: visible cards = %d, want %d", tc.id, with, want)
		}
	}
}

func TestPlanUsageTickReArmsAndDeduplicatesOpenProviders(t *testing.T) {
	prev := planUsageRefreshFn
	t.Cleanup(func() { planUsageRefreshFn = prev })

	var refreshed []string
	planUsageRefreshFn = func(_ context.Context, providerID string) {
		refreshed = append(refreshed, providerID)
	}

	a := newMixedUsageTestApp(t,
		providers.AntigravityProviderID,
		providers.ClaudeCodeProviderID,
		providers.AntigravityProviderID,
		providers.VertexProviderID,
	)
	gotIDs := a.planUsageProviderIDs()
	wantIDs := []string{providers.AntigravityProviderID, providers.ClaudeCodeProviderID}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("planUsageProviderIDs = %v, want %v", gotIDs, wantIDs)
	}

	for _, cmd := range a.planUsageFetchCmds() {
		msg := cmd()
		if _, ok := msg.(planUsageRefreshedMsg); !ok {
			t.Fatalf("fetch cmd returned %T, want planUsageRefreshedMsg", msg)
		}
	}
	if !slices.Equal(refreshed, wantIDs) {
		t.Fatalf("refreshed = %v, want %v", refreshed, wantIDs)
	}

	_, cmd := a.Update(planUsageTickMsg{})
	if cmd == nil {
		t.Fatal("planUsageTickMsg must return a command (re-arm + fetch)")
	}

	// No plan-usage tab: still re-arms so a later tab is picked up.
	b := newUsageTestApp(t, "fake", 1)
	_, cmd2 := b.Update(planUsageTickMsg{})
	if cmd2 == nil {
		t.Fatal("tick must re-arm even without a plan-usage tab")
	}
}

func TestPlanUsageRefreshedMsgIsNoOp(t *testing.T) {
	a := newUsageTestApp(t, providers.AntigravityProviderID, 1)
	got, cmd := a.Update(planUsageRefreshedMsg{})
	if _, ok := got.(app); !ok {
		t.Fatalf("expected app back, got %T", got)
	}
	if cmd != nil {
		t.Error("refreshed msg should not schedule further work")
	}
}

func TestPlanUsageFetchCmdSkipsUnsupportedProvider(t *testing.T) {
	if cmd := planUsageFetchCmd(providers.VertexProviderID); cmd != nil {
		t.Fatal("planUsageFetchCmd(vertex) should return nil")
	}

	prev := planUsageRefreshFn
	t.Cleanup(func() { planUsageRefreshFn = prev })
	var gotID string
	planUsageRefreshFn = func(_ context.Context, id string) { gotID = id }

	cmd := planUsageFetchCmd(providers.AntigravityProviderID)
	if cmd == nil {
		t.Fatal("planUsageFetchCmd(antigravity) returned nil")
	}
	msg := cmd()
	if gotID != providers.AntigravityProviderID {
		t.Errorf("refresh called for %q, want %q", gotID, providers.AntigravityProviderID)
	}
	if _, ok := msg.(planUsageRefreshedMsg); !ok {
		t.Fatalf("fetch cmd returned %T, want planUsageRefreshedMsg", msg)
	}
}

func TestAppInitArmsPlanUsageTick(t *testing.T) {
	prev := planUsageRefreshFn
	t.Cleanup(func() { planUsageRefreshFn = prev })
	planUsageRefreshFn = func(context.Context, string) {}

	a := newUsageTestApp(t, providers.AntigravityProviderID, 1)
	if cmd := a.Init(); cmd == nil {
		t.Fatal("app.Init must return commands including the usage tick")
	}
}

func TestSwitchToAntigravityTriggersPlanUsageFetch(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	prev := planUsageRefreshFn
	t.Cleanup(func() { planUsageRefreshFn = prev })

	var gotID string
	planUsageRefreshFn = func(_ context.Context, id string) { gotID = id }

	startProv := newFakeProvider()
	startProv.id = providers.VertexProviderID
	m := newTestModel(t, startProv)

	agyProv := newFakeProvider()
	agyProv.id = providers.AntigravityProviderID
	_, cmd := m.applyProviderModelSwitch(agyProv, "gemini-4-neon")
	if cmd == nil {
		t.Fatal("switching to antigravity must return a plan usage fetch command")
	}
	var sawRefresh bool
	for _, msg := range drainBatch(t, cmd) {
		if _, ok := msg.(planUsageRefreshedMsg); ok {
			sawRefresh = true
		}
	}
	if !sawRefresh {
		t.Error("expected planUsageRefreshedMsg from provider switch command")
	}
	if gotID != providers.AntigravityProviderID {
		t.Errorf("refreshed provider = %q, want %q", gotID, providers.AntigravityProviderID)
	}
}
