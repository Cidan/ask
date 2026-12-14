package main

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	xansi "github.com/charmbracelet/x/ansi"
)

type notifyRunRecord struct {
	name string
	args []string
}

func withNotifyStubs(
	t *testing.T,
	goos string,
	env map[string]string,
	present map[string]bool,
	run func(name string, args ...string) error,
) {
	t.Helper()
	prevGOOS, prevEnv, prevLook, prevRun := notifyGOOS, notifyGetenv, notifyLookPath, notifyRun
	t.Cleanup(func() {
		notifyGOOS, notifyGetenv, notifyLookPath, notifyRun = prevGOOS, prevEnv, prevLook, prevRun
	})
	notifyGOOS = goos
	notifyGetenv = func(k string) string { return env[k] }
	notifyLookPath = func(name string) (string, error) {
		if present[name] {
			return "/fake/" + name, nil
		}
		return "", errors.New("not found")
	}
	if run == nil {
		run = func(string, ...string) error { return nil }
	}
	notifyRun = run
}

func collectRawWrites(t *testing.T, cmd tea.Cmd) []string {
	t.Helper()
	var out []string
	for _, msg := range drainBatch(t, cmd) {
		if rm, ok := msg.(tea.RawMsg); ok {
			if s, ok := rm.Msg.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func TestDetectTermMux(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want termMux
	}{
		{"plain", map[string]string{"TERM": "xterm-ghostty"}, termMuxNone},
		{"TMUX env", map[string]string{"TMUX": "/tmp/tmux-1000/default,1,0", "TERM": "screen-256color"}, termMuxTmux},
		{"TERM tmux without TMUX env", map[string]string{"TERM": "tmux-256color"}, termMuxTmux},
		{"STY env", map[string]string{"STY": "123.pts-0.host"}, termMuxScreen},
		{"TERM screen", map[string]string{"TERM": "screen-256color"}, termMuxScreen},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectTermMux(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Errorf("detectTermMux(%v) = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}

func TestDetectOSC99Support(t *testing.T) {
	if !detectOSC99Support("\x1b]99;i=" + osc99QueryID + ":p=?;a=focus:p=body,title,icon\x1b\\") {
		t.Error("expected ST-terminated OSC 99 capability response with title to match")
	}
	if !detectOSC99Support("\x1b]99;i=" + osc99QueryID + ":p=?;p=title\x07") {
		t.Error("expected BEL-terminated OSC 99 capability response to match")
	}
	if detectOSC99Support("\x1b]99;i=other-id:p=?;p=title\x1b\\") {
		t.Error("response for another query id must not match")
	}
	if detectOSC99Support("\x1b]99;i=" + osc99QueryID + ":p=?;p=body,icon\x1b\\") {
		t.Error("response without title capability must not match")
	}
	if detectOSC99Support("\x1b]52;c;aGVsbG8=\x07") {
		t.Error("unrelated OSC must not match")
	}
}

func TestNotifyProbeCmd(t *testing.T) {
	withNotifyStubs(t, "linux", map[string]string{"TMUX": "/tmp/tmux,1,0"}, nil, nil)
	raws := collectRawWrites(t, notifyProbeCmd())
	if len(raws) != 1 {
		t.Fatalf("expected 1 raw probe write, got %d", len(raws))
	}
	if !strings.HasPrefix(raws[0], xansi.RequestModeFocusEvent) {
		t.Errorf("probe must query focus mode directly (outside tmux passthrough): %q", raws[0])
	}
	if !strings.Contains(raws[0], "\x1bPtmux;") || !strings.Contains(raws[0], osc99QueryID) {
		t.Errorf("probe must wrap OSC 99 query in tmux passthrough: %q", raws[0])
	}
}

func TestFormatOSCNotifications(t *testing.T) {
	n := desktopNotification{
		Title:     "ask · fix;auth\x1b[31m\nnow",
		Body:      "Tool approval required: bash;rm\x07",
		Urgent:    true,
		ForceShow: true,
	}

	got99 := formatOSC99(n, "ask-7", termMuxNone)
	wantTitleB64 := base64.StdEncoding.EncodeToString([]byte("ask · fix;auth[31m now"))
	wantBodyB64 := base64.StdEncoding.EncodeToString([]byte("Tool approval required: bash;rm"))
	if !strings.Contains(got99, "i=ask-7:d=0:p=title:e=1:f=ask:o=always:u=2;"+wantTitleB64) {
		t.Errorf("OSC 99 title chunk malformed: %q", got99)
	}
	if !strings.Contains(got99, "i=ask-7:d=0:p=body:e=1;"+wantBodyB64) {
		t.Errorf("OSC 99 body chunk malformed: %q", got99)
	}
	if !strings.HasSuffix(got99, "\x1b]99;i=ask-7:d=1;\x07") {
		t.Errorf("OSC 99 finish chunk missing: %q", got99)
	}

	got777 := formatOSC777(n, termMuxTmux)
	if !strings.HasPrefix(got777, "\x1bPtmux;") || !strings.Contains(got777, "777;notify;ask · fix:auth[31m now;Tool approval required: bash:rm") {
		t.Errorf("OSC 777 must sanitize semicolons and wrap for tmux: %q", got777)
	}

	got9 := formatOSC9(desktopNotification{Title: "2;conemu", Body: "done"}, termMuxNone)
	if !strings.HasPrefix(got9, "\x1b]9;ask: 2;conemu") {
		t.Errorf("OSC 9 must guard against ConEmu 9;2; collision: %q", got9)
	}
}

func TestSelectNotifier_AutoAcrossSSHLinuxMacOS(t *testing.T) {
	var seq atomic.Uint64

	t.Run("SSH uses OSC 777 by default and never forks native", func(t *testing.T) {
		var ran bool
		withNotifyStubs(t, "linux",
			map[string]string{"SSH_TTY": "/dev/pts/1", "TERM": "xterm-ghostty"},
			map[string]bool{"notify-send": true},
			func(string, ...string) error { ran = true; return nil },
		)
		nb := selectNotifier(notifyModeAuto, notifyCaps{focusReporting: true}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		raws := collectRawWrites(t, nb.Send(desktopNotification{Title: "ask · repo", Body: "Turn completed"}))
		if ran {
			t.Fatal("SSH must never execute local notify-send")
		}
		if len(raws) != 1 || !strings.Contains(raws[0], "\x1b]777;notify;ask · repo;Turn completed\x07") {
			t.Fatalf("SSH OSC output = %q", raws)
		}
	})

	t.Run("SSH with OSC 99 capability uses OSC 99", func(t *testing.T) {
		withNotifyStubs(t, "linux", map[string]string{"SSH_CONNECTION": "1 2 3 4"}, nil, nil)
		nb := selectNotifier(notifyModeAuto, notifyCaps{osc99: true}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		raws := collectRawWrites(t, nb.Send(desktopNotification{Title: "ask", Body: "Turn completed"}))
		if len(raws) != 1 || !strings.Contains(raws[0], "\x1b]99;") || !strings.Contains(raws[0], "o=unfocused") {
			t.Fatalf("SSH OSC 99 output = %q", raws)
		}
	})

	t.Run("SSH from iTerm2 uses OSC 9", func(t *testing.T) {
		withNotifyStubs(t, "linux", map[string]string{"SSH_TTY": "/dev/pts/2", "TERM_PROGRAM": "iTerm.app"}, nil, nil)
		nb := selectNotifier(notifyModeAuto, notifyCaps{}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		raws := collectRawWrites(t, nb.Send(desktopNotification{Title: "ask · tab", Body: "Turn completed"}))
		if len(raws) != 1 || !strings.HasPrefix(raws[0], "\x1b]9;ask · tab") {
			t.Fatalf("iTerm2 OSC 9 output = %q", raws)
		}
	})

	t.Run("local Linux with focus reporting runs notify-send", func(t *testing.T) {
		var runs []notifyRunRecord
		withNotifyStubs(t, "linux", map[string]string{}, map[string]bool{"notify-send": true},
			func(name string, args ...string) error {
				runs = append(runs, notifyRunRecord{name: name, args: args})
				return nil
			})
		nb := selectNotifier(notifyModeAuto, notifyCaps{focusReporting: true}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		raws := collectRawWrites(t, nb.Send(desktopNotification{Title: "ask · repo", Body: "Turn completed", Urgent: true}))
		if len(raws) != 0 {
			t.Fatalf("successful native notify must not emit duplicate OSC: %q", raws)
		}
		if len(runs) != 1 || runs[0].name != "notify-send" {
			t.Fatalf("runs = %+v, want notify-send", runs)
		}
		joined := strings.Join(runs[0].args, " ")
		if !strings.Contains(joined, "--app-name=ask") || !strings.Contains(joined, "--urgency=critical") {
			t.Errorf("notify-send args = %v", runs[0].args)
		}
	})

	t.Run("local Linux native failure falls back to OSC", func(t *testing.T) {
		withNotifyStubs(t, "linux", map[string]string{}, map[string]bool{"notify-send": true},
			func(string, ...string) error { return errors.New("no dbus") })
		nb := selectNotifier(notifyModeAuto, notifyCaps{focusReporting: true}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		raws := collectRawWrites(t, nb.Send(desktopNotification{Title: "ask", Body: "Turn completed"}))
		if len(raws) != 1 || !strings.Contains(raws[0], "\x1b]777;notify;") {
			t.Fatalf("failed native notify must fall back to OSC; got %q", raws)
		}
	})

	t.Run("local Linux without focus reporting prefers OSC for normal and native for forceShow", func(t *testing.T) {
		var runs []notifyRunRecord
		withNotifyStubs(t, "linux", map[string]string{}, map[string]bool{"notify-send": true},
			func(name string, args ...string) error {
				runs = append(runs, notifyRunRecord{name: name, args: args})
				return nil
			})
		nbNormal := selectNotifier(notifyModeAuto, notifyCaps{focusReporting: false}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		raws := collectRawWrites(t, nbNormal.Send(desktopNotification{Title: "ask", Body: "Turn completed"}))
		if len(runs) != 0 || len(raws) != 1 {
			t.Fatalf("without focus reporting normal notify should use OSC: runs=%v raws=%q", runs, raws)
		}

		nbForce := selectNotifier(notifyModeAuto, notifyCaps{focusReporting: false}, true, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		_ = collectRawWrites(t, nbForce.Send(desktopNotification{Title: "ask", Body: "Answer required", ForceShow: true}))
		if len(runs) != 1 || runs[0].name != "notify-send" {
			t.Fatalf("forceShow background awaiting-input should use notify-send; runs=%+v", runs)
		}
	})

	t.Run("local macOS Ghostty uses OSC while Terminal.app uses osascript", func(t *testing.T) {
		var runs []notifyRunRecord
		withNotifyStubs(t, "darwin", map[string]string{"TERM_PROGRAM": "ghostty"}, map[string]bool{"osascript": true},
			func(name string, args ...string) error {
				runs = append(runs, notifyRunRecord{name: name, args: args})
				return nil
			})
		nbGhostty := selectNotifier(notifyModeAuto, notifyCaps{}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		raws := collectRawWrites(t, nbGhostty.Send(desktopNotification{Title: "ask", Body: "Turn completed"}))
		if len(runs) != 0 || len(raws) != 1 {
			t.Fatalf("macOS Ghostty should use OSC: runs=%v raws=%q", runs, raws)
		}

		withNotifyStubs(t, "darwin", map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, map[string]bool{"osascript": true},
			func(name string, args ...string) error {
				runs = append(runs, notifyRunRecord{name: name, args: args})
				return nil
			})
		nbApple := selectNotifier(notifyModeAuto, notifyCaps{}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		_ = collectRawWrites(t, nbApple.Send(desktopNotification{Title: "ask · app", Body: "Turn completed"}))
		if len(runs) != 1 || runs[0].name != "osascript" {
			t.Fatalf("Apple Terminal should run osascript: runs=%+v", runs)
		}
	})

	t.Run("explicit modes bell and off", func(t *testing.T) {
		withNotifyStubs(t, "linux", map[string]string{}, nil, nil)
		bell := selectNotifier(notifyModeBell, notifyCaps{}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		if raws := collectRawWrites(t, bell.Send(desktopNotification{Title: "ask"})); len(raws) != 1 || raws[0] != "\x07" {
			t.Fatalf("bell = %q, want BEL", raws)
		}
		off := selectNotifier(notifyModeOff, notifyCaps{}, false, notifyGOOS, notifyGetenv, notifyLookPath, notifyRun, &seq)
		if cmd := off.Send(desktopNotification{Title: "ask"}); cmd != nil {
			t.Fatalf("off mode must return nil cmd")
		}
	})
}

func TestAppNotifications_FocusAndBackgroundAwaitingInput(t *testing.T) {
	withNotifyStubs(t, "linux", map[string]string{"SSH_TTY": "/dev/pts/1"}, nil, nil)

	a := testAppWithTwoTabs(t)
	a.active = 0
	a.tabs[0].tabTitle = "main-tab"
	a.tabs[1].tabTitle = "bg-tab"
	a.tabs[0].proc = &providerProc{}
	a.tabs[1].proc = &providerProc{}

	// Confirm focus reporting and OSC 99 capability via terminal responses.
	next, _ := a.Update(tea.ModeReportMsg{Mode: xansi.ModeFocusEvent, Value: xansi.ModeSet})
	a = asApp(t, next)
	next, _ = a.Update(uv.UnknownOscEvent("\x1b]99;i=" + osc99QueryID + ":p=?;p=title,body\x1b\\"))
	a = asApp(t, next)
	if !a.notifyCaps.focusReporting || !a.notifyCaps.osc99 {
		t.Fatalf("caps = %+v, want focusReporting=true osc99=true", a.notifyCaps)
	}

	// While focused: active tab done and background tab done are suppressed.
	next, cmd := a.Update(turnCompleteMsg{proc: a.tabs[0].proc})
	a = asApp(t, next)
	if raws := collectRawWrites(t, cmd); len(raws) != 0 {
		t.Fatalf("active tab done while focused must not notify: %q", raws)
	}
	next, cmd = a.Update(turnCompleteMsg{proc: a.tabs[1].proc})
	a = asApp(t, next)
	if raws := collectRawWrites(t, cmd); len(raws) != 0 {
		t.Fatalf("background tab done while focused must not notify: %q", raws)
	}

	// While focused: active tab approval is suppressed.
	next, cmd = a.Update(approvalRequestMsg{tabID: a.tabs[0].id, toolName: "bash", reply: make(chan approvalReply, 1)})
	a = asApp(t, next)
	if raws := collectRawWrites(t, cmd); len(raws) != 0 {
		t.Fatalf("active tab approval while focused must not notify: %q", raws)
	}

	// While focused: background tab awaiting input MUST notify with o=always.
	next, cmd = a.Update(approvalRequestMsg{tabID: a.tabs[1].id, toolName: "edit", reply: make(chan approvalReply, 1)})
	a = asApp(t, next)
	raws := collectRawWrites(t, cmd)
	if len(raws) != 1 || !strings.Contains(raws[0], "o=always") || !strings.Contains(raws[0], base64.StdEncoding.EncodeToString([]byte("Tool approval required: edit"))) {
		t.Fatalf("background tab approval while focused must notify with o=always: %q", raws)
	}

	// Blur terminal: active tab turn completion notifies with o=unfocused.
	next, _ = a.Update(tea.BlurMsg{})
	a = asApp(t, next)
	next, cmd = a.Update(turnCompleteMsg{proc: a.tabs[0].proc})
	a = asApp(t, next)
	raws = collectRawWrites(t, cmd)
	if len(raws) != 1 || !strings.Contains(raws[0], "o=unfocused") || !strings.Contains(raws[0], base64.StdEncoding.EncodeToString([]byte("Turn completed"))) {
		t.Fatalf("blurred turn completion must notify: %q", raws)
	}

	// Cancelled turn while blurred must NOT notify.
	next, _ = a.Update(providerDoneMsg{proc: a.tabs[0].proc, err: context.Canceled})
	a = asApp(t, next)
	next, cmd = a.Update(turnCompleteMsg{proc: a.tabs[0].proc})
	a = asApp(t, next)
	if raws := collectRawWrites(t, cmd); len(raws) != 0 {
		t.Fatalf("cancelled turn must not notify: %q", raws)
	}

	// Errored turn while blurred notifies with Turn failed and urgent u=2.
	next, _ = a.Update(providerDoneMsg{proc: a.tabs[0].proc, err: errors.New("boom")})
	a = asApp(t, next)
	next, cmd = a.Update(turnCompleteMsg{proc: a.tabs[0].proc})
	a = asApp(t, next)
	raws = collectRawWrites(t, cmd)
	if len(raws) != 1 || !strings.Contains(raws[0], "u=2") || !strings.Contains(raws[0], base64.StdEncoding.EncodeToString([]byte("Turn failed"))) {
		t.Fatalf("failed turn while blurred must notify with Turn failed: %q", raws)
	}

	// Mode off suppresses everything, including background awaiting input.
	next, _ = a.Update(notifyModeChangedMsg{mode: notifyModeOff})
	a = asApp(t, next)
	next, cmd = a.Update(askToolRequestMsg{
		tabID:     a.tabs[1].id,
		questions: []question{{kind: qPickOne, prompt: "pick", options: []string{"a"}}},
		reply:     make(chan askReply, 1),
	})
	a = asApp(t, next)
	if raws := collectRawWrites(t, cmd); len(raws) != 0 {
		t.Fatalf("notifyModeOff must suppress notifications: %q", raws)
	}
}

func TestAppNotifications_FinalizedPlanAndWorkflowCompletion(t *testing.T) {
	withNotifyStubs(t, "linux", map[string]string{"SSH_TTY": "/dev/pts/1"}, nil, nil)

	a := testAppWithTwoTabs(t)
	a.active = 0
	a.tabs[1].tabTitle = "planner"
	next, _ := a.Update(tea.FocusMsg{})
	a = asApp(t, next)

	// Background finalized plan notifies even while focused.
	next, cmd := a.Update(finalizedPlanRequestMsg{
		tabID: a.tabs[1].id,
		plan:  "step 1",
		reply: make(chan finalizedPlanReply, 1),
	})
	a = asApp(t, next)
	raws := collectRawWrites(t, cmd)
	if len(raws) != 1 || !strings.Contains(raws[0], "Plan prepared for review") {
		t.Fatalf("background finalized plan must notify: %q", raws)
	}
	if !a.tabs[1].needsUserInput() {
		t.Error("finalized plan modal must report needsUserInput() = true")
	}

	// Headless workflow tab auto-denies approval without notifying, and notifies on WorkflowDoneMsg when unfocused.
	a.tabs[0].workflowRun = &workflowRunState{Workflow: workflowDef{Name: "ship"}}
	next, _ = a.Update(tea.BlurMsg{})
	a = asApp(t, next)
	reply := make(chan approvalReply, 1)
	next, cmd = a.Update(approvalRequestMsg{tabID: a.tabs[0].id, toolName: "bash", reply: reply})
	a = asApp(t, next)
	if raws := collectRawWrites(t, cmd); len(raws) != 0 {
		t.Fatalf("headless workflow auto-denied approval must not notify: %q", raws)
	}

	next, cmd = a.Update(WorkflowDoneMsg{TabID: a.tabs[0].id, Description: "done"})
	a = asApp(t, next)
	raws = collectRawWrites(t, cmd)
	if len(raws) != 1 || !strings.Contains(raws[0], "Workflow completed: ship") {
		t.Fatalf("WorkflowDoneMsg must notify: %q", raws)
	}
}

func TestAppNotifications_WatcherApprovalAndConfigChoice(t *testing.T) {
	isolateHome(t)
	withNotifyStubs(t, "linux", map[string]string{"SSH_TTY": "/dev/pts/1"}, nil, nil)

	h := useWatcherHub(t)
	h.mu.Lock()
	h.live["w-deploys"] = &watcherLive{id: "w-deploys", name: "deploys", tabID: -42, cancel: func() {}}
	h.mu.Unlock()

	a := testAppWithTwoTabs(t)
	a.active = 0
	next, _ := a.Update(tea.FocusMsg{})
	a = asApp(t, next)

	// Focused on chat screen: parked watcher approval notifies as background awaiting input.
	next, cmd := a.Update(approvalRequestMsg{tabID: -42, toolName: "bash", reply: make(chan approvalReply, 1)})
	a = asApp(t, next)
	raws := collectRawWrites(t, cmd)
	if len(raws) != 1 || !strings.Contains(raws[0], "ask · watcher deploys") || !strings.Contains(raws[0], "Tool approval required: bash") {
		t.Fatalf("watcher approval must notify while on chat screen: %q", raws)
	}

	// Focused on /watchers screen: watcher approval is suppressed while terminal is focused.
	a.tabs[0].screen = screenWatchers
	next, cmd = a.Update(approvalRequestMsg{tabID: -42, toolName: "bash", reply: make(chan approvalReply, 1)})
	a = asApp(t, next)
	if raws := collectRawWrites(t, cmd); len(raws) != 0 {
		t.Fatalf("watcher approval while focused on /watchers must be suppressed: %q", raws)
	}

	// /config → Session → Notifications persists to ask.json and emits notifyModeChangedMsg.
	cfg, _ := loadConfig()
	sec := a.tabs[0].configSessionSection(cfg)
	var notifRow configRow
	found := false
	for _, r := range sec.rows {
		if r.id == "notifications" {
			notifRow = r
			found = true
			break
		}
	}
	if !found {
		t.Fatal("notifications row missing from /config Session section")
	}
	_, cmd = a.tabs[0].setConfigChoice(notifRow, 4) // "off"
	msgs := drainBatch(t, cmd)
	gotChanged := false
	for _, msg := range msgs {
		if ch, ok := msg.(notifyModeChangedMsg); ok && ch.mode == notifyModeOff {
			gotChanged = true
		}
	}
	if !gotChanged {
		t.Fatalf("setConfigChoice(notifications→off) did not emit notifyModeChangedMsg{off}; got %+v", msgs)
	}
	reloaded, err := loadConfig()
	if err != nil || reloaded.UI.Notifications != "off" {
		t.Fatalf("reloaded UI.Notifications = %q (err=%v), want off", reloaded.UI.Notifications, err)
	}
}
