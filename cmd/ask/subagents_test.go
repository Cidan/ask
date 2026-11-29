package main

import (
	"context"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/Cidan/ask/pkg/config"
	"github.com/Cidan/ask/pkg/engine"
	"github.com/Cidan/ask/pkg/providers"
	"github.com/Cidan/ask/pkg/tools"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// subagentHarness runs real tab sessions on the vertex provider with every
// model call answered by reply, and records what the sessions hand the
// program.
type subagentHarness struct {
	t     *testing.T
	reply func(ctx context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse

	mu   sync.Mutex
	sent []tea.Msg
	reqs []*adkmodel.LLMRequest
}

func newSubagentHarness(t *testing.T, reply func(ctx context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse) *subagentHarness {
	t.Helper()
	isolateHome(t)
	h := &subagentHarness{t: t, reply: reply}
	prevBuild, prevSend := engine.ModelBuilder, agentSendToProgram
	engine.ModelBuilder = func(_ context.Context, _ providers.Provider, _ config.Config, modelID string) (adkmodel.LLM, error) {
		return &mockADKModel{name: modelID, generateFunc: func(ctx context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
			h.mu.Lock()
			h.reqs = append(h.reqs, req)
			h.mu.Unlock()
			return func(yield func(*adkmodel.LLMResponse, error) bool) {
				resp := h.reply(ctx, req)
				if resp == nil || ctx.Err() != nil {
					yield(nil, context.Canceled)
					return
				}
				yield(resp, nil)
			}
		}}, nil
	}
	agentSendToProgram = func(msg tea.Msg) bool {
		h.mu.Lock()
		h.sent = append(h.sent, msg)
		h.mu.Unlock()
		return true
	}
	t.Cleanup(func() { engine.ModelBuilder, agentSendToProgram = prevBuild, prevSend })
	return h
}

// start starts a tab session as Coordinator.Dispatch would, and stops it —
// and every sub-agent session it started — when the test ends.
func (h *subagentHarness) start(args ProviderSessionArgs) *agentSession {
	h.t.Helper()
	if args.TabID == 0 {
		args.TabID = 7
	}
	args.SkipAllPermissions = true
	proc, ch, err := providerByID("vertex").StartSession(args)
	if err != nil {
		h.t.Fatalf("StartSession: %v", err)
	}
	sess := proc.payload.(*agentSession)
	done := make(chan struct{})
	go func() {
		for range ch {
		}
		close(done)
	}()
	h.t.Cleanup(func() {
		var subs []*agentSession
		for _, a := range sess.subagents.list() {
			a.mu.Lock()
			if a.sess != nil {
				subs = append(subs, a.sess)
			}
			a.mu.Unlock()
		}
		proc.kill()
		waitClosed(h.t, done)
		for _, s := range subs {
			subDone := make(chan struct{})
			go func() {
				for range s.ch {
				}
				close(subDone)
			}()
			waitClosed(h.t, subDone)
		}
	})
	return sess
}

func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("a session never shut down")
	}
}

func (h *subagentHarness) messages() []tea.Msg {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]tea.Msg(nil), h.sent...)
}

func (h *subagentHarness) requests() []*adkmodel.LLMRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*adkmodel.LLMRequest(nil), h.reqs...)
}

func reqSystem(req *adkmodel.LLMRequest) string {
	var b strings.Builder
	if req.Config != nil && req.Config.SystemInstruction != nil {
		for _, p := range req.Config.SystemInstruction.Parts {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func reqText(req *adkmodel.LLMRequest) string {
	var b strings.Builder
	for _, c := range req.Contents {
		for _, p := range c.Parts {
			if p != nil {
				b.WriteString(p.Text)
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

func reqLastUser(req *adkmodel.LLMRequest) string {
	for i := len(req.Contents) - 1; i >= 0; i-- {
		c := req.Contents[i]
		if c.Role != genai.RoleUser {
			continue
		}
		var b strings.Builder
		for _, p := range c.Parts {
			if p != nil && p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		if b.Len() > 0 {
			return b.String()
		}
	}
	return ""
}

func reqTools(req *adkmodel.LLMRequest) []string {
	var names []string
	if req.Config != nil {
		for _, tl := range req.Config.Tools {
			for _, fd := range tl.FunctionDeclarations {
				names = append(names, fd.Name)
			}
		}
	}
	return names
}

func isSubagentReq(req *adkmodel.LLMRequest) bool {
	return strings.Contains(reqSystem(req), "# Sub-agent")
}

func textResp(s string) *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{Content: genai.NewContentFromText(s, genai.RoleModel), FinishReason: genai.FinishReasonStop}
}

// toolText is a tool response's text fields, decoded from the JSON the
// typed tool returns.
func toolText(resp tools.ToolResponse) string {
	var fields map[string]any
	if json.Unmarshal([]byte(resp.Content), &fields) != nil {
		return resp.Content
	}
	var parts []string
	for _, k := range []string{"status", "label", "report", "output", "note"} {
		if s, ok := fields[k].(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

func hasTool(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

func lookupTool(t *testing.T, s *agentSession, name string) tools.Tool {
	t.Helper()
	for _, tl := range s.currentTools() {
		if tl.Name() == name {
			return tl
		}
	}
	t.Fatalf("session has no %s tool", name)
	return nil
}

// A foreground task call starts a sub-agent as a session of its own, under
// a label, and returns its report. The sub-agent keeps its session: a
// follow-up through agent_send reaches it as the parent's message and
// answers with a new report, which the idle parent is handed on its own.
// Everything the sub-agent's session emits reaches the parent's tab wrapped
// in a subagentMsg, and the set is saved beside the parent's transcript.
func TestSubagents_ForegroundTaskAndFollowUp(t *testing.T) {
	var mu sync.Mutex
	var parentPrompts []string
	h := newSubagentHarness(t, func(_ context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse {
		if isSubagentReq(req) {
			return textResp("findings at file.go:42 for: " + reqLastUser(req))
		}
		mu.Lock()
		parentPrompts = append(parentPrompts, reqLastUser(req))
		mu.Unlock()
		return textResp("noted")
	})
	parent := h.start(ProviderSessionArgs{Cwd: t.TempDir(), NewSessionID: newUUIDv4()})
	for _, name := range []string{"task", "agent_send", "agent_status", "agent_stop"} {
		lookupTool(t, parent, name)
	}

	resp := runTool(t, lookupTool(t, parent, "task"), agentTaskParams{Prompt: "investigate auth", Label: "Auth Review", Description: "auth search"})
	if resp.IsError || !strings.Contains(toolText(resp), "findings at file.go:42 for: investigate auth") {
		t.Fatalf("the call returns the report: %+v", resp)
	}
	a := parent.subagents.get("auth-review")
	if a == nil {
		t.Fatalf("no sub-agent under the label; have %v", parent.subagents.labels())
	}
	if info := a.info(); info.state != subagentFinished || info.sessionID == "" || info.description != "auth search" {
		t.Fatalf("sub-agent state = %+v", info)
	}
	if len(parent.subagents.undelivered()) != 0 {
		t.Error("a report the call returned is delivered")
	}

	var subReq *adkmodel.LLMRequest
	for _, r := range h.requests() {
		if isSubagentReq(r) {
			subReq = r
		}
	}
	if subReq == nil {
		t.Fatal("the sub-agent never called its model")
	}
	if !strings.Contains(reqSystem(subReq), `You are the sub-agent "auth-review"`) {
		t.Errorf("the sub-agent is told its label:\n%s", reqSystem(subReq))
	}
	subTools := reqTools(subReq)
	if hasTool(subTools, "task") || hasTool(subTools, "agent_stop") || !hasTool(subTools, "agent_send") || !hasTool(subTools, "agent_status") || !hasTool(subTools, "read") {
		t.Errorf("a sub-agent reaches its peers but starts no sub-agents: %v", subTools)
	}

	var sawStart, sawStream bool
	subProc := a.proc()
	for _, m := range h.messages() {
		sm, ok := m.(subagentMsg)
		if !ok || sm.info.label != "auth-review" {
			continue
		}
		if sm.tabID != 7 {
			t.Errorf("a sub-agent's messages go to the parent's tab, got tab %d", sm.tabID)
		}
		if sm.inner == nil && sm.info.state == subagentRunning && sm.info.prompt == "investigate auth" {
			sawStart = true
		}
		if at, ok := sm.inner.(assistantTextMsg); ok && at.proc == subProc && strings.Contains(at.text, "findings") {
			sawStream = true
		}
	}
	if !sawStart || !sawStream {
		t.Errorf("the tab sees the sub-agent start and its stream: start=%v stream=%v", sawStart, sawStream)
	}

	recs := (&agentSessionStore{provider: "vertex"}).loadSubagentRecords(parent.sessionID, parent.args.Cwd)
	if len(recs) != 1 || recs[0].Label != "auth-review" || recs[0].State != subagentFinished || recs[0].SessionID != a.info().sessionID || !recs[0].Delivered {
		t.Fatalf("sidecar = %+v", recs)
	}

	if resp := runTool(t, lookupTool(t, parent, "agent_send"), agentSendParams{Label: "auth-review", Message: "check the logout path too"}); resp.IsError {
		t.Fatalf("agent_send failed: %+v", resp)
	}
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range parentPrompts {
			if strings.Contains(p, `<subagent_report label="auth-review" status="finished">`) {
				return true
			}
		}
		return false
	})
	_, report, _ := a.outcome()
	if !strings.Contains(report, "Message from the parent agent:\n\ncheck the logout path too") {
		t.Errorf("the follow-up reaches the sub-agent as the parent's message: %q", report)
	}
	mu.Lock()
	joined := strings.Join(parentPrompts, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "check the logout path too") {
		t.Errorf("the parent is handed the new report:\n%s", joined)
	}
	var notice, inbound bool
	for _, m := range h.messages() {
		switch v := m.(type) {
		case agentReportsMsg:
			notice = notice || v.summary == "report from finished sub-agent auth-review delivered to the model"
		case subagentMsg:
			if in, ok := v.inner.(subagentInboundMsg); ok && in.from == "the parent agent" && in.text == "check the logout path too" {
				inbound = true
			}
		}
	}
	if !notice || !inbound {
		t.Errorf("the tab is told: reports notice=%v inbound message=%v", notice, inbound)
	}
}

// A background sub-agent returns its label at once; agent_status lists it,
// waits for it, and returns its report; agent_stop stops another, which
// owes no report. A sub-agent's message to the parent reaches the idle
// parent as a turn and the tab as a note.
func TestSubagents_BackgroundStatusStopAndMessages(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var parentPrompts []string
	h := newSubagentHarness(t, func(ctx context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse {
		if !isSubagentReq(req) {
			mu.Lock()
			parentPrompts = append(parentPrompts, reqLastUser(req))
			mu.Unlock()
			return textResp("ok")
		}
		if strings.Contains(reqSystem(req), `"slow"`) {
			<-ctx.Done()
			return nil
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil
		}
		return textResp("bg report")
	})
	parent := h.start(ProviderSessionArgs{Cwd: t.TempDir(), NewSessionID: newUUIDv4()})

	resp := runTool(t, lookupTool(t, parent, "task"), agentTaskParams{Prompt: "scan the db layer", Label: "db", RunInBackground: true, Description: "db scan"})
	if resp.IsError || !strings.Contains(toolText(resp), "started sub-agent db in the background") {
		t.Fatalf("a background task returns its label: %+v", resp)
	}
	list := runTool(t, lookupTool(t, parent, "agent_status"), agentStatusParams{})
	if list.IsError || !strings.Contains(toolText(list), "db: running") || !strings.Contains(toolText(list), "db scan") {
		t.Fatalf("agent_status lists the running sub-agent: %+v", list)
	}

	waited := make(chan tools.ToolResponse, 1)
	go func() {
		waited <- runTool(t, lookupTool(t, parent, "agent_status"), agentStatusParams{Labels: []string{"db"}, Wait: true})
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	select {
	case got := <-waited:
		if got.IsError || !strings.Contains(toolText(got), `<subagent_report label="db" status="finished">`) || !strings.Contains(toolText(got), "bg report") {
			t.Fatalf("the wait returns the report: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait never returned")
	}
	if len(parent.subagents.undelivered()) != 0 {
		t.Error("a report agent_status returned is delivered")
	}

	runTool(t, lookupTool(t, parent, "task"), agentTaskParams{Prompt: "never ends", Label: "slow", RunInBackground: true, Description: "slow"})
	slow := parent.subagents.get("slow")
	waitFor(t, func() bool { return slow.info().calls == 0 && slow.info().running() })
	stopped := runTool(t, lookupTool(t, parent, "agent_stop"), agentStopParams{Label: "slow"})
	if stopped.IsError || slow.info().state != subagentStopped {
		t.Fatalf("agent_stop stops it: %+v %+v", stopped, slow.info())
	}
	if len(parent.subagents.undelivered()) != 0 {
		t.Error("a stopped sub-agent owes no report")
	}

	db := parent.subagents.get("db")
	db.mu.Lock()
	dbSess := db.sess
	db.mu.Unlock()
	send := runTool(t, lookupTool(t, dbSess, "agent_send"), agentSendParams{Label: subagentParentLabel, Message: "which schema owns sessions?"})
	if send.IsError {
		t.Fatalf("a sub-agent messages its parent: %+v", send)
	}
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range parentPrompts {
			if strings.Contains(p, "Message from sub-agent db:\n\nwhich schema owns sessions?") {
				return true
			}
		}
		return false
	})
	noted := false
	for _, m := range h.messages() {
		if n, ok := m.(subagentNoteMsg); ok && n.text == "db → parent: which schema owns sessions?" {
			noted = true
		}
	}
	if !noted {
		t.Error("the tab notes the message")
	}
	peers := runTool(t, lookupTool(t, dbSess, "agent_status"), agentPeerStatusParams{})
	if !strings.Contains(toolText(peers), "slow: stopped") || strings.Contains(toolText(peers), "db:") {
		t.Errorf("a sub-agent's agent_status lists its siblings, not itself: %q", peers.Content)
	}
}

// What the user writes to a sub-agent reaches it framed as theirs, and the
// parent agent hears of it in the same message as the report it is owed:
// never as a second user content on the turn's first call, which a model
// holding its own history (claude-code) defers to a later step.
func TestSubagents_UserMessageNotifiesParent(t *testing.T) {
	var mu sync.Mutex
	var parentLast []string
	h := newSubagentHarness(t, func(_ context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse {
		if isSubagentReq(req) {
			return textResp("saw: " + reqLastUser(req))
		}
		mu.Lock()
		parentLast = append(parentLast, reqLastUser(req))
		mu.Unlock()
		return textResp("ok")
	})
	parent := h.start(ProviderSessionArgs{Cwd: t.TempDir(), NewSessionID: newUUIDv4()})
	runTool(t, lookupTool(t, parent, "task"), agentTaskParams{Prompt: "review the api", Label: "api", Description: "api review"})

	if err := parent.subagents.userSend("api", "also look at rate limits", nil); err != nil {
		t.Fatal(err)
	}
	notice := `The user wrote to your sub-agent api directly: "also look at rate limits"`
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, last := range parentLast {
			if strings.Contains(last, notice) && strings.Contains(last, `<subagent_report label="api" status="finished">`) &&
				strings.Contains(last, "Message from the user (sent to you directly):\n\nalso look at rate limits") {
				return true
			}
		}
		return false
	})
	if notes := parent.subagents.takeNotices(); len(notes) != 0 {
		t.Errorf("a notice is handed over once: %v", notes)
	}
}

// A resumed parent finds its sub-agents as it left them, none live: a
// message to one resumes its stored session, with its whole conversation.
// One that was running when the parent closed is interrupted and owes no
// report.
func TestSubagents_ResumeRestoresSessions(t *testing.T) {
	h := newSubagentHarness(t, func(_ context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse {
		if isSubagentReq(req) {
			return textResp("report for: " + reqLastUser(req))
		}
		return textResp("ok")
	})
	cwd := t.TempDir()
	first := h.start(ProviderSessionArgs{Cwd: cwd, NewSessionID: newUUIDv4()})
	// The parent's transcript exists once it ran a turn; a resume reads it.
	if err := first.queueTurn("hello"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		for _, m := range h.messages() {
			if tc, ok := m.(turnCompleteMsg); ok && tc.proc == first.proc {
				return true
			}
		}
		return false
	})
	runTool(t, lookupTool(t, first, "task"), agentTaskParams{Prompt: "map the store", Label: "store", Description: "store map"})
	stored := first.subagents.get("store").info()
	recs := first.store.loadSubagentRecords(first.sessionID, cwd)
	recs = append(recs, subagentRecord{Label: "ghost", Prompt: "x", Provider: "vertex", SessionID: "gone", State: subagentRunning})
	if err := first.store.saveSubagentRecords(first.sessionID, cwd, recs); err != nil {
		t.Fatal(err)
	}
	first.proc.kill()

	resumed := h.start(ProviderSessionArgs{Cwd: cwd, SessionID: first.sessionID})
	if got := resumed.subagents.labels(); strings.Join(got, ",") != "store,ghost" {
		t.Fatalf("restored labels = %v", got)
	}
	ghost := resumed.subagents.get("ghost").info()
	if ghost.state != subagentInterrupted || len(resumed.subagents.undelivered()) != 0 {
		t.Errorf("a run cut off by the close is interrupted and owes nothing: %+v", ghost)
	}
	store := resumed.subagents.get("store")
	if store.proc() != nil {
		t.Fatal("a restored sub-agent is not live")
	}
	if err := resumed.subagents.send(subagentParentLabel, "store", "and the cache?"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !store.info().running() && store.proc() != nil })
	if info := store.info(); info.sessionID != stored.sessionID {
		t.Errorf("the resumed sub-agent keeps its session: %s, want %s", info.sessionID, stored.sessionID)
	}
	var last *adkmodel.LLMRequest
	for _, r := range h.requests() {
		if isSubagentReq(r) {
			last = r
		}
	}
	if text := reqText(last); !strings.Contains(text, "map the store") || !strings.Contains(text, "and the cache?") {
		t.Errorf("the resumed sub-agent sees its earlier conversation:\n%s", text)
	}
}

// A named agent runs as itself: its own instructions head a prompt that
// still carries the project, and it gets its grants plus memory lookup and
// the peer tools; a plain sub-agent keeps ask's prompt.
func TestSubagents_NamedAgentRunsAsItself(t *testing.T) {
	h := newSubagentHarness(t, func(_ context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse {
		return textResp("done")
	})
	cwd := t.TempDir()
	writeTestFile(t, cwd, "CLAUDE.md", "PROJECT_INSTRUCTIONS_MARKER\n")
	writeTestFile(t, cwd, filepath.Join(".claude", "agents", "auditor.md"), "---\nname: auditor\ndescription: security auditor\ntools: read, grep\n---\nYou are a security auditor.")
	parent := h.start(ProviderSessionArgs{Cwd: cwd, NewSessionID: newUUIDv4()})
	task := lookupTool(t, parent, "task")

	if resp := runTool(t, task, agentTaskParams{Prompt: "audit", Agent: "nonexistent"}); !resp.IsError || !strings.Contains(toolText(resp), "unknown agent nonexistent") {
		t.Errorf("an unknown agent is refused: %+v", resp)
	}
	if resp := runTool(t, task, agentTaskParams{Prompt: "   "}); !resp.IsError || !strings.Contains(toolText(resp), "prompt is required") {
		t.Errorf("an empty prompt is refused: %+v", resp)
	}
	if resp := runTool(t, task, agentTaskParams{Prompt: "audit auth", Agent: "auditor", Description: "audit"}); resp.IsError {
		t.Fatalf("named agent failed: %+v", resp)
	}
	if resp := runTool(t, task, agentTaskParams{Prompt: "investigate auth", Description: "research"}); resp.IsError {
		t.Fatalf("plain sub-agent failed: %+v", resp)
	}
	if a := parent.subagents.get("audit"); a == nil || a.info().agent != "auditor" {
		t.Fatalf("the named agent's sub-agent: %v", parent.subagents.labels())
	}
	var named, plain *adkmodel.LLMRequest
	for _, r := range h.requests() {
		switch sys := reqSystem(r); {
		case strings.HasPrefix(sys, "You are a security auditor."):
			named = r
		case isSubagentReq(r):
			plain = r
		}
	}
	if named == nil || plain == nil {
		t.Fatal("both sub-agents called their models")
	}
	sys := reqSystem(named)
	for _, want := range []string{"PROJECT_INSTRUCTIONS_MARKER", `Your internal name is "auditor"`, "# Sub-agent"} {
		if !strings.Contains(sys, want) {
			t.Errorf("the named agent's prompt lacks %q", want)
		}
	}
	if strings.Contains(sys, "You are a software engineering agent running inside ask") {
		t.Error("a named agent's prompt is its own")
	}
	granted := reqTools(named)
	if !hasTool(granted, "read") || !hasTool(granted, "load_memory") || !hasTool(granted, "agent_send") || hasTool(granted, "bash") || hasTool(granted, "task") {
		t.Errorf("named agent tools = %v", granted)
	}
	if !strings.Contains(reqSystem(plain), "You are a software engineering agent running inside ask") || !strings.Contains(reqSystem(plain), "PROJECT_INSTRUCTIONS_MARKER") {
		t.Error("a plain sub-agent keeps ask's prompt and the project")
	}
}

// A foreground sub-agent the user writes over keeps running, and the call
// returns so the parent can answer; its report later arrives on its own.
func TestSubagents_ForegroundYieldsToUserInput(t *testing.T) {
	prevGrace := tools.SteerYieldGrace
	tools.SteerYieldGrace = 20 * time.Millisecond
	t.Cleanup(func() { tools.SteerYieldGrace = prevGrace })
	release := make(chan struct{})
	h := newSubagentHarness(t, func(ctx context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse {
		if !isSubagentReq(req) {
			return textResp("ok")
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil
		}
		return textResp("slow findings")
	})
	parent := h.start(ProviderSessionArgs{Cwd: t.TempDir(), NewSessionID: newUUIDv4()})
	steer := testSteering{ch: make(chan struct{})}
	close(steer.ch)
	parent.env.Steering = steer

	resp := runTool(t, lookupTool(t, parent, "task"), agentTaskParams{Prompt: "dig through the logs", Label: "logs", Description: "log dig"})
	if resp.IsError || !strings.Contains(toolText(resp), "sub-agent logs is still running") {
		t.Fatalf("the call returns with the sub-agent still running: %+v", resp)
	}
	a := parent.subagents.get("logs")
	if !a.info().running() || len(parent.subagents.undelivered()) != 1 {
		t.Fatal("the handed-off sub-agent keeps running and owes its report")
	}
	close(release)
	waitFor(t, func() bool { return a.info().state == subagentFinished })
	waitFor(t, func() bool {
		for _, m := range h.messages() {
			if n, ok := m.(agentReportsMsg); ok && strings.Contains(n.summary, "finished sub-agent logs") {
				return true
			}
		}
		return false
	})
}

type testSteering struct{ ch chan struct{} }

func (s testSteering) SteerSignal() <-chan struct{} { return s.ch }

// A report is the final message of the run's last turn alone: what the
// sub-agent wrote before a tool call never reaches the parent. Tool calls
// are counted per run. A stopped run has no report; agent_status shows the
// last message it wrote instead, and that is saved.
func TestSubagents_ReportIsTheFinalMessage(t *testing.T) {
	answered := func(req *adkmodel.LLMRequest) bool {
		last := req.Contents[len(req.Contents)-1]
		for _, p := range last.Parts {
			if p != nil && p.FunctionResponse != nil {
				return true
			}
		}
		return false
	}
	withCall := func(text string) *adkmodel.LLMResponse {
		return &adkmodel.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
			genai.NewPartFromText(text),
			genai.NewPartFromFunctionCall("ls", map[string]any{"description": "look around"}),
		}}, FinishReason: genai.FinishReasonStop}
	}
	blocked := make(chan struct{})
	var once sync.Once
	h := newSubagentHarness(t, func(ctx context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse {
		sys := reqSystem(req)
		switch {
		case !isSubagentReq(req):
			return textResp("ok")
		case strings.Contains(sys, `"progress"`) && answered(req):
			once.Do(func() { close(blocked) })
			<-ctx.Done()
			return nil
		case strings.Contains(sys, `"progress"`):
			return withCall("3 of 9 done")
		case answered(req):
			return textResp("FINAL ANSWER")
		case strings.Contains(reqLastUser(req), "Message from the parent agent"):
			return textResp("FOLLOW-UP ANSWER")
		}
		return withCall("Let me look around first.")
	})
	parent := h.start(ProviderSessionArgs{Cwd: t.TempDir(), NewSessionID: newUUIDv4()})
	peek := func(a *subagent) (subagentState, string, string, int) {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.state, a.report, a.lastOutput, a.calls
	}

	resp := runTool(t, lookupTool(t, parent, "task"), agentTaskParams{Prompt: "look around", Label: "final", Description: "final"})
	if got := toolText(resp); resp.IsError || !strings.Contains(got, "FINAL ANSWER") || strings.Contains(got, "Let me look around") {
		t.Fatalf("the report is the final message alone: %+v", resp)
	}
	final := parent.subagents.get("final")
	if state, report, _, calls := peek(final); state != subagentFinished || report != "FINAL ANSWER" || calls != 1 {
		t.Fatalf("first run = %s %q %d calls", state, report, calls)
	}

	if err := parent.subagents.send(subagentParentLabel, "final", "anything else?"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		state, report, _, _ := peek(final)
		return state == subagentFinished && report == "FOLLOW-UP ANSWER"
	})
	if _, _, _, calls := peek(final); calls != 0 {
		t.Errorf("the follow-up run made no tool calls, counted %d", calls)
	}

	runTool(t, lookupTool(t, parent, "task"), agentTaskParams{Prompt: "count the files", Label: "progress", RunInBackground: true, Description: "progress"})
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the sub-agent never reached its second model call")
	}
	if stopped := runTool(t, lookupTool(t, parent, "agent_stop"), agentStopParams{Label: "progress"}); stopped.IsError {
		t.Fatalf("agent_stop: %+v", stopped)
	}
	progress := parent.subagents.get("progress")
	if state, report, out, _ := peek(progress); state != subagentStopped || report != "" || out != "3 of 9 done" {
		t.Fatalf("stopped run = %s report %q last output %q", state, report, out)
	}
	status := toolText(runTool(t, lookupTool(t, parent, "agent_status"), agentStatusParams{Labels: []string{"progress"}}))
	if !strings.Contains(status, `<subagent_last_output label="progress" status="stopped">`) || !strings.Contains(status, "no report: it was stopped before it finished\nlast output:\n3 of 9 done") || strings.Contains(status, "<subagent_report") {
		t.Errorf("agent_status shows a stopped run's last output, not a report:\n%s", status)
	}
	var saved subagentRecord
	for _, rec := range parent.store.loadSubagentRecords(parent.sessionID, parent.args.Cwd) {
		if rec.Label == "progress" {
			saved = rec
		}
	}
	if saved.State != subagentStopped || saved.Report != "" || saved.LastOutput != "3 of 9 done" || !saved.Delivered {
		t.Errorf("saved record = %+v", saved)
	}
}

// A sub-agent's model calls, and the calls made on its behalf, are the
// parent session's spend: on its meter and in its ledger.
func TestSubagents_SpendRollsUpToParent(t *testing.T) {
	h := newSubagentHarness(t, func(_ context.Context, req *adkmodel.LLMRequest) *adkmodel.LLMResponse {
		resp := textResp("report")
		if isSubagentReq(req) {
			providers.AttachUsage(resp, providers.Usage{Provider: "vertex", Model: "m", ContextTokens: 400, InputTokens: 380, OutputTokens: 20, CostUSD: 0.05, CostSource: providers.CostReported})
		}
		return resp
	})
	parent := h.start(ProviderSessionArgs{Cwd: t.TempDir(), NewSessionID: newUUIDv4()})
	if resp := runTool(t, lookupTool(t, parent, "task"), agentTaskParams{Prompt: "find it", Description: "search"}); resp.IsError {
		t.Fatalf("task failed: %+v", resp)
	}
	waitFor(t, func() bool {
		for _, e := range parent.store.loadUsageLedger(parent.sessionID, parent.args.Cwd) {
			if e.Kind == spendSubagent && e.Usage.ContextTokens == 400 {
				return true
			}
		}
		return false
	})
	var cost float64
	for _, m := range h.messages() {
		if c, ok := m.(costMsg); ok && c.proc == parent.proc {
			cost += c.costUSD
		}
	}
	if cost < 0.049 || cost > 0.051 {
		t.Errorf("the parent's meter got %v, want 0.05", cost)
	}
}

// Labels come from what the model called the sub-agent, else its
// description or prompt, and are unique in their registry.
func TestSubagentLabel(t *testing.T) {
	for _, tc := range []struct{ label, desc, prompt, want string }{
		{"Auth Review", "", "", "auth-review"},
		{"", "Map the DB layer quickly please", "", "map-the-db"},
		{"", "", "investigate: sessions!", "investigate-sessions"},
		{"", "", "", "agent"},
		{"parent", "", "", "parent-agent"},
		{"an-extremely-long-label-that-goes-on", "", "", "an-extremely-long"},
		{"supercalifragilisticexpialidocious x", "", "", "supercalifragilisticexpi"},
	} {
		if got := subagentLabel(tc.label, tc.desc, tc.prompt); got != tc.want {
			t.Errorf("subagentLabel(%q, %q, %q) = %q, want %q", tc.label, tc.desc, tc.prompt, got, tc.want)
		}
	}
	r := newSubagentRegistry(nil)
	for range 3 {
		r.add(&subagent{reg: r, label: "db"})
	}
	if got := strings.Join(r.labels(), ","); got != "db,db-2,db-3" {
		t.Errorf("labels = %s", got)
	}
}

// The parent hands over reports only once the last sub-agent it owes one
// has finished, and only in a chat tab: a watcher run waits for its own,
// and a workflow run's turns belong to its graph.
func TestPendingAgentReports_WaitsForTheLastAndOnlyInChatTabs(t *testing.T) {
	isolateHome(t)
	for name, args := range map[string]ProviderSessionArgs{
		"watcher":  {Background: true},
		"workflow": {InWorkflow: true},
		"chat":     {},
	} {
		s := &agentSession{args: args, ch: make(chan tea.Msg, 8), closed: make(chan struct{})}
		s.subagents = newSubagentRegistry(s)
		done := subagentFromRecord(s.subagents, subagentRecord{Label: "one", State: subagentFinished, Report: "report one"})
		done.delivered = false
		s.subagents.agents = append(s.subagents.agents, done)
		_, ok := s.pendingAgentReports()
		if ok != (name == "chat") {
			t.Errorf("%s: pendingAgentReports = %v", name, ok)
		}
	}

	s := &agentSession{args: ProviderSessionArgs{}, ch: make(chan tea.Msg, 8), closed: make(chan struct{})}
	s.subagents = newSubagentRegistry(s)
	one := subagentFromRecord(s.subagents, subagentRecord{Label: "one", State: subagentFinished, Report: "report one"})
	one.delivered = false
	two := subagentFromRecord(s.subagents, subagentRecord{Label: "two", State: subagentFinished})
	two.mu.Lock()
	two.claimLocked()
	two.mu.Unlock()
	seen := subagentFromRecord(s.subagents, subagentRecord{Label: "seen", State: subagentFinished, Report: "already read", Delivered: true})
	s.subagents.agents = append(s.subagents.agents, seen, one, two)
	if _, ok := s.pendingAgentReports(); ok {
		t.Fatal("reports wait while a sub-agent still runs")
	}
	two.mu.Lock()
	two.lastErr = "model refused"
	two.mu.Unlock()
	two.turnsSettled()
	turn, ok := s.pendingAgentReports()
	if !ok {
		t.Fatal("once the last one settles, the reports go over")
	}
	for _, want := range []string{
		`<subagent_report label="one" status="finished">` + "\nreport one",
		`<subagent_report label="two" status="failed">` + "\nmodel refused",
	} {
		if !strings.Contains(turn.text, want) {
			t.Errorf("the turn lacks %q:\n%s", want, turn.text)
		}
	}
	if strings.Contains(turn.text, "already read") {
		t.Error("a delivered report is not handed over again")
	}
	if _, ok := s.pendingAgentReports(); ok {
		t.Error("delivered reports start no second turn")
	}
}

// A sub-agent session's sidecar holds what a resumed tab lists, a running
// record reading as interrupted.
func TestLoadSubagentsFor(t *testing.T) {
	isolateHome(t)
	cwd := t.TempDir()
	st := &agentSessionStore{provider: "vertex"}
	if err := st.saveEvents("p1", cwd, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.saveSubagentRecords("p1", cwd, []subagentRecord{
		{Label: "a", State: subagentFinished, SessionID: "s1", Provider: "vertex"},
		{Label: "b", State: subagentRunning, SessionID: "s2", Provider: "vertex"},
	}); err != nil {
		t.Fatal(err)
	}
	recs := loadSubagentsFor(providerByID("vertex"), "p1")
	if len(recs) != 2 {
		t.Fatalf("records = %+v", recs)
	}
	if info := subagentInfoFromRecord(recs[1]); info.state != subagentInterrupted {
		t.Errorf("a running record restores interrupted: %+v", info)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(mustPath(t, st, "p1", cwd)), "p1.subagents.json")); err != nil {
		t.Errorf("the sidecar sits beside the transcript: %v", err)
	}
}

func mustPath(t *testing.T, st *agentSessionStore, id, cwd string) string {
	t.Helper()
	p, err := st.subagentsPath(id, cwd)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
