package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	lipgloss "charm.land/lipgloss/v2"
	"github.com/Cidan/ask/pkg/herdr"
)

const cursorBlinkSpeed = 650 * time.Millisecond

func applyCursorBlink(ta *textarea.Model, enabled bool) {
	s := ta.Styles()
	s.Cursor.Blink = enabled
	s.Cursor.BlinkSpeed = cursorBlinkSpeed
	ta.SetStyles(s)
}

// applyInputTheme clears the textarea bubble's hardcoded CursorLine background
// (ansi 0 / 255) so the focused row inherits the theme's background instead of
// flashing a dark band across the input.
func applyInputTheme(ta *textarea.Model) {
	s := ta.Styles()
	s.Focused.CursorLine = lipgloss.NewStyle()
	s.Blurred.CursorLine = lipgloss.NewStyle()
	ta.SetStyles(s)
}

func newTab(id int, cfg askConfig) (*model, error) {
	themeName := cfg.UI.Theme
	if themeName == "" {
		themeName = "default"
	}
	applyTheme(themeByName(themeName))

	ta := textarea.New()
	ta.Placeholder = "ask anything (try /resume)"
	ta.Prompt = ""
	ta.ShowLineNumbers = false
	ta.EndOfBufferCharacter = ' '
	ta.CharLimit = 0
	ta.MaxHeight = 0
	ta.DynamicHeight = true
	ta.MinHeight = 3
	ta.KeyMap.InsertNewline = key.NewBinding(
		key.WithKeys("shift+enter", "ctrl+j"),
	)
	ta.SetHeight(3)
	ta.Focus()

	cursorBlink := cfg.UI.CursorBlink == nil || *cfg.UI.CursorBlink
	applyCursorBlink(&ta, cursorBlink)
	applyInputTheme(&ta)

	sp := spinner.New()
	sp.Spinner = spinner.Spinner{
		Frames: spinner.Dot.Frames,
		FPS:    time.Second / 60,
	}

	renderer := newRenderer(100)

	vp := newChatView()
	vp.style = lipgloss.NewStyle().PaddingTop(1)
	vp.mouseWheelEnabled = true

	cwd, _ := os.Getwd()

	provider := providerByID(cfg.Provider)
	if provider == nil {
		return nil, fmt.Errorf("no provider registered")
	}
	settings := provider.LoadSettings()

	m := &model{
		id:                 id,
		cwd:                cwd,
		provider:           provider,
		mode:               modeInput,
		input:              ta,
		chat:               vp,
		spinner:            sp,
		renderer:           renderer,
		width:              100,
		height:             30,
		providerSlashCmds:  settings.SlashCommands,
		providerModel:      settings.Model,
		providerEffort:     settings.Effort,
		themeName:          themeName,
		quietMode:          cfg.UI.QuietMode == nil || *cfg.UI.QuietMode,
		cursorBlink:        cursorBlink,
		renderDiffs:        cfg.UI.RenderDiffs == nil || *cfg.UI.RenderDiffs,
		toolOutputMode:     parseToolOutputMode(cfg.UI.ToolOutput),
		skipAllPermissions: cfg.UI.SkipAllPermissions != nil && *cfg.UI.SkipAllPermissions,
		worktree:           worktreeEnabled(cfg, cwd),
		historyIdx:         -1,
		shellOutIdx:        -1,
		shellOutTrIdx:      -1,
		shellHistoryIdx:    -1,
		fc:                 &frameCache{},
	}
	// 80 cells gives a SQLite error (e.g. "database is locked:
	// connectivity: ...") room to wrap across a few lines instead of
	// being truncated with an ellipsis the user can't expand. The
	// toast still tail-truncates past defaultToastMaxHeight rows so a
	// runaway message can't take over the chat viewport.
	m.toast = NewToastModel(80, 3*time.Second)
	m.toast.applyTheme(activeTheme)
	m.refreshPrompt()
	return m, nil
}

// printHelp writes the user-facing CLI usage block. Kept as a shared
// helper so `ask --help` (stdout, exit 0) and the `ask resume` arity
// error path (stderr, exit 2) print the exact same text.
func printHelp(w io.Writer) {
	fmt.Fprint(w, `Usage:
  ask                reopen saved tabs, or start a new TUI session in
                     the current directory when no tabs are saved
  ask resume <vid>   resume the virtual session with id <vid> — chdirs to
                     the workspace recorded for that session, then opens
                     the TUI already attached to it
  ask --help         show this help

Virtual session ids look like vs-<hex> and are listed by /resume inside
the TUI. Quitting ask prints the active tab's id so it can be passed to
`+"`"+`ask resume`+"`"+` later.

ask writes open tabs to ~/.config/ask/tabs.json whenever the set of tabs
changes; /quit saves open tabs, closes every tab, and exits. Running ask
with no arguments reopens saved tabs from any directory, opening each
tab in its own directory with its own session. Quitting when only one
tab is open and that tab has no session saves nothing. Only one ask
process at a time saves and reopens tabs. An ask process started while
another is running neither reopens nor saves tabs, and ask resume never
reopens or saves tabs.
`)
}

// cliCommandKind discriminates the dispatched ask subcommand.
type cliCommandKind string

const (
	cliRun    cliCommandKind = "run"
	cliHelp   cliCommandKind = "help"
	cliResume cliCommandKind = "resume"
)

// cliCommand is the parsed shape of os.Args[1:].
type cliCommand struct {
	Kind cliCommandKind
	VSID string
}

// parseCLICommand validates argv (without the program name) and
// returns the dispatched command. Bare ask is "run"; --help/-h/help
// are "help"; resume <vid> is "resume". Anything else — unknown
// flags, unknown leading positionals, wrong-arity resume — is an
// error so typos in shell aliases (`ask --proivder vertex`) fail
// loudly instead of silently launching the TUI.
//
// The internal _hook subcommand is stripped by the caller before
// parseCLICommand sees argv: it's a non-user entry point and its
// argv is opaque to the validator.
func parseCLICommand(args []string) (cliCommand, error) {
	if len(args) == 0 {
		return cliCommand{Kind: cliRun}, nil
	}
	head, rest := args[0], args[1:]
	switch head {
	case "--help", "-h", "help":
		if len(rest) > 0 {
			return cliCommand{}, fmt.Errorf("help takes no arguments")
		}
		return cliCommand{Kind: cliHelp}, nil
	case "resume":
		switch {
		case len(rest) == 0:
			return cliCommand{}, fmt.Errorf("resume: missing virtual session id")
		case strings.HasPrefix(rest[0], "-"):
			return cliCommand{}, fmt.Errorf("unknown option: %s", rest[0])
		case len(rest) > 1:
			return cliCommand{}, fmt.Errorf("resume: extra arguments after vsID: %v", rest[1:])
		}
		return cliCommand{Kind: cliResume, VSID: rest[0]}, nil
	}
	if strings.HasPrefix(head, "-") {
		return cliCommand{}, fmt.Errorf("unknown option: %s", head)
	}
	return cliCommand{}, fmt.Errorf("unknown argument: %s", head)
}

// resumeLookup resolves vsID against ~/.config/ask/sessions.json and
// returns the matching VS id, the recorded workspace path, and the
// provider id that wrote the most recent turn (empty for legacy VSes
// stored before LastProvider was tracked). Pure: no side effects —
// main is responsible for the os.Chdir, which keeps tests
// self-contained (chdirs from a test process pollute every test
// that follows because the cleanup ordering against t.TempDir teardown
// is fragile when the cwd points inside a doomed tempdir).
func resumeLookup(vsID string) (id, workspace, lastProvider string, err error) {
	if vsID == "" {
		return "", "", "", fmt.Errorf("missing virtual session id")
	}
	store, err := loadVirtualSessions()
	if err != nil {
		return "", "", "", err
	}
	vs := store.findByID(vsID)
	if vs == nil {
		return "", "", "", fmt.Errorf("virtual session %q not found", vsID)
	}
	if vs.Workspace == "" {
		return "", "", "", fmt.Errorf("virtual session %q has no workspace recorded", vsID)
	}
	if _, err := os.Stat(vs.Workspace); err != nil {
		return "", "", "", fmt.Errorf("workspace %s: %w", vs.Workspace, err)
	}
	return vs.ID, vs.Workspace, vs.LastProvider, nil
}

// resolveStartupProvider picks the provider id ask should use for
// this session, given an optional resume-side override and the saved
// default. When the override resolves to a registered provider it
// wins; when the override is a stale id (provider removed or renamed
// since the VS was written), warn on `warn` and fall back to the
// saved default. Empty override → saved default, matching the pre-fix
// CLI behavior so legacy VSes (written before LastProvider tracking)
// keep working.
//
// The warn writer is parameterised so tests can capture the line
// without touching os.Stderr.
func resolveStartupProvider(resumeProviderID, savedDefault string, warn io.Writer) string {
	if resumeProviderID == "" {
		return savedDefault
	}
	if _, ok := providerByIDStrict(resumeProviderID); ok {
		return resumeProviderID
	}
	fmt.Fprintf(warn, "ask: resumed session was last used with provider %q which is no longer registered; falling back to %q\n",
		resumeProviderID, savedDefault)
	return savedDefault
}

func main() {
	if isAskPassInvocation() {
		if err := runAskPassHelper(); err != nil {
			fmt.Fprintln(os.Stderr, "ask askpass:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	_ = os.Unsetenv(askSudoSocketEnv)

	cmd, err := parseCLICommand(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "ask:", err)
		fmt.Fprintln(os.Stderr)
		printHelp(os.Stderr)
		os.Exit(2)
	}
	var startupResumeVID, startupResumeProvider string
	switch cmd.Kind {
	case cliHelp:
		printHelp(os.Stdout)
		return
	case cliResume:
		vid, ws, lastProv, err := resumeLookup(cmd.VSID)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ask resume:", err)
			os.Exit(1)
		}
		if err := os.Chdir(ws); err != nil {
			fmt.Fprintln(os.Stderr, "ask resume: chdir", ws+":", err)
			os.Exit(1)
		}
		startupResumeVID = vid
		startupResumeProvider = lastProv
	}
	cfg, _ := loadConfig()
	_ = saveConfig(cfg)
	if err := openMemoryService(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "ask: memory service failed to start: %v\n", err)
	}
	defer closeMemoryService()
	// Resume-time provider override: respects the conversation's
	// LastProvider so a session written by one provider reopens under
	// that provider even when another is the configured default.
	// Applied AFTER saveConfig so the override stays per-launch and
	// never rewrites the persisted default.
	cfg.Provider = resolveStartupProvider(startupResumeProvider, cfg.Provider, os.Stderr)
	// Re-save right after load so any silent migration applied by
	// loadConfig (legacy field rewrites) lands on disk in the
	// canonical shape. Held under the lock for consistency with
	// every other production write site, even though main runs
	// before any goroutine fires.
	_ = withConfigLock(func() error { return saveConfig(cfg) })
	var tabs []*model
	active := 0
	if cmd.Kind == cliRun {
		tabs, active = startSavedTabs(cfg, os.Stderr)
	}
	if startCwd, err := os.Getwd(); err == nil && worktreeEnabled(cfg, startCwd) {
		ensureWorktreeGitignore()
	}
	pruneWorktrees()
	if len(tabs) == 0 {
		first, err := newTab(1, cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ask: mcp:", err)
			os.Exit(1)
		}
		if startupResumeVID != "" {
			first.virtualSessionID = startupResumeVID
		}
		tabs = []*model{first}
	}
	a := newApp(tabs, active)
	a.notifyMode = parseNotifyMode(cfg.UI.Notifications)
	herdr.DebugLog = debugLog
	herdrPane = herdr.FromEnv(os.Getenv)
	p := tea.NewProgram(a, tea.WithFPS(120))
	setTeaProgram(p)
	final, err := p.Run()
	herdrPane.Release()
	if fa, ok := final.(app); ok {
		fa.shutdown()
	}
	closeSudoIPCServer()
	pruneWorktrees()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ask:", err)
		os.Exit(1)
	}
}
