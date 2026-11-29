package providers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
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
	AntigravityDefaultModel = "gemini-4-carbon-medium"
	AntigravityCheapModel   = "gemini-4-hydrogen-low"

	AntigravityFieldBinary = "binary"
	AntigravityEnvBinary   = "ASK_AGY_BIN"
	AntigravityDefaultBin  = "agy"

	AntigravityContextWindow  = 1_048_576
	AntigravityMaxOutputToken = 65_536
)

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

// EffortOptions is empty: an agy model id carries its own effort
// (gemini-4-carbon-medium, claude-opus-5-5-high), so /effort has nothing to set.
func (Antigravity) EffortOptions() []string { return nil }

// CheapModel is Gemini 4's lowest tier at its lowest effort. The plan bills by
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

// CallOptions sets nothing: the model id already names the effort, and agy
// takes no sampling parameters from its caller.
func (Antigravity) CallOptions(modelID, effort string) (*genai.GenerateContentConfig, *float64) {
	return &genai.GenerateContentConfig{}, nil
}

func (Antigravity) SupportsImages(modelID string) bool {
	return CatalogSupportsImages(AntigravityProviderID, modelID, true)
}

func (Antigravity) ContextWindow(modelID string) int64 {
	return CatalogContextWindow(AntigravityProviderID, modelID, antigravityFamilyWindow(modelID))
}

func (Antigravity) MaxOutputTokens(modelID string) int64 {
	return CatalogDefaultMaxTokens(AntigravityProviderID, modelID, AntigravityMaxOutputToken)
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

// ListModels returns the account's live model list from `agy models`, which
// answers locally from the signed-in account without running a turn. Falls
// back to the static catalog on a failure so the picker is never empty.
func (Antigravity) ListModels(ctx context.Context, pc config.ProviderConfig) ([]string, error) {
	entries, err := AntigravityListModels(ctx, AntigravityResolveBinary(pc))
	if err != nil || len(entries) == 0 {
		return AntigravityModelOptions, err
	}
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	cacheAntigravityMeta(entries)
	return ids, nil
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
// model id. In memory only, like OpenRouter's — the picker must never block
// on a spawn.
var antigravityMeta = struct {
	mu   sync.RWMutex
	byID map[string]AntigravityModelEntry
}{byID: map[string]AntigravityModelEntry{}}

func cacheAntigravityMeta(entries []AntigravityModelEntry) {
	antigravityMeta.mu.Lock()
	defer antigravityMeta.mu.Unlock()
	for _, e := range entries {
		antigravityMeta.byID[e.ID] = e
	}
}

func cachedAntigravityMeta(modelID string) (ModelMeta, bool) {
	antigravityMeta.mu.RLock()
	defer antigravityMeta.mu.RUnlock()
	e, ok := antigravityMeta.byID[modelID]
	if !ok {
		return ModelMeta{}, false
	}
	return ModelMeta{ID: e.ID, Name: e.Name, ContextWindow: antigravityFamilyWindow(e.ID)}, true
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
