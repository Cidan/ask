package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Cidan/ask/pkg/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/genai"
)

func TestAntigravity_IdentityAndOptions(t *testing.T) {
	p := Antigravity{}
	if p.ID() != AntigravityProviderID || p.DisplayName() != "Antigravity" {
		t.Fatalf("identity = %q/%q", p.ID(), p.DisplayName())
	}
	if got, ok := Get(AntigravityProviderID); !ok || got.ID() != AntigravityProviderID {
		t.Fatal("Antigravity is not registered")
	}
	opts := p.ModelOptions()
	if len(opts) == 0 || opts[0] != p.DefaultModel() {
		t.Fatalf("ModelOptions = %v, want the default model first", opts)
	}
	if family, level, pinned := agySplitEffort(p.CheapModel()); !pinned || level != "low" || !slices.Contains(opts, family) {
		t.Errorf("cheap model %q must pin the lowest effort of a catalog family", p.CheapModel())
	}
	if !slices.Equal(p.EffortOptions(), []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Errorf("EffortOptions = %v", p.EffortOptions())
	}
	if CheapestModel(AntigravityProviderID) != AntigravityCheapModel {
		t.Errorf("CheapestModel = %q, want %q", CheapestModel(AntigravityProviderID), AntigravityCheapModel)
	}
	s := p.Settings()
	if len(s) != 1 || s[0].Key != AntigravityFieldBinary || s[0].EnvKey != AntigravityEnvBinary || s[0].Default != "agy" || s[0].Secret {
		t.Fatalf("Settings = %+v", s)
	}
	cfg, _ := p.CallOptions("gemini-4-carbon", "high")
	if cfg == nil || cfg.ThinkingConfig == nil || cfg.ThinkingConfig.ThinkingLevel != "HIGH" {
		t.Errorf("CallOptions(high) = %+v; the adapter reads the effort back off the ThinkingLevel", cfg)
	}
	for _, e := range []string{"", "off"} {
		if cfg, _ := p.CallOptions("gemini-4-carbon", e); cfg == nil || cfg.ThinkingConfig != nil {
			t.Errorf("CallOptions(%q) = %+v, want no effort", e, cfg)
		}
	}
	if got := p.CanonicalModelID("", ""); got != AntigravityDefaultModel {
		t.Errorf("empty id canonicalized to %q", got)
	}
	if got := p.CanonicalModelID(" claude-opus-5-5-high ", ""); got != "claude-opus-5-5-high" {
		t.Errorf("explicit id canonicalized to %q", got)
	}
}

func TestAntigravity_Limits(t *testing.T) {
	p := Antigravity{}
	cases := []struct {
		id     string
		window int64
	}{
		{"gemini-4-carbon", AntigravityContextWindow},
		{"gemini-3.8-flash-medium", AntigravityContextWindow},
		{"claude-opus-5-5", 200_000},
		{"claude-opus-5-5-high", 200_000},
		{"gpt-oss-120b", 131_072},
		{"gpt-oss-120b-medium", 131_072},
		{"gemini-9-unlisted-low", AntigravityContextWindow},
		{"claude-unlisted", 200_000},
		{"mystery", 200_000},
	}
	for _, c := range cases {
		if got := p.ContextWindow(c.id); got != c.window {
			t.Errorf("ContextWindow(%s) = %d, want %d", c.id, got, c.window)
		}
	}
	if !p.SupportsImages("gemini-3.8-flash") || p.SupportsImages("gpt-oss-120b") || p.SupportsImages("gpt-oss-120b-medium") {
		t.Error("image support must follow the catalog, for a family and for a pinned id of it")
	}
	if p.MaxOutputTokens("claude-sonnet-5-5") != 64_000 || p.MaxOutputTokens("claude-sonnet-5-5-low") != 64_000 || p.MaxOutputTokens("unlisted") != AntigravityMaxOutputToken {
		t.Error("MaxOutputTokens must follow the catalog, else the default")
	}
}

func TestAntigravity_ConfiguredAndBuildModel(t *testing.T) {
	t.Setenv(AntigravityEnvBinary, filepath.Join(t.TempDir(), "no-agy"))
	p := Antigravity{}
	if p.Configured(config.ProviderConfig{}) {
		t.Fatal("Configured with a missing binary")
	}
	if _, err := p.BuildModel(context.Background(), config.ProviderConfig{}, ""); err == nil || !strings.Contains(err.Error(), AntigravityEnvBinary) {
		t.Fatalf("BuildModel without a binary = %v, want a fail-fast error naming %s", err, AntigravityEnvBinary)
	}

	t.Setenv(AntigravityEnvBinary, os.Args[0])
	if !p.Configured(config.ProviderConfig{}) {
		t.Fatal("not Configured with an existing binary")
	}
	pc := config.ProviderConfig{}.WithField(AntigravityFieldBinary, os.Args[0])
	if AntigravityResolveBinary(pc) != os.Args[0] {
		t.Fatal("the configured binary must win over the env")
	}
	llm, err := p.BuildModel(context.Background(), config.ProviderConfig{}, "")
	if err != nil {
		t.Fatalf("BuildModel: %v", err)
	}
	if llm.Name() != AntigravityDefaultModel {
		t.Errorf("model name = %q, want the default", llm.Name())
	}
	for name, ok := range map[string]bool{
		"io.Closer":      isType[io.Closer](llm),
		"HistoryRebaser": isType[HistoryRebaser](llm),
		"TurnCloser":     isType[TurnCloser](llm),
	} {
		if !ok {
			t.Errorf("the model must be a %s", name)
		}
	}
	_ = llm.(io.Closer).Close()
}

func isType[T any](v any) bool {
	_, ok := v.(T)
	return ok
}

func TestAntigravity_ListModels(t *testing.T) {
	prev := AntigravityListModels
	antigravityMeta.mu.Lock()
	saved := antigravityMeta.byID
	antigravityMeta.byID = map[string]antigravityFamily{}
	antigravityMeta.mu.Unlock()
	t.Cleanup(func() {
		AntigravityListModels = prev
		antigravityMeta.mu.Lock()
		antigravityMeta.byID = saved
		antigravityMeta.mu.Unlock()
	})

	listing := "Fetching available models...\n" +
		"gemini-9-zinc-xhigh\tGemini 9 Zinc (XHigh)\n" +
		"gemini-9-zinc-low\tGemini 9 Zinc (Low)\n" +
		"gemini-9-zinc-high\tGemini 9 Zinc (High)\n" +
		"gemini-pro-orchestrator\tOrchestrator (Carbon)\n" +
		"claude-opus-5-5-medium\tClaude Opus 5.5 (Medium)\n" +
		"claude-opus-5-5-low\tClaude Opus 5.5 (Low)\n" +
		"not a model line\n"
	AntigravityListModels = func(context.Context, string) ([]AntigravityModelEntry, error) {
		return parseAntigravityModels(listing), nil
	}
	ids, err := Antigravity{}.ListModels(context.Background(), config.ProviderConfig{})
	if err != nil || !slices.Equal(ids, []string{"gemini-9-zinc", "gemini-pro-orchestrator", "claude-opus-5-5"}) {
		t.Fatalf("ListModels = %v, %v; want one entry per family, in listing order", ids, err)
	}
	meta, ok := ModelMetaFor(AntigravityProviderID, "gemini-9-zinc")
	if !ok || meta.Name != "Gemini 9 Zinc" || meta.ContextWindow != AntigravityContextWindow || !slices.Equal(meta.ReasoningLevels, []string{"low", "high", "xhigh"}) {
		t.Fatalf("ModelMetaFor(live family) = %+v, %v", meta, ok)
	}
	if meta, ok := ModelMetaFor(AntigravityProviderID, "gemini-pro-orchestrator"); !ok || len(meta.ReasoningLevels) != 0 || meta.Name != "Orchestrator (Carbon)" {
		t.Fatalf("a model listed without an effort = %+v, %v; it is a family with no levels", meta, ok)
	}
	if meta, ok := ModelMetaFor(AntigravityProviderID, "claude-opus-5-5"); !ok || meta.ContextWindow != 200_000 || !slices.Equal(meta.ReasoningLevels, []string{"low", "medium"}) {
		t.Fatalf("ModelMetaFor(catalog family) = %+v, %v; the catalog window stands, the live levels win", meta, ok)
	}

	AntigravityListModels = func(context.Context, string) ([]AntigravityModelEntry, error) {
		return nil, errors.New("antigravity: agy models: Please sign in to view available models.")
	}
	ids, err = Antigravity{}.ListModels(context.Background(), config.ProviderConfig{})
	if err == nil || !slices.Equal(ids, AntigravityModelOptions) {
		t.Fatalf("a failed listing = %v, %v; want the catalog and the error", ids, err)
	}
}

func TestAgyArgvAndEnv(t *testing.T) {
	argv := agyArgv("claude-opus-5-5", "high", "/p/agy.log", "")
	want := []string{
		"--input-format", "stream-json", "--output-format", "stream-json",
		"--agent", "ask", "--log-file", "/p/agy.log", "--disable-slash-commands",
		"--settings", `{"permissions":{"allow":["mcp(ask/*)"]}}`,
		"--model", "claude-opus-5-5", "--effort", "high",
	}
	if !slices.Equal(argv, want) {
		t.Fatalf("argv = %q\nwant %q", argv, want)
	}
	if slices.Contains(argv, "-p") {
		t.Error("-p would take the next flag as its prompt")
	}
	if slices.Contains(agyArgv("gemini-4-carbon", "", "/l", ""), "--effort") {
		t.Error("an unset effort must leave the choice to agy")
	}
	resumed := agyArgv("m", "", "/l", "11111111-2222-4333-8444-555555555555")
	if i := slices.Index(resumed, "--conversation"); i < 0 || resumed[i+1] != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("resume argv = %q", resumed)
	}

	t.Setenv("AGY_CLI_AUTO_COMPACT_OVERRIDE", "50%")
	t.Setenv("HERDR_PANE_ID", "7")
	env := agySessionEnv()
	if slices.Contains(env, "AGY_CLI_AUTO_COMPACT_OVERRIDE=50%") || !slices.Contains(env, "AGY_CLI_AUTO_COMPACT_OVERRIDE=100%") {
		t.Errorf("env must move agy's compaction to the full window, got %v", filterPrefix(env, "AGY_"))
	}
	if len(filterPrefix(env, "HERDR_")) != 0 {
		t.Error("herdr's pane variables must not reach the child")
	}
}

// TestAgyEffortFlag covers how ask's effort becomes agy's --effort: clamped
// to the levels a family offers, dropped for a pinned id (agy rejects
// --effort beside one) and for a model with no levels, passed through for a
// model no listing describes.
func TestAgyEffortFlag(t *testing.T) {
	cases := []struct {
		model, effort, want string
	}{
		{"gemini-4-hydrogen", "xhigh", "xhigh"},
		{"gemini-4-carbon", "xhigh", "high"},
		{"gemini-4-carbon", "max", "high"},
		{"gemini-4-carbon", "LOW", "low"},
		{"gemini-4-carbon", "minimal", "low"},
		{"gpt-oss-120b", "high", "medium"},
		{"gemini-4-carbon", "", ""},
		{"gemini-4-carbon", "off", ""},
		{"gemini-4-hydrogen-low", "high", ""},
		{"gemini-pro-orchestrator", "high", ""},
		{"gemini-9-unknown", "high", "high"},
	}
	for _, c := range cases {
		if got := agyEffortFlag(c.model, c.effort); got != c.want {
			t.Errorf("agyEffortFlag(%q, %q) = %q, want %q", c.model, c.effort, got, c.want)
		}
	}
	for id, want := range map[string][2]string{
		"gemini-4-hydrogen-low":       {"gemini-4-hydrogen", "low"},
		"gpt-oss-120b-medium":         {"gpt-oss-120b", "medium"},
		"gemini-4-neon-xhigh":         {"gemini-4-neon", "xhigh"},
		"gemini-3.1-pro-low-thinking": {"gemini-3.1-pro-low-thinking", ""},
		"gemini-pro-orchestrator":     {"gemini-pro-orchestrator", ""},
	} {
		family, level, _ := agySplitEffort(id)
		if family != want[0] || level != want[1] {
			t.Errorf("agySplitEffort(%q) = %q, %q", id, family, level)
		}
	}
}

func filterPrefix(env []string, prefix string) []string {
	var out []string
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}

func TestAgyAgentMarkdown(t *testing.T) {
	md := agyAgentMarkdown(agyAgentSpec{
		Prompt:  "You are ask.",
		History: "<conversation>\n<user>\nhi\n</user>\n</conversation>",
		Current: "a very long message",
		MCPURL:  "http://127.0.0.1:4242/mcp",
		Token:   `tok"en`,
		Tools:   []string{"read", "bash"},
	})
	front, body, ok := strings.Cut(strings.TrimPrefix(md, "---\n"), "\n---\n")
	if !strings.HasPrefix(md, "---\n") || !ok {
		t.Fatalf("no frontmatter:\n%s", md)
	}
	for _, line := range []string{
		"name: ask",
		"excludeDefaultComponents: true",
		"inheritMcp: false",
		"inheritCustomizations: false",
		"mainAgent: true",
		"subagent: false",
		"  - name: ask",
		`    url: "http://127.0.0.1:4242/mcp"`,
		`      Authorization: "Bearer tok\"en"`,
		"    timeoutSeconds: 86400",
		"    tools:\n      \"bash\":\n        eager: true\n      \"read\":\n        eager: true",
	} {
		if !strings.Contains(front, line) {
			t.Errorf("frontmatter lacks %q:\n%s", line, front)
		}
	}
	for _, want := range []string{"You are ask.", "`mcp_ask_read` is the `read` tool", "# Conversation so far", "<user>\nhi\n</user>", "# Current message\n\na very long message"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Index(body, "You are ask.") > strings.Index(body, "# Conversation so far") {
		t.Error("ask's prompt must come before the history")
	}

	bare := agyAgentMarkdown(agyAgentSpec{MCPURL: "u", Token: "t"})
	if strings.Contains(bare, "tools:") || strings.Contains(bare, "# Conversation so far") || strings.Contains(bare, "# Current message") {
		t.Errorf("an agent without tools or history declares them anyway:\n%s", bare)
	}
}

func TestAgyTranscript(t *testing.T) {
	var saved []*genai.Blob
	save := func(b *genai.Blob) string {
		saved = append(saved, b)
		return "/att/" + b.MIMEType
	}
	contents := []*genai.Content{
		{Role: "user", Parts: []*genai.Part{{Text: "look at this"}, {InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte{1}}}}},
		{Role: "model", Parts: []*genai.Part{{Text: "secret plan", Thought: true}, {Text: "Reading."}, {FunctionCall: &genai.FunctionCall{Name: "read", Args: map[string]any{"path": "a.go"}}}}},
		{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: "read", Response: map[string]any{"content": "package a"}}}}},
		{Role: "model", Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "bash", Args: map[string]any{"command": "false"}}}}},
		{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: "bash", Response: map[string]any{"error": "exit 1"}}}}},
	}
	got := agyTranscript(contents, save)
	for _, want := range []string{
		"<conversation>\n<user>\nlook at this\n\n[image, saved at /att/image/png]\n</user>",
		"<assistant>\nReading.\n<tool_call name=\"read\">{\"path\":\"a.go\"}</tool_call>\n</assistant>",
		"<tool_result name=\"read\">\npackage a\n</tool_result>",
		"<tool_result name=\"bash\" error=\"true\">\nexit 1\n</tool_result>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("transcript lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "secret plan") {
		t.Error("thoughts must not reach the transcript")
	}
	if len(saved) != 1 {
		t.Errorf("saved %d images, want 1", len(saved))
	}
	if agyTranscript(nil, save) != "" {
		t.Error("an empty history must render nothing")
	}
}

func TestAgyTranscriptFit(t *testing.T) {
	save := func(*genai.Blob) string { return "" }

	// Build a multi-turn transcript with tool calls, tool results, and replies.
	var contents []*genai.Content
	contents = append(contents, &genai.Content{Role: "user", Parts: []*genai.Part{{Text: "original task"}}})
	for i := range 6 {
		tag := fmt.Sprintf("turn-%d", i)
		contents = append(contents,
			&genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "read", Args: map[string]any{"path": tag}}}}},
			&genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: "read", Response: map[string]any{"content": tag + " " + strings.Repeat("x", 400)}}}}},
			&genai.Content{Role: "model", Parts: []*genai.Part{{Text: "done " + tag}}},
		)
	}

	full := agyTranscript(contents, save)
	if got := agyTranscriptFit(contents, len(full), save, nil); got != full {
		t.Fatal("history within maxBytes must render identically to agyTranscript")
	}
	if got := agyTranscriptFit(contents, 0, save, nil); got != "" {
		t.Fatalf("maxBytes=0 rendered %d bytes, want empty", len(got))
	}

	// Tool results pass through fit when provided.
	var fitted []string
	fit := func(tool, text string) string {
		fitted = append(fitted, tool)
		if len(text) > 50 {
			return text[:50] + "...[cut]"
		}
		return text
	}
	withFit := agyTranscriptFit(contents, -1, save, fit)
	if len(fitted) != 6 || len(withFit) >= len(full) {
		t.Fatalf("fit ran %d times, len %d vs full %d", len(fitted), len(withFit), len(full))
	}

	// Tight budget keeps original task + elision notice + newest valid cut-point
	// suffix, never starting the retained tail on a bare <tool_result>.
	budget := 1500
	trimmed := agyTranscriptFit(contents, budget, save, nil)
	if len(trimmed) > budget {
		t.Fatalf("trimmed length %d exceeds budget %d", len(trimmed), budget)
	}
	for _, want := range []string{"<conversation>\n<user>\noriginal task\n</user>\n", agyHistoryElidedWithHead, "done turn-5", "</conversation>"} {
		if !strings.Contains(trimmed, want) {
			t.Errorf("trimmed transcript missing %q:\n%s", want, trimmed)
		}
	}
	afterNotice := trimmed[strings.Index(trimmed, agyHistoryElidedWithHead)+len(agyHistoryElidedWithHead):]
	if strings.HasPrefix(afterNotice, "<tool_result") {
		t.Fatalf("retained tail must not start on an orphaned tool result:\n%s", afterNotice)
	}

	// Oversized original request is not pinned when it would crowd out recent work.
	bigHead := append([]*genai.Content{{Role: "user", Parts: []*genai.Part{{Text: strings.Repeat("H", 2000)}}}}, contents[1:]...)
	headless := agyTranscriptFit(bigHead, 1200, save, nil)
	if len(headless) > 1200 {
		t.Fatalf("headless length %d exceeds budget 1200", len(headless))
	}
	if !strings.Contains(headless, agyHistoryElidedHeadless) || !strings.Contains(headless, "done turn-5") {
		t.Fatalf("oversized head should drop head and retain newest work:\n%s", headless)
	}

	// Single multi-byte UTF-8 entry exceeding maxBytes trims to valid UTF-8 <= maxBytes.
	single := []*genai.Content{{Role: "user", Parts: []*genai.Part{{Text: strings.Repeat("日本語テスト\n", 100)}}}}
	cutSingle := agyTranscriptFit(single, 600, save, nil)
	if len(cutSingle) > 600 || !utf8.ValidString(cutSingle) || !strings.HasPrefix(cutSingle, "<conversation>\n") || !strings.HasSuffix(cutSingle, "</conversation>") {
		t.Fatalf("single-entry trim invalid: len=%d validUTF8=%v\n%s", len(cutSingle), utf8.ValidString(cutSingle), cutSingle)
	}
}

func TestAgyConversationID(t *testing.T) {
	for id, want := range map[string]bool{
		"07e12cb9-71eb-46b2-8330-dbeb249f5e07": true,
		"07E12CB9-71EB-46B2-8330-DBEB249F5E07": false,
		"../../etc":                            false,
		"07e12cb9-71eb-46b2-8330-dbeb249f5e0":  false,
		"07e12cb9x71eb-46b2-8330-dbeb249f5e07": false,
	} {
		if agyConversationID(id) != want {
			t.Errorf("agyConversationID(%q) = %v", id, !want)
		}
	}
}

// bearerTransport adds the token agy sends on every request.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connectAgyMCP(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "fake-agy", Version: "1"}, nil)
	sess, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestAgyMCP_RefusesUnauthorizedRequests(t *testing.T) {
	s, err := newAgyMCP()
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	for name, set := range map[string]func(*http.Request){
		"no token":    func(*http.Request) {},
		"wrong token": func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") },
		"browser": func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+s.token)
			r.Header.Set("Origin", "http://evil.example")
		},
	} {
		req, _ := http.NewRequest(http.MethodPost, s.url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		set(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status %d, want 401 or 403", name, resp.StatusCode)
		}
	}
	if !strings.HasPrefix(s.url, "http://127.0.0.1:") {
		t.Errorf("the server must bind loopback, got %s", s.url)
	}
}

// TestAgyMCP_HoldsACallUntilAnswered proves a tools/call is handed to the
// model and blocks until ask answers it, with images riding the result.
func TestAgyMCP_HoldsACallUntilAnswered(t *testing.T) {
	s, err := newAgyMCP()
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	s.setTools(ccToolsFromRequest(readTool()))
	sess := connectAgyMCP(t, s.url, s.token)

	list, err := sess.ListTools(context.Background(), nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "read" || !list.Tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("tools/list = %+v, %v", list, err)
	}

	type out struct {
		res *mcp.CallToolResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "read", Arguments: map[string]any{"path": "a.go"}})
		done <- out{res, err}
	}()
	var call *agyCall
	select {
	case call = <-s.calls:
	case <-time.After(5 * time.Second):
		t.Fatal("the call never reached the model")
	}
	if call.name != "read" || call.args["path"] != "a.go" {
		t.Fatalf("call = %+v", call)
	}
	select {
	case <-done:
		t.Fatal("the call returned before ask answered it")
	case <-time.After(100 * time.Millisecond):
	}
	call.reply <- agyCallResult{text: "package a", images: []*genai.Blob{{MIMEType: "image/png", Data: []byte{9, 8}}}}
	r := <-done
	if r.err != nil || r.res.IsError || len(r.res.Content) != 2 {
		t.Fatalf("result = %+v, %v", r.res, r.err)
	}
	if txt, ok := r.res.Content[0].(*mcp.TextContent); !ok || txt.Text != "package a" {
		t.Errorf("text content = %+v", r.res.Content[0])
	}
	if img, ok := r.res.Content[1].(*mcp.ImageContent); !ok || img.MIMEType != "image/png" || string(img.Data) != string([]byte{9, 8}) {
		t.Errorf("image content = %+v", r.res.Content[1])
	}

	// A call queued for a child ask stopped is refused, not left hanging.
	go func() {
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "read", Arguments: map[string]any{"path": "b"}})
		done <- out{res, err}
	}()
	deadline := time.After(5 * time.Second)
	for len(s.calls) == 0 {
		select {
		case <-deadline:
			t.Fatal("the second call never queued")
		case <-time.After(5 * time.Millisecond):
		}
	}
	s.refuseQueued("interrupted")
	if r := <-done; r.err != nil || !r.res.IsError {
		t.Fatalf("refused call = %+v, %v; want an error result", r.res, r.err)
	}
}

// TestCLIToolResultText covers what a CLI child's model reads of a tool
// result: the text, then the fields Vertex and OpenRouter would also hand the
// model, which the text field alone drops.
func TestCLIToolResultText(t *testing.T) {
	cases := []struct {
		name  string
		resp  map[string]any
		want  string
		isErr bool
	}{
		{"read paging", map[string]any{"content": "body", "lines": float64(3), "next_offset": float64(4), "truncated": true}, "body\n\n[lines: 3, next_offset: 4, truncated: true]", false},
		{"bash", map[string]any{"output": "x", "exit_code": float64(1), "raw_path": "/tmp/r"}, "x\n\n[exit_code: 1, raw_path: /tmp/r]", false},
		{"text only", map[string]any{"content": "c"}, "c", false},
		{"error with text", map[string]any{"error": "boom", "content": "c"}, "boom\nc", true},
		{"error only", map[string]any{"error": "boom"}, "boom", true},
		{"structured field", map[string]any{"summary": "s", "todos": []any{map[string]any{"a": float64(1)}}}, "s\n\n[todos: [{\"a\":1}]]", false},
		{"no text field", map[string]any{"count": float64(2)}, `{"count":2}`, false},
	}
	for _, c := range cases {
		got, isErr := cliToolResultText(c.resp)
		if got != c.want || isErr != c.isErr {
			t.Errorf("%s: cliToolResultText = %q, %v; want %q, %v", c.name, got, isErr, c.want, c.isErr)
		}
	}
}

func TestAntigravity_ToolOutputLimit(t *testing.T) {
	if got := ToolOutputLimit(Antigravity{}); got != AntigravityToolOutputLimit {
		t.Fatalf("ToolOutputLimit(Antigravity) = %d", got)
	}
	if ToolOutputLimit(Vertex{}) != 0 || ToolOutputLimit(OpenRouter{}) != 0 || ToolOutputLimit(ClaudeCode{}) != 0 {
		t.Fatal("only a provider that declares a limit has one")
	}
	if AntigravityToolOutputLimit+1_000 > agyMaxResultBytes {
		t.Fatal("a read page must leave room under the result cap for its closing fields and appended rules")
	}
}

// TestAgyCutResult covers the cut itself: whole lines of head and tail
// around a note that names exactly the lines left out and where to read them.
func TestAgyCutResult(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 2000; i++ {
		fmt.Fprintf(&b, "line %04d of a long tool result\n", i)
	}
	full := b.String()
	out := agyCutResult(full, "/x/results/1-read.txt")
	if len(out) > agyMaxResultBytes {
		t.Fatalf("cut result is %d bytes, over %d", len(out), agyMaxResultBytes)
	}
	m := regexp.MustCompile(`\[… lines (\d+)-(\d+) of 2000 .* saved at /x/results/1-read\.txt: read those lines with the read tool \(offset (\d+), limit (\d+)\) …\]`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no note naming the cut lines:\n%s", out[len(out)/2-300:len(out)/2+300])
	}
	first, _ := strconv.Atoi(m[1])
	last, _ := strconv.Atoi(m[2])
	offset, _ := strconv.Atoi(m[3])
	limit, _ := strconv.Atoi(m[4])
	if offset != first || limit != last-first+1 {
		t.Fatalf("the read the note asks for (offset %d, limit %d) is not the cut lines %d-%d", offset, limit, first, last)
	}
	var kept []int
	for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		var n int
		if _, err := fmt.Sscanf(l, "line %d of", &n); err == nil {
			kept = append(kept, n)
		}
	}
	for i, n := range kept {
		want := i + 1
		if i >= first-1 {
			want = i + 1 + (last - first + 1)
		}
		if n != want {
			t.Fatalf("kept line %d is %d, want %d: the head and tail must be whole and the note exact", i, n, want)
		}
	}
	if kept[len(kept)-1] != 2000 || kept[0] != 1 {
		t.Fatal("the cut must keep the first and the last line")
	}

	wide := strings.Repeat("é", 20_000)
	out = agyCutResult(wide, "")
	if len(out) > agyMaxResultBytes || !utf8.ValidString(out) || !strings.Contains(out, "it could not be saved") {
		t.Fatalf("a single long line must be cut at rune boundaries (%d bytes, valid %v)", len(out), utf8.ValidString(out))
	}
}
