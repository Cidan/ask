package main

// Sub-agents. Every task call starts a session of its own — an agentSession
// like a tab's — addressed by a label unique within its parent session. The
// parent session's subagentRegistry owns them: it starts and resumes their
// sessions, tracks each one's runs (a run is the turns from the message that
// woke it until it went idle again; the last turn's answer is the run's
// report), carries messages between the user, the parent agent, and the
// sub-agents, and saves the set beside the parent's transcript so /resume
// restores it.
//
// A sub-agent session is Background (no memory extraction, no deslop) and
// emits nothing to the program itself: everything it emits goes through
// subagent.observe, which folds it into the sub-agent's state and hands it to
// the parent session's tab inside a subagentMsg.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/Cidan/ask/pkg/engine"
	"github.com/Cidan/ask/pkg/tools"
)

type subagentState string

const (
	subagentRunning  subagentState = "running"
	subagentFinished subagentState = "finished"
	subagentFailed   subagentState = "failed"
	subagentStopped  subagentState = "stopped"
	// subagentInterrupted is a run that was going when its parent session
	// closed; a resumed parent finds it so.
	subagentInterrupted subagentState = "interrupted"
)

// subagentParentLabel addresses the parent agent in agent_send.
const subagentParentLabel = "parent"

// subagentMaxLabel bounds a label's length.
const subagentMaxLabel = 24

// subagentInfo is one sub-agent's state as the tab shows it.
type subagentInfo struct {
	label       string
	agent       string
	description string
	prompt      string
	provider    string
	model       string
	effort      string
	sessionID   string
	state       subagentState
	started     time.Time
	ended       time.Time
	calls       int
	lastCall    string
	activity    string
}

func (i subagentInfo) running() bool { return i.state == subagentRunning }

// subagentMsg carries one sub-agent's state to its parent session's tab and,
// when inner is set, one message of the sub-agent session's own stream.
// sessProc is the sub-agent session's proc, which its stream is tagged with.
type subagentMsg struct {
	info     subagentInfo
	inner    tea.Msg
	sessProc *providerProc
	tabID    int
	proc     *providerProc
}

// subagentNoteMsg is a line the parent tab shows about its sub-agents: a
// message one of them sent to another, or to the parent agent.
type subagentNoteMsg struct {
	text  string
	tabID int
	proc  *providerProc
}

// subagentSpec is what starting a sub-agent needs.
type subagentSpec struct {
	label       string
	description string
	prompt      string
	def         *subagentDef
	provider    string
	model       string
	effort      string
	// inline marks the first run as waited on by a foreground task call,
	// which takes its outcome instead of a report.
	inline bool
}

// subagent is one sub-agent of a parent session.
type subagent struct {
	reg         *subagentRegistry
	label       string
	agentName   string
	description string
	prompt      string
	provider    string
	effort      string

	mu        sync.Mutex
	model     string
	sessionID string
	sess      *agentSession
	state     subagentState
	gen       uint64
	started   time.Time
	ended     time.Time
	report    string
	failure   string
	// lastOutput is a stopped or interrupted run's last model message: it
	// owes no report, but this says how far it got.
	lastOutput string
	delivered  bool
	inline     bool
	stopping   bool
	// queued counts turns handed to the session's send channel that it has
	// not taken yet; a run cannot settle while one waits.
	queued     int
	calls      int
	lastCall   string
	activity   string
	lastText   string
	lastErr    string
	done       chan struct{}
	doneClosed bool
}

// subagentRegistry is a parent session's sub-agents.
type subagentRegistry struct {
	parent *agentSession

	mu      sync.Mutex
	agents  []*subagent
	notices []string
	// inbox is closed when a sub-agent messages the parent agent, so a
	// parent waiting in agent_status returns to read it; replaced once read.
	inbox chan struct{}
}

func newSubagentRegistry(parent *agentSession) *subagentRegistry {
	return &subagentRegistry{parent: parent, inbox: make(chan struct{})}
}

// subagentLabel turns what the model called a sub-agent (or, without that,
// its description or prompt) into a label: up to three lowercase words of
// letters and digits joined by hyphens.
func subagentLabel(label, description, prompt string) string {
	src := label
	if strings.TrimSpace(src) == "" {
		src = description
	}
	if strings.TrimSpace(src) == "" {
		src = prompt
	}
	words := strings.FieldsFunc(strings.ToLower(src), func(r rune) bool {
		return !(r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)))
	})
	if len(words) > 3 {
		words = words[:3]
	}
	out := strings.Join(words, "-")
	if len(out) > subagentMaxLabel {
		out = strings.TrimRight(out[:subagentMaxLabel], "-")
	}
	switch out {
	case "":
		return "agent"
	case subagentParentLabel, "user":
		return out + "-agent"
	}
	return out
}

func (r *subagentRegistry) get(label string) *subagent {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.agents {
		if a.label == label {
			return a
		}
	}
	return nil
}

func (r *subagentRegistry) list() []*subagent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*subagent(nil), r.agents...)
}

func (r *subagentRegistry) labels() []string {
	var out []string
	for _, a := range r.list() {
		out = append(out, a.label)
	}
	return out
}

// add registers a under a label unique in the registry.
func (r *subagentRegistry) add(a *subagent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	base := a.label
	for n := 2; ; n++ {
		taken := false
		for _, o := range r.agents {
			if o.label == a.label {
				taken = true
				break
			}
		}
		if !taken {
			break
		}
		a.label = fmt.Sprintf("%s-%d", base, n)
	}
	r.agents = append(r.agents, a)
}

func (r *subagentRegistry) remove(a *subagent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, o := range r.agents {
		if o == a {
			r.agents = append(r.agents[:i], r.agents[i+1:]...)
			return
		}
	}
}

// start registers a sub-agent, starts its session, and hands it the prompt
// as its first run.
func (r *subagentRegistry) start(spec subagentSpec) (*subagent, error) {
	a := &subagent{
		reg:         r,
		label:       subagentLabel(spec.label, spec.description, spec.prompt),
		description: strings.TrimSpace(spec.description),
		prompt:      spec.prompt,
		provider:    spec.provider,
		model:       spec.model,
		effort:      spec.effort,
	}
	if spec.def != nil {
		a.agentName = spec.def.Name
	}
	if a.description == "" {
		a.description = clipText(firstLineOf(spec.prompt), 80)
	}
	r.add(a)
	sess, err := r.startSession(a, spec.def, "")
	if err != nil {
		r.remove(a)
		return nil, err
	}
	a.mu.Lock()
	a.sess = sess
	a.model = sess.modelID
	a.sessionID = sess.sessionID
	a.claimLocked()
	a.inline = spec.inline
	a.queued++
	a.mu.Unlock()
	r.save()
	r.notify(a, nil)
	if err := sess.queueTurn(spec.prompt); err != nil {
		a.settleWith(subagentFailed, "", err.Error())
		return a, err
	}
	return a, nil
}

// startSession starts a's session: a new one, or with resumeID the stored
// one, which keeps the sub-agent's whole conversation.
func (r *subagentRegistry) startSession(a *subagent, def *subagentDef, resumeID string) (*agentSession, error) {
	p := r.parent
	prov := providerByID(a.provider)
	if prov == nil {
		return nil, errors.New("no provider registered")
	}
	args := ProviderSessionArgs{
		Cwd:                p.args.Cwd,
		TabID:              p.args.TabID,
		Model:              a.model,
		Effort:             cmp.Or(a.effort, p.args.Effort),
		SkipAllPermissions: true,
		AddedDirs:          p.args.AddedDirs,
		Background:         true,
		Agent:              def,
		Subagent:           a,
	}
	if resumeID != "" {
		args.SessionID = resumeID
	} else {
		args.NewSessionID = newUUIDv4()
	}
	proc, _, err := prov.StartSession(args)
	if err != nil {
		return nil, err
	}
	sess, ok := proc.payload.(*agentSession)
	if !ok {
		proc.kill()
		return nil, errors.New("sub-agent session is not an agent session")
	}
	return sess, nil
}

// claimLocked starts a new run: its report, tool calls, and activity are its
// own. Caller holds a.mu.
func (a *subagent) claimLocked() {
	a.gen++
	a.state = subagentRunning
	a.started = time.Now()
	a.ended = time.Time{}
	a.report, a.failure, a.lastOutput = "", "", ""
	a.lastText, a.lastErr = "", ""
	a.calls, a.lastCall, a.activity = 0, "", ""
	a.delivered = false
	a.inline = false
	a.stopping = false
	a.done = make(chan struct{})
	a.doneClosed = false
}

// deliver hands a the message: it steers the run that is going, or starts
// a run of its own, resuming the stored session when none is live.
func (a *subagent) deliver(text string, files []engine.FilePart) error {
	a.mu.Lock()
	sess := a.sess
	if sess != nil && sess.gate.Steer(engine.TurnInput{Text: text, Files: files}) {
		a.mu.Unlock()
		return nil
	}
	if a.state != subagentRunning {
		a.claimLocked()
	}
	a.queued++
	a.mu.Unlock()
	if sess == nil {
		var def *subagentDef
		if a.agentName != "" {
			for _, d := range discoverSubagents(a.reg.parent.args.Cwd) {
				if d.Name == a.agentName {
					dd := d
					def = &dd
					break
				}
			}
		}
		started, err := a.reg.startSession(a, def, a.sessionID)
		if err != nil {
			a.mu.Lock()
			a.queued--
			a.mu.Unlock()
			a.settleWith(subagentFailed, "", "could not resume the sub-agent's session: "+err.Error())
			return err
		}
		a.mu.Lock()
		a.sess = started
		a.mu.Unlock()
		sess = started
	}
	a.reg.save()
	a.reg.notify(a, nil)
	return sess.queueTurn(text, files)
}

// turnTaken records that the session took one queued turn, and reports
// whether to run it: a run being stopped runs no more turns.
func (a *subagent) turnTaken() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.queued > 0 {
		a.queued--
	}
	return !a.stopping
}

// stoppingRun reports whether the current run is being stopped, so a turn
// that begins after the stop interrupts itself.
func (a *subagent) stoppingRun() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopping
}

// turnsSettled ends the run once the session has no turn left to take: the
// last model message of its last turn becomes the report.
func (a *subagent) turnsSettled() {
	a.mu.Lock()
	if a.queued > 0 || a.state != subagentRunning {
		a.mu.Unlock()
		return
	}
	state := subagentFinished
	switch {
	case a.stopping:
		state = subagentStopped
	case a.lastErr != "":
		state = subagentFailed
	case strings.TrimSpace(a.lastText) == "":
		state = subagentFailed
		a.lastErr = "the sub-agent returned no report"
	}
	text, failure := a.lastText, a.lastErr
	a.mu.Unlock()
	a.settleWith(state, text, failure)
}

// settleWith ends the current run in state. A run nobody waits on wakes the
// parent session so its report reaches the model; a stopped or interrupted
// one has none — what it said last is kept as its last output.
func (a *subagent) settleWith(state subagentState, report, failure string) {
	a.mu.Lock()
	if a.state != subagentRunning {
		a.mu.Unlock()
		return
	}
	a.state = state
	a.ended = time.Now()
	a.report = strings.TrimSpace(report)
	a.failure = failure
	a.stopping = false
	if state == subagentStopped || state == subagentInterrupted {
		a.lastOutput = strings.TrimSpace(nonEmpty(a.report, a.lastText))
		a.report = ""
		a.delivered = true
	}
	wake := !a.inline && !a.delivered
	if a.done != nil && !a.doneClosed {
		close(a.done)
		a.doneClosed = true
	}
	a.mu.Unlock()
	a.reg.save()
	a.reg.notify(a, nil)
	if wake && a.reg.parent != nil {
		a.reg.parent.agentFinished()
	}
}

// stop interrupts a's run; the run settles as stopped once its session has
// unwound (a turn still queued is skipped, one about to begin interrupts
// itself). It reports false when a is not running.
func (a *subagent) stop() bool {
	a.mu.Lock()
	if a.state != subagentRunning {
		a.mu.Unlock()
		return false
	}
	a.stopping = true
	sess := a.sess
	a.mu.Unlock()
	if sess == nil {
		a.settleWith(subagentStopped, "", "")
		return true
	}
	sess.interruptTurn()
	return true
}

// detach hands run gen, which a foreground task call was waiting on, to
// the report path. It reports false when the run already settled, in which
// case the caller takes its outcome.
func (a *subagent) detach(gen uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if gen != a.gen || a.state != subagentRunning {
		return false
	}
	a.inline = false
	return true
}

// runDone is the current run's generation and the channel that closes when
// it settles.
func (a *subagent) runDone() (uint64, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.done == nil {
		ch := make(chan struct{})
		close(ch)
		return a.gen, ch
	}
	return a.gen, a.done
}

// outcome is the latest run's state, report, and failure, marking the
// report delivered when the run has settled — and saving that, so a resumed
// parent is not handed it again.
func (a *subagent) outcome() (subagentState, string, string) {
	a.mu.Lock()
	taken := a.state != subagentRunning && !a.delivered
	if a.state != subagentRunning {
		a.delivered = true
	}
	state, report, failure := a.state, a.report, a.failure
	a.mu.Unlock()
	if taken {
		a.reg.save()
	}
	return state, report, failure
}

func (a *subagent) info() subagentInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	return subagentInfo{
		label:       a.label,
		agent:       a.agentName,
		description: a.description,
		prompt:      a.prompt,
		provider:    a.provider,
		model:       a.model,
		effort:      a.effort,
		sessionID:   a.sessionID,
		state:       a.state,
		started:     a.started,
		ended:       a.ended,
		calls:       a.calls,
		lastCall:    a.lastCall,
		activity:    a.activity,
	}
}

func (a *subagent) proc() *providerProc {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sess == nil {
		return nil
	}
	return a.sess.proc
}

// observe folds one message of a's session stream into its state, rolls
// its spend up to the parent session, and hands the message to the
// parent's tab.
func (a *subagent) observe(msg tea.Msg) {
	a.mu.Lock()
	switch m := msg.(type) {
	case toolCallMsg:
		if !m.nested {
			a.calls++
			a.lastCall = nonEmpty(toolCallPhrase(m.input), m.name)
			a.activity = a.lastCall
		}
	case streamStatusMsg:
		if m.status != "" {
			a.activity = m.status
		}
	case todoUpdatedMsg:
		for _, t := range m.todos {
			if t.Status == "in_progress" {
				a.activity = nonEmpty(t.ActiveForm, t.Content)
			}
		}
	case providerDoneMsg:
		a.lastText = m.res.Final
		a.lastErr = ""
		switch {
		case m.err != nil:
			a.lastErr = m.err.Error()
		case m.res.IsError:
			a.lastErr = nonEmpty(m.res.Result, "the sub-agent's turn failed")
		}
	}
	a.mu.Unlock()
	if u, ok := msg.(usageMsg); ok && a.reg.parent != nil && (u.usage.InputTokens > 0 || u.usage.CostKnown()) {
		a.reg.parent.recordSpend(spendSubagent, u.usage)
	}
	a.reg.notify(a, msg)
}

// notify hands the parent's tab a's state, with inner when set.
func (r *subagentRegistry) notify(a *subagent, inner tea.Msg) {
	if r.parent == nil {
		return
	}
	r.parent.emit(subagentMsg{info: a.info(), inner: inner, sessProc: a.proc()})
}

// note shows the parent's tab a line about its sub-agents.
func (r *subagentRegistry) note(text string) {
	if r.parent != nil {
		r.parent.emit(subagentNoteMsg{text: text})
	}
}

// Message framings: who a message is from, as the recipient reads it.
func subagentFromParent(text string) string {
	return "Message from the parent agent:\n\n" + text
}

func subagentFromSibling(from, text string) string {
	return "Message from sub-agent " + from + ":\n\n" + text
}

func subagentFromUser(text string) string {
	return "Message from the user (sent to you directly):\n\n" + text
}

// send delivers text from from — the parent agent ("" or
// subagentParentLabel) or a sub-agent's label — to the sub-agent to, or to
// the parent agent when to is subagentParentLabel.
func (r *subagentRegistry) send(from, to, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("message is required")
	}
	fromParent := from == "" || from == subagentParentLabel
	if to == subagentParentLabel {
		if fromParent {
			return errors.New("the parent agent cannot message itself")
		}
		r.deliverToParent(from, text)
		return nil
	}
	a := r.get(to)
	if a == nil {
		return fmt.Errorf("no sub-agent %q — agent_status lists them", to)
	}
	if !fromParent && from == to {
		return errors.New("a sub-agent cannot message itself")
	}
	if fromParent {
		if err := a.deliver(subagentFromParent(text), nil); err != nil {
			return err
		}
		r.notify(a, subagentInboundMsg{from: "the parent agent", text: text})
		return nil
	}
	r.note(from + " → " + to + ": " + clipText(firstLineOf(text), 120))
	if err := a.deliver(subagentFromSibling(from, text), nil); err != nil {
		return err
	}
	r.notify(a, subagentInboundMsg{from: "sub-agent " + from, text: text})
	return nil
}

// deliverToParent hands the parent agent a sub-agent's message: its next
// model call takes it when a turn is going, else it runs as a turn.
func (r *subagentRegistry) deliverToParent(from, text string) {
	p := r.parent
	framed := subagentFromSibling(from, text)
	r.note(from + " → parent: " + clipText(firstLineOf(text), 120))
	if !p.gate.Inject(engine.TurnInput{Text: framed}) {
		if err := p.queueTurn(framed); err != nil {
			debugLog("sub-agent %s message to a closed parent: %v", from, err)
		}
	}
	r.mu.Lock()
	close(r.inbox)
	r.inbox = make(chan struct{})
	r.mu.Unlock()
}

// inboxSignal is closed when the next message for the parent agent arrives.
func (r *subagentRegistry) inboxSignal() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inbox
}

// userSend delivers the user's own message to a sub-agent, and tells the
// parent agent at its next model call.
func (r *subagentRegistry) userSend(label, text string, files []engine.FilePart) error {
	a := r.get(label)
	if a == nil {
		return fmt.Errorf("no sub-agent %q", label)
	}
	notice := fmt.Sprintf("The user wrote to your sub-agent %s directly: %q. Its next report accounts for it.", label, clipText(strings.TrimSpace(text), 400))
	r.mu.Lock()
	r.notices = append(r.notices, notice)
	r.mu.Unlock()
	if err := a.deliver(subagentFromUser(text), files); err != nil {
		r.mu.Lock()
		for i, n := range r.notices {
			if n == notice {
				r.notices = append(r.notices[:i], r.notices[i+1:]...)
				break
			}
		}
		r.mu.Unlock()
		return err
	}
	return nil
}

// takeNotices hands over what the parent agent has to be told.
func (r *subagentRegistry) takeNotices() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.notices
	r.notices = nil
	return out
}

// undelivered is the sub-agents whose latest report the parent agent does
// not have yet — still running, or settled but never read — oldest first.
func (r *subagentRegistry) undelivered() []*subagent {
	var out []*subagent
	for _, a := range r.list() {
		a.mu.Lock()
		owed := a.gen > 0 && !a.delivered && !a.inline
		a.mu.Unlock()
		if owed {
			out = append(out, a)
		}
	}
	return out
}

// allSettled reports whether none of agents is running.
func allSettled(agents []*subagent) bool {
	for _, a := range agents {
		a.mu.Lock()
		running := a.state == subagentRunning
		a.mu.Unlock()
		if running {
			return false
		}
	}
	return true
}

// settledSignal closes once every agent's current run has settled.
func settledSignal(agents []*subagent, stop <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, a := range agents {
			_, ch := a.runDone()
			select {
			case <-ch:
			case <-stop:
				return
			}
		}
	}()
	return done
}

// subagentReportsTurn is the turn that hands the parent agent the reports
// of agents, marking each delivered.
func subagentReportsTurn(agents []*subagent) string {
	var b strings.Builder
	b.WriteString("The sub-agents you started have finished. Their reports follow; carry on with your instructions using them. Each one keeps its session, so agent_send can ask it a follow-up.\n")
	for _, a := range agents {
		b.WriteString("\n")
		b.WriteString(subagentReportBlock(a))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// subagentReportBlock is one sub-agent's latest outcome as the parent agent
// reads it, marking it delivered once settled.
func subagentReportBlock(a *subagent) string {
	state, report, failure := a.outcome()
	body := report
	switch {
	case state == subagentRunning:
		body = "(still running)"
	case failure != "" && body == "":
		body = failure
	case failure != "":
		body += "\n\n(failed: " + failure + ")"
	case body == "":
		body = "(no report)"
	}
	return fmt.Sprintf("<subagent_report label=%q status=%q>\n%s\n</subagent_report>", a.label, state, tools.TruncateMiddle(body))
}

// subagentNoReportBlock is a stopped or interrupted run as the parent agent
// reads it: no report, and the last message it wrote before it ended.
func subagentNoReportBlock(a *subagent) string {
	a.mu.Lock()
	state, out := a.state, a.lastOutput
	a.mu.Unlock()
	body := fmt.Sprintf("no report: it was %s before it finished", state)
	if out != "" {
		body += "\nlast output:\n" + tools.TruncateMiddle(out)
	}
	return fmt.Sprintf("<subagent_last_output label=%q status=%q>\n%s\n</subagent_last_output>", a.label, state, body)
}

// closeAll shuts down every live sub-agent session; a run that was going is
// interrupted.
func (r *subagentRegistry) closeAll() {
	for _, a := range r.list() {
		a.mu.Lock()
		sess := a.sess
		a.sess = nil
		a.mu.Unlock()
		a.settleWith(subagentInterrupted, "", "the parent session closed")
		if sess != nil {
			sess.shutdown()
		}
	}
}

// Persistence: <parent session id>.subagents.json beside the parent's
// transcript.

const subagentSidecarVersion = 1

type subagentRecord struct {
	Label       string        `json:"label"`
	Agent       string        `json:"agent,omitempty"`
	Description string        `json:"description,omitempty"`
	Prompt      string        `json:"prompt"`
	Provider    string        `json:"provider"`
	Model       string        `json:"model,omitempty"`
	Effort      string        `json:"effort,omitempty"`
	SessionID   string        `json:"session_id"`
	State       subagentState `json:"state"`
	Started     time.Time     `json:"started,omitzero"`
	Ended       time.Time     `json:"ended,omitzero"`
	Report      string        `json:"report,omitempty"`
	Error       string        `json:"error,omitempty"`
	LastOutput  string        `json:"last_output,omitempty"`
	Delivered   bool          `json:"delivered,omitempty"`
	Calls       int           `json:"calls,omitempty"`
}

type subagentSidecar struct {
	Version int              `json:"version"`
	Agents  []subagentRecord `json:"agents"`
}

var subagentSidecarMu sync.Mutex

func (st *agentSessionStore) subagentsPath(id, cwd string) (string, error) {
	dir, err := st.svc(cwd).DirFor(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, id+".subagents.json"), nil
}

// loadSubagentRecords reads a session's sub-agents; none when there are
// none or the file is unreadable.
func (st *agentSessionStore) loadSubagentRecords(id, cwd string) []subagentRecord {
	if id == "" {
		return nil
	}
	path, err := st.subagentsPath(id, cwd)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var sc subagentSidecar
	if json.Unmarshal(data, &sc) != nil {
		return nil
	}
	return sc.Agents
}

func (st *agentSessionStore) saveSubagentRecords(id, cwd string, recs []subagentRecord) error {
	if id == "" {
		return nil
	}
	path, err := st.subagentsPath(id, cwd)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(subagentSidecar{Version: subagentSidecarVersion, Agents: recs}, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (a *subagent) record() subagentRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	return subagentRecord{
		Label:       a.label,
		Agent:       a.agentName,
		Description: a.description,
		Prompt:      a.prompt,
		Provider:    a.provider,
		Model:       a.model,
		Effort:      a.effort,
		SessionID:   a.sessionID,
		State:       a.state,
		Started:     a.started,
		Ended:       a.ended,
		Report:      a.report,
		Error:       a.failure,
		LastOutput:  a.lastOutput,
		Delivered:   a.delivered,
		Calls:       a.calls,
	}
}

// save writes the registry beside the parent session's transcript.
func (r *subagentRegistry) save() {
	p := r.parent
	if p == nil || p.store == nil || p.sessionID == "" {
		return
	}
	agents := r.list()
	recs := make([]subagentRecord, 0, len(agents))
	for _, a := range agents {
		recs = append(recs, a.record())
	}
	subagentSidecarMu.Lock()
	defer subagentSidecarMu.Unlock()
	if err := p.store.saveSubagentRecords(p.sessionID, p.args.Cwd, recs); err != nil {
		debugLog("sub-agents sidecar %s: %v", p.sessionID, err)
	}
}

// load restores the sub-agents a resumed parent session had. None of them
// is live: a message to one resumes its stored session. A run that was going
// when the parent closed is interrupted, and owes no report.
func (r *subagentRegistry) load() {
	p := r.parent
	if p == nil || p.store == nil {
		return
	}
	for _, rec := range p.store.loadSubagentRecords(p.sessionID, p.args.Cwd) {
		a := subagentFromRecord(r, rec)
		r.mu.Lock()
		r.agents = append(r.agents, a)
		r.mu.Unlock()
	}
}

func subagentFromRecord(r *subagentRegistry, rec subagentRecord) *subagent {
	state, delivered := rec.State, rec.Delivered
	if state == subagentRunning || state == "" {
		state, delivered = subagentInterrupted, true
	}
	done := make(chan struct{})
	close(done)
	return &subagent{
		reg:         r,
		label:       rec.Label,
		agentName:   rec.Agent,
		description: rec.Description,
		prompt:      rec.Prompt,
		provider:    rec.Provider,
		model:       rec.Model,
		effort:      rec.Effort,
		sessionID:   rec.SessionID,
		state:       state,
		gen:         1,
		started:     rec.Started,
		ended:       rec.Ended,
		report:      rec.Report,
		failure:     rec.Error,
		lastOutput:  rec.LastOutput,
		delivered:   delivered,
		calls:       rec.Calls,
		done:        done,
		doneClosed:  true,
	}
}

// subagentLoader is the optional capability of a TUI provider whose
// sessions can start sub-agents, so /resume lists them.
type subagentLoader interface {
	LoadSubagents(sessionID string) []subagentRecord
}

func (p agentAPIProvider) LoadSubagents(sessionID string) []subagentRecord {
	st := p.store()
	file, err := st.load(sessionID)
	if err != nil {
		return nil
	}
	return st.loadSubagentRecords(sessionID, file.Cwd)
}

// loadSubagentsFor returns the sub-agents p's stored session started.
func loadSubagentsFor(p Provider, sessionID string) []subagentRecord {
	sl, ok := p.(subagentLoader)
	if !ok || sessionID == "" {
		return nil
	}
	return sl.LoadSubagents(sessionID)
}

// subagentInfoFromRecord is a stored sub-agent as the tab shows it.
func subagentInfoFromRecord(rec subagentRecord) subagentInfo {
	state := rec.State
	if state == subagentRunning || state == "" {
		state = subagentInterrupted
	}
	return subagentInfo{
		label:       rec.Label,
		agent:       rec.Agent,
		description: rec.Description,
		prompt:      rec.Prompt,
		provider:    rec.Provider,
		model:       rec.Model,
		effort:      rec.Effort,
		sessionID:   rec.SessionID,
		state:       state,
		started:     rec.Started,
		ended:       rec.Ended,
		calls:       rec.Calls,
	}
}
