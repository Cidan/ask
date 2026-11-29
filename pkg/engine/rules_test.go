package engine

import (
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cidan/ask/pkg/config"
	"github.com/Cidan/ask/pkg/providers"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

func TestRules_FrontmatterParsing(t *testing.T) {
	tmp := t.TempDir()

	p1 := writeTestDoc(t, tmp, "eager.md", "---\ndescription: test\n---\nBody here.\n")
	r1, ok := ParseRuleFile(p1, RuleScope{Root: tmp, Dir: tmp})
	if !ok || !r1.Eager() || r1.Body != "Body here." {
		t.Errorf("eager rule failed: %+v ok=%v", r1, ok)
	}

	p2 := writeTestDoc(t, tmp, "scoped_block.md", "---\npaths:\n  - src/**/*.go\n  - pkg/**/*.go\n---\nScoped body.\n")
	r2, ok := ParseRuleFile(p2, RuleScope{Root: tmp, Dir: tmp})
	if !ok || r2.Eager() || len(r2.Paths) != 2 || r2.Paths[0] != "src/**/*.go" {
		t.Errorf("scoped block rule failed: %+v ok=%v", r2, ok)
	}

	p3 := writeTestDoc(t, tmp, "scoped_inline.md", "---\npaths: [\"*.ts\", \"*.tsx\"]\n---\nInline body.\n")
	r3, ok := ParseRuleFile(p3, RuleScope{Root: tmp, Dir: tmp})
	if !ok || len(r3.Paths) != 2 || r3.Paths[0] != "*.ts" || r3.Paths[1] != "*.tsx" {
		t.Errorf("scoped inline rule failed: %+v ok=%v", r3, ok)
	}
}

func TestDiscoverRules_Precedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()

	userRuleDir := filepath.Join(home, ".claude", "rules")
	projRuleDir := filepath.Join(cwd, ".claude", "rules")

	writeTestDoc(t, userRuleDir, "style.md", "User style rule.")
	writeTestDoc(t, projRuleDir, "style.md", "Project style rule.")
	writeTestDoc(t, projRuleDir, "other.md", "Project other rule.")

	rules := DiscoverRules(cwd)
	if len(rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(rules))
	}
	for _, r := range rules {
		if r.Rel == "style.md" && r.Body != "Project style rule." {
			t.Errorf("project rule should override user rule: %+v", r)
		}
	}
}

func TestRulesPromptBlock(t *testing.T) {
	rules := []Rule{
		{Path: "/p/.claude/rules/style.md", Rel: "style.md", Body: "Use tabs."},
		{Path: "/p/.claude/rules/api.md", Rel: "api.md", Paths: []string{"src/**"}, Body: "Validate input."},
	}
	block := RulesPromptBlock(rules)
	if !strings.Contains(block, "<project_rules>") || !strings.Contains(block, "Use tabs.") {
		t.Errorf("eager rule missing from block:\n%s", block)
	}
	if strings.Contains(block, "Validate input.") {
		t.Error("path-scoped rule must NOT appear in the eager prompt block")
	}
	if strings.Contains(block, "style.md") && !strings.Contains(block, `path="/p/.claude/rules/style.md"`) {
		t.Errorf("rule path attribute missing:\n%s", block)
	}

	if RulesPromptBlock([]Rule{{Paths: []string{"x/**"}, Body: "y"}}) != "" {
		t.Error("block must be empty when there are no eager rules")
	}
}

type fakeRuleTestTool struct {
	cwd string
}

func (f *fakeRuleTestTool) Name() string        { return "read" }
func (f *fakeRuleTestTool) Description() string { return "read file" }
func (f *fakeRuleTestTool) IsLongRunning() bool { return false }
func (f *fakeRuleTestTool) Info() ToolInfo {
	return ToolInfo{
		Name:        "read",
		Description: "read file",
		Parameters:  map[string]any{"file_path": map[string]any{"type": "string"}},
	}
}
func (f *fakeRuleTestTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: "read", Description: "read file"}
}
func (f *fakeRuleTestTool) Run(ctx agent.Context, args any) (map[string]any, error) {
	argsMap, _ := args.(map[string]any)
	fp, _ := argsMap["file_path"].(string)
	path := filepath.Join(f.cwd, fp)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return map[string]any{"content": fmt.Sprintf("%d\t%s", 1, string(data))}, nil
}

// TestContextAwareTool_ADKDispatchRunsTheWrapper drives a read call through
// ADK's own dispatch: ADK runs whatever tool registered the name during
// ProcessRequest, and a wrapper that only forwarded ProcessRequest left the
// inner functiontool registered — its rules and instruction files never
// reached a model on any provider.
func TestContextAwareTool_ADKDispatchRunsTheWrapper(t *testing.T) {
	isolateTestHome(t)
	cwd := t.TempDir()
	writeTestDoc(t, cwd, "src/api/CLAUDE.md", "SUBDIR_INSTRUCTIONS")
	writeTestDoc(t, cwd, "src/api/handler.go", "package api\n")
	rules := []Rule{{Path: "/r/api.md", Rel: "api.md", Paths: []string{"src/api/**/*.go"}, Body: "API_RULE_BODY"}}

	type readArgs struct {
		FilePath string `json:"file_path"`
	}
	type readResult struct {
		Content string `json:"content"`
	}
	inner, err := functiontool.New[readArgs, readResult](functiontool.Config{Name: "read", Description: "read a file"},
		func(_ agent.Context, a readArgs) (readResult, error) {
			data, err := os.ReadFile(filepath.Join(cwd, a.FilePath))
			return readResult{Content: string(data)}, err
		})
	if err != nil {
		t.Fatal(err)
	}
	wrapped := WrapContextAwareTools([]Tool{inner}, cwd, rules)

	req := &model.LLMRequest{}
	if err := wrapped[0].(*ContextAwareTool).ProcessRequest(testAgentCtx(), req); err != nil {
		t.Fatal(err)
	}
	if req.Tools["read"] != wrapped[0] {
		t.Fatalf("ADK would dispatch read to %T, not the wrapper", req.Tools["read"])
	}
	if n := len(req.Config.Tools); n != 1 || len(req.Config.Tools[0].FunctionDeclarations) != 1 {
		t.Fatalf("read must be declared exactly once, got %+v", req.Config.Tools)
	}

	var second *model.LLMRequest
	step := 0
	origBuilder := ModelBuilder
	ModelBuilder = func(ctx context.Context, p providers.Provider, cfg config.Config, modelID string) (model.LLM, error) {
		return &mockLLM{name: modelID, generateFunc: func(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
			step++
			if step == 1 {
				return mockLLMSequence(functionCallResponse("read", map[string]any{"file_path": "src/api/handler.go"}, nil))
			}
			second = req
			return mockLLMSequence(textResponse("done"))
		}}, nil
	}
	defer func() { ModelBuilder = origBuilder }()

	if _, err := Run(context.Background(), RunOptions{Prompt: "read it", Cwd: cwd, Provider: "vertex", Tools: wrapped}); err != nil {
		t.Fatal(err)
	}
	if second == nil {
		t.Fatal("the model never saw the tool result")
	}
	var got string
	for _, c := range second.Contents {
		for _, p := range c.Parts {
			if p.FunctionResponse != nil && p.FunctionResponse.Name == "read" {
				got, _ = ToolResultText(p.FunctionResponse.Response)
			}
		}
	}
	for _, want := range []string{"package api", "API_RULE_BODY", "SUBDIR_INSTRUCTIONS"} {
		if !strings.Contains(got, want) {
			t.Errorf("the read result the model got lacks %q:\n%s", want, got)
		}
	}
}

func TestDispatchThrough_PacksAWrapperOverAToolWithoutProcessRequest(t *testing.T) {
	cwd := t.TempDir()
	wrapped := WrapContextAwareTools([]Tool{&fakeRuleTestTool{cwd: cwd}}, cwd, nil)[0].(*ContextAwareTool)
	req := &model.LLMRequest{}
	if err := wrapped.ProcessRequest(testAgentCtx(), req); err != nil {
		t.Fatal(err)
	}
	if req.Tools["read"] != wrapped || req.Config == nil || len(req.Config.Tools) != 1 || req.Config.Tools[0].FunctionDeclarations[0].Name != "read" {
		t.Fatalf("the wrapper must register and declare itself: tools=%v config=%+v", req.Tools, req.Config)
	}
}

func TestWrapContextAwareTools_JITInjectionAndDedup(t *testing.T) {
	cwd := t.TempDir()
	writeTestDoc(t, cwd, "src/api/handler.go", "package api\n")
	writeTestDoc(t, cwd, "README.md", "# readme\n")

	rules := []Rule{
		{Path: "/r/api.md", Rel: "api.md", Paths: []string{"src/api/**/*.go"}, Body: "API rule body."},
		{Path: "/r/eager.md", Rel: "eager.md", Body: "Eager body."},
	}

	fakeReadTool := &fakeRuleTestTool{cwd: cwd}
	wrapped := WrapContextAwareTools([]Tool{fakeReadTool}, cwd, rules)
	read := wrapped[0]

	// Read matching file
	resp, err := RunADKTool(testAgentCtx(), read, map[string]any{
		"file_path":   "src/api/handler.go",
		"description": "read handler",
	})
	if err != nil {
		t.Fatal(err)
	}
	content := mustToolText(resp)
	if !strings.Contains(content, "API rule body.") {
		t.Errorf("matching read should inject the rule:\n%s", content)
	}
	if strings.Contains(content, "Eager body.") {
		t.Error("eager rule must never be injected JIT")
	}

	// Read again -> dedup
	resp, err = RunADKTool(testAgentCtx(), read, map[string]any{
		"file_path":   "src/api/handler.go",
		"description": "read handler again",
	})
	if err != nil {
		t.Fatal(err)
	}
	content = mustToolText(resp)
	if strings.Contains(content, "API rule body.") {
		t.Error("rule must inject at most once per session")
	}

	// Read non-matching
	resp, err = RunADKTool(testAgentCtx(), read, map[string]any{
		"file_path":   "README.md",
		"description": "read readme",
	})
	if err != nil {
		t.Fatal(err)
	}
	content = mustToolText(resp)
	if strings.Contains(content, "API rule body.") || strings.Contains(content, "Eager body.") {
		t.Error("non-matching read must not inject rules")
	}
}

func TestWrapContextAwareTools_BatchedReadFiresForEveryTarget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	writeTestDoc(t, cwd, "src/api/handler.go", "package api\n")
	writeTestDoc(t, cwd, "web/ui/view.ts", "export {}\n")
	writeTestDoc(t, cwd, "docs/CLAUDE.md", "docs-instructions-marker\n")
	writeTestDoc(t, cwd, "docs/guide.md", "# guide\n")

	rules := []Rule{
		{Path: "/r/api.md", Rel: "api.md", Paths: []string{"src/api/**/*.go"}, Body: "API rule body."},
		{Path: "/r/ui.md", Rel: "ui.md", Paths: []string{"web/**"}, Body: "UI rule body."},
		{Path: "/r/docs.md", Rel: "docs.md", Paths: []string{"docs/**"}, Body: "Docs rule body."},
	}
	read := WrapContextAwareTools([]Tool{&fakeRuleTestTool{cwd: cwd}}, cwd, rules)[0]

	resp, err := RunADKTool(testAgentCtx(), read, map[string]any{
		"file_path": "src/api/handler.go",
		"files": []any{
			map[string]any{"file_path": "web/ui/view.ts", "ranges": []any{map[string]any{"offset": 1}}},
			map[string]any{"file_path": "src/api/handler.go"},
		},
		"grep":        []any{map[string]any{"pattern": "guide", "path": "docs"}},
		"description": "batched read",
	})
	if err != nil {
		t.Fatal(err)
	}
	content := mustToolText(resp)
	if strings.Count(content, "API rule body.") != 1 || !strings.Contains(content, "UI rule body.") {
		t.Errorf("every file of a batched read fires its rules, once:\n%s", content)
	}
	if !strings.Contains(content, "docs-instructions-marker") {
		t.Errorf("a batched search's directory brings its unseen instructions:\n%s", content)
	}
	if strings.Contains(content, "Docs rule body.") {
		t.Error("a search fires no rule; only a file that is read does")
	}

	resp, err = RunADKTool(testAgentCtx(), read, map[string]any{
		"file_path":   "src/api/handler.go",
		"files":       []any{map[string]any{"file_path": "web/ui/view.ts"}},
		"description": "read again",
	})
	if err != nil {
		t.Fatal(err)
	}
	if content := mustToolText(resp); strings.Contains(content, "rule body.") || strings.Contains(content, "docs-instructions-marker") {
		t.Errorf("rules and instructions already delivered are not sent again:\n%s", content)
	}
}

func TestReadCallFilesAndSearchPaths(t *testing.T) {
	args := map[string]any{
		"file_path": "a.go",
		"files": []any{
			map[string]any{"file_path": "b.go"},
			map[string]any{"file_path": "a.go"},
			map[string]any{"file_path": "  "},
		},
		"grep": []any{map[string]any{"pattern": "x"}, map[string]any{"pattern": "y", "path": "pkg"}},
	}
	if got := ReadCallFiles(args); strings.Join(got, ",") != "a.go,b.go" {
		t.Errorf("ReadCallFiles = %q", got)
	}
	if got := ReadCallSearchPaths(args); len(got) != 2 || got[0] != "" || got[1] != "pkg" {
		t.Errorf("ReadCallSearchPaths = %q", got)
	}
}

// The instruction files BuildSystemPrompt already inlined must never be
// re-sent as a tool-result footer. Before this was fixed, reading a
// 3KB file next to a CLAUDE.md returned a ~99KB result — the whole
// CLAUDE.md, twice, because a symlinked AGENTS.md counted separately.
func TestWrapContextAwareTools_DoesNotResendPromptContextFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestDoc(t, cwd, "CLAUDE.md", "# repo notes\nsystem-prompt-marker\n")
	if err := os.Symlink(filepath.Join(cwd, "CLAUDE.md"), filepath.Join(cwd, "AGENTS.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeTestDoc(t, cwd, "go.mod", "module example.com/x\n")

	// What BuildSystemPrompt inlines is what the tool must not repeat.
	if docs := AgentContextFiles(cwd); len(docs) != 1 {
		t.Fatalf("precondition: want 1 context file in the prompt, got %d", len(docs))
	}

	wrapped := WrapContextAwareTools([]Tool{&fakeRuleTestTool{cwd: cwd}}, cwd, nil)
	resp, err := RunADKTool(testAgentCtx(), wrapped[0], map[string]any{
		"file_path":   "go.mod",
		"description": "read go.mod",
	})
	if err != nil {
		t.Fatal(err)
	}
	content := mustToolText(resp)
	if !strings.Contains(content, "module example.com/x") {
		t.Fatalf("precondition: the read itself must succeed, got %q", content)
	}
	if strings.Contains(content, "system-prompt-marker") {
		t.Errorf("tool result re-sent a context file already in the system prompt:\n%s", content)
	}
	if strings.Contains(content, "## Project instructions from") {
		t.Errorf("tool result must carry no project-instruction footer:\n%s", content)
	}
	if len(content) > 4096 {
		t.Errorf("tool result inflated to %d bytes for a tiny file", len(content))
	}
}

// Instructions the model has NOT seen still arrive JIT: a CLAUDE.md in a
// subdirectory below cwd is injected the first time that subtree is
// read, and only once.
func TestWrapContextAwareTools_InjectsUnseenSubdirContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestDoc(t, cwd, "CLAUDE.md", "root-marker")
	writeTestDoc(t, cwd, "sub/CLAUDE.md", "subdir-marker")
	writeTestDoc(t, cwd, "sub/main.go", "package sub\n")

	wrapped := WrapContextAwareTools([]Tool{&fakeRuleTestTool{cwd: cwd}}, cwd, nil)

	resp, err := RunADKTool(testAgentCtx(), wrapped[0], map[string]any{
		"file_path":   "sub/main.go",
		"description": "read sub/main.go",
	})
	if err != nil {
		t.Fatal(err)
	}
	content := mustToolText(resp)
	if !strings.Contains(content, "subdir-marker") {
		t.Errorf("unseen subdirectory instructions must be injected:\n%s", content)
	}
	if strings.Contains(content, "root-marker") {
		t.Error("root instructions are already in the system prompt; must not repeat")
	}
	if got := strings.Count(content, "subdir-marker"); got != 1 {
		t.Errorf("subdir instructions injected %d times, want 1", got)
	}

	// Second read of the same subtree adds nothing further.
	resp, err = RunADKTool(testAgentCtx(), wrapped[0], map[string]any{
		"file_path":   "sub/main.go",
		"description": "read again",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mustToolText(resp), "subdir-marker") {
		t.Error("subdirectory instructions must inject at most once per session")
	}
}

// A rule body is capped like any other instruction doc, but an @-link in
// the cut tail is still a dependency and must still be resolved when the
// rule fires.
func TestParseRuleFile_LinksSurviveTruncation(t *testing.T) {
	root := t.TempDir()
	scope := RuleScope{Root: root, Dir: root}
	path := writeTestDoc(t, root, "big.md",
		strings.Repeat("filler line\n", ruleFileCap/12+50)+"\nSee @notes.md.\n")

	rule, ok := ParseRuleFile(path, scope)
	if !ok {
		t.Fatal("rule failed to parse")
	}
	if !strings.Contains(rule.Body, "… (truncated)") {
		t.Fatal("precondition: oversized rule body should be truncated")
	}
	if strings.Contains(rule.Body, "@notes.md") {
		t.Fatal("precondition: the link should have been cut from Body")
	}
	if len(rule.Links) != 1 || rule.Links[0] != "notes.md" {
		t.Errorf("Links must come from the untruncated body, got %v", rule.Links)
	}
}

func TestWrapContextAwareTools_JITRuleLinkPastCap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestDoc(t, cwd, "notes.md", "# Notes\nnotes-marker\n")
	writeTestDoc(t, cwd, "src/api/handler.go", "package api\n")

	rulePath := writeTestDoc(t, cwd, "rule.md",
		"---\npaths:\n  - \"src/**/*.go\"\n---\n"+
			strings.Repeat("filler line\n", ruleFileCap/12+50)+"\nSee @notes.md.\n")
	rule, ok := ParseRuleFile(rulePath, RuleScope{Root: cwd, Dir: cwd})
	if !ok {
		t.Fatal("rule failed to parse")
	}

	wrapped := WrapContextAwareTools([]Tool{&fakeRuleTestTool{cwd: cwd}}, cwd, []Rule{rule})
	resp, err := RunADKTool(testAgentCtx(), wrapped[0], map[string]any{
		"file_path":   "src/api/handler.go",
		"description": "read handler",
	})
	if err != nil {
		t.Fatal(err)
	}
	content := mustToolText(resp)
	if !strings.Contains(content, "notes-marker") {
		t.Error("a rule's @-link past the cap must still be injected when the rule fires")
	}
}

func TestRuleAwareTool_RelPathRejectsOutsideRoot(t *testing.T) {
	rt := &ContextAwareTool{root: "/proj", cwd: "/proj"}
	if got := rt.RelPath("/proj/src/a.go"); got != "src/a.go" {
		t.Errorf("relPath abs in-root = %q, want src/a.go", got)
	}
	if got := rt.RelPath("src/a.go"); got != "src/a.go" {
		t.Errorf("relPath rel in-root = %q, want src/a.go", got)
	}
	if got := rt.RelPath("/etc/passwd"); got != "" {
		t.Errorf("relPath outside root must be empty, got %q", got)
	}
}

// A rewrapped tool set starts over: a scoped rule an earlier holder of the
// tools was given reaches the new one again, while the old set still
// remembers it delivered it.
func TestRewrapContextAwareTools_FreshState(t *testing.T) {
	cwd := t.TempDir()
	writeTestDoc(t, cwd, "src/api/handler.go", "package api\n")
	rules := []Rule{{Path: "/r/api.md", Rel: "api.md", Paths: []string{"src/api/**/*.go"}, Body: "API rule body."}}
	read := func(ts []Tool) string {
		resp, err := RunADKTool(testAgentCtx(), ts[0], map[string]any{"file_path": "src/api/handler.go", "description": "read"})
		if err != nil {
			t.Fatal(err)
		}
		return mustToolText(resp)
	}
	first := WrapContextAwareTools([]Tool{&fakeRuleTestTool{cwd: cwd}}, cwd, rules)
	if !strings.Contains(read(first), "API rule body.") {
		t.Fatal("the first read must carry the rule")
	}
	if strings.Contains(read(first), "API rule body.") {
		t.Fatal("the same set delivers a rule once")
	}
	second := RewrapContextAwareTools(first, cwd, rules)
	if _, ok := second[0].(*ContextAwareTool).Inner.(*fakeRuleTestTool); !ok {
		t.Fatal("rewrapping must wrap the inner tool, not the old wrapper")
	}
	if !strings.Contains(read(second), "API rule body.") {
		t.Error("a rewrapped set must deliver the rule again")
	}
	if strings.Contains(read(first), "API rule body.") {
		t.Error("rewrapping must leave the original set's state alone")
	}
}
