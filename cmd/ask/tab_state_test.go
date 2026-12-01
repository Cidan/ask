package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/Cidan/ask/pkg/engine"
)

// claimTestTabStore makes the test process the owner of the saved tabs in
// an isolated home, as a bare `ask` is.
func claimTestTabStore(t *testing.T) *savedTabsStore {
	t.Helper()
	isolateHome(t)
	s, err := claimSavedTabs()
	if err != nil || s == nil {
		t.Fatalf("claimSavedTabs = %v, %v", s, err)
	}
	prev := tabStore
	tabStore = s
	t.Cleanup(func() {
		tabStore = prev
		s.lock.Close()
	})
	return s
}

func readSavedTabsFile(t *testing.T) (savedTabs, bool) {
	t.Helper()
	path, err := savedTabsPath()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return savedTabs{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	var st savedTabs
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return st, true
}

func writeSavedTabsFile(t *testing.T, st savedTabs) {
	t.Helper()
	path, err := savedTabsPath()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(data))
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSnapshotTabs_SavesEachTabAndTheChatAWorkflowSupplanted(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs[0].virtualSessionID = "vs-chat"
	a.tabs[0].providerModel = "m-one"
	a.tabs[0].providerEffort = "high"

	stepProv := newFakeProvider()
	stepProv.id = "step"
	chatProv := newFakeProvider()
	chatProv.id = "chat"
	a.tabs[1].provider = stepProv
	a.tabs[1].providerModel = "step-model"
	a.tabs[1].virtualSessionID = "vs-run"
	a.tabs[1].workflowRun = &workflowRunState{supplanted: &workflowTabSnapshot{
		provider:         chatProv,
		providerModel:    "chat-model",
		providerEffort:   "low",
		virtualSessionID: "vs-parent",
	}}

	want := savedTabs{Version: savedTabsVersion, Active: 1, Tabs: []savedTab{
		{Cwd: a.tabs[0].cwd, Provider: "fake", Model: "m-one", Effort: "high", VirtualSessionID: "vs-chat"},
		{Cwd: a.tabs[1].cwd, Provider: "chat", Model: "chat-model", Effort: "low", VirtualSessionID: "vs-parent"},
	}}
	if got := a.snapshotTabs(); !reflect.DeepEqual(got, want) {
		t.Errorf("snapshot=%+v\nwant %+v", got, want)
	}
}

// A triage tab saves its issue and an unseen result saves as unread; a tab
// with neither writes no issue key at all.
func TestSnapshotTabs_SavesTheTriageIssueAndUnreadResult(t *testing.T) {
	a := testAppWithTwoTabs(t)
	a.tabs[0].virtualSessionID = "vs-plain"
	a.tabs[1].virtualSessionID = "vs-triage"
	a.tabs[1].unreadAt = time.Now()
	a.tabs[1].triageIssue = &triageIssue{
		ref:   issueRef{Provider: "linear", Project: "ENG", Number: 42, Separator: "-"},
		title: "Crash on save",
	}

	st := a.snapshotTabs()
	if st.Tabs[0].Unread || st.Tabs[0].Issue != (savedIssue{}) {
		t.Errorf("plain tab saved %+v: want no issue and nothing unread", st.Tabs[0])
	}
	want := savedIssue{Provider: "linear", Project: "ENG", Number: 42, Separator: "-", Title: "Crash on save"}
	if !st.Tabs[1].Unread || st.Tabs[1].Issue != want {
		t.Errorf("triage tab saved %+v: want unread and issue %+v", st.Tabs[1], want)
	}
	data, err := json.Marshal(st.Tabs[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"issue"`) || strings.Contains(string(data), `"unread"`) {
		t.Errorf("plain tab JSON %s: want no issue or unread key", data)
	}
}

// A reopened triage tab is bound to its issue again and an unread result
// stays unread; a tab whose session is gone reopens empty, unbound, and
// read.
func TestStartSavedTabs_RestoresTheTriageIssueAndUnreadResult(t *testing.T) {
	isolateHome(t)
	t.Chdir(t.TempDir())
	t.Cleanup(func() {
		if tabStore != nil {
			tabStore.lock.Close()
			tabStore = nil
		}
	})
	withRegisteredProviders(t, newFakeProvider())
	first, second := realDir(t), realDir(t)
	store := &virtualSessionStore{Version: virtualSessionStoreVersion}
	upsertVirtualSession(store, "vs-1", first, "fake", "native-1", first, "hi", time.Now().UTC())
	if err := saveVirtualSessions(store); err != nil {
		t.Fatal(err)
	}
	issue := savedIssue{Provider: "github", Project: "o/r", Number: 7, Title: "Bug"}
	writeSavedTabsFile(t, savedTabs{Version: savedTabsVersion, Tabs: []savedTab{
		{Cwd: first, Provider: "fake", VirtualSessionID: "vs-1", Unread: true, Issue: issue},
		{Cwd: second, Provider: "fake", VirtualSessionID: "vs-missing", Unread: true, Issue: issue},
	}})

	tabs, _ := startSavedTabs(askConfig{Provider: "fake"}, &bytes.Buffer{})
	if len(tabs) != 2 {
		t.Fatalf("restored %d tabs, want 2", len(tabs))
	}
	got := tabs[0].triageIssue
	if got == nil || got.ref != (issueRef{Provider: "github", Project: "o/r", Number: 7}) || got.title != "Bug" {
		t.Errorf("restored triageIssue = %+v, want github o/r#7 \"Bug\"", got)
	}
	if tabs[0].unreadAt.IsZero() {
		t.Error("an unread result must stay unread across a restart")
	}
	if tabs[1].triageIssue != nil || !tabs[1].unreadAt.IsZero() {
		t.Errorf("sessionless tab triage=%+v unread=%v: want unbound and read", tabs[1].triageIssue, tabs[1].unreadAt)
	}
}

func TestSavedTabsRestorable(t *testing.T) {
	cases := []struct {
		name string
		tabs []savedTab
		want bool
	}{
		{"no tabs", nil, false},
		{"one tab without a session", []savedTab{{Cwd: "/a"}}, false},
		{"one tab with a session", []savedTab{{Cwd: "/a", VirtualSessionID: "vs-1"}}, true},
		{"two tabs without sessions", []savedTab{{Cwd: "/a"}, {Cwd: "/b"}}, true},
	}
	for _, c := range cases {
		if got := (savedTabs{Tabs: c.tabs}).restorable(); got != c.want {
			t.Errorf("%s: restorable=%v want %v", c.name, got, c.want)
		}
	}
}

// The store writes a changed state atomically at 0600, skips an unchanged
// one, and removes the file for a state that is not restorable.
func TestSavedTabsStore_WritesChangesAndRemovesUnrestorable(t *testing.T) {
	s := claimTestTabStore(t)
	two := savedTabs{Version: savedTabsVersion, Active: 1, Tabs: []savedTab{
		{Cwd: "/a", Provider: "fake", VirtualSessionID: "vs-1"},
		{Cwd: "/b", Provider: "fake", Model: "m-two"},
	}}

	s.save(two)
	got, ok := readSavedTabsFile(t)
	if !ok || !reflect.DeepEqual(got, two) {
		t.Fatalf("saved=%+v ok=%v want %+v", got, ok, two)
	}
	info, err := os.Stat(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("tabs.json mode=%o want 600", perm)
	}

	if err := os.Remove(s.path); err != nil {
		t.Fatal(err)
	}
	s.save(two)
	if _, ok := readSavedTabsFile(t); ok {
		t.Error("an unchanged state must not be written again")
	}

	moved := two
	moved.Active = 0
	s.save(moved)
	if got, ok := readSavedTabsFile(t); !ok || got.Active != 0 {
		t.Fatalf("a changed active tab must be written: %+v ok=%v", got, ok)
	}

	s.save(savedTabs{Version: savedTabsVersion, Tabs: []savedTab{{Cwd: "/a", Provider: "fake"}}})
	if _, ok := readSavedTabsFile(t); ok {
		t.Error("a single tab without a session must remove tabs.json")
	}
}

func TestClaimSavedTabs_OneProcessAtATime(t *testing.T) {
	isolateHome(t)
	first, err := claimSavedTabs()
	if err != nil || first == nil {
		t.Fatalf("first claim = %v, %v", first, err)
	}
	second, err := claimSavedTabs()
	if err != nil || second != nil {
		t.Fatalf("a second claim while the first is held = %v, %v; want nil, nil", second, err)
	}
	first.lock.Close()
	third, err := claimSavedTabs()
	if err != nil || third == nil {
		t.Fatalf("a claim after the holder exits = %v, %v", third, err)
	}
	third.lock.Close()
}

// A bare ask reopens every saved tab in its own directory on its own
// provider, model, and effort, seeded with its session; a tab whose
// directory is gone is dropped, an unregistered provider falls back to the
// configured one, and a session missing from sessions.json leaves its tab
// empty.
func TestStartSavedTabs_ReopensTabsInTheirDirectories(t *testing.T) {
	isolateHome(t)
	t.Chdir(t.TempDir())
	t.Cleanup(func() {
		if tabStore != nil {
			tabStore.lock.Close()
			tabStore = nil
		}
	})
	def := newFakeProvider()
	other := newFakeProvider()
	other.id = "other"
	withRegisteredProviders(t, def, other)

	first, second := realDir(t), realDir(t)
	gone := filepath.Join(t.TempDir(), "gone")
	store := &virtualSessionStore{Version: virtualSessionStoreVersion}
	upsertVirtualSession(store, "vs-1", first, "other", "native-1", first, "hi", time.Now().UTC())
	if err := saveVirtualSessions(store); err != nil {
		t.Fatal(err)
	}
	writeSavedTabsFile(t, savedTabs{Version: savedTabsVersion, Active: 2, Tabs: []savedTab{
		{Cwd: first, Provider: "other", Model: "m-two", Effort: "high", VirtualSessionID: "vs-1"},
		{Cwd: gone, Provider: "fake", VirtualSessionID: "vs-1"},
		{Cwd: second, Provider: "removed", Model: "x-model", VirtualSessionID: "vs-missing"},
	}})

	var warn bytes.Buffer
	tabs, active := startSavedTabs(askConfig{Provider: "fake"}, &warn)
	if tabStore == nil {
		t.Fatal("a bare ask must claim the saved tabs")
	}
	if len(tabs) != 2 || active != 1 {
		t.Fatalf("restored %d tabs, active %d; want 2 tabs with the second active", len(tabs), active)
	}
	one, two := tabs[0], tabs[1]
	if one.id != 1 || one.cwd != first || one.provider.ID() != "other" ||
		one.providerModel != "m-two" || one.providerEffort != "high" || one.virtualSessionID != "vs-1" {
		t.Errorf("first tab id=%d cwd=%q provider=%s model=%q effort=%q vs=%q",
			one.id, one.cwd, one.provider.ID(), one.providerModel, one.providerEffort, one.virtualSessionID)
	}
	if two.id != 2 || two.cwd != second || two.provider.ID() != "fake" ||
		two.providerModel != "" || two.virtualSessionID != "" {
		t.Errorf("second tab id=%d cwd=%q provider=%s model=%q vs=%q: want the default provider and no session",
			two.id, two.cwd, two.provider.ID(), two.providerModel, two.virtualSessionID)
	}
	if !strings.Contains(warn.String(), `"removed"`) {
		t.Errorf("warn=%q: want the unregistered provider named", warn.String())
	}
	if cwd, _ := os.Getwd(); cwd != second {
		t.Errorf("process cwd=%q want the active tab's %q", cwd, second)
	}
	if a := newApp(tabs, active); a.nextID != 3 || a.active != 1 {
		t.Errorf("app nextID=%d active=%d want 3, 1", a.nextID, a.active)
	}

	var resume *startupResumeMsg
	for _, msg := range drainBatch(t, one.Init()) {
		if sr, ok := msg.(startupResumeMsg); ok {
			resume = &sr
		}
	}
	if resume == nil || resume.tabID != 1 || resume.vsID != "vs-1" {
		t.Errorf("first tab Init resume=%+v: want vs-1 resumed on tab 1", resume)
	}
}

func TestStartSavedTabs_NothingRestorableStartsInTheLaunchDirectory(t *testing.T) {
	isolateHome(t)
	launch := realDir(t)
	t.Chdir(launch)
	t.Cleanup(func() {
		if tabStore != nil {
			tabStore.lock.Close()
			tabStore = nil
		}
	})
	withRegisteredProviders(t, newFakeProvider())
	writeSavedTabsFile(t, savedTabs{Version: savedTabsVersion, Tabs: []savedTab{
		{Cwd: realDir(t), Provider: "fake"},
		{Cwd: filepath.Join(t.TempDir(), "gone"), Provider: "fake", VirtualSessionID: "vs-1"},
	}})

	tabs, _ := startSavedTabs(askConfig{Provider: "fake"}, &bytes.Buffer{})
	if tabs != nil {
		t.Fatalf("restored %d tabs; one empty tab left must start the default way", len(tabs))
	}
	if cwd, _ := os.Getwd(); cwd != launch {
		t.Errorf("process cwd=%q want the launch directory %q", cwd, launch)
	}
}

func TestStartSavedTabs_AnotherAskOwnsThem(t *testing.T) {
	isolateHome(t)
	t.Chdir(t.TempDir())
	withRegisteredProviders(t, newFakeProvider())
	owner, err := claimSavedTabs()
	if err != nil || owner == nil {
		t.Fatalf("claim = %v, %v", owner, err)
	}
	t.Cleanup(func() { owner.lock.Close() })
	writeSavedTabsFile(t, savedTabs{Version: savedTabsVersion, Tabs: []savedTab{
		{Cwd: realDir(t), Provider: "fake"},
		{Cwd: realDir(t), Provider: "fake"},
	}})

	tabs, _ := startSavedTabs(askConfig{Provider: "fake"}, &bytes.Buffer{})
	if tabs != nil || tabStore != nil {
		t.Errorf("tabs=%d store=%v: a second ask must neither reopen nor save tabs", len(tabs), tabStore)
	}
}

func TestApp_SavesTabsAsTheyChange(t *testing.T) {
	claimTestTabStore(t)
	t.Chdir(t.TempDir())
	a := testAppWithTwoTabs(t)

	next, _ := a.Update(focusTabMsg{tabID: 1})
	st, ok := readSavedTabsFile(t)
	if !ok || st.Active != 0 || len(st.Tabs) != 2 {
		t.Fatalf("after focusing tab 1 saved=%+v ok=%v: want two tabs, the first active", st, ok)
	}

	next, _ = next.(app).Update(closeTabMsg{tabID: 2})
	if len(next.(app).tabs) != 1 {
		t.Fatalf("closing tab 2 left %d tabs", len(next.(app).tabs))
	}
	if _, ok := readSavedTabsFile(t); ok {
		t.Error("one tab without a session left must remove tabs.json")
	}
}

func TestQuitCommand_SavesEveryTabAndQuits(t *testing.T) {
	claimTestTabStore(t)
	a := testAppWithTwoTabs(t)
	a.tabs[1].virtualSessionID = "vs-active"

	_, cmd := a.tabs[1].handleCommand("/quit")
	if cmd == nil {
		t.Fatal("/quit returned no command")
	}
	msg := cmd()
	if _, ok := msg.(quitAppMsg); !ok {
		t.Fatalf("/quit command yields %T, want quitAppMsg", msg)
	}

	next, quit := a.Update(msg)
	if quit == nil || quit() != (tea.QuitMsg{}) {
		t.Fatal("quitAppMsg must quit the program")
	}
	a2 := next.(app)
	if len(a2.tabs) != 2 || !a2.quitting || a2.quittingVID != "vs-active" || a2.quittingTabs != 2 {
		t.Errorf("tabs=%d quitting=%v vid=%q saved=%d", len(a2.tabs), a2.quitting, a2.quittingVID, a2.quittingTabs)
	}
	st, ok := readSavedTabsFile(t)
	if !ok || len(st.Tabs) != 2 || st.Active != 1 || st.Tabs[1].VirtualSessionID != "vs-active" {
		t.Errorf("saved=%+v ok=%v: want both tabs, the second active with its session", st, ok)
	}
	view := a2.View()
	if view.AltScreen || !strings.Contains(view.Content, "last session: vs-active") ||
		!strings.Contains(view.Content, "saved tabs: 2") {
		t.Errorf("quit frame altscreen=%v content=%q", view.AltScreen, view.Content)
	}
}

func TestQuitCommand_WithoutTheClaimSavesNothing(t *testing.T) {
	isolateHome(t)
	a := testAppWithTwoTabs(t)
	a.tabs[1].virtualSessionID = "vs-active"

	next, _ := a.Update(quitAppMsg{})
	a2 := next.(app)
	if !a2.quitting || a2.quittingVID != "vs-active" || a2.quittingTabs != 0 {
		t.Errorf("quitting=%v vid=%q saved=%d: want only the last session announced", a2.quitting, a2.quittingVID, a2.quittingTabs)
	}
	if _, ok := readSavedTabsFile(t); ok {
		t.Error("an ask without the claim must not write tabs.json")
	}
}

func TestCloseLastTab_SavesItsSession(t *testing.T) {
	claimTestTabStore(t)
	a := newApp([]*model{newTabModelStub(t, 1, "vs-only")}, 0)

	next, quit := a.Update(closeTabMsg{tabID: 1})
	if quit == nil || quit() != (tea.QuitMsg{}) {
		t.Fatal("closing the last tab must quit")
	}
	st, ok := readSavedTabsFile(t)
	if !ok || len(st.Tabs) != 1 || st.Tabs[0].VirtualSessionID != "vs-only" {
		t.Errorf("saved=%+v ok=%v: want the closed tab and its session", st, ok)
	}
	if a2 := next.(app); a2.quittingTabs != 1 || !strings.Contains(a2.View().Content, "saved tabs: 1") {
		t.Errorf("saved=%d content=%q", a2.quittingTabs, a2.View().Content)
	}
}

func TestCloseLastEmptyTab_SavesNothing(t *testing.T) {
	s := claimTestTabStore(t)
	s.save(savedTabs{Version: savedTabsVersion, Tabs: []savedTab{{Cwd: "/a"}, {Cwd: "/b"}}})
	a := newApp([]*model{newTabModelStub(t, 1, "")}, 0)

	next, _ := a.Update(closeTabMsg{tabID: 1})
	if _, ok := readSavedTabsFile(t); ok {
		t.Error("quitting from one tab without a session must remove tabs.json")
	}
	if next.(app).quitting {
		t.Error("nothing to announce must leave quitting off")
	}
}

// The first message mints the session and records its virtual session
// before the turn runs, and the start creates the session under that id.
func TestFirstSend_MintsAndRecordsTheSession(t *testing.T) {
	isolateHome(t)
	dir := t.TempDir()
	t.Chdir(dir)
	p := newFakeProvider()
	p.preMintFn = func(ProviderSessionArgs) string { return "minted-1" }
	withRegisteredProviders(t, p)
	m := newTestModel(t, p)
	m.cwd = dir

	sent, cmd := m.sendToProvider("hello there")
	got := sent.(model)
	if got.sessionID != "minted-1" || !got.sessionMinted || got.virtualSessionID == "" {
		t.Fatalf("session=%q minted=%v vs=%q", got.sessionID, got.sessionMinted, got.virtualSessionID)
	}
	store, err := loadVirtualSessions()
	if err != nil {
		t.Fatal(err)
	}
	vs := store.findByID(got.virtualSessionID)
	if vs == nil || vs.ProviderSessions["fake"].SessionID != "minted-1" || vs.Preview != "hello there" {
		t.Fatalf("recorded VS=%+v", vs)
	}

	drainBatch(t, cmd)
	if len(p.startArgs) != 1 || p.startArgs[0].NewSessionID != "minted-1" || p.startArgs[0].SessionID != "" {
		t.Errorf("start args=%+v: want the minted id as NewSessionID", p.startArgs)
	}
}

// A restored tab whose session was recorded at its first message but never
// started has no session file: the resume reports nothing to replay, and
// the next start creates the session under the recorded id rather than
// failing to resume it.
func TestResume_SessionThatNeverStartedIsCreatedOnTheNextStart(t *testing.T) {
	isolateHome(t)
	p := newFakeProvider()
	p.loadHistoryFn = func(id string) ([]transcriptItem, error) {
		return nil, fmt.Errorf("session %s %w", id, engine.ErrSessionNotFound)
	}
	withRegisteredProviders(t, p)
	m := newTestModel(t, p)
	store := &virtualSessionStore{Version: virtualSessionStoreVersion}
	upsertVirtualSession(store, "vs-1", m.cwd, "fake", "native-1", m.cwd, "hello", time.Now().UTC())
	if err := saveVirtualSessions(store); err != nil {
		t.Fatal(err)
	}
	m.virtualSessionID = "vs-1"

	resumed, cmd := runUpdate(t, m, startupResumeMsg{tabID: m.id, vsID: "vs-1"})
	if resumed.sessionID != "native-1" || resumed.sessionMinted {
		t.Fatalf("before the load session=%q minted=%v", resumed.sessionID, resumed.sessionMinted)
	}
	var loaded tea.Msg
	for _, msg := range drainBatch(t, cmd) {
		if _, ok := msg.(historyLoadedMsg); ok {
			loaded = msg
		}
	}
	if loaded == nil {
		t.Fatal("resume did not load the session's history")
	}
	got, _ := runUpdate(t, resumed, loaded)
	if !got.sessionMinted || got.sessionID != "native-1" {
		t.Errorf("after the load session=%q minted=%v: want the recorded id kept as minted", got.sessionID, got.sessionMinted)
	}
	if args := got.sessionArgs(); args.NewSessionID != "native-1" || args.SessionID != "" {
		t.Errorf("next start NewSessionID=%q SessionID=%q", args.NewSessionID, args.SessionID)
	}
}

// A minted session recorded at the project root moves to its worktree the
// moment the worktree exists, so a quit mid-first-turn resumes it there.
func TestProviderCwdMsg_RepointsAMintedSessionAtItsWorktree(t *testing.T) {
	isolateHome(t)
	root := t.TempDir()
	t.Chdir(root)
	p := newFakeProvider()
	p.preMintFn = func(ProviderSessionArgs) string { return "minted-1" }
	m := newTestModel(t, p)
	m.cwd = root
	m.history = []historyEntry{{kind: histUser, text: "first"}}
	(&m).preMintNativeSessionIfNeeded()
	m.proc = &providerProc{}

	wt := worktreePath(root, "ask-fake-brave-run-fox")
	got, _ := runUpdate(t, m, providerCwdMsg{cwd: wt, proc: m.proc})
	if got.worktreeName != "ask-fake-brave-run-fox" {
		t.Fatalf("worktreeName=%q", got.worktreeName)
	}
	store, err := loadVirtualSessions()
	if err != nil {
		t.Fatal(err)
	}
	vs := store.findByID(got.virtualSessionID)
	if vs == nil || vs.ProviderSessions["fake"].Cwd != wt {
		t.Errorf("recorded VS=%+v: want the fake session at %q", vs, wt)
	}
}
