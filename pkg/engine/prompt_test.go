package engine

import (
	"context"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func stubGitStatus(t *testing.T, out string) {
	t.Helper()
	prev := AgentGitStatus
	AgentGitStatus = func(string) string { return out }
	t.Cleanup(func() { AgentGitStatus = prev })
}

func TestBuildSystemPrompt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubGitStatus(t, "## main\n M foo.go")
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "CLAUDE.md"), []byte("Project rules here.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := PromptOptions{Cwd: cwd}
	prompt := BuildSystemPrompt(opts)

	for _, want := range []string{
		"<tool_call_hygiene>",
		"Working directory: " + cwd,
		"Is a git repository: true",
		"## main",
		"Project rules here.",
		`<file path="` + filepath.Join(cwd, "CLAUDE.md") + `"`,
		"You are an AI LLM and can work at super human speeds",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}

	if prompt != BuildSystemPrompt(opts) {
		t.Error("prompt must be deterministic for identical inputs")
	}
}

func TestBuildSystemPrompt_WorktreePinsClause(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubGitStatus(t, "")
	root := t.TempDir()
	wt := filepath.Join(root, ".claude", "worktrees", "test-tree")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := BuildSystemPrompt(PromptOptions{Cwd: wt})
	if !strings.Contains(prompt, "dedicated git worktree") {
		t.Error("worktree cwd must include the pinning clause")
	}
}

func TestBuildSystemPrompt_InWorkflow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubGitStatus(t, "")
	cwd := t.TempDir()
	opts := PromptOptions{
		Cwd:        cwd,
		InWorkflow: true,
	}
	prompt := BuildSystemPrompt(opts)

	if strings.Contains(prompt, "checking the project's workflows is a hard precondition") {
		t.Error("prompt should not instruct agent to check workflows when already in a workflow")
	}

	if strings.Contains(prompt, "Before you make changes — writing or editing files, modifying configuration, or executing commands with side effects — confirm the plan") {
		t.Error("prompt should not require confirmation for side effects when already in a workflow")
	}

	if strings.Contains(prompt, "Don't implement until the user agrees") {
		t.Error("prompt should not contain 'Don't implement until the user agrees' when already in a workflow")
	}

	if strings.Contains(prompt, "Report your findings and stop. Don't apply a fix until they ask for one") {
		t.Error("prompt should not contain 'Report your findings and stop' when already in a workflow")
	}

	if !strings.Contains(prompt, "You are running as a step in an automated workflow. All changes are pre-cleared by the user") {
		t.Error("prompt should state that steps are pre-cleared in automated workflow")
	}

	if !strings.Contains(prompt, "When you have finished the step's tasks, you MUST call the end_turn tool") {
		t.Error("workflow prompt should explicitly require calling end_turn tool")
	}

	if strings.Contains(prompt, "<planning_mode>") {
		t.Error("prompt should not contain planning_mode block when inside a workflow")
	}
}

func TestBuildSystemPrompt_NoPreToolAnnouncement(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubGitStatus(t, "")
	cwd := t.TempDir()
	opts := PromptOptions{
		Cwd: cwd,
	}
	prompt := BuildSystemPrompt(opts)

	if strings.Contains(prompt, "say in a sentence what you're about to do") {
		t.Error("prompt should not instruct agent to say in a sentence what it is about to do before the first tool call")
	}

	if strings.Contains(prompt, "Keep text between tool calls to brief status notes") {
		t.Error("prompt should not instruct agent to keep text between tool calls to brief status notes")
	}
}

// TestAgentCoderPrompt_PassesAntigravitysFilter pins the wording of the
// dual-use sentence: Antigravity's backend refuses, as RESOURCE_EXHAUSTED, a
// system prompt that names C2 frameworks, credential testing, and exploit
// development together, and agy retries that refusal for about two minutes
// before it fails the turn.
func TestAgentCoderPrompt_PassesAntigravitysFilter(t *testing.T) {
	if strings.Contains(AgentCoderPrompt, "C2 frameworks") {
		t.Fatal("AgentCoderPrompt abbreviates command-and-control as C2, which Antigravity's backend refuses")
	}
	if !strings.Contains(AgentCoderPrompt, "command-and-control frameworks, credential testing, exploit development") {
		t.Fatal("the dual-use sentence lost its examples")
	}
}

func TestBuildSystemPrompt_NonRepoOmitsGit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubGitStatus(t, "should not appear")
	cwd := t.TempDir()
	prompt := BuildSystemPrompt(PromptOptions{Cwd: cwd})
	if !strings.Contains(prompt, "Is a git repository: false") {
		t.Error("non-repo env flag wrong")
	}
	if strings.Contains(prompt, "should not appear") {
		t.Error("git status must be omitted outside a repo")
	}
	if strings.Contains(prompt, "<project_instructions>") {
		t.Error("no context files → no project_instructions block")
	}
}

func TestBuildSystemPrompt_EagerRulesBlock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubGitStatus(t, "")
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	rulesDir := filepath.Join(cwd, ".claude", "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "style.md"),
		[]byte("# Style\nAlways use tabs.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "api.md"),
		[]byte("---\npaths:\n  - \"src/**/*.go\"\n---\n# API\nValidate input.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prompt := BuildSystemPrompt(PromptOptions{Cwd: cwd})
	if !strings.Contains(prompt, "<project_rules>") || !strings.Contains(prompt, "Always use tabs.") {
		t.Errorf("eager rule must be in the system prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "Validate input.") {
		t.Error("path-scoped rule must not appear in the system prompt")
	}
}

func TestAgentContextFiles_DedupeAndCap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("agents body"), 0o644); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", AgentContextFileCap+100)
	if err := os.WriteFile(filepath.Join(cwd, "CLAUDE.md"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	docs := AgentContextFiles(cwd)
	var bodies []string
	for _, d := range docs {
		bodies = append(bodies, d.Body)
	}
	out := strings.Join(bodies, "\n")
	if strings.Count(out, "agents body") != 1 {
		t.Errorf("AGENTS.md must appear exactly once: %d", strings.Count(out, "agents body"))
	}
	if !strings.Contains(out, "… (truncated)") {
		t.Error("oversized context file must be truncated")
	}
}

func TestTruncateInstructionDoc(t *testing.T) {
	t.Run("under the limit is returned verbatim", func(t *testing.T) {
		body := "line one\nline two\n"
		if got := TruncateInstructionDoc("/p/CLAUDE.md", body, 1000); got != body {
			t.Errorf("body must not be altered under the cap, got %q", got)
		}
	})

	t.Run("names the file and the dropped byte count", func(t *testing.T) {
		body := strings.Repeat("abcdefgh\n", 200) // 1800 bytes
		got := TruncateInstructionDoc("/proj/docs/CLAUDE.md", body, 500)
		if !strings.Contains(got, "… (truncated)") {
			t.Fatalf("missing truncation marker:\n%s", got)
		}
		for _, want := range []string{"CLAUDE.md", "1800 bytes", "/proj/docs/CLAUDE.md"} {
			if !strings.Contains(got, want) {
				t.Errorf("notice must mention %q:\n%s", want, got)
			}
		}
	})

	t.Run("cuts on a line boundary", func(t *testing.T) {
		body := strings.Repeat("0123456789\n", 100)
		got := TruncateInstructionDoc("/p/r.md", body, 55)
		head, _, _ := strings.Cut(got, "\n\n… (truncated)")
		if head == "" || strings.HasSuffix(head, "0") && !strings.HasSuffix(head, "9") {
			t.Errorf("expected whole lines, got %q", head)
		}
		for _, line := range strings.Split(head, "\n") {
			if line != "0123456789" {
				t.Errorf("partial line survived truncation: %q", line)
			}
		}
	})

	t.Run("never splits a UTF-8 rune", func(t *testing.T) {
		// No newline anywhere, so the line-boundary path cannot help and
		// the cut lands inside a 3-byte rune.
		body := strings.Repeat("あ", 400) // 1200 bytes, 3 bytes per rune
		for _, limit := range []int{100, 101, 102, 103} {
			got := TruncateInstructionDoc("/p/CLAUDE.md", body, limit)
			if !utf8.ValidString(got) {
				t.Errorf("limit %d produced invalid UTF-8", limit)
			}
			head, _, _ := strings.Cut(got, "\n\n… (truncated)")
			if strings.ContainsRune(head, utf8.RuneError) {
				t.Errorf("limit %d left a replacement char in the body", limit)
			}
		}
	})

	t.Run("a cap of zero or less disables truncation", func(t *testing.T) {
		body := strings.Repeat("x", 100)
		if got := TruncateInstructionDoc("/p/a.md", body, 0); got != body {
			t.Error("cap 0 must pass the body through")
		}
	})
}

// The cap is a backstop for pathological files, not a budget that trims
// hand-written instructions. ask's own CLAUDE.md was 83KB and lost ~42%
// of its body at the old 48_000.
func TestAgentContextFileCap_FitsRealInstructionFiles(t *testing.T) {
	if AgentContextFileCap < 100_000 {
		t.Errorf("cap %d is too small for a real hand-written CLAUDE.md", AgentContextFileCap)
	}
}

// End to end: a CLAUDE.md that overflows the cap still gets its @-linked
// docs into <included_docs>, even when the link itself sits in the part
// that was cut.
// An @-link in the user-global CLAUDE.md resolves inside ~/.claude, not
// inside whichever repository happens to be open. This is the real case:
// ~/.claude/CLAUDE.md contains "@RTK.md", which lives next to it, and
// resolving against the project root looked for <repo>/RTK.md and
// silently found nothing.
func TestBuildSystemPrompt_GlobalScopeLinksResolveInHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubGitStatus(t, "")

	writeTestDoc(t, home, ".claude/CLAUDE.md", "Global rules.\nSee @RTK.md for the CLI.\n")
	writeTestDoc(t, home, ".claude/RTK.md", "# RTK\nrtk-marker\n")

	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestDoc(t, cwd, "CLAUDE.md", "Project rules.\n")
	// A same-named file in the project must not be what gets picked up.
	writeTestDoc(t, cwd, "RTK.md", "wrong-file-marker")

	prompt := BuildSystemPrompt(PromptOptions{Cwd: cwd})
	if !strings.Contains(prompt, "rtk-marker") {
		t.Errorf("global @-link must resolve under ~/.claude:\n%s", prompt)
	}
	if strings.Contains(prompt, "wrong-file-marker") {
		t.Error("global @-link resolved into the project root")
	}
}

// A project document's links still resolve against the project root.
func TestBuildSystemPrompt_ProjectScopeLinksResolveInProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubGitStatus(t, "")
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestDoc(t, cwd, "CLAUDE.md", "See @docs/guide.md.\n")
	writeTestDoc(t, cwd, "docs/guide.md", "project-guide-marker")

	prompt := BuildSystemPrompt(PromptOptions{Cwd: cwd})
	if !strings.Contains(prompt, "project-guide-marker") {
		t.Errorf("project @-link must still resolve under the project root:\n%s", prompt)
	}
}

func TestBuildSystemPrompt_FollowsContextLinkPastCap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubGitStatus(t, "")
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestDoc(t, cwd, "docs/guide.md", "# Guide\nguide-marker\n")
	writeTestDoc(t, cwd, "CLAUDE.md",
		strings.Repeat("filler line\n", AgentContextFileCap/12+50)+"\nSee @docs/guide.md.\n")

	prompt := BuildSystemPrompt(PromptOptions{Cwd: cwd})
	if !strings.Contains(prompt, "… (truncated)") {
		t.Fatal("precondition: the oversized CLAUDE.md should be truncated")
	}
	if strings.Contains(prompt, "See @docs/guide.md.") {
		t.Fatal("precondition: the link line should have been cut from the body")
	}
	if !strings.Contains(prompt, "<included_docs>") || !strings.Contains(prompt, "guide-marker") {
		t.Error("an @-link past the cap must still be resolved into <included_docs>")
	}
	// The truncation notice has to be actionable: it names the file so
	// the model can read the part that did not fit.
	if !strings.Contains(prompt, filepath.Join(cwd, "CLAUDE.md")) {
		t.Error("truncation notice must name the file to read")
	}
}

// A symlinked AGENTS.md -> CLAUDE.md is one file under two names. It
// must contribute its body once, not twice.
func TestAgentContextFiles_SymlinkDedupe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	writeTestDoc(t, cwd, "CLAUDE.md", "# repo notes\nunique-marker\n")
	if err := os.Symlink(filepath.Join(cwd, "CLAUDE.md"), filepath.Join(cwd, "AGENTS.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	docs := AgentContextFiles(cwd)
	if len(docs) != 1 {
		var paths []string
		for _, d := range docs {
			paths = append(paths, d.Path)
		}
		t.Fatalf("symlinked context file must load once, got %d: %v", len(docs), paths)
	}
	if got := strings.Count(docs[0].Body, "unique-marker"); got != 1 {
		t.Errorf("body repeated %d times, want 1", got)
	}
}

// Running ask from a subdirectory must still see the project's
// instructions — DiscoverRules/DiscoverSkills already walk to the
// project root, and context files were the odd one out.
func TestAgentContextFiles_WalksToProjectRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestDoc(t, root, "CLAUDE.md", "root instructions")
	writeTestDoc(t, root, "cmd/ask/CLAUDE.md", "leaf instructions")
	sub := filepath.Join(root, "cmd", "ask")

	docs := AgentContextFiles(sub)
	if len(docs) != 2 {
		t.Fatalf("want root + leaf context files, got %d", len(docs))
	}
	// Root first, deeper (more specific) last.
	if !strings.Contains(docs[0].Body, "root instructions") {
		t.Errorf("first doc should be the root file, got %q", docs[0].Path)
	}
	if !strings.Contains(docs[1].Body, "leaf instructions") {
		t.Errorf("second doc should be the leaf file, got %q", docs[1].Path)
	}

	// An intermediate directory with no context file is simply skipped.
	mid := AgentContextFiles(filepath.Join(root, "cmd"))
	if len(mid) != 1 || !strings.Contains(mid[0].Body, "root instructions") {
		t.Errorf("intermediate dir should yield only the root file, got %d", len(mid))
	}
}

// ~/.claude/CLAUDE.md is the user-global scope that DiscoverRules and
// DiscoverSkills already honour via ~/.claude/rules and ~/.claude/skills.
func TestAgentContextFiles_UserGlobalScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeTestDoc(t, home, ".claude/CLAUDE.md", "global user instructions")

	cwd := t.TempDir()
	writeTestDoc(t, cwd, "CLAUDE.md", "project instructions")

	docs := AgentContextFiles(cwd)
	if len(docs) != 2 {
		t.Fatalf("want global + project context files, got %d", len(docs))
	}
	if !strings.Contains(docs[0].Body, "global user instructions") {
		t.Errorf("global scope must load first, got %q", docs[0].Path)
	}
	if !strings.Contains(docs[1].Body, "project instructions") {
		t.Errorf("project file must follow the global one, got %q", docs[1].Path)
	}
}

func TestAgentContextSearchDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	got := AgentContextSearchDirs(sub)
	want := []string{
		filepath.Join(home, ".claude"),
		root,
		filepath.Join(root, "a"),
		sub,
	}
	if len(got) != len(want) {
		t.Fatalf("search dirs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("search dir %d = %q, want %q", i, got[i], want[i])
		}
	}

	// No cwd: the user-global scope is still searched.
	if only := AgentContextSearchDirs(""); len(only) != 1 || only[0] != filepath.Join(home, ".claude") {
		t.Errorf("empty cwd should yield only the global scope, got %v", only)
	}
}

func TestBuildSystemPrompt_ContextLinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubGitStatus(t, "## main")
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(cwd, "CLAUDE.md"), []byte(
		"Project rules here.\nSee @docs/guide.md and @bad-link for more.\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "docs", "guide.md"), []byte(
		"# Guide\nExtra context.\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	prompt := BuildSystemPrompt(PromptOptions{Cwd: cwd})

	if !strings.Contains(prompt, "<included_docs>") {
		t.Error("prompt must contain <included_docs> block")
	}
	if !strings.Contains(prompt, "Extra context.") {
		t.Error("linked doc body must appear in the prompt")
	}
	if !strings.Contains(prompt, `path="`+filepath.Join(cwd, "docs", "guide.md")+`"`) {
		t.Error("linked doc path must appear in the prompt")
	}
}

type mockReadonlyContext struct {
	context.Context
	state session.ReadonlyState
}

func (m *mockReadonlyContext) AppName() string {
	return "ask"
}
func (m *mockReadonlyContext) UserID() string {
	return "user"
}
func (m *mockReadonlyContext) Branch() string {
	return ""
}
func (m *mockReadonlyContext) ReadonlyState() session.ReadonlyState {
	return m.state
}
func (m *mockReadonlyContext) UserContent() *genai.Content {
	return nil
}
func (m *mockReadonlyContext) AgentName() string {
	return "ask_coder"
}
func (m *mockReadonlyContext) InvocationID() string {
	return "inv-1"
}
func (m *mockReadonlyContext) SessionID() string {
	return "ses-1"
}

type mockReadonlyState struct {
	data map[string]any
}

func (m *mockReadonlyState) Get(key string) (any, error) {
	if v, ok := m.data[key]; ok {
		return v, nil
	}
	return nil, session.ErrStateKeyNotExist
}

func (m *mockReadonlyState) All() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		for k, v := range m.data {
			if !yield(k, v) {
				return
			}
		}
	}
}

func TestBuildInstructionProvider_DynamicState(t *testing.T) {
	cwd := t.TempDir()
	opts := PromptOptions{
		Cwd:          cwd,
		SystemPrompt: "Base system prompt.",
	}
	provider := BuildInstructionProvider(opts)

	// Test with nil context
	resNil, err := provider(nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resNil != "Base system prompt." {
		t.Errorf("expected base prompt, got %q", resNil)
	}

	// Test with empty state
	ctxEmpty := &mockReadonlyContext{Context: context.Background(), state: &mockReadonlyState{data: map[string]any{}}}
	resEmpty, err := provider(ctxEmpty)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resEmpty != "Base system prompt." {
		t.Errorf("expected base prompt, got %q", resEmpty)
	}

	// Test with dynamic state reminders and extra instructions
	stateWithDeltas := &mockReadonlyState{
		data: map[string]any{
			"system_reminder":    "Remember to run tests before finishing.",
			"step_incomplete":    "Step validation requires reviewing diff.",
			"extra_instructions": "Follow Go formatting rules strictly.",
		},
	}
	ctxWithDeltas := &mockReadonlyContext{Context: context.Background(), state: stateWithDeltas}
	resDeltas, err := provider(ctxWithDeltas)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.HasPrefix(resDeltas, "Base system prompt.") {
		t.Errorf("expected prompt to start with base prompt, got %q", resDeltas)
	}
	if !strings.Contains(resDeltas, "<system_reminder>\nRemember to run tests before finishing.\n</system_reminder>") {
		t.Errorf("missing system_reminder block in %q", resDeltas)
	}
	if !strings.Contains(resDeltas, "<step_incomplete>\nStep validation requires reviewing diff.\n</step_incomplete>") {
		t.Errorf("missing step_incomplete block in %q", resDeltas)
	}
	if !strings.Contains(resDeltas, "<extra_instructions>\nFollow Go formatting rules strictly.\n</extra_instructions>") {
		t.Errorf("missing extra_instructions block in %q", resDeltas)
	}
}

// ask's instruction text is user-authored documentation, not a template.
// Braces in it must reach the model exactly as written — including a name
// that collides with a state key ask sets, and the `{var?}` optional form
// that ADK resolves to the empty string.
func TestBuildInstructionProvider_BracesAreNotTemplates(t *testing.T) {
	base := "Expand ${VAR} or ${VAR:-default} in server config.\n" +
		"The runtime injects {system_reminder} blocks.\n" +
		"Optional placeholders look like {notes_dir?} in ADK.\n" +
		"Workflow shape: {Name, Description, Steps, Scope}."
	provider := BuildInstructionProvider(PromptOptions{SystemPrompt: base})

	// State deliberately holds a key that collides with prose in the body.
	ctx := &mockReadonlyContext{
		Context: context.Background(),
		state: &mockReadonlyState{data: map[string]any{
			"system_reminder": "Run the tests.",
			"notes_dir":       "/tmp/notes",
		}},
	}

	res, err := provider(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.HasPrefix(res, base) {
		t.Errorf("instruction body must survive verbatim, got:\n%s", res)
	}
	for _, want := range []string{"${VAR}", "${VAR:-default}", "{notes_dir?}", "{Name, Description, Steps, Scope}"} {
		if !strings.Contains(res, want) {
			t.Errorf("brace text %q was rewritten out of the prompt:\n%s", want, res)
		}
	}
	// The collision case: the literal prose survives, and the state value
	// is delivered as its own tagged block rather than substituted inline.
	if strings.Contains(res, "The runtime injects Run the tests. blocks.") {
		t.Error("state value was interpolated into user documentation")
	}
	if !strings.Contains(res, "<system_reminder>\nRun the tests.\n</system_reminder>") {
		t.Errorf("dynamic state must arrive as a tagged block:\n%s", res)
	}
}

// testAgentCtx builds the fake agent.Context tests run tools under.
// Production always has a real one from the ADK runner.
func testAgentCtx() agent.Context {
	return NewStandaloneAgentContext(context.Background())
}

// mustToolText reads the human-readable text out of a tool result,
// whichever per-tool field carries it.
func mustToolText(resp map[string]any) string {
	text, _ := ToolResultText(resp)
	return text
}

// EnvBlock names the working directory, the platform, and the date, and a
// repository's status from the function it is given.
func TestEnvBlock(t *testing.T) {
	plain := t.TempDir()
	block := EnvBlock(plain, func(string) string { t.Error("git status asked of a directory that is no repository"); return "" })
	for _, want := range []string{"<env>\n", "Working directory: " + plain + "\n", "Is a git repository: false\n", "Platform: ", "Today's date: ", "</env>"} {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	block = EnvBlock(repo, func(string) string { return "## main\n M foo.go" })
	if !strings.Contains(block, "Is a git repository: true\n") || !strings.Contains(block, "## main\n M foo.go\n") {
		t.Errorf("a repository's block:\n%s", block)
	}
}

// projectWithContext is a repository with an instruction file, an eager
// rule, a doc the instruction file @-links, a named agent, and a scoped
// rule, in an isolated home.
func projectWithContext(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	stubGitStatus(t, "")
	cwd := t.TempDir()
	for path, body := range map[string]string{
		".git/HEAD":                  "ref: refs/heads/main\n",
		"CLAUDE.md":                  "Project rules here. See @docs/style.md\n",
		"docs/style.md":              "Use tabs.\n",
		".claude/rules/eager.md":     "Always run make test.\n",
		".claude/rules/scoped.md":    "---\npaths:\n  - \"pkg/**\"\n---\nScoped rule body.\n",
		".claude/agents/reviewer.md": "---\nname: reviewer\ndescription: reviews code\n---\nYou review code.\n",
	} {
		full := filepath.Join(cwd, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return cwd
}

// ProjectContext carries the instruction files, the eager rules, and the
// docs they link — never the scoped rules, which arrive on read.
func TestProjectContext(t *testing.T) {
	cwd := projectWithContext(t)
	block := ProjectContext(cwd)
	for _, want := range []string{"<project_instructions>", "Project rules here.", "<project_rules>", "Always run make test.", "<included_docs>", "Use tabs."} {
		if !strings.Contains(block, want) {
			t.Errorf("project context lacks %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "Scoped rule body.") {
		t.Error("a scoped rule belongs to the reads that match it, not the prompt")
	}
	if ProjectContext(t.TempDir()) != "" {
		t.Error("a bare directory has no project context")
	}
}

// A named agent's prompt is the tab's prompt with the agent's own
// instructions as its head: the same environment and project context, no
// agents list, and steering for working alone.
func TestBuildSystemPrompt_AgentInstructions(t *testing.T) {
	cwd := projectWithContext(t)
	tab := BuildSystemPrompt(PromptOptions{Cwd: cwd})
	agent := BuildSystemPrompt(PromptOptions{Cwd: cwd, AgentInstructions: "You review code."})

	if !strings.HasPrefix(agent, "You review code.") || strings.Contains(agent, "<tool_call_hygiene>") {
		t.Errorf("the agent's own instructions must replace ask's coding prompt:\n%s", agent[:200])
	}
	context := ProjectContext(cwd)
	if !strings.Contains(tab, context) || !strings.Contains(agent, context) {
		t.Error("a named agent gets the same project context a tab does")
	}
	if !strings.Contains(agent, "Working directory: "+cwd) {
		t.Error("a named agent gets the environment")
	}
	if !strings.Contains(tab, "<available_agents>") || strings.Contains(agent, "<available_agents>") {
		t.Error("only a tab lists the named agents: a named agent cannot start one")
	}
	if strings.Contains(agent, "You have a team of sub-agents") || strings.Contains(agent, "stop for the user's go-ahead") {
		t.Error("a named agent's steering neither delegates nor waits for a go-ahead")
	}
	for _, want := range []string{"You must never rely on your internal memory", "You MUST actively use the 'todos' tool"} {
		if !strings.Contains(agent, want) {
			t.Errorf("a named agent keeps the shared steering %q", want)
		}
	}

	wt := filepath.Join(cwd, ".claude", "worktrees", "tree")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(BuildSystemPrompt(PromptOptions{Cwd: wt, AgentInstructions: "x"}), "dedicated git worktree") {
		t.Error("a named agent in a worktree is pinned to it like a tab")
	}
}
