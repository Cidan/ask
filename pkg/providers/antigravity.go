package providers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Cidan/ask/pkg/config"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// Antigravity is the provider that forks Google's `agy` CLI in headless
// stream-json mode and drives it with ask's own tools, prompt, and modals.
// agy never runs a tool of its own: it starts on a generated custom agent
// whose `excludeDefaultComponents` drops every built-in file, command, and
// browser tool, and whose only MCP server is ask itself — a loopback
// Streamable HTTP server this process runs for the child — so the ADK loop
// executes every tool exactly as it does for Vertex or OpenRouter. Auth is
// whatever `agy` is signed in as; ask never stores a credential.
type Antigravity struct{}

const (
	AntigravityProviderID   = "antigravity"
	AntigravityDefaultModel = "gemini-4-carbon"
	AntigravityCheapModel   = "gemini-4-hydrogen-low"

	AntigravityFieldBinary = "binary"
	AntigravityEnvBinary   = "ASK_AGY_BIN"
	AntigravityDefaultBin  = "agy"

	AntigravityContextWindow  = 1_048_576
	AntigravityMaxOutputToken = 65_536
)

// AntigravityEffortOptions are agy's effort levels. A model family offers a
// subset of them (gemini-4-carbon: low, medium, high), and a pick is clamped
// to that subset when the child starts: agy rejects a level the family lacks.
var AntigravityEffortOptions = []string{"low", "medium", "high", "xhigh", "max"}

var antigravitySettings = []SettingField{
	{
		Key:     AntigravityFieldBinary,
		Title:   "Binary",
		Hint:    "path to the agy CLI (default: agy on PATH); enter to save",
		EnvKey:  AntigravityEnvBinary,
		Default: AntigravityDefaultBin,
	},
}

func (Antigravity) ID() string             { return AntigravityProviderID }
func (Antigravity) DisplayName() string    { return "Antigravity" }
func (Antigravity) DefaultModel() string   { return AntigravityDefaultModel }
func (Antigravity) ModelOptions() []string { return AntigravityModelOptions }

func (Antigravity) EffortOptions() []string { return AntigravityEffortOptions }

// CheapModel is Gemini 4's lowest tier, pinned at its lowest effort so a
// background call does not inherit the session's /effort. The plan bills by
// quota, not USD, so the catalog has no prices for CheapestModel to rank.
func (Antigravity) CheapModel() string { return AntigravityCheapModel }

func (Antigravity) Settings() []SettingField {
	return append([]SettingField(nil), antigravitySettings...)
}

// Configured reports whether the agy binary resolves. Auth lives in the
// binary, so there is no credential to check.
func (Antigravity) Configured(pc config.ProviderConfig) bool {
	_, err := exec.LookPath(AntigravityResolveBinary(pc))
	return err == nil
}

// BuildModel returns the lock-step adapter. It does not spawn the child — the
// process starts on the first GenerateContent — but it fails fast if the
// binary cannot be found, so a misconfigured session errors at session start.
func (Antigravity) BuildModel(ctx context.Context, pc config.ProviderConfig, modelID string) (model.LLM, error) {
	bin := AntigravityResolveBinary(pc)
	if _, err := exec.LookPath(bin); err != nil {
		return nil, errors.New("antigravity: the agy CLI was not found — install it, set it in /config → Antigravity, or export " + AntigravityEnvBinary)
	}
	return newAntigravityModel(bin, CanonicalAntigravityModelID(modelID), observedToolSinkFromCtx(ctx)), nil
}

func (Antigravity) CanonicalModelID(modelID, fallback string) string {
	return CanonicalAntigravityModelID(modelID, fallback)
}

// CallOptions rides ask's effort onto a ThinkingConfig; the adapter reads the
// resulting ThinkingLevel back into a --effort flag when it starts the child.
func (Antigravity) CallOptions(modelID, effort string) (*genai.GenerateContentConfig, *float64) {
	cfg := &genai.GenerateContentConfig{}
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "" || e == "off" {
		return cfg, nil
	}
	cfg.ThinkingConfig = &genai.ThinkingConfig{IncludeThoughts: true, ThinkingLevel: genai.ThinkingLevel(strings.ToUpper(e))}
	return cfg, nil
}

func (Antigravity) SupportsImages(modelID string) bool {
	return CatalogSupportsImages(AntigravityProviderID, antigravityCatalogID(modelID), true)
}

func (Antigravity) ContextWindow(modelID string) int64 {
	return CatalogContextWindow(AntigravityProviderID, antigravityCatalogID(modelID), antigravityFamilyWindow(modelID))
}

func (Antigravity) MaxOutputTokens(modelID string) int64 {
	return CatalogDefaultMaxTokens(AntigravityProviderID, antigravityCatalogID(modelID), AntigravityMaxOutputToken)
}

// agySplitEffort splits a pinned model id — one `agy models` lists, with the
// effort as its last component (gemini-4-hydrogen-low) — into its family and
// level. agy refuses --effort alongside a pinned id.
func agySplitEffort(modelID string) (family, level string, ok bool) {
	id := strings.TrimSpace(modelID)
	for _, l := range AntigravityEffortOptions {
		if f, found := strings.CutSuffix(id, "-"+l); found && f != "" {
			return f, l, true
		}
	}
	return id, "", false
}

// antigravityCatalogID is the static-catalog entry describing modelID: the id
// itself, else the family of a pinned id.
func antigravityCatalogID(modelID string) string {
	if _, ok := CatalogModel(AntigravityProviderID, modelID); ok {
		return modelID
	}
	if family, _, ok := agySplitEffort(modelID); ok {
		if _, ok := CatalogModel(AntigravityProviderID, family); ok {
			return family
		}
	}
	return modelID
}

// antigravityLevels returns the effort levels modelID offers, from the live
// listing, else the static catalog; known is false when neither lists it.
func antigravityLevels(modelID string) (levels []string, known bool) {
	if m, ok := cachedAntigravityMeta(modelID); ok {
		return m.ReasoningLevels, true
	}
	if m, ok := CatalogModel(AntigravityProviderID, modelID); ok {
		return m.ReasoningLevels, true
	}
	return nil, false
}

// agyEffortFlag is the --effort a child on modelID starts with for ask's
// effort: none for an unset effort, a pinned id, or a model that offers no
// levels; otherwise the effort clamped to the family's levels, or passed
// through for a model no listing describes.
func agyEffortFlag(modelID, effort string) string {
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "" || e == "off" {
		return ""
	}
	if _, _, pinned := agySplitEffort(modelID); pinned {
		return ""
	}
	levels, known := antigravityLevels(modelID)
	switch {
	case !known:
		return e
	case len(levels) == 0:
		return ""
	default:
		return clampEffortToSet(e, levels)
	}
}

// antigravityFamilyWindow is the window of a model id the static catalog does
// not list, judged by its family: agy publishes no limits.
func antigravityFamilyWindow(modelID string) int64 {
	id := strings.ToLower(strings.TrimSpace(modelID))
	switch {
	case strings.HasPrefix(id, "gemini-"):
		return AntigravityContextWindow
	case strings.HasPrefix(id, "claude-"):
		return 200_000
	case strings.HasPrefix(id, "gpt-oss"):
		return 131_072
	default:
		return 200_000
	}
}

// ListModels returns the account's model families from `agy models`, which
// answers locally from the signed-in account without running a turn. agy
// lists one id per effort (gemini-4-carbon-low, -medium, -high); they fold
// into one family whose levels /effort picks from. Falls back to the static
// catalog on a failure so the picker is never empty.
func (Antigravity) ListModels(ctx context.Context, pc config.ProviderConfig) ([]string, error) {
	entries, err := AntigravityListModels(ctx, AntigravityResolveBinary(pc))
	if err != nil || len(entries) == 0 {
		return AntigravityModelOptions, err
	}
	families := groupAntigravityModels(entries)
	ids := make([]string, len(families))
	for i, f := range families {
		ids[i] = f.ID
	}
	cacheAntigravityMeta(families)
	return ids, nil
}

// antigravityFamily is one picker entry: a model family and the effort levels
// agy lists for it, lowest first. A model listed without an effort suffix
// (gemini-pro-orchestrator) is a family of its own with no levels.
type antigravityFamily struct {
	ID     string
	Name   string
	Levels []string
}

// groupAntigravityModels folds `agy models` lines into families, in the order
// each family first appears.
func groupAntigravityModels(entries []AntigravityModelEntry) []antigravityFamily {
	var out []antigravityFamily
	index := map[string]int{}
	for _, e := range entries {
		family, level, pinned := agySplitEffort(e.ID)
		name := e.Name
		if pinned {
			if i := strings.LastIndex(name, " ("); i > 0 && strings.HasSuffix(name, ")") {
				name = name[:i]
			}
		}
		i, seen := index[family]
		if !seen {
			index[family] = len(out)
			out = append(out, antigravityFamily{ID: family, Name: name})
			i = len(out) - 1
		}
		if pinned && !slices.Contains(out[i].Levels, level) {
			out[i].Levels = append(out[i].Levels, level)
		}
	}
	for i := range out {
		slices.SortFunc(out[i].Levels, func(a, b string) int { return effortRank[a] - effortRank[b] })
	}
	return out
}

// AntigravityModelEntry is one line of `agy models`: the id `--model` takes and
// its display name.
type AntigravityModelEntry struct {
	ID   string
	Name string
}

// agyListTimeout bounds `agy models`; it starts the CLI's backend, so it takes
// a second or two even though no turn runs.
const agyListTimeout = 30 * time.Second

// AntigravityListModels runs `agy models` and parses its tab-separated lines.
// Swappable in tests.
var AntigravityListModels = func(ctx context.Context, binary string) ([]AntigravityModelEntry, error) {
	lctx, cancel := context.WithTimeout(ctx, agyListTimeout)
	defer cancel()
	cmd := exec.CommandContext(lctx, binary, "models")
	cmd.Env = agySessionEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String() + "\n" + stdout.String()); msg != "" {
			return nil, fmt.Errorf("antigravity: agy models: %s", agyLastLine(msg))
		}
		return nil, fmt.Errorf("antigravity: agy models: %w", err)
	}
	entries := parseAntigravityModels(stdout.String())
	if len(entries) == 0 {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("antigravity: agy models: %s", agyLastLine(msg))
		}
		return nil, errors.New("antigravity: agy models listed nothing")
	}
	return entries, nil
}

// parseAntigravityModels reads `<id>\t<name>` lines; progress and status
// lines carry no tab and are skipped.
func parseAntigravityModels(out string) []AntigravityModelEntry {
	var entries []AntigravityModelEntry
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		id, name, ok := strings.Cut(sc.Text(), "\t")
		id = strings.TrimSpace(id)
		if !ok || id == "" || strings.ContainsAny(id, " ") {
			continue
		}
		entries = append(entries, AntigravityModelEntry{ID: id, Name: strings.TrimSpace(name)})
	}
	return entries
}

func agyLastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// antigravityMeta is the in-memory cache of the live model listing, keyed by
// family id. In memory only, like OpenRouter's — the picker must never block
// on a spawn.
var antigravityMeta = struct {
	mu   sync.RWMutex
	byID map[string]antigravityFamily
}{byID: map[string]antigravityFamily{}}

func cacheAntigravityMeta(families []antigravityFamily) {
	antigravityMeta.mu.Lock()
	defer antigravityMeta.mu.Unlock()
	for _, f := range families {
		antigravityMeta.byID[f.ID] = f
	}
}

func cachedAntigravityMeta(modelID string) (ModelMeta, bool) {
	antigravityMeta.mu.RLock()
	defer antigravityMeta.mu.RUnlock()
	f, ok := antigravityMeta.byID[modelID]
	if !ok {
		return ModelMeta{}, false
	}
	return ModelMeta{
		ID:              f.ID,
		Name:            f.Name,
		ContextWindow:   antigravityFamilyWindow(f.ID),
		Reasoning:       len(f.Levels) > 0,
		ReasoningLevels: slices.Clone(f.Levels),
	}, true
}

var (
	_ Provider     = Antigravity{}
	_ ModelLister  = Antigravity{}
	_ CheapModeler = Antigravity{}
)

// AntigravityResolveBinary: config value wins, then ASK_AGY_BIN, then the
// default "agy".
func AntigravityResolveBinary(pc config.ProviderConfig) string {
	return SettingValue(pc, antigravitySettings[0])
}

// CanonicalAntigravityModelID passes any id through; only an empty one falls
// back. agy's listing is per account, so ask does not second-guess an id it
// has not seen.
func CanonicalAntigravityModelID(modelID string, fallback ...string) string {
	fb := AntigravityDefaultModel
	if len(fallback) > 0 && fallback[0] != "" {
		fb = fallback[0]
	}
	if norm := strings.TrimSpace(modelID); norm != "" {
		return norm
	}
	return fb
}
