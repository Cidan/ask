package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"
)

type termMux int

const (
	termMuxNone termMux = iota
	termMuxTmux
	termMuxScreen
)

func detectTermMux(getenv func(string) string) termMux {
	if getenv("TMUX") != "" {
		return termMuxTmux
	}
	term := strings.ToLower(getenv("TERM"))
	if strings.HasPrefix(term, "tmux") {
		return termMuxTmux
	}
	if getenv("STY") != "" || strings.HasPrefix(term, "screen") {
		return termMuxScreen
	}
	return termMuxNone
}

func wrapTermMux(seq string, mux termMux) string {
	switch mux {
	case termMuxTmux:
		return xansi.TmuxPassthrough(seq)
	case termMuxScreen:
		return xansi.ScreenPassthrough(seq, 768)
	default:
		return seq
	}
}

func envOverSSH(getenv func(string) string) bool {
	return getenv("SSH_TTY") != "" ||
		getenv("SSH_CONNECTION") != "" ||
		getenv("SSH_CLIENT") != ""
}

type notifyMode string

const (
	notifyModeAuto   notifyMode = "auto"
	notifyModeNative notifyMode = "native"
	notifyModeOSC    notifyMode = "osc"
	notifyModeBell   notifyMode = "bell"
	notifyModeOff    notifyMode = "off"
)

func parseNotifyMode(s string) notifyMode {
	switch notifyMode(strings.ToLower(strings.TrimSpace(s))) {
	case notifyModeNative:
		return notifyModeNative
	case notifyModeOSC:
		return notifyModeOSC
	case notifyModeBell:
		return notifyModeBell
	case notifyModeOff:
		return notifyModeOff
	default:
		return notifyModeAuto
	}
}

type notifyKind int

const (
	notifyDone notifyKind = iota
	notifyAwaitingInput
)

type desktopNotification struct {
	Title     string
	Body      string
	Urgent    bool
	ForceShow bool
}

type notifyCaps struct {
	focusReporting bool
	osc99          bool
}

type notifyModeChangedMsg struct {
	mode notifyMode
}

type notifier interface {
	Send(n desktopNotification) tea.Cmd
}

var (
	notifyGOOS     = runtime.GOOS
	notifyGetenv   = os.Getenv
	notifyLookPath = exec.LookPath
	notifyRun      = func(name string, args ...string) error {
		return exec.Command(name, args...).Run()
	}
)

const osc99QueryID = "ask-osc99-query"

func osc99QuerySequence(mux termMux) string {
	return wrapTermMux(xansi.DesktopNotification("", "i="+osc99QueryID, "p=?"), mux)
}

// notifyProbeCmd queries the terminal for focus-event mode support (DECRQM
// 1004) and Kitty OSC 99 notification support. Focus mode is queried directly
// (multiplexers answer for themselves), while OSC 99 is wrapped in multiplexer
// passthrough when inside tmux or screen.
func notifyProbeCmd() tea.Cmd {
	mux := detectTermMux(notifyGetenv)
	return tea.Raw(xansi.RequestModeFocusEvent + osc99QuerySequence(mux))
}

func detectOSC99Support(seq string) bool {
	var ok bool
	p := xansi.NewParser()
	p.SetHandler(xansi.Handler{
		HandleOsc: func(cmd int, data []byte) {
			if cmd != 99 {
				return
			}
			response := strings.TrimPrefix(string(data), "99;")
			metadata, payload, found := strings.Cut(response, ";")
			if !found {
				return
			}
			var hasID, hasQuery bool
			for field := range strings.SplitSeq(metadata, ":") {
				hasID = hasID || field == "i="+osc99QueryID
				hasQuery = hasQuery || field == "p=?"
			}
			if !hasID || !hasQuery {
				return
			}
			ok = isOSC99TitleCapable(payload)
		},
	})
	for i := range len(seq) {
		p.Advance(seq[i])
	}
	return ok
}

func isOSC99TitleCapable(payload string) bool {
	for field := range strings.SplitSeq(payload, ":") {
		key, value, found := strings.Cut(field, "=")
		if !found || key != "p" {
			continue
		}
		for item := range strings.SplitSeq(value, ",") {
			if item == "title" {
				return true
			}
		}
	}
	return false
}

type oscNotifyProto int

const (
	oscNotify777 oscNotifyProto = iota
	oscNotify99
	oscNotify9
)

func isITerm2(getenv func(string) string) bool {
	return getenv("TERM_PROGRAM") == "iTerm.app" || getenv("LC_TERMINAL") == "iTerm2"
}

func isMacOSOSCTerminal(getenv func(string) string) bool {
	if isITerm2(getenv) || getenv("KITTY_WINDOW_ID") != "" || getenv("GHOSTTY_RESOURCES_DIR") != "" {
		return true
	}
	term := strings.ToLower(getenv("TERM"))
	prog := strings.ToLower(getenv("TERM_PROGRAM"))
	for _, name := range []string{"ghostty", "kitty", "wezterm", "iterm"} {
		if strings.Contains(term, name) || strings.Contains(prog, name) {
			return true
		}
	}
	return false
}

func pickOSCNotifyProto(caps notifyCaps, getenv func(string) string) oscNotifyProto {
	if caps.osc99 {
		return oscNotify99
	}
	if isITerm2(getenv) {
		return oscNotify9
	}
	return oscNotify777
}

func sanitizeOSCText(s string, maxBytes int) string {
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	prevSpace := true
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || r == ' ':
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			continue
		default:
			b.WriteRune(r)
			prevSpace = false
		}
	}
	out := strings.TrimSpace(b.String())
	if maxBytes > 0 && len(out) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = strings.TrimSpace(out[:cut])
	}
	return out
}

func formatOSC99(n desktopNotification, id string, mux termMux) string {
	title := sanitizeOSCText(n.Title, 256)
	body := sanitizeOSCText(n.Body, 512)
	if title == "" {
		title = "ask"
	}
	occasion := "unfocused"
	if n.ForceShow {
		occasion = "always"
	}
	urgency := "1"
	if n.Urgent {
		urgency = "2"
	}
	var sb strings.Builder
	titlePayload := base64.StdEncoding.EncodeToString([]byte(title))
	sb.WriteString(wrapTermMux(xansi.DesktopNotification(
		titlePayload,
		"i="+id, "d=0", "p=title", "e=1", "f=ask", "o="+occasion, "u="+urgency,
	), mux))
	if body != "" {
		bodyPayload := base64.StdEncoding.EncodeToString([]byte(body))
		sb.WriteString(wrapTermMux(xansi.DesktopNotification(
			bodyPayload,
			"i="+id, "d=0", "p=body", "e=1",
		), mux))
	}
	sb.WriteString(wrapTermMux(xansi.DesktopNotification("", "i="+id, "d=1"), mux))
	return sb.String()
}

func formatOSC777(n desktopNotification, mux termMux) string {
	title := strings.ReplaceAll(sanitizeOSCText(n.Title, 256), ";", ":")
	body := strings.ReplaceAll(sanitizeOSCText(n.Body, 512), ";", ":")
	if title == "" {
		title = "ask"
	}
	return wrapTermMux(xansi.URxvtExt("notify", title, body), mux)
}

func formatOSC9(n desktopNotification, mux termMux) string {
	title := sanitizeOSCText(n.Title, 256)
	body := sanitizeOSCText(n.Body, 512)
	msg := title
	switch {
	case msg == "" && body == "":
		msg = "ask"
	case msg == "":
		msg = "ask: " + body
	case body != "":
		msg = msg + " — " + body
	}
	// Prefix with "ask: " if the text could otherwise collide with ConEmu OSC 9
	// subcommands (9;1..9;4, 9;10..9;12).
	if !strings.HasPrefix(strings.ToLower(msg), "ask") {
		msg = "ask: " + msg
	}
	return wrapTermMux(xansi.Notify(msg), mux)
}

type oscNotifier struct {
	proto oscNotifyProto
	mux   termMux
	seq   *atomic.Uint64
}

func newOSCNotifier(caps notifyCaps, getenv func(string) string, seq *atomic.Uint64) *oscNotifier {
	return &oscNotifier{
		proto: pickOSCNotifyProto(caps, getenv),
		mux:   detectTermMux(getenv),
		seq:   seq,
	}
}

func (o *oscNotifier) format(n desktopNotification) string {
	switch o.proto {
	case oscNotify99:
		var num uint64 = 1
		if o.seq != nil {
			num = o.seq.Add(1)
		}
		return formatOSC99(n, fmt.Sprintf("ask-%d", num), o.mux)
	case oscNotify9:
		return formatOSC9(n, o.mux)
	default:
		return formatOSC777(n, o.mux)
	}
}

func (o *oscNotifier) Send(n desktopNotification) tea.Cmd {
	seq := o.format(n)
	debugLog("notify osc proto=%d mux=%d force=%v title=%q body=%q", o.proto, o.mux, n.ForceShow, n.Title, n.Body)
	return tea.Raw(seq)
}

func nativeNotifyAvailable(goos string, lookPath func(string) (string, error)) bool {
	switch goos {
	case "linux":
		_, err := lookPath("notify-send")
		return err == nil
	case "darwin":
		if _, err := lookPath("terminal-notifier"); err == nil {
			return true
		}
		_, err := lookPath("osascript")
		return err == nil
	default:
		return false
	}
}

func runNativeNotification(goos string, lookPath func(string) (string, error), run func(string, ...string) error, n desktopNotification) error {
	title := sanitizeOSCText(n.Title, 256)
	body := sanitizeOSCText(n.Body, 512)
	if title == "" {
		title = "ask"
	}
	switch goos {
	case "linux":
		if _, err := lookPath("notify-send"); err != nil {
			return err
		}
		urgency := "normal"
		if n.Urgent {
			urgency = "critical"
		}
		return run("notify-send", "--app-name=ask", "--urgency="+urgency, "--", title, body)
	case "darwin":
		if _, err := lookPath("terminal-notifier"); err == nil {
			return run("terminal-notifier", "-title", title, "-message", body)
		}
		if _, err := lookPath("osascript"); err != nil {
			return err
		}
		const script = "on run argv\ndisplay notification (item 2 of argv) with title (item 1 of argv)\nend run"
		return run("osascript", "-e", script, title, body)
	default:
		return fmt.Errorf("native notifications unsupported on %s", goos)
	}
}

type nativeNotifier struct {
	goos     string
	lookPath func(string) (string, error)
	run      func(string, ...string) error
	fallback *oscNotifier
}

func (b *nativeNotifier) Send(n desktopNotification) tea.Cmd {
	debugLog("notify native goos=%s urgent=%v title=%q body=%q", b.goos, n.Urgent, n.Title, n.Body)
	return func() tea.Msg {
		if err := runNativeNotification(b.goos, b.lookPath, b.run, n); err != nil {
			debugLog("notify native failed (%v); falling back to OSC", err)
			if b.fallback != nil {
				return tea.RawMsg{Msg: b.fallback.format(n)}
			}
		}
		return nil
	}
}

type bellNotifier struct{}

func (bellNotifier) Send(n desktopNotification) tea.Cmd {
	debugLog("notify bell title=%q body=%q", n.Title, n.Body)
	return tea.Raw("\x07")
}

type noopNotifier struct{}

func (noopNotifier) Send(desktopNotification) tea.Cmd { return nil }

func selectNotifier(
	mode notifyMode,
	caps notifyCaps,
	forceShow bool,
	goos string,
	getenv func(string) string,
	lookPath func(string) (string, error),
	run func(string, ...string) error,
	seq *atomic.Uint64,
) notifier {
	osc := newOSCNotifier(caps, getenv, seq)
	makeNative := func() notifier {
		return &nativeNotifier{
			goos:     goos,
			lookPath: lookPath,
			run:      run,
			fallback: osc,
		}
	}
	switch mode {
	case notifyModeOff:
		return noopNotifier{}
	case notifyModeBell:
		return bellNotifier{}
	case notifyModeOSC:
		return osc
	case notifyModeNative:
		if nativeNotifyAvailable(goos, lookPath) {
			return makeNative()
		}
		return osc
	default: // notifyModeAuto
		if envOverSSH(getenv) {
			return osc
		}
		if goos == "darwin" {
			if caps.osc99 || isMacOSOSCTerminal(getenv) {
				return osc
			}
			if nativeNotifyAvailable(goos, lookPath) {
				return makeNative()
			}
			return osc
		}
		// Locally on Linux/Unix, use native OS notifications when focus
		// reporting is confirmed active or when the notification must show
		// regardless of focus (background tab awaiting input); otherwise prefer
		// OSC so the terminal emulator enforces focus suppression itself.
		if (caps.focusReporting || forceShow) && nativeNotifyAvailable(goos, lookPath) {
			return makeNative()
		}
		return osc
	}
}

func notificationTitle(tabTitle string) string {
	tabTitle = strings.TrimSpace(tabTitle)
	if tabTitle == "" {
		return "ask"
	}
	return "ask · " + tabTitle
}

func watcherNotificationTitle(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "ask · watcher"
	}
	return "ask · watcher " + name
}
