package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Cidan/ask/pkg/config"
)

// Claude Code subscription usage limits are not exposed by the headless
// `claude -p` stream ask drives: the CLI's statusLine assembles them from
// cached `anthropic-ratelimit-unified-*` headers, but that only runs in the
// TUI, and the SDK's rate_limit_event omits per-bucket utilization under
// normal load. The community-discovered `GET /api/oauth/usage` endpoint is
// the one path that returns live per-bucket percentages, so ask polls it the
// same way ccusage / the ccstatusline tools do: an OAuth bearer read from the
// same credentials the `claude` CLI maintains, plus the `claude-code/<ver>`
// User-Agent the endpoint requires to avoid an aggressively rate-limited
// bucket. It is undocumented and best-effort — every failure degrades to the
// last good snapshot or to showing nothing.

const (
	claudeUsageEndpoint = "https://api.anthropic.com/api/oauth/usage"
	// claudeUsageBeta is the anthropic-beta header the endpoint expects for
	// OAuth-authenticated calls.
	claudeUsageBeta = "oauth-2025-04-20"
	// claudeUsageTTL is how long a successful snapshot is served before the
	// next network refresh. Matches the community tools' default to stay well
	// clear of the endpoint's rate limiter.
	claudeUsageTTL = 5 * time.Minute
	// claudeUsageErrTTL is the shorter backoff after a failed fetch so a
	// transient error (missing token mid-login, a 429) recovers quickly
	// without hammering.
	claudeUsageErrTTL = 30 * time.Second
)

// claudeUsageUserAgent is sent verbatim as the User-Agent. The endpoint keys
// its generous rate-limit bucket off the `claude-code/` prefix; without it the
// caller lands in an aggressively throttled bucket and gets persistent 429s.
var claudeUsageUserAgent = "claude-code/2.1.0"

// errNoClaudeToken means no OAuth credential could be resolved (not logged in
// to a Claude subscription, or running on an API key). Usage limits simply do
// not apply, so callers treat it as "nothing to show".
var errNoClaudeToken = errors.New("claude-code: no oauth credential found")

// ClaudeUsageWindow is one rate-limit bucket: how much of it is used and when
// it resets. Utilization is a percentage in [0, 100]. On dollar-budgeted
// accounts (enterprise / pay-as-you-go) the same window also carries a dollar
// view — used/limit/remaining — which is nil on plain subscription accounts.
type ClaudeUsageWindow struct {
	Utilization float64
	ResetsAt    time.Time // zero when the endpoint omitted resets_at

	// Dollar view of the window; HasDollars is set only when the endpoint
	// populated limit_dollars (i.e. the account is billed by dollars).
	HasDollars       bool
	UsedDollars      float64
	LimitDollars     float64
	RemainingDollars float64
}

// ClaudeExtraUsage is the pay-as-you-go dollar budget attached to a paid plan
// ("extra usage"). When enabled with a monthly limit it is the account's
// dollar ceiling — the answer to "budget controlled by dollars".
type ClaudeExtraUsage struct {
	IsEnabled    bool
	MonthlyLimit float64
	UsedCredits  float64
	HasLimit     bool // MonthlyLimit was present (non-null) in the response
}

// ClaudeUsage is the parsed /api/oauth/usage response. Each window pointer is
// nil when the endpoint returned null for that bucket (e.g. seven_day_opus for
// a plan without Opus weekly tracking).
type ClaudeUsage struct {
	FiveHour       *ClaudeUsageWindow
	SevenDay       *ClaudeUsageWindow
	SevenDayOpus   *ClaudeUsageWindow
	SevenDaySonnet *ClaudeUsageWindow
	Extra          ClaudeExtraUsage
	FetchedAt      time.Time
}

// claudeUsageCacheT caches the single account-global snapshot. fetchMu
// serializes network refreshes while mu protects snapshot reads and updates so
// CachedClaudeUsage never blocks on an in-flight HTTP request.
type claudeUsageCacheT struct {
	fetchMu sync.Mutex

	mu        sync.RWMutex
	snap      *ClaudeUsage
	ok        bool
	lastErr   error
	fetchedAt time.Time
}

var claudeUsageCache claudeUsageCacheT

// Seams so tests exercise the parse/cache logic without a token, a subprocess,
// or the network.
var (
	claudeUsageTokenFn = defaultClaudeUsageToken
	claudeUsageFetchFn = defaultClaudeUsageFetch
)

var claudeUsageHTTPClient = &http.Client{Timeout: 10 * time.Second}

// ClaudeCodeUsage returns the current usage snapshot, refreshing from the
// network when the cached one is stale. Concurrent callers serialize on
// fetchMu, so a burst of tabs refreshing at once produces one network call. On
// any failure the last good snapshot is returned alongside the error; with no
// snapshot yet, a zero value + error.
func ClaudeCodeUsage(ctx context.Context) (ClaudeUsage, error) {
	if u, err, fresh := claudeUsageCache.freshSnapshot(); fresh {
		return u, err
	}

	claudeUsageCache.fetchMu.Lock()
	defer claudeUsageCache.fetchMu.Unlock()

	if u, err, fresh := claudeUsageCache.freshSnapshot(); fresh {
		return u, err
	}

	token, err := claudeUsageTokenFn()
	var parsed ClaudeUsage
	if err == nil {
		var body []byte
		body, err = claudeUsageFetchFn(ctx, token)
		if err == nil {
			parsed, err = parseClaudeUsage(body)
		}
	}

	now := time.Now()
	claudeUsageCache.mu.Lock()
	defer claudeUsageCache.mu.Unlock()

	if err == nil {
		parsed.FetchedAt = now
		claudeUsageCache.snap = &parsed
		claudeUsageCache.ok = true
		claudeUsageCache.lastErr = nil
		claudeUsageCache.fetchedAt = now
		return parsed, nil
	}

	claudeUsageCache.lastErr = err
	claudeUsageCache.fetchedAt = now
	return claudeUsageCache.snapshotLocked()
}

func (c *claudeUsageCacheT) freshSnapshot() (ClaudeUsage, error, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.fetchedAt.IsZero() {
		return ClaudeUsage{}, nil, false
	}
	ttl := claudeUsageTTL
	if c.lastErr != nil {
		ttl = claudeUsageErrTTL
	}
	if time.Since(c.fetchedAt) >= ttl {
		return ClaudeUsage{}, nil, false
	}
	u, err := c.snapshotLocked()
	return u, err, true
}

// snapshotLocked returns the cached snapshot (or a zero value) with the last
// error. Caller holds mu (read or write).
func (c *claudeUsageCacheT) snapshotLocked() (ClaudeUsage, error) {
	if c.ok && c.snap != nil {
		return *c.snap, c.lastErr
	}
	return ClaudeUsage{}, c.lastErr
}

// CachedClaudeUsage returns the last fetched snapshot without touching the
// network or blocking on an in-flight refresh. ok is false until a fetch has
// succeeded at least once.
func CachedClaudeUsage() (ClaudeUsage, bool) {
	claudeUsageCache.mu.RLock()
	defer claudeUsageCache.mu.RUnlock()
	if !claudeUsageCache.ok || claudeUsageCache.snap == nil {
		return ClaudeUsage{}, false
	}
	return *claudeUsageCache.snap, true
}

func (ClaudeCode) RefreshPlanUsage(ctx context.Context, _ config.ProviderConfig) error {
	_, err := ClaudeCodeUsage(ctx)
	return err
}

func (ClaudeCode) CachedPlanUsage() (PlanUsage, bool) {
	u, ok := CachedClaudeUsage()
	if !ok {
		return PlanUsage{}, false
	}
	p := ClaudeUsageToPlanUsage(u)
	if p.Empty() {
		return PlanUsage{}, false
	}
	return p, true
}

// ClaudeUsageToPlanUsage converts a ClaudeUsage snapshot to the provider-neutral
// PlanUsage shape.
func ClaudeUsageToPlanUsage(u ClaudeUsage) PlanUsage {
	var buckets []PlanUsageBucket
	appendWindow := func(id, window string, w *ClaudeUsageWindow) {
		if w == nil {
			return
		}
		buckets = append(buckets, PlanUsageBucket{
			ID:          id,
			Window:      window,
			Utilization: w.Utilization,
			ResetsAt:    w.ResetsAt,
		})
	}
	appendWindow("five_hour", "5h", u.FiveHour)
	appendWindow("seven_day", "weekly", u.SevenDay)
	appendWindow("seven_day_opus", "opus", u.SevenDayOpus)
	appendWindow("seven_day_sonnet", "sonnet", u.SevenDaySonnet)

	var groups []PlanUsageGroup
	if len(buckets) > 0 {
		groups = []PlanUsageGroup{{Buckets: buckets}}
	}

	var budget *PlanUsageBudget
	if w := u.FiveHour; w != nil && w.HasDollars && w.LimitDollars > 0 {
		budget = &PlanUsageBudget{Used: w.UsedDollars, Limit: w.LimitDollars}
	} else if u.Extra.IsEnabled && u.Extra.HasLimit {
		budget = &PlanUsageBudget{Used: u.Extra.UsedCredits, Limit: u.Extra.MonthlyLimit}
	}

	return PlanUsage{
		Groups:    groups,
		Budget:    budget,
		FetchedAt: u.FetchedAt,
	}
}

var _ PlanUsageProvider = ClaudeCode{}

// claudeUsageWire mirrors the endpoint's JSON. Unknown buckets
// (seven_day_oauth_apps, seven_day_cowork, …) are ignored by the decoder.
type claudeUsageWire struct {
	FiveHour       *claudeWindowWire `json:"five_hour"`
	SevenDay       *claudeWindowWire `json:"seven_day"`
	SevenDayOpus   *claudeWindowWire `json:"seven_day_opus"`
	SevenDaySonnet *claudeWindowWire `json:"seven_day_sonnet"`
	ExtraUsage     *struct {
		IsEnabled    bool     `json:"is_enabled"`
		MonthlyLimit *float64 `json:"monthly_limit"`
		UsedCredits  *float64 `json:"used_credits"`
		Utilization  *float64 `json:"utilization"`
	} `json:"extra_usage"`
}

type claudeWindowWire struct {
	Utilization      float64  `json:"utilization"`
	ResetsAt         string   `json:"resets_at"`
	UsedDollars      *float64 `json:"used_dollars"`
	LimitDollars     *float64 `json:"limit_dollars"`
	RemainingDollars *float64 `json:"remaining_dollars"`
}

func parseClaudeUsage(body []byte) (ClaudeUsage, error) {
	var w claudeUsageWire
	if err := json.Unmarshal(body, &w); err != nil {
		return ClaudeUsage{}, fmt.Errorf("claude-code: decode usage: %w", err)
	}
	u := ClaudeUsage{
		FiveHour:       toUsageWindow(w.FiveHour),
		SevenDay:       toUsageWindow(w.SevenDay),
		SevenDayOpus:   toUsageWindow(w.SevenDayOpus),
		SevenDaySonnet: toUsageWindow(w.SevenDaySonnet),
	}
	if e := w.ExtraUsage; e != nil {
		u.Extra.IsEnabled = e.IsEnabled
		if e.MonthlyLimit != nil {
			u.Extra.MonthlyLimit = *e.MonthlyLimit
			u.Extra.HasLimit = true
		}
		if e.UsedCredits != nil {
			u.Extra.UsedCredits = *e.UsedCredits
		}
	}
	return u, nil
}

func toUsageWindow(w *claudeWindowWire) *ClaudeUsageWindow {
	if w == nil {
		return nil
	}
	out := &ClaudeUsageWindow{Utilization: w.Utilization}
	if s := strings.TrimSpace(w.ResetsAt); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			out.ResetsAt = t
		} else if t, err := time.Parse(time.RFC3339, s); err == nil {
			out.ResetsAt = t
		}
	}
	if w.LimitDollars != nil {
		out.HasDollars = true
		out.LimitDollars = *w.LimitDollars
	}
	if w.UsedDollars != nil {
		out.UsedDollars = *w.UsedDollars
	}
	if w.RemainingDollars != nil {
		out.RemainingDollars = *w.RemainingDollars
	}
	return out
}

func defaultClaudeUsageFetch(ctx context.Context, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeUsageEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", claudeUsageBeta)
	req.Header.Set("User-Agent", claudeUsageUserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := claudeUsageHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("claude-code: usage endpoint status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// defaultClaudeUsageToken resolves the OAuth bearer: the CLAUDE_CODE_OAUTH_TOKEN
// env (a long-lived `claude setup-token` credential) wins, then the JSON
// credentials file the CLI maintains, then the macOS Keychain.
func defaultClaudeUsageToken() (string, error) {
	if t := strings.TrimSpace(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")); t != "" {
		return t, nil
	}
	if t := claudeTokenFromFile(); t != "" {
		return t, nil
	}
	if runtime.GOOS == "darwin" {
		if t := claudeTokenFromKeychain(); t != "" {
			return t, nil
		}
	}
	return "", errNoClaudeToken
}

// claudeCredentials is the shape ask reads out of the CLI's credential store.
type claudeCredentials struct {
	ClaudeAiOauth struct {
		AccessToken string `json:"accessToken"`
	} `json:"claudeAiOauth"`
}

func claudeTokenFromFile() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json"))
	if err != nil {
		return ""
	}
	return tokenFromCredentials(data)
}

func claudeTokenFromKeychain() string {
	out, err := exec.Command("security", "find-generic-password",
		"-s", "Claude Code-credentials", "-w").Output()
	if err != nil {
		return ""
	}
	return tokenFromCredentials(out)
}

func tokenFromCredentials(data []byte) string {
	var c claudeCredentials
	if err := json.Unmarshal(data, &c); err != nil {
		return ""
	}
	return strings.TrimSpace(c.ClaudeAiOauth.AccessToken)
}
