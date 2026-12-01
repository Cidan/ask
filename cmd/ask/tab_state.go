package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

const savedTabsVersion = 1

// savedTabs is ~/.config/ask/tabs.json: the open tabs in sidebar order and
// the active one, which a bare `ask` reopens from any directory.
type savedTabs struct {
	Version int        `json:"version"`
	Active  int        `json:"active"`
	Tabs    []savedTab `json:"tabs"`
}

type savedTab struct {
	Cwd              string     `json:"cwd"`
	Provider         string     `json:"provider"`
	Model            string     `json:"model,omitempty"`
	Effort           string     `json:"effort,omitempty"`
	VirtualSessionID string     `json:"virtualSessionID,omitempty"`
	Unread           bool       `json:"unread,omitempty"`
	Issue            savedIssue `json:"issue,omitzero"`
}

// savedIssue is a triage tab's triageIssue; the zero value is a tab bound
// to no issue.
type savedIssue struct {
	Provider  string `json:"provider"`
	Project   string `json:"project"`
	Number    int    `json:"number"`
	Separator string `json:"separator,omitempty"`
	Title     string `json:"title,omitempty"`
}

// restorable is false for a single tab without a session: quitting from
// there starts the next ask in its launch directory, as it always has.
func (st savedTabs) restorable() bool {
	switch len(st.Tabs) {
	case 0:
		return false
	case 1:
		return st.Tabs[0].VirtualSessionID != ""
	}
	return true
}

func (st savedTabs) equal(o savedTabs) bool {
	return st.Active == o.Active && slices.Equal(st.Tabs, o.Tabs)
}

func (a app) snapshotTabs() savedTabs {
	st := savedTabs{Version: savedTabsVersion, Active: a.active, Tabs: make([]savedTab, len(a.tabs))}
	for i, t := range a.tabs {
		st.Tabs[i] = t.snapshotTab()
	}
	return st
}

// snapshotTab saves a tab a workflow supplanted as the chat the workflow
// hands back to: the run itself dies with the process.
func (m *model) snapshotTab() savedTab {
	prov, modelID, effort := m.provider, m.providerModel, m.providerEffort
	if r := m.workflowRun; r != nil && r.supplanted != nil {
		prov, modelID, effort = r.supplanted.provider, r.supplanted.providerModel, r.supplanted.providerEffort
	}
	st := savedTab{
		Cwd:              m.cwd,
		Model:            modelID,
		Effort:           effort,
		VirtualSessionID: m.resumableSessionID(),
		Unread:           !m.unreadAt.IsZero(),
	}
	if prov != nil {
		st.Provider = prov.ID()
	}
	if ti := m.triageIssue; ti != nil {
		st.Issue = savedIssue{
			Provider:  ti.ref.Provider,
			Project:   ti.ref.Project,
			Number:    ti.ref.Number,
			Separator: ti.ref.Separator,
			Title:     ti.title,
		}
	}
	return st
}

// tabStore is this process's claim on the saved tabs; app.Update saves
// every change through it. nil when another live ask holds the claim or
// the process runs `ask resume`: such a process neither reopens nor saves
// tabs.
var tabStore *savedTabsStore

type savedTabsStore struct {
	path string
	// lock holds the flock on tabs.json.lock for the life of the process.
	lock    *os.File
	last    savedTabs
	written bool
}

func savedTabsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "ask", "tabs.json"), nil
}

// claimSavedTabs takes the saved tabs for this process. nil, nil when
// another live ask already holds them.
func claimSavedTabs() (*savedTabsStore, error) {
	path, err := savedTabsPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return &savedTabsStore{path: path, lock: lock}, nil
}

func (s *savedTabsStore) load() (savedTabs, error) {
	if s == nil {
		return savedTabs{}, nil
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return savedTabs{}, nil
	}
	if err != nil {
		return savedTabs{}, err
	}
	var st savedTabs
	if err := json.Unmarshal(data, &st); err != nil {
		return savedTabs{}, fmt.Errorf("parse %s: %w", s.path, err)
	}
	s.last, s.written = st, true
	return st, nil
}

// save writes st when it differs from what the store last wrote. A state
// that is not restorable removes the file instead.
func (s *savedTabsStore) save(st savedTabs) {
	if s == nil || (s.written && st.equal(s.last)) {
		return
	}
	if err := s.write(st); err != nil {
		debugLog("save tabs: %v", err)
		return
	}
	s.last, s.written = st, true
}

func (s *savedTabsStore) write(st savedTabs) error {
	if !st.restorable() {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".tabs-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, s.path)
}

// startSavedTabs claims the saved tabs for a bare `ask` and reopens them.
// No tabs when another live ask holds the claim or nothing restorable was
// saved: ask then starts in its launch directory.
func startSavedTabs(cfg askConfig, warn io.Writer) ([]*model, int) {
	store, err := claimSavedTabs()
	if err != nil {
		fmt.Fprintln(warn, "ask: saved tabs:", err)
		return nil, 0
	}
	if store == nil {
		return nil, 0
	}
	tabStore = store
	st, err := store.load()
	if err != nil {
		fmt.Fprintln(warn, "ask: saved tabs:", err)
		return nil, 0
	}
	return restoreSavedTabs(st, cfg, warn)
}

// restoreSavedTabs rebuilds the saved tabs in order, each in its own
// directory on its own provider, model, and effort, with its virtual
// session seeded so Init resumes it as `ask resume` does. A tab whose
// directory is gone is dropped, a provider no longer registered falls back
// to the configured one, and a session no longer in sessions.json leaves
// its tab empty. nil when nothing restorable is left, so ask starts in its
// launch directory. On return the process is in the active tab's directory.
func restoreSavedTabs(st savedTabs, cfg askConfig, warn io.Writer) ([]*model, int) {
	known, err := loadVirtualSessions()
	if err != nil {
		debugLog("restore tabs: %v", err)
		known = nil
	}
	kept := savedTabs{Version: savedTabsVersion}
	for i, e := range st.Tabs {
		if fi, err := os.Stat(e.Cwd); err != nil || !fi.IsDir() {
			continue
		}
		if known != nil && known.findByID(e.VirtualSessionID) == nil {
			e.VirtualSessionID = ""
		}
		if i == st.Active {
			kept.Active = len(kept.Tabs)
		}
		kept.Tabs = append(kept.Tabs, e)
	}
	if !kept.restorable() {
		return nil, 0
	}
	tabs := make([]*model, 0, len(kept.Tabs))
	active := 0
	restoredAt := time.Now()
	for i, e := range kept.Tabs {
		if err := os.Chdir(e.Cwd); err != nil {
			continue
		}
		tabCfg := cfg
		tabCfg.Provider = resolveStartupProvider(e.Provider, cfg.Provider, warn)
		t, err := newTab(len(tabs)+1, tabCfg)
		if err != nil {
			continue
		}
		if tabCfg.Provider == e.Provider {
			t.providerModel, t.providerEffort = e.Model, e.Effort
		}
		t.virtualSessionID = e.VirtualSessionID
		if e.Unread && e.VirtualSessionID != "" {
			t.unreadAt = restoredAt
		}
		if e.Issue != (savedIssue{}) && e.VirtualSessionID != "" {
			t.triageIssue = &triageIssue{
				ref: issueRef{
					Provider:  e.Issue.Provider,
					Project:   e.Issue.Project,
					Number:    e.Issue.Number,
					Separator: e.Issue.Separator,
				},
				title: e.Issue.Title,
			}
		}
		if i == kept.Active {
			active = len(tabs)
		}
		tabs = append(tabs, t)
	}
	if len(tabs) == 0 {
		return nil, 0
	}
	_ = os.Chdir(tabs[active].cwd)
	return tabs, active
}
