package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// agyInterruptGrace bounds how long an interrupted child gets to write its
// result and exit before it is killed.
var agyInterruptGrace = 5 * time.Second

// agyCallSettle bounds how long a step waits, once ask's MCP server holds a
// call, for the child's report of that call — the model call's usage comes
// just before it — and for calls dispatched alongside it.
var agyCallSettle = 150 * time.Millisecond

// agyNativeTools are the built-ins excludeDefaultComponents cannot remove.
// None can write a file or run a command (they list MCP resources, read one,
// or list background tasks — and the agent can start none), so a call to one
// runs and is surfaced; any other native tool stops the run.
var agyNativeTools = map[string]bool{
	"list_resources": true,
	"read_resource":  true,
	"manage_task":    true,
}

// errAgyRebuild makes send start a new conversation from the request's
// history instead of continuing the current one.
var errAgyRebuild = errors.New("antigravity: rebuild the conversation")

const (
	// agyMaxBudgetRetries bounds how many times GenerateContent halves a
	// rebuilt history budget after agy reports maxMessageTokens must be
	// positive. Twelve halvings take a 1.5 MB history past agyMinHistoryBytes
	// down to zero.
	agyMaxBudgetRetries = 12
	// agyMinHistoryBytes is the smallest non-zero history budget worth
	// retrying before dropping history altogether.
	agyMinHistoryBytes = 2048
)

// agySendInfo records whether send rebuilt the conversation and how large the
// resulting agent.md baseline and history were, so a maxMessageTokens failure
// knows how to shrink the budget for a retry.
type agySendInfo struct {
	rebuilt       bool
	baselineBytes int
	historyBytes  int
}

// antigravityModel is the ADK model.LLM backed by one `agy` child at a time,
// run in lock-step with ADK's function-call loop. Each GenerateContent hands
// the child what ADK added since the last call — the results of the tool
// calls it is blocked on, or a new user message — then reads the child until
// it calls one of ask's tools (yielded as FunctionCalls) or ends its turn.
//
// The child holds the conversation. It is resumed (--conversation) after an
// interrupt or an exit; it is rebuilt — a new conversation whose agent carries
// the history as text — on the first call, after RebaseHistory, when ask's
// tool set changes, and whenever the request shares nothing with it.
type antigravityModel struct {
	binary  string
	modelID string
	sink    ObservedToolSink

	mu sync.Mutex
	// dir is the private directory: the agent's workspace, agy's log, and
	// saved attachments. Removed by Close.
	dir string
	mcp *agyMCP
	// conn is the running child, nil between a stop and the next spawn.
	conn *agyConn
	// conversation is the agy conversation the model continues; created
	// lists every one its children started, for Close to delete.
	conversation string
	created      []string
	// convReady is set once the current conversation has produced a response
	// or tool call. A conversation that fails before becoming ready is dropped
	// so the next turn rebuilds instead of resuming a broken agent.md.
	convReady bool
	// maxBaselineBytes caps agent.md plus eager tool schema bytes on rebuild.
	// Zero uses agyDefaultBaselineBytes(modelID); a maxMessageTokens failure
	// lowers it for the rest of the session.
	maxBaselineBytes int
	// toolsKey is the tool set the conversation's agent declares eager;
	// serverKey the one the MCP server serves.
	toolsKey  string
	serverKey string
	rebase    bool
	// effort is the --effort the latest request asks for; childEffort the
	// one the running child started with.
	effort      string
	childEffort string
	// results numbers the oversized tool results saved under dir; savedResults
	// deduplicates them across live calls and rebuilds.
	results      int
	savedResults map[[32]byte]string
	// consumed marks the last request content the child has been sent.
	consumed ccMark
	// pending maps a yielded FunctionCall id to the call agy is blocked on.
	pending map[string]*agyCall
	// inTurn is set from the user message that starts a child's turn to the
	// result that ends it.
	inTurn bool
	closed bool
}

func newAntigravityModel(binary, modelID string, sink ObservedToolSink) *antigravityModel {
	return &antigravityModel{
		binary:  binary,
		modelID: modelID,
		sink:    sink,
		pending: map[string]*agyCall{},
	}
}

func (m *antigravityModel) Name() string { return m.modelID }

// Close stops the child, shuts the MCP server, deletes every conversation the
// model's children saved, and removes the private directory. Idempotent.
func (m *antigravityModel) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	m.stopChildLocked()
	if m.mcp != nil {
		m.mcp.close()
	}
	for _, id := range m.created {
		AntigravityDeleteConversation(m.binary, id)
	}
	m.created, m.conversation = nil, ""
	if m.dir != "" {
		_ = os.RemoveAll(m.dir)
	}
	return nil
}

// RebaseHistory implements HistoryRebaser: ask rewrote the history it sends
// (compaction), so the next GenerateContent starts a new conversation from
// that call's request.
func (m *antigravityModel) RebaseHistory() {
	m.mu.Lock()
	m.rebase = true
	m.mu.Unlock()
}

// CloseTurn implements TurnCloser. ADK's turn is over; if the child's is not
// — it is generating, or blocked on a tool result ADK will never send — it is
// interrupted, so the next user message starts a turn of its own.
func (m *antigravityModel) CloseTurn() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inTurn || len(m.pending) > 0 {
		m.interruptLocked()
	}
}

func (m *antigravityModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		for attempt := range agyMaxBudgetRetries + 1 {
			if ctx.Err() != nil {
				yield(nil, ctx.Err())
				return
			}
			info, err := m.send(req)
			if err != nil {
				yield(nil, err)
				return
			}
			budgetErr := m.readStep(ctx, stream, yield)
			if budgetErr == nil {
				return
			}
			if attempt == agyMaxBudgetRetries || !m.shrinkBaselineBudget(info) {
				yield(nil, budgetErr)
				return
			}
		}
	}
}

// shrinkBaselineBudget lowers the rebuild baseline cap after agy rejects a
// conversation with maxMessageTokens must be positive, returning false when
// there is no history left to trim.
func (m *antigravityModel) shrinkBaselineBudget(info agySendInfo) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !info.rebuilt {
		m.rebase = true
		return true
	}
	if info.historyBytes <= 0 {
		return false
	}
	overhead := info.baselineBytes - info.historyBytes
	nextHistory := info.historyBytes / 2
	if nextHistory < agyMinHistoryBytes {
		nextHistory = 0
	}
	m.maxBaselineBytes = overhead + nextHistory
	m.rebase = true
	return true
}

// send hands the child what this call adds, continuing the conversation when
// it can and rebuilding it otherwise.
func (m *antigravityModel) send(req *model.LLMRequest) (agySendInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return agySendInfo{}, errors.New("antigravity: the model is closed")
	}
	if err := m.ensureLocked(); err != nil {
		return agySendInfo{}, err
	}
	m.effort = agyEffortFlag(m.modelID, reqEffort(req))
	tools := ccToolsFromRequest(reqTools(req))
	key := agyToolsKey(tools)
	if key != m.serverKey {
		m.mcp.setTools(tools)
		m.serverKey = key
	}
	if !m.rebase && m.conversation != "" && key == m.toolsKey {
		if start, ok := m.anchorLocked(req.Contents); ok {
			err := m.continueLocked(req.Contents, start)
			if !errors.Is(err, errAgyRebuild) {
				return agySendInfo{}, err
			}
		}
	}
	m.rebase = false
	return m.rebuildLocked(req, tools, key)
}

// ensureLocked creates the private directory and the MCP server on first use.
func (m *antigravityModel) ensureLocked() error {
	if m.dir == "" {
		dir, err := os.MkdirTemp("", "ask-agy-*")
		if err != nil {
			return fmt.Errorf("antigravity: private dir: %w", err)
		}
		m.dir = dir
	}
	if m.mcp == nil {
		s, err := newAgyMCP()
		if err != nil {
			return err
		}
		m.mcp = s
	}
	return nil
}

// anchorLocked finds where the conversation the child holds ends in
// contents: the last content it was sent, or — when that content is gone —
// its latest reply. See claudeCodeModel.anchorLocked.
func (m *antigravityModel) anchorLocked(contents []*genai.Content) (int, bool) {
	pendingIdx := ccPendingAnchorIndex(contents, m.pending)
	if i, ok := ccLocateMark(contents, m.consumed); ok {
		if pendingIdx < 0 || i <= pendingIdx {
			return i, true
		}
		return pendingIdx, true
	}
	if pendingIdx >= 0 {
		return pendingIdx, true
	}
	for i := len(contents) - 1; i >= 0; i-- {
		if isModelContent(contents[i]) {
			return i, true
		}
	}
	return 0, false
}

// continueLocked delivers what follows contents[start] to the conversation:
// function responses answer the calls agy is blocked on, per-request reminders
// and tool-rendered images ride the active tool result, and a new user message
// is written as a turn — after interrupting a turn ADK abandoned. A
// conversation whose child is gone is resumed first. It returns errAgyRebuild
// when the conversation cannot take what is new: a stopped child with no user
// message to resume on, a message too long for stdin, or a request that leaves
// the child idle or blocked on unanswered calls.
func (m *antigravityModel) continueLocked(contents []*genai.Content, start int) error {
	var users []*genai.Content
	var answers []string
	lastAnswer := ""
	results := map[string]agyCallResult{}
	lastPersisted := start
	for i := start + 1; i < len(contents); i++ {
		c := contents[i]
		switch {
		case isModelContent(c):
			lastPersisted = i
		case hasFunctionResponses(c):
			lastPersisted = i
			for _, p := range c.Parts {
				if p == nil || p.FunctionResponse == nil {
					continue
				}
				id := p.FunctionResponse.ID
				if _, ok := m.pending[id]; !ok {
					continue
				}
				text, isErr := cliToolResultText(p.FunctionResponse.Response)
				if _, seen := results[id]; !seen {
					answers = append(answers, id)
				}
				results[id] = agyCallResult{text: text, isErr: isErr}
				lastAnswer = id
			}
		case lastAnswer != "" && len(users) == 0 && ccIsReminderContent(c):
			// Fold per-request reminders onto the active tool result so they
			// do not interrupt the running child or block trailing tool images.
			if rt := ccReminderText(c); rt != "" {
				r := results[lastAnswer]
				r.text = strings.TrimSpace(r.text + "\n\n" + rt)
				results[lastAnswer] = r
			}
		case lastAnswer != "" && len(users) == 0 && ccIsToolImageContent(c):
			r := results[lastAnswer]
			for _, p := range c.Parts {
				switch {
				case p == nil:
				case p.InlineData != nil && len(p.InlineData.Data) > 0:
					r.images = append(r.images, p.InlineData)
				case p.Text != "":
					r.text = strings.TrimSpace(r.text + "\n" + p.Text)
				}
			}
			results[lastAnswer] = r
		default:
			lastPersisted = i
			users = append(users, c)
		}
	}

	if m.conn == nil && len(users) == 0 {
		return errAgyRebuild
	}
	var text string
	if len(users) > 0 {
		parts := make([]string, 0, len(users))
		for _, u := range users {
			if t := agyUserText(u, m.saveImageLocked); strings.TrimSpace(t) != "" {
				parts = append(parts, t)
			}
		}
		text = strings.Join(parts, "\n\n")
		if len(text) > agyMaxUserMessage {
			return errAgyRebuild
		}
	}
	if strings.TrimSpace(text) == "" && ((!m.inTurn && len(answers) == 0) || len(results) < len(m.pending)) {
		return errAgyRebuild
	}

	for _, id := range answers {
		call, ok := m.pending[id]
		if !ok || call == nil {
			continue
		}
		r := results[id]
		r.text = m.fitResultLocked(call.name, r.text)
		call.reply <- r
		delete(m.pending, id)
	}
	if strings.TrimSpace(text) != "" {
		if m.inTurn || len(m.pending) > 0 || (m.conn != nil && m.childEffort != m.effort) {
			m.interruptLocked()
		}
		if m.conn == nil {
			if err := m.spawnLocked(m.conversation); err != nil {
				return err
			}
		}
		m.inTurn = true
		if err := m.conn.writeUser(text); err != nil {
			return err
		}
	}
	if lastPersisted >= 0 && lastPersisted < len(contents) {
		m.consumed = ccMarkAt(contents, lastPersisted)
	}
	return nil
}

// rebuildLocked replaces the conversation with a new one whose agent carries
// req's history as text, and starts its turn: the request's newest user
// message, or agyResumeNudge when the history ends mid-turn.
func (m *antigravityModel) rebuildLocked(req *model.LLMRequest, tools []ccTool, key string) (agySendInfo, error) {
	m.dropConversationLocked()
	seed, input := ccSplitSeed(req.Contents)
	text := agyUserText(input, m.saveImageLocked)
	current := ""
	if len(text) > agyMaxUserMessage {
		current, text = text, agyCurrentNudge
	}
	if strings.TrimSpace(text) == "" {
		text = agyResumeNudge
	}
	spec := agyAgentSpec{
		Prompt:  reqSystemPrompt(req),
		Current: current,
		MCPURL:  m.mcp.url,
		Token:   m.mcp.token,
		Tools:   agyToolNames(tools),
	}
	baselineBudget := m.maxBaselineBytes
	if baselineBudget <= 0 {
		baselineBudget = agyDefaultBaselineBytes(m.modelID)
	}
	overhead := len(agyAgentMarkdown(spec)) + len(key) + agyHistoryHeaderLen
	historyBudget := max(baselineBudget-overhead, 0)
	spec.History = agyTranscriptFit(seed, historyBudget, m.saveImageLocked, m.fitResultLocked)
	md := agyAgentMarkdown(spec)
	if err := writeAgyAgentMarkdown(m.dir, md); err != nil {
		return agySendInfo{}, err
	}
	m.toolsKey = key
	if err := m.spawnLocked(""); err != nil {
		return agySendInfo{}, err
	}
	m.inTurn = true
	if err := m.conn.writeUser(text); err != nil {
		return agySendInfo{}, err
	}
	if idx := ccLastPersistedIndex(req.Contents); idx >= 0 {
		m.consumed = ccMarkAt(req.Contents, idx)
	} else {
		m.consumed = ccMark{}
	}
	return agySendInfo{
		rebuilt:       true,
		baselineBytes: len(md) + len(key),
		historyBytes:  len(spec.History),
	}, nil
}

// dropConversationLocked stops the running child and deletes the active
// conversation so the next request rebuilds from scratch.
func (m *antigravityModel) dropConversationLocked() {
	m.stopChildLocked()
	if old := m.conversation; old != "" {
		AntigravityDeleteConversation(m.binary, old)
		m.created = slices.DeleteFunc(m.created, func(id string) bool { return id == old })
		m.conversation = ""
	}
	m.convReady = false
}

// spawnLocked starts a child on the agent in the private workspace, resuming
// conversation when it is set.
func (m *antigravityModel) spawnLocked(conversation string) error {
	argv := agyArgv(m.modelID, m.effort, filepath.Join(m.dir, "agy.log"), conversation)
	conn, err := agyDial(AntigravityStartArgs{
		Binary: m.binary,
		Argv:   argv,
		Dir:    agyWorkspace(m.dir),
		Env:    agySessionEnv(),
	})
	if err != nil {
		return err
	}
	m.conn = conn
	m.childEffort = m.effort
	m.pending = map[string]*agyCall{}
	return nil
}

// interruptLocked ends the child's turn (agy cancels its in-flight MCP call
// and exits) and refuses every call it was blocked on. The calls are refused
// before the wait: a client shutting down can block on a call still held. The
// conversation survives; the next message resumes it.
func (m *antigravityModel) interruptLocked() {
	conn := m.conn
	m.conn = nil
	if conn != nil {
		conn.signalInterrupt()
	}
	m.refuseLocked()
	if conn != nil {
		conn.waitExit(agyInterruptGrace)
	}
}

func (m *antigravityModel) interrupt() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.interruptLocked()
}

// stopChildLocked refuses the child's calls and kills it, if any.
func (m *antigravityModel) stopChildLocked() {
	conn := m.conn
	m.conn = nil
	m.refuseLocked()
	if conn != nil {
		_ = conn.stop()
	}
}

func (m *antigravityModel) refuseLocked() {
	for id, c := range m.pending {
		c.reply <- agyCallResult{text: "interrupted", isErr: true}
		delete(m.pending, id)
	}
	if m.mcp != nil {
		m.mcp.refuseQueued("interrupted")
	}
	m.inTurn = false
}

// saveImageLocked writes an attachment under the private directory, named by
// its content so a rebuild that re-renders the history reuses the file.
func (m *antigravityModel) saveImageLocked(b *genai.Blob) string {
	if b == nil || len(b.Data) == 0 || m.dir == "" {
		return ""
	}
	sum := sha256.Sum256(b.Data)
	dir := filepath.Join(m.dir, "attachments")
	path := filepath.Join(dir, hex.EncodeToString(sum[:8])+agyImageExt(b.MIMEType))
	if _, err := os.Stat(path); err == nil {
		return path
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	if err := os.WriteFile(path, b.Data, 0o600); err != nil {
		return ""
	}
	return path
}

// readStep reads the child until it calls ask's tools or ends its turn,
// yielding text deltas as they stream when ADK asked for streaming. It returns
// a non-nil error only when agy rejected the turn with maxMessageTokens before
// any output was yielded, signalling GenerateContent to shrink the rebuilt
// baseline budget and retry.
func (m *antigravityModel) readStep(ctx context.Context, stream bool, yield func(*model.LLMResponse, error) bool) error {
	m.mu.Lock()
	conn := m.conn
	var calls chan *agyCall
	if m.mcp != nil {
		calls = m.mcp.calls
	}
	m.mu.Unlock()
	if conn == nil {
		yield(nil, errAgyExited)
		return nil
	}

	var text strings.Builder
	var step agyStep
	var got []*genai.FunctionCall
	reported := 0
	yielded := false
	var settle <-chan time.Time

	final := func(t string) *model.LLMResponse { return m.finalResponse(t, got, &step) }

	for {
		if len(got) > 0 && reported >= len(got) {
			m.markConvReady(conn)
			yield(final(text.String()), nil)
			return nil
		}
		select {
		case <-ctx.Done():
			m.interrupt()
			yield(nil, ctx.Err())
			return nil
		case <-conn.signIn:
			m.stopConn(conn)
			yield(nil, errAgySignIn)
			return nil
		case <-settle:
			m.markConvReady(conn)
			yield(final(text.String()), nil)
			return nil
		case call := <-calls:
			m.mu.Lock()
			m.pending[call.id] = call
			m.mu.Unlock()
			got = append(got, &genai.FunctionCall{ID: call.id, Name: call.name, Args: call.args})
			if settle == nil {
				settle = time.After(agyCallSettle)
			}
		case ev, ok := <-conn.events:
			if !ok {
				m.connExited(conn)
				if len(got) > 0 {
					m.markConvReady(conn)
					yield(final(text.String()), nil)
					return nil
				}
				select {
				case <-conn.signIn:
					yield(nil, errAgySignIn)
				default:
					yield(nil, agyExitError(conn))
				}
				return nil
			}
			m.observeConversation(ev)
			switch ev.Event {
			case "step_update":
				su := ev.StepUpdate
				if su == nil {
					continue
				}
				switch su.StepType {
				case agStepAgentResponse:
					if su.TextDelta != "" {
						text.WriteString(su.TextDelta)
						if stream {
							yielded = true
							if !yield(partialResponse(su.TextDelta, ""), nil) {
								return nil
							}
						}
					}
					if su.State == agStateDone && su.Usage != nil {
						step.add(*su.Usage)
					}
				case agStepTool:
					own, err := m.classifyTool(su)
					if err != nil {
						m.stopConn(conn)
						yield(nil, err)
						return nil
					}
					if own && su.State == agStateActive {
						reported++
					}
				}
			case "result":
				m.mu.Lock()
				if m.conn == conn {
					m.inTurn = false
				}
				m.mu.Unlock()
				r := ev.Result
				if r == nil {
					continue
				}
				if r.Status != agStatusSuccess {
					isBudget := isAgyContextBudgetError(r.Error)
					if isBudget || !m.isConvReady(conn) {
						m.dropConversation(conn)
					}
					resErr := agyResultError(r)
					if isBudget && !yielded {
						return resErr
					}
					yield(nil, resErr)
					return nil
				}
				m.markConvReady(conn)
				t := text.String()
				if t == "" {
					t = r.Response
				}
				yield(final(t), nil)
				return nil
			}
		}
	}
}

// classifyTool reports whether a tool step is a call of ask's own tools —
// served by ask's MCP server — and surfaces the native ones agy cannot drop.
// Any other native tool is an error: the run is stopped rather than let agy
// act on its own.
func (m *antigravityModel) classifyTool(su *agStepUpdate) (bool, error) {
	name := su.ToolName
	if name == "" && su.ToolInfo != nil {
		name = su.ToolInfo.Name
	}
	switch {
	case strings.HasPrefix(name, agyMCPToolPrefix):
		return true, nil
	case name == "call_mcp_tool":
		var server any
		if su.ToolInfo != nil {
			server = su.ToolInfo.Parameters["ServerName"]
		}
		if server == agyMCPServerName {
			return true, nil
		}
		return false, fmt.Errorf("antigravity: agy called MCP server %v, which ask does not provide; the run was stopped", server)
	case agyNativeTools[name]:
		m.observeNative(name, su)
		return false, nil
	default:
		return false, fmt.Errorf("antigravity: agy started its own tool %q, which ask does not allow; the run was stopped", name)
	}
}

// observeNative forwards a native tool step to the sink so the call shows in
// the session like any other.
func (m *antigravityModel) observeNative(name string, su *agStepUpdate) {
	if m.sink == nil {
		return
	}
	id := fmt.Sprintf("agy_native_%d", su.StepIndex)
	switch su.State {
	case agStateActive:
		var params map[string]any
		if su.ToolInfo != nil {
			params = su.ToolInfo.Parameters
		}
		m.sink.ObservedToolCall(id, name, params)
	case agStateDone, agStateError:
		out, isErr := "", su.State == agStateError
		if su.ToolInfo != nil {
			out = su.ToolInfo.Output
			if su.ToolInfo.Error != nil && su.ToolInfo.Error.Message != "" {
				out, isErr = su.ToolInfo.Error.Message, true
			}
		}
		m.sink.ObservedToolResult(id, name, out, isErr)
	}
}

// observeConversation records the conversation the events belong to.
func (m *antigravityModel) observeConversation(ev agEvent) {
	id := ev.ConversationID
	if id == "" && ev.StepUpdate != nil {
		id = ev.StepUpdate.ConversationID
	}
	if id == "" && ev.Result != nil {
		id = ev.Result.ConversationID
	}
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if id != m.conversation {
		m.conversation = id
	}
	if !slices.Contains(m.created, id) {
		m.created = append(m.created, id)
	}
}

// connExited records that conn's child exited on its own. Its conversation
// survives for the next message to resume.
func (m *antigravityModel) connExited(conn *agyConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn != conn {
		return
	}
	_ = conn.stop()
	m.conn = nil
	m.inTurn = false
}

func (m *antigravityModel) stopConn(conn *agyConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn == conn {
		m.stopChildLocked()
	}
}

func (m *antigravityModel) markConvReady(conn *agyConn) {
	m.mu.Lock()
	if m.conn == conn {
		m.convReady = true
	}
	m.mu.Unlock()
}

func (m *antigravityModel) isConvReady(conn *agyConn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conn == conn && m.convReady
}

func (m *antigravityModel) dropConversation(conn *agyConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn == conn {
		m.dropConversationLocked()
	}
}

func isAgyContextBudgetError(msg string) bool {
	return strings.Contains(msg, "maxMessageTokens must be positive")
}

func agyExitError(conn *agyConn) error {
	if tail := conn.stderrTail(); tail != "" {
		return fmt.Errorf("%w: %s", errAgyExited, agyLastLine(tail))
	}
	return errAgyExited
}

// agyError is a turn agy failed. agy retries a failing model call itself
// (nine attempts over about two minutes), so none is transient to ask: ask's
// retry wrapper retries a transient error without end, and every retry would
// run agy's attempts again.
type agyError struct{ msg string }

func (e agyError) Error() string   { return e.msg }
func (e agyError) Transient() bool { return false }

func agyResultError(r *agResult) error {
	switch {
	case strings.Contains(r.Error, "RESOURCE_EXHAUSTED"):
		return agyError{msg: "antigravity: " + r.Error + " The account's quota is used up (`agy -p /quota` shows it), or the backend refuses the prompt's content."}
	case r.Error != "":
		return agyError{msg: "antigravity: " + r.Error}
	case r.FinishedReason != "":
		return agyError{msg: fmt.Sprintf("antigravity: the turn ended early (%s)", r.FinishedReason)}
	default:
		return agyError{msg: fmt.Sprintf("antigravity: the turn failed (%s)", r.Status)}
	}
}

// finalResponse assembles a step's final LLMResponse: its text, the calls it
// yields, and the usage of the model calls the step made.
func (m *antigravityModel) finalResponse(text string, calls []*genai.FunctionCall, step *agyStep) *model.LLMResponse {
	var parts []*genai.Part
	if text != "" {
		parts = append(parts, &genai.Part{Text: text})
	}
	for _, c := range calls {
		parts = append(parts, &genai.Part{FunctionCall: c})
	}
	resp := &model.LLMResponse{
		Content:      &genai.Content{Role: "model", Parts: parts},
		TurnComplete: true,
	}
	if u, md, ok := step.usage(); ok {
		resp.UsageMetadata = md
		u.Model = m.modelID
		AttachUsage(resp, u)
	}
	return resp
}

// agyStep accumulates the model calls the child made during one step — one
// GenerateContent. A step is usually one call; a native tool between calls
// makes it several.
type agyStep struct {
	calls []agUsage
}

func (s *agyStep) add(u agUsage) { s.calls = append(s.calls, u) }

// usage returns the step's accounting and the genai metadata of its last
// call, with Gemini's semantics: the prompt counts cached reads, candidates
// exclude thinking, and the total is the context after the call.
func (s *agyStep) usage() (Usage, *genai.GenerateContentResponseUsageMetadata, bool) {
	if len(s.calls) == 0 {
		return Usage{}, nil, false
	}
	var u Usage
	for _, c := range s.calls {
		u.InputTokens += c.InputTokens
		u.CacheReadTokens += c.CacheReadTokens
		u.OutputTokens += c.OutputTokens
		u.ThinkingTokens += c.ThinkingTokens
	}
	last := s.calls[len(s.calls)-1]
	prompt := last.InputTokens + last.CacheReadTokens
	u.ContextTokens = prompt + last.OutputTokens
	md := &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount:        int32(prompt),
		CachedContentTokenCount: int32(last.CacheReadTokens),
		CandidatesTokenCount:    int32(max(last.OutputTokens-last.ThinkingTokens, 0)),
		ThoughtsTokenCount:      int32(last.ThinkingTokens),
		TotalTokenCount:         int32(u.ContextTokens),
	}
	return u, md, true
}

var (
	_ model.LLM      = (*antigravityModel)(nil)
	_ HistoryRebaser = (*antigravityModel)(nil)
	_ TurnCloser     = (*antigravityModel)(nil)
)

// agy passes at most about 10,160 bytes of one tool result's text to its
// model, after a timestamp header of its own, and cuts the middle out of a
// longer one into a file the session cannot page. ask cuts first: a result
// past agyMaxResultBytes keeps its first and last lines, and the lines
// between are named, with the file holding the whole result, so the model
// reads exactly those with the read tool.
const (
	agyMaxResultBytes  = 10_000
	agyResultTailBytes = 2_000
	agyResultNoteBytes = 500
)

// AntigravityToolOutputLimit is the read tool's page for a model on
// Antigravity: it leaves room under agyMaxResultBytes for the result's
// closing fields and the rules and instructions a read appends.
const AntigravityToolOutputLimit = 7_000

func (Antigravity) ToolOutputLimit() int { return AntigravityToolOutputLimit }

// fitResultLocked returns text as agy may pass it whole: text itself when it
// fits, else its head and tail around a note naming the cut lines and the
// file under the private directory that holds all of them. Identical oversized
// results reuse the same saved file across live calls and rebuilds.
func (m *antigravityModel) fitResultLocked(tool, text string) string {
	if len(text) <= agyMaxResultBytes {
		return text
	}
	path := ""
	if m.dir != "" {
		sum := sha256.Sum256([]byte(tool + "\x00" + text))
		if p, ok := m.savedResults[sum]; ok {
			if _, err := os.Stat(p); err == nil {
				path = p
			}
		}
		if path == "" {
			dir := filepath.Join(m.dir, "results")
			m.results++
			p := filepath.Join(dir, fmt.Sprintf("%d-%s.txt", m.results, agyFileName(tool)))
			if err := os.MkdirAll(dir, 0o700); err == nil && os.WriteFile(p, []byte(text), 0o600) == nil {
				path = p
				if m.savedResults == nil {
					m.savedResults = map[[32]byte]string{}
				}
				m.savedResults[sum] = p
			}
		}
	}
	return agyCutResult(text, path)
}

// agyCutResult keeps text's head and tail, at line boundaries, around a note
// naming the lines cut and where the whole of text is saved.
func agyCutResult(text, path string) string {
	headEnd := agyCutBefore(text, agyMaxResultBytes-agyResultTailBytes-agyResultNoteBytes)
	tailStart := len(text) - agyResultTailBytes
	if i := strings.IndexByte(text[tailStart:], '\n'); i >= 0 && tailStart+i+1 < len(text) {
		tailStart += i + 1
	} else {
		for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
			tailStart++
		}
	}
	tailStart = max(tailStart, headEnd)
	first := strings.Count(text[:headEnd], "\n") + 1
	last := strings.Count(text[:tailStart], "\n")
	if tailStart > 0 && text[tailStart-1] != '\n' {
		last++
	}
	last = max(last, first)
	total := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		total++
	}
	where := "it could not be saved"
	if path != "" {
		where = fmt.Sprintf("the whole result is saved at %s: read those lines with the read tool (offset %d, limit %d)", path, first, last-first+1)
	}
	head := text[:headEnd]
	if head != "" && !strings.HasSuffix(head, "\n") {
		head += "\n"
	}
	note := fmt.Sprintf("[… lines %d-%d of %d (%d of %d bytes) cut to fit the %d-byte limit on one tool result; %s …]\n",
		first, last, total, tailStart-headEnd, len(text), agyMaxResultBytes, where)
	return head + note + text[tailStart:]
}

// agyCutBefore is the end of text's longest prefix of whole lines within
// limit bytes, or of its longest whole-rune prefix when the first line alone
// is longer.
func agyCutBefore(text string, limit int) int {
	if len(text) <= limit {
		return len(text)
	}
	if i := strings.LastIndexByte(text[:limit], '\n'); i >= 0 {
		return i + 1
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return limit
}

// agyFileName is tool as a file-name fragment.
func agyFileName(tool string) string {
	b := []byte(tool)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			b[i] = '_'
		}
	}
	if len(b) == 0 {
		return "result"
	}
	return string(b)
}

var _ ToolOutputLimiter = Antigravity{}
