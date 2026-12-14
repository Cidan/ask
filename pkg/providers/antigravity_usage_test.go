package providers

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Cidan/ask/pkg/config"
)

func resetAntigravityUsageCache() {
	antigravityUsageCache.mu.Lock()
	defer antigravityUsageCache.mu.Unlock()
	antigravityUsageCache.binary = ""
	antigravityUsageCache.snap = nil
	antigravityUsageCache.ok = false
	antigravityUsageCache.lastErr = nil
	antigravityUsageCache.fetchedAt = time.Time{}
}

const sampleAntigravityUsageJSON = `{
  "conversation_id": "",
  "status": "SUCCESS",
  "response": "Gemini Models\tWeekly Limit Remaining\t95%\t2026-12-21T00:47:24Z\n",
  "command": {
    "name": "usage",
    "data": {
      "groups": [
        {
          "name": "Gemini Models",
          "description": "Models within this group: Gemini 4 Neon, Gemini 4 Carbon",
          "buckets": [
            {
              "id": "gemini-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 0.95,
              "reset_time": "2026-12-21T00:47:24Z"
            },
            {
              "id": "gemini-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 0.83,
              "reset_time": "2026-12-14T05:47:24Z"
            }
          ]
        },
        {
          "name": "Claude and GPT models",
          "description": "Models within this group: Claude Opus 5.5, Claude Sonnet 5.5",
          "buckets": [
            {
              "id": "3p-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 1
            },
            {
              "id": "3p-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 0
            }
          ]
        }
      ]
    }
  }
}`

func TestAntigravityPlanUsage_ParsesGroupsAndConvertsToUsed(t *testing.T) {
	resetAntigravityUsageCache()
	t.Cleanup(resetAntigravityUsageCache)

	prevFetch := AntigravityUsageFetch
	t.Cleanup(func() { AntigravityUsageFetch = prevFetch })
	AntigravityUsageFetch = func(context.Context, string) ([]byte, error) {
		return []byte(sampleAntigravityUsageJSON), nil
	}

	u, err := AntigravityPlanUsage(context.Background(), "agy")
	if err != nil {
		t.Fatalf("AntigravityPlanUsage: %v", err)
	}
	if u.FetchedAt.IsZero() {
		t.Error("FetchedAt not set")
	}
	if len(u.Groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(u.Groups))
	}

	gem := u.Groups[0]
	if gem.Kind != "gemini" || gem.Name != "Gemini Models" {
		t.Errorf("group[0] = %+v, want gemini / Gemini Models", gem)
	}
	if len(gem.Buckets) != 2 {
		t.Fatalf("gemini buckets = %d, want 2", len(gem.Buckets))
	}
	// 5h must be sorted ahead of weekly regardless of wire order.
	if gem.Buckets[0].Window != "5h" || math.Abs(gem.Buckets[0].Utilization-17.0) > 1e-6 {
		t.Errorf("gemini bucket[0] = %+v, want 5h at 17%% used", gem.Buckets[0])
	}
	want5hReset := time.Date(2026, 12, 14, 5, 47, 24, 0, time.UTC)
	if !gem.Buckets[0].ResetsAt.Equal(want5hReset) {
		t.Errorf("gemini 5h resets_at = %v, want %v", gem.Buckets[0].ResetsAt, want5hReset)
	}
	if gem.Buckets[1].Window != "weekly" || math.Abs(gem.Buckets[1].Utilization-5.0) > 1e-6 {
		t.Errorf("gemini bucket[1] = %+v, want weekly at 5%% used", gem.Buckets[1])
	}

	tp := u.Groups[1]
	if tp.Kind != "3p" {
		t.Errorf("group[1].Kind = %q, want 3p", tp.Kind)
	}
	if len(tp.Buckets) != 2 {
		t.Fatalf("3p buckets = %d, want 2", len(tp.Buckets))
	}
	// 0 remaining_fraction means 100% used; 1 remaining_fraction means 0% used.
	if tp.Buckets[0].Window != "5h" || math.Abs(tp.Buckets[0].Utilization-100.0) > 1e-6 {
		t.Errorf("3p bucket[0] = %+v, want 5h at 100%% used", tp.Buckets[0])
	}
	if !tp.Buckets[0].ResetsAt.IsZero() {
		t.Errorf("3p 5h resets_at = %v, want zero", tp.Buckets[0].ResetsAt)
	}
	if tp.Buckets[1].Window != "weekly" || math.Abs(tp.Buckets[1].Utilization-0.0) > 1e-6 {
		t.Errorf("3p bucket[1] = %+v, want weekly at 0%% used", tp.Buckets[1])
	}

	pu, ok := CachedPlanUsage(AntigravityProviderID)
	if !ok {
		t.Fatal("CachedPlanUsage(antigravity) returned false after fetch")
	}
	if len(pu.Groups) != 2 || pu.Groups[0].Kind != "gemini" || pu.Groups[1].Kind != "3p" {
		t.Errorf("CachedPlanUsage groups = %+v, want gemini and 3p", pu.Groups)
	}
}

func TestAntigravityPlanUsage_ExtraGroupClampingAndMissingFraction(t *testing.T) {
	const payload = `{
	  "status": "SUCCESS",
	  "command": {
	    "name": "usage",
	    "data": {
	      "groups": [
	        {
	          "name": "Experimental Pool",
	          "buckets": [
	            { "id": "exp-5h", "window": "", "remaining_fraction": -0.2 },
	            { "id": "exp-weekly", "window": "weekly", "remaining_fraction": 1.4 },
	            { "id": "exp-empty", "window": "daily" }
	          ]
	        }
	      ]
	    }
	  }
	}`
	u, err := parseAntigravityUsage([]byte(payload))
	if err != nil {
		t.Fatalf("parseAntigravityUsage: %v", err)
	}
	if len(u.Groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(u.Groups))
	}
	g := u.Groups[0]
	if g.Kind != "experimental" {
		t.Errorf("kind = %q, want experimental", g.Kind)
	}
	if len(g.Buckets) != 2 {
		t.Fatalf("buckets = %d, want 2 (missing remaining_fraction skipped)", len(g.Buckets))
	}
	if g.Buckets[0].Window != "5h" || g.Buckets[0].Utilization != 100 {
		t.Errorf("bucket[0] = %+v, want 5h clamped to 100%%", g.Buckets[0])
	}
	if g.Buckets[1].Window != "weekly" || g.Buckets[1].Utilization != 0 {
		t.Errorf("bucket[1] = %+v, want weekly clamped to 0%%", g.Buckets[1])
	}
}

func TestAntigravityPlanUsage_RejectsInvalidResponses(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty", "   "},
		{"bad json", "{not json"},
		{"error status", `{"status":"ERROR","error":"not logged in"}`},
		{"missing command", `{"status":"SUCCESS"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseAntigravityUsage([]byte(tc.body)); err == nil {
				t.Fatalf("parseAntigravityUsage(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestAntigravityPlanUsage_CachesWithinTTL(t *testing.T) {
	resetAntigravityUsageCache()
	t.Cleanup(resetAntigravityUsageCache)

	prevFetch := AntigravityUsageFetch
	t.Cleanup(func() { AntigravityUsageFetch = prevFetch })

	calls := 0
	AntigravityUsageFetch = func(context.Context, string) ([]byte, error) {
		calls++
		return []byte(sampleAntigravityUsageJSON), nil
	}

	for i := 0; i < 3; i++ {
		if _, err := AntigravityPlanUsage(context.Background(), "agy"); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if calls != 1 {
		t.Errorf("fetch called %d times, want 1", calls)
	}
}

func TestAntigravityPlanUsage_ErrorRetainsLastGoodSnapshot(t *testing.T) {
	resetAntigravityUsageCache()
	t.Cleanup(resetAntigravityUsageCache)

	prevFetch := AntigravityUsageFetch
	t.Cleanup(func() { AntigravityUsageFetch = prevFetch })

	AntigravityUsageFetch = func(context.Context, string) ([]byte, error) {
		return []byte(sampleAntigravityUsageJSON), nil
	}
	if _, err := AntigravityPlanUsage(context.Background(), "agy"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	antigravityUsageCache.mu.Lock()
	antigravityUsageCache.fetchedAt = time.Now().Add(-2 * antigravityUsageTTL)
	antigravityUsageCache.mu.Unlock()

	AntigravityUsageFetch = func(context.Context, string) ([]byte, error) {
		return nil, errors.New("backend unreachable")
	}

	u, err := AntigravityPlanUsage(context.Background(), "agy")
	if err == nil {
		t.Fatal("expected error from failing fetch")
	}
	if len(u.Groups) != 2 {
		t.Errorf("expected retained snapshot on error, got %+v", u)
	}
	if _, ok := CachedAntigravityUsage(); !ok {
		t.Error("CachedAntigravityUsage should still return the last good snapshot")
	}
}

func TestAntigravityPlanUsage_BinaryChangeInvalidatesCache(t *testing.T) {
	resetAntigravityUsageCache()
	t.Cleanup(resetAntigravityUsageCache)

	prevFetch := AntigravityUsageFetch
	t.Cleanup(func() { AntigravityUsageFetch = prevFetch })

	var seenBins []string
	AntigravityUsageFetch = func(_ context.Context, bin string) ([]byte, error) {
		seenBins = append(seenBins, bin)
		if bin == "/other/agy" {
			return nil, errors.New("missing binary")
		}
		return []byte(sampleAntigravityUsageJSON), nil
	}

	if _, err := AntigravityPlanUsage(context.Background(), "agy"); err != nil {
		t.Fatalf("initial fetch: %v", err)
	}
	if _, err := AntigravityPlanUsage(context.Background(), "/other/agy"); err == nil {
		t.Fatal("expected error for failing replacement binary")
	}
	if len(seenBins) != 2 || seenBins[0] != "agy" || seenBins[1] != "/other/agy" {
		t.Fatalf("seen binaries = %v, want [agy /other/agy]", seenBins)
	}
	if _, ok := CachedAntigravityUsage(); ok {
		t.Error("cache should drop snapshot from old binary when a new binary fails")
	}
}

func TestAntigravityPlanUsage_CachedReadDoesNotBlockDuringFetch(t *testing.T) {
	resetAntigravityUsageCache()
	t.Cleanup(resetAntigravityUsageCache)

	prevFetch := AntigravityUsageFetch
	t.Cleanup(func() { AntigravityUsageFetch = prevFetch })

	AntigravityUsageFetch = func(context.Context, string) ([]byte, error) {
		return []byte(sampleAntigravityUsageJSON), nil
	}
	if _, err := AntigravityPlanUsage(context.Background(), "agy"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	antigravityUsageCache.mu.Lock()
	antigravityUsageCache.fetchedAt = time.Now().Add(-2 * antigravityUsageTTL)
	antigravityUsageCache.mu.Unlock()

	started := make(chan struct{})
	release := make(chan struct{})
	AntigravityUsageFetch = func(context.Context, string) ([]byte, error) {
		close(started)
		<-release
		return []byte(sampleAntigravityUsageJSON), nil
	}

	done := make(chan error, 1)
	go func() {
		done <- RefreshPlanUsage(context.Background(), AntigravityProviderID, config.ProviderConfig{})
	}()

	<-started

	readDone := make(chan bool, 1)
	go func() {
		_, ok := CachedAntigravityUsage()
		readDone <- ok
	}()

	select {
	case ok := <-readDone:
		if !ok {
			t.Error("CachedAntigravityUsage returned false while refresh was in flight")
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("CachedAntigravityUsage blocked on in-flight fetch")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("RefreshPlanUsage: %v", err)
	}
}

func TestAntigravityUsageGroupKind(t *testing.T) {
	cases := map[string]string{
		"gemini-4-neon":                "gemini",
		"gemini-4-carbon-high":         "gemini",
		"gemini-pro-orchestrator-neon": "gemini",
		"orchestrator":                 "gemini",
		"claude-opus-5-5":              "3p",
		"claude-sonnet-5-5-low":        "3p",
		"gpt-oss-120b":                 "3p",
		"unknown-model":                "",
	}
	for modelID, want := range cases {
		if got := AntigravityUsageGroupKind(modelID); got != want {
			t.Errorf("AntigravityUsageGroupKind(%q) = %q, want %q", modelID, got, want)
		}
	}
}

func TestPlanUsageCapabilityRegistry(t *testing.T) {
	if !SupportsPlanUsage(ClaudeCodeProviderID) {
		t.Error("ClaudeCode must implement PlanUsageProvider")
	}
	if !SupportsPlanUsage(AntigravityProviderID) {
		t.Error("Antigravity must implement PlanUsageProvider")
	}
	if SupportsPlanUsage(VertexProviderID) {
		t.Error("Vertex must not report PlanUsageProvider")
	}
	if SupportsPlanUsage(OpenRouterProviderID) {
		t.Error("OpenRouter must not report PlanUsageProvider")
	}
}
