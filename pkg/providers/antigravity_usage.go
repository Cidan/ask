package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Cidan/ask/pkg/config"
)

// Antigravity subscription quota is exposed by `agy usage --json`, which
// queries the signed-in account's backend and returns per-group 5-hour and
// weekly remaining fractions without creating a conversation. Each fetch spawns
// a short-lived `agy` subprocess (~2s), so results are cached account-globally
// and read lock-free with respect to in-flight fetches.

const (
	antigravityUsageTTL    = 2 * time.Minute
	antigravityUsageErrTTL = 30 * time.Second
	agyUsageTimeout        = 20 * time.Second
)

// AntigravityUsageBucket is one quota window returned by `agy usage --json`.
// RemainingFraction is the raw remaining fraction in [0, 1]; Utilization is the
// corresponding percentage used in [0, 100].
type AntigravityUsageBucket struct {
	ID                string
	Name              string
	Window            string // canonical key: "5h", "weekly", ...
	RemainingFraction float64
	Utilization       float64
	ResetsAt          time.Time // zero when omitted
}

// AntigravityUsageGroup is one model quota pool (e.g. Gemini Models, Claude and
// GPT models).
type AntigravityUsageGroup struct {
	Kind        string // "gemini", "3p", or derived lowercased label
	Name        string
	Description string
	Buckets     []AntigravityUsageBucket
}

// AntigravityUsage is the parsed `agy usage --json` snapshot.
type AntigravityUsage struct {
	Groups    []AntigravityUsageGroup
	FetchedAt time.Time
}

// antigravityUsageCacheT caches the account-global Antigravity snapshot.
// fetchMu serializes subprocess refreshes; mu protects snapshot reads and
// updates so CachedAntigravityUsage never blocks on a running `agy` process.
type antigravityUsageCacheT struct {
	fetchMu sync.Mutex

	mu        sync.RWMutex
	binary    string
	snap      *AntigravityUsage
	ok        bool
	lastErr   error
	fetchedAt time.Time
}

var antigravityUsageCache antigravityUsageCacheT

// AntigravityUsageFetch runs `<binary> usage --json` and returns stdout.
// Swappable in tests.
var AntigravityUsageFetch = defaultAntigravityUsageFetch

// AntigravityPlanUsage returns the current Antigravity quota snapshot,
// refreshing through `agy usage --json` when the cached snapshot is stale or
// came from a different binary path. On failure with the same binary, the last
// successful snapshot is returned alongside the error.
func AntigravityPlanUsage(ctx context.Context, binary string) (AntigravityUsage, error) {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = AntigravityDefaultBin
	}

	if u, err, fresh := antigravityUsageCache.freshSnapshot(bin); fresh {
		return u, err
	}

	antigravityUsageCache.fetchMu.Lock()
	defer antigravityUsageCache.fetchMu.Unlock()

	if u, err, fresh := antigravityUsageCache.freshSnapshot(bin); fresh {
		return u, err
	}

	body, err := AntigravityUsageFetch(ctx, bin)
	var parsed AntigravityUsage
	if err == nil {
		parsed, err = parseAntigravityUsage(body)
	}

	now := time.Now()
	antigravityUsageCache.mu.Lock()
	defer antigravityUsageCache.mu.Unlock()

	if err == nil {
		parsed.FetchedAt = now
		antigravityUsageCache.binary = bin
		antigravityUsageCache.snap = &parsed
		antigravityUsageCache.ok = true
		antigravityUsageCache.lastErr = nil
		antigravityUsageCache.fetchedAt = now
		return cloneAntigravityUsage(parsed), nil
	}

	if antigravityUsageCache.binary != bin {
		antigravityUsageCache.binary = bin
		antigravityUsageCache.snap = nil
		antigravityUsageCache.ok = false
	}
	antigravityUsageCache.lastErr = err
	antigravityUsageCache.fetchedAt = now
	return antigravityUsageCache.snapshotLocked()
}

func (c *antigravityUsageCacheT) freshSnapshot(binary string) (AntigravityUsage, error, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.binary != binary || c.fetchedAt.IsZero() {
		return AntigravityUsage{}, nil, false
	}
	ttl := antigravityUsageTTL
	if c.lastErr != nil {
		ttl = antigravityUsageErrTTL
	}
	if time.Since(c.fetchedAt) >= ttl {
		return AntigravityUsage{}, nil, false
	}
	u, err := c.snapshotLocked()
	return u, err, true
}

func (c *antigravityUsageCacheT) snapshotLocked() (AntigravityUsage, error) {
	if c.ok && c.snap != nil {
		return cloneAntigravityUsage(*c.snap), c.lastErr
	}
	return AntigravityUsage{}, c.lastErr
}

// CachedAntigravityUsage returns the last fetched Antigravity quota snapshot
// without spawning `agy` or blocking on an in-flight fetch.
func CachedAntigravityUsage() (AntigravityUsage, bool) {
	antigravityUsageCache.mu.RLock()
	defer antigravityUsageCache.mu.RUnlock()
	if !antigravityUsageCache.ok || antigravityUsageCache.snap == nil {
		return AntigravityUsage{}, false
	}
	return cloneAntigravityUsage(*antigravityUsageCache.snap), true
}

func cloneAntigravityUsage(u AntigravityUsage) AntigravityUsage {
	if len(u.Groups) == 0 {
		return u
	}
	groups := make([]AntigravityUsageGroup, len(u.Groups))
	for i, g := range u.Groups {
		g.Buckets = slices.Clone(g.Buckets)
		groups[i] = g
	}
	u.Groups = groups
	return u
}

// AntigravityUsageGroupKind maps an Antigravity model id to the quota group
// kind it consumes ("gemini" or "3p"), or "" when the model family is unknown.
func AntigravityUsageGroupKind(modelID string) string {
	id := strings.ToLower(strings.TrimSpace(modelID))
	switch {
	case strings.HasPrefix(id, "gemini-"), strings.Contains(id, "orchestrator"):
		return "gemini"
	case strings.HasPrefix(id, "claude-"), strings.HasPrefix(id, "gpt-"):
		return "3p"
	default:
		return ""
	}
}

func (Antigravity) RefreshPlanUsage(ctx context.Context, pc config.ProviderConfig) error {
	_, err := AntigravityPlanUsage(ctx, AntigravityResolveBinary(pc))
	return err
}

func (Antigravity) CachedPlanUsage() (PlanUsage, bool) {
	u, ok := CachedAntigravityUsage()
	if !ok {
		return PlanUsage{}, false
	}
	p := antigravityToPlanUsage(u)
	if p.Empty() {
		return PlanUsage{}, false
	}
	return p, true
}

func antigravityToPlanUsage(u AntigravityUsage) PlanUsage {
	groups := make([]PlanUsageGroup, 0, len(u.Groups))
	for _, g := range u.Groups {
		if len(g.Buckets) == 0 {
			continue
		}
		buckets := make([]PlanUsageBucket, len(g.Buckets))
		for i, b := range g.Buckets {
			buckets[i] = PlanUsageBucket{
				ID:          b.ID,
				Window:      b.Window,
				Utilization: b.Utilization,
				ResetsAt:    b.ResetsAt,
			}
		}
		groups = append(groups, PlanUsageGroup{
			Kind:    g.Kind,
			Name:    g.Name,
			Buckets: buckets,
		})
	}
	return PlanUsage{
		Groups:    groups,
		FetchedAt: u.FetchedAt,
	}
}

var _ PlanUsageProvider = Antigravity{}

type agyUsageWire struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command *struct {
		Name string `json:"name"`
		Data *struct {
			Groups []agyUsageGroupWire `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyUsageGroupWire struct {
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Buckets     []agyUsageBucketWire `json:"buckets"`
}

type agyUsageBucketWire struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

func parseAntigravityUsage(body []byte) (AntigravityUsage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return AntigravityUsage{}, errors.New("antigravity: empty usage response")
	}
	var w agyUsageWire
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return AntigravityUsage{}, fmt.Errorf("antigravity: decode usage: %w", err)
	}
	if w.Status != "" && !strings.EqualFold(w.Status, agStatusSuccess) {
		if msg := strings.TrimSpace(w.Error); msg != "" {
			return AntigravityUsage{}, fmt.Errorf("antigravity: usage status %s: %s", w.Status, msg)
		}
		return AntigravityUsage{}, fmt.Errorf("antigravity: usage status %s", w.Status)
	}
	if w.Command == nil || w.Command.Data == nil {
		return AntigravityUsage{}, errors.New("antigravity: usage response missing command data")
	}

	groups := make([]AntigravityUsageGroup, 0, len(w.Command.Data.Groups))
	for _, gw := range w.Command.Data.Groups {
		buckets := make([]AntigravityUsageBucket, 0, len(gw.Buckets))
		for _, bw := range gw.Buckets {
			if bw.RemainingFraction == nil {
				continue
			}
			rem := clampFloat(*bw.RemainingFraction, 0, 1)
			util := clampFloat((1.0-rem)*100.0, 0, 100)
			b := AntigravityUsageBucket{
				ID:                strings.TrimSpace(bw.ID),
				Name:              strings.TrimSpace(bw.Name),
				Window:            agyCanonicalWindow(bw.Window, bw.ID),
				RemainingFraction: rem,
				Utilization:       util,
			}
			if s := strings.TrimSpace(bw.ResetTime); s != "" {
				if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
					b.ResetsAt = t
				} else if t, err := time.Parse(time.RFC3339, s); err == nil {
					b.ResetsAt = t
				}
			}
			buckets = append(buckets, b)
		}
		if len(buckets) == 0 {
			continue
		}
		slices.SortStableFunc(buckets, func(a, b AntigravityUsageBucket) int {
			return agyWindowRank(a.Window) - agyWindowRank(b.Window)
		})
		groups = append(groups, AntigravityUsageGroup{
			Kind:        agyGroupKind(gw.Name, buckets),
			Name:        strings.TrimSpace(gw.Name),
			Description: strings.TrimSpace(gw.Description),
			Buckets:     buckets,
		})
	}
	return AntigravityUsage{Groups: groups}, nil
}

func agyCanonicalWindow(window, id string) string {
	w := strings.ToLower(strings.TrimSpace(window))
	if w != "" {
		return w
	}
	lowID := strings.ToLower(strings.TrimSpace(id))
	if idx := strings.LastIndex(lowID, "-"); idx >= 0 && idx+1 < len(lowID) {
		return lowID[idx+1:]
	}
	return lowID
}

func agyWindowRank(window string) int {
	switch window {
	case "5h":
		return 0
	case "weekly":
		return 1
	default:
		return 2
	}
}

func agyGroupKind(name string, buckets []AntigravityUsageBucket) string {
	for _, b := range buckets {
		id := strings.ToLower(b.ID)
		switch {
		case strings.HasPrefix(id, "gemini-"):
			return "gemini"
		case strings.HasPrefix(id, "3p-"):
			return "3p"
		}
	}
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(low, "gemini"):
		return "gemini"
	case strings.Contains(low, "claude"), strings.Contains(low, "gpt"), strings.Contains(low, "3p"):
		return "3p"
	}
	fields := strings.Fields(low)
	if len(fields) > 0 {
		return fields[0]
	}
	return ""
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func defaultAntigravityUsageFetch(ctx context.Context, binary string) ([]byte, error) {
	uctx, cancel := context.WithTimeout(ctx, agyUsageTimeout)
	defer cancel()
	cmd := exec.CommandContext(uctx, binary, "usage", "--json")
	cmd.Env = agySessionEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String() + "\n" + stdout.String()); msg != "" {
			return nil, fmt.Errorf("antigravity: agy usage: %s", agyLastLine(msg))
		}
		return nil, fmt.Errorf("antigravity: agy usage: %w", err)
	}
	return stdout.Bytes(), nil
}
