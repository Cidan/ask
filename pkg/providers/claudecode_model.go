package providers

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

var errCCRebuild = errors.New("claude-code: rebuild the child")

// ccBatchWindow is how long the adapter waits after the first tools/call of a
// step for sibling calls before yielding the batch. Read-only tools arrive
// together (parallel); a serial tool arrives alone and this window just
// elapses. Small enough to be invisible, large enough to coalesce a burst.
var ccBatchWindow = 30 * time.Millisecond

// claudeCodeModel is the ADK model.LLM backed by one forked `claude -p`. It
// runs in lock-step with ADK's function-call loop: each GenerateContent feeds
// the contents ADK added since the last call to the child, then reads the
// child until a batch of tool calls (yielded as FunctionCalls) or the turn's
// result (yielded as final text). The child holds its own conversation
// history, so only new content is ever sent — until RebaseHistory, after which
// the next call replaces the child with one seeded from that call's request.
type claudeCodeModel struct {
	binary     string
	modelID    string
	cwd        string
	callPrefix string

	nativeWebSearch bool             // pass --tools WebSearch to the child
	sink            ObservedToolSink // renders native tool activity; may be nil

	mu         sync.Mutex
	conn       ccConn
	procCancel context.CancelFunc // cancels the child's own lifetime context
	started    bool
	// rebase makes the next GenerateContent rebuild the child from its
	// request (see RebaseHistory).
	rebase bool
	tools  []ccTool // served on the child's tools/list
	// consumed marks the last request content the child has been sent. The
	// next call sends what follows it; see drainLocked.
	consumed ccMark
	// pending maps a tool_use id to the control-request id ask must answer
	// with that tool's result.
	pending map[string]ccPending
	// nativeCalls maps a native (non-MCP) tool_use id to its tool name, so a
	// later tool_result frame can be matched and surfaced. Only touched from
	// readStep (one GenerateContent at a time), so it needs no lock.
	nativeCalls map[string]string
	// sysPromptPath is the temp file passed to the child as
	// --system-prompt-file; seedPath the transcript passed as --resume.
	// Both are removed when the child is torn down (and on a failed spawn).
	sysPromptPath string
	seedPath      string

	// inTurn is set while the child is running a turn: from the user frame
	// that starts one to the result frame that ends it.
	inTurn bool
	// staleResults counts result frames still to come from turns ask
	// interrupted. The CLI answers an interrupt with a result frame; left
	// unread it would end the next turn before that turn's own frames.
	staleResults int
	// costSeen is the child's cumulative total_cost_usd at its last result
	// frame. costCarry is reported cost not yet attached to a response — an
	// interrupted turn's, or a replaced child's — and costPending marks that
	// a result frame's cost is waiting to be attached, even a zero one.
	costSeen    float64
	costCarry   float64
	costPending bool
}

type ccPending struct {
	requestID string
	innerID   json.RawMessage
}

func newClaudeCodeModel(binary, modelID, cwd string, nativeWebSearch bool, sink ObservedToolSink) *claudeCodeModel {
	return &claudeCodeModel{
		binary:          binary,
		modelID:         modelID,
		cwd:             cwd,
		callPrefix:      rand.Text()[:12],
		nativeWebSearch: nativeWebSearch,
		sink:            sink,
		pending:         map[string]ccPending{},
		nativeCalls:     map[string]string{},
	}
}

func (m *claudeCodeModel) Name() string { return m.modelID }

// Close terminates the child. Idempotent.
func (m *claudeCodeModel) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked(false)
}

// RebaseHistory implements HistoryRebaser: ask rewrote the history it sends
// (compaction), so the next GenerateContent replaces the child with one
// seeded from that call's request rather than appending to what the current
// child holds.
func (m *claudeCodeModel) RebaseHistory() {
	m.mu.Lock()
	m.rebase = true
	m.mu.Unlock()
}

// CloseTurn implements TurnCloser. ADK's turn is over; if the child's is not
// — it is generating, or blocked on a tool result ADK will never send — it is
// interrupted, so the next user content starts a turn of its own instead of
// steering the one the user stopped.
func (m *claudeCodeModel) CloseTurn() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inTurn || len(m.pending) > 0 {
		m.interruptLocked()
	}
}

// ResolveContextWindow implements ContextWindowResolver. It first waits,
// bounded by ctx, for the probe BuildModel started, so the first call of a
// resumed session is not measured against the catalog's guess.
func (m *claudeCodeModel) ResolveContextWindow(ctx context.Context) int64 {
	awaitClaudeCodeWindowProbe(ctx, m.modelID)
	return ClaudeCode{}.ContextWindow(m.modelID)
}

func (m *claudeCodeModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if err := m.send(req); err != nil {
			yield(nil, err)
			return
		}
		m.readStep(ctx, stream, yield)
	}
}

// send hands the child what this call adds. A running child is sent only the
// contents that follow what it already holds; a first call, the first after
// RebaseHistory, or a request that shares nothing with the child (a workflow
// loop's next iteration) starts a child from the request's whole history.
func (m *claudeCodeModel) send(req *model.LLMRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tools = ccToolsFromRequest(reqTools(req))
	if m.started && m.conn != nil && !m.rebase {
		if start, ok := m.anchorLocked(req.Contents); ok {
			err := m.drainLocked(req.Contents, start)
			if !errors.Is(err, errCCRebuild) {
				return err
			}
		}
	}
	// The old child is killed, so its exit status is always an error.
	_ = m.stopLocked(true)
	m.rebase = false
	return m.spawnLocked(req)
}

// spawnLocked starts a child seeded with req's history and writes the user
// message that runs its first turn: the request's newest user content, or
// ccSeedNudge when the history ends mid-turn on a tool result. The child's MCP
// initialize/tools_list and the system/init frame are served lazily by
// readStep as they arrive, so spawning never blocks on them. Caller holds
// m.mu.
func (m *claudeCodeModel) spawnLocked(req *model.LLMRequest) error {
	seed, input := ccSplitSeed(req.Contents)
	sysPath, err := writeClaudeSystemPromptFile(reqSystemPrompt(req))
	if err != nil {
		return err
	}
	seedPath, err := writeClaudeSeedFile(seed, m.cwd)
	if err != nil {
		_ = os.Remove(sysPath)
		return err
	}
	argv := ccArgv(m.modelID, reqEffort(req), sysPath, seedPath, m.nativeWebSearch)
	// The child lives for the model's lifetime, not one turn: dial with a
	// context derived from Background and cancelled only by Close. Binding it
	// to the per-turn ctx (which the TUI cancels at turn end) would kill the
	// child between turns and the next write would hit a broken pipe.
	procCtx, cancel := context.WithCancel(context.Background())
	conn, err := ccDial(procCtx, ClaudeCodeStartArgs{
		Binary: m.binary,
		Argv:   argv,
		Dir:    m.cwd,
		Env:    ccSessionEnv(),
	})
	if err != nil {
		cancel()
		_ = os.Remove(sysPath)
		if seedPath != "" {
			_ = os.Remove(seedPath)
		}
		return err
	}
	m.conn = conn
	m.procCancel = cancel
	m.started = true
	m.sysPromptPath = sysPath
	m.seedPath = seedPath
	m.pending = map[string]ccPending{}
	m.nativeCalls = map[string]string{}
	if err := conn.send(ccControlEnvelope{
		Type:      "control_request",
		RequestID: "init",
		Request:   map[string]any{"subtype": "initialize", "hooks": nil},
	}); err != nil {
		return err
	}
	wrote, err := m.writeUserContent(input)
	if err != nil {
		return err
	}
	if !wrote {
		if err := m.writeUserText(ccSeedNudge); err != nil {
			return err
		}
	}
	if idx := ccLastPersistedIndex(req.Contents); idx >= 0 {
		m.consumed = ccMarkAt(req.Contents, idx)
	} else {
		m.consumed = ccMark{}
	}
	return nil
}

// anchorLocked finds where the child's history ends in contents: the last
// persisted content it was sent, or — when that content is gone — its latest
// reply. When the child is blocked on pending calls, the anchor never advances
// past the model content carrying those calls. Caller holds m.mu.
func (m *claudeCodeModel) anchorLocked(contents []*genai.Content) (int, bool) {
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

// drainLocked sends what follows contents[start]: function responses answer
// pending tool calls; a user content is written as a user frame (interrupting
// any abandoned pending calls first); model contents are the child's own
// replies and are skipped. Returns errCCRebuild when pending calls remain
// unanswered so the caller replaces the child rather than deadlocking in
// readStep. Caller holds m.mu.
func (m *claudeCodeModel) drainLocked(contents []*genai.Content, start int) error {
	answered := false
	sawUser := false
	lastPersisted := start
	for i := start + 1; i < len(contents); i++ {
		c := contents[i]
		switch {
		case isModelContent(c):
			lastPersisted = i
		case hasFunctionResponses(c):
			lastPersisted = i
			for _, p := range c.Parts {
				if p != nil && p.FunctionResponse != nil {
					if m.answerCall(p.FunctionResponse) {
						answered = true
					}
				}
			}
		default:
			ephemeral := answered && !sawUser && (ccIsReminderContent(c) || ccIsToolImageContent(c))
			if !ephemeral {
				sawUser = true
				lastPersisted = i
			}
			if len(m.pending) > 0 {
				m.interruptLocked() // ADK abandoned the turn; unblock the child
			}
			if _, err := m.writeUserContent(c); err != nil {
				return err
			}
		}
	}
	if len(m.pending) > 0 {
		return errCCRebuild
	}
	if lastPersisted >= 0 && lastPersisted < len(contents) {
		m.consumed = ccMarkAt(contents, lastPersisted)
	}
	return nil
}

// ccSettleGrace bounds how long replacing a child waits for the result frames
// of the turns it interrupts. The CLI answers an interrupt at once; the wait
// only matters for a child that has stopped answering.
var ccSettleGrace = 2 * time.Second

// stopLocked tears down the child, if any, and removes its temp files. With
// settle, a child being replaced mid-turn is interrupted and its outstanding
// result frames read first, so the cost of the calls it already made is
// carried to the next response instead of dying with it. Caller holds m.mu.
func (m *claudeCodeModel) stopLocked(settle bool) error {
	for _, p := range []*string{&m.sysPromptPath, &m.seedPath} {
		if *p != "" {
			_ = os.Remove(*p)
			*p = ""
		}
	}
	m.consumed = ccMark{}
	if m.conn == nil {
		return nil
	}
	if settle {
		m.interruptLocked()
		m.settleLocked()
	} else {
		// Best-effort interrupt so any in-flight turn unwinds before the kill.
		_ = m.conn.send(ccControlEnvelope{Type: "control_request", RequestID: "close", Request: map[string]any{"subtype": "interrupt"}})
	}
	err := m.conn.close()
	if m.procCancel != nil {
		m.procCancel()
		m.procCancel = nil
	}
	m.conn = nil
	m.started = false
	m.pending = map[string]ccPending{}
	m.inTurn, m.staleResults, m.costSeen = false, 0, 0
	return err
}

// settleLocked reads the child's outstanding result frames — one per turn ask
// interrupted — and carries their cost. Caller holds m.mu, and no read is in
// flight: it only runs between steps.
func (m *claudeCodeModel) settleLocked() {
	deadline := time.After(ccSettleGrace)
	for m.staleResults > 0 {
		select {
		case <-deadline:
			return
		case fr, ok := <-m.conn.frames():
			if !ok {
				return
			}
			if fr.Type != "result" {
				continue
			}
			if fr.TotalCostUSD > m.costSeen {
				m.costCarry += fr.TotalCostUSD - m.costSeen
				m.costSeen = fr.TotalCostUSD
			}
			m.staleResults--
		}
	}
}

// readStep reads child frames until a tool-call batch or the turn result,
// yielding partial text/thinking as it streams. Caller holds no lock; readStep
// takes it only for short mutations.
func (m *claudeCodeModel) readStep(ctx context.Context, stream bool, yield func(*model.LLMResponse, error) bool) {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		yield(nil, errChildExited)
		return
	}

	var text, thought strings.Builder
	var calls []*genai.FunctionCall
	var step ccStep
	var batch <-chan time.Time

	final := func() *model.LLMResponse {
		return m.finalResponse(text.String(), thought.String(), calls, &step, nil)
	}

	for {
		select {
		case <-ctx.Done():
			m.interrupt()
			yield(nil, ctx.Err())
			return
		case <-batch:
			yield(final(), nil)
			return
		case fr, ok := <-conn.frames():
			if !ok {
				if len(calls) > 0 || text.Len() > 0 {
					yield(final(), nil)
					return
				}
				yield(nil, m.exitError())
				return
			}
			if m.discarding() {
				// Everything up to an interrupted turn's result frame is that
				// turn's — the partial reply it had written, the interrupt's
				// echo — and none of it belongs to this step.
				m.discardFrame(conn, fr)
				continue
			}
			switch fr.Type {
			case "stream_event":
				step.observeEvent(fr.Event)
				// Partial deltas are live-display only, and only when ADK asked
				// for streaming (RunConfig StreamingModeSSE). In non-streaming
				// mode ADK/consumers accumulate every text event, so yielding
				// partials there would double the text against the final. The
				// completed text is accumulated from the assistant frames.
				if !stream {
					continue
				}
				if d, t := ccDelta(fr.Event); d != "" {
					if t == "thinking" {
						if !yield(partialResponse("", d), nil) {
							return
						}
					} else if !yield(partialResponse(d, ""), nil) {
						return
					}
				}
			case "assistant":
				at, ath, u := ccAssistantContent(fr.Message)
				text.WriteString(at)
				thought.WriteString(ath)
				step.observeFrame(u)
				m.observeToolUses(fr.Message)
			case "user":
				// The child echoes results of tools it ran natively (its
				// WebSearch fallback) as tool_result blocks on user frames.
				// MCP results ride the bridge, not this path, so only calls we
				// surfaced are matched.
				m.observeToolResults(fr.Message)
			case "control_request":
				call := m.handleControl(conn, fr)
				if call != nil {
					calls = append(calls, call)
					if batch == nil {
						batch = time.After(ccBatchWindow)
					}
				}
			case "result":
				if w := ccContextWindowFromModelUsage(fr.ModelUsage); w > 0 {
					observeClaudeCodeContextWindow(m.modelID, w)
				}
				if m.takeResult(fr.TotalCostUSD) {
					// The answer to an interrupt ask sent earlier, not this
					// turn's end: its cost and window are kept, the frame is
					// not.
					continue
				}
				// result.result is the turn's authoritative final text; the
				// streamed assistant blocks are its live preview. result.usage
				// is cumulative across every call of the turn, so it only
				// stands in for a turn that reported no call of its own.
				finalText := fr.Result
				if finalText == "" {
					finalText = text.String()
				}
				yield(m.finalResponse(finalText, thought.String(), calls, &step, fr.Usage), nil)
				return
			}
		}
	}
}

// discarding reports whether the frames being read still belong to a turn ask
// interrupted: the CLI answers an interrupt by finishing the turn's frames —
// whatever partial reply it had written, the interrupt's echo — and then its
// result frame.
func (m *claudeCodeModel) discarding() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.staleResults > 0
}

// discardFrame consumes one frame of an interrupted turn. Its result frame
// carries the turn's cost and closes it; a tool call it raced out is refused
// on its own — never by another interrupt, which would land on the turn now
// being read — and the bridge's other requests are still answered.
func (m *claudeCodeModel) discardFrame(conn ccConn, fr ccFrame) {
	switch fr.Type {
	case "result":
		if w := ccContextWindowFromModelUsage(fr.ModelUsage); w > 0 {
			observeClaudeCodeContextWindow(m.modelID, w)
		}
		m.takeResult(fr.TotalCostUSD)
	case "control_request":
		var req ccControlRequest
		var msg ccJSONRPC
		if json.Unmarshal(fr.Request, &req) == nil && req.Subtype == "mcp_message" &&
			json.Unmarshal(req.Message, &msg) == nil && msg.Method == "tools/call" {
			m.mu.Lock()
			m.refuseCallLocked(conn, ccPending{requestID: fr.RequestID, innerID: msg.ID})
			m.mu.Unlock()
			return
		}
		m.handleControl(conn, fr)
	}
}

// handleControl answers an MCP bridge request and, for a tools/call, returns
// the FunctionCall to yield (the child is now blocked awaiting our reply, which
// the next GenerateContent sends from ADK's FunctionResponse).
func (m *claudeCodeModel) handleControl(conn ccConn, fr ccFrame) *genai.FunctionCall {
	var req ccControlRequest
	if err := json.Unmarshal(fr.Request, &req); err != nil {
		return nil
	}
	switch req.Subtype {
	case "can_use_tool":
		// ask is the permission gate inside its tools; always allow here.
		_ = conn.send(ccControlEnvelope{Type: "control_response", Response: map[string]any{
			"subtype": "success", "request_id": fr.RequestID,
			"response": map[string]any{"behavior": "allow", "updatedInput": req.Input},
		}})
		return nil
	case "mcp_message":
		return m.handleMCP(conn, fr.RequestID, req.Message)
	default:
		_ = conn.send(ccControlEnvelope{Type: "control_response", Response: map[string]any{
			"subtype": "success", "request_id": fr.RequestID, "response": map[string]any{},
		}})
		return nil
	}
}

func (m *claudeCodeModel) handleMCP(conn ccConn, requestID string, raw json.RawMessage) *genai.FunctionCall {
	var msg ccJSONRPC
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil
	}
	reply := func(result any) {
		_ = conn.send(ccControlEnvelope{Type: "control_response", Response: map[string]any{
			"subtype": "success", "request_id": requestID,
			"response": map[string]any{"mcp_response": map[string]any{
				"jsonrpc": "2.0", "id": msg.ID, "result": result,
			}},
		}})
	}
	switch msg.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		reply(ccMCPInitializeResult(p.ProtocolVersion))
	case "tools/list":
		m.mu.Lock()
		tools := m.tools
		m.mu.Unlock()
		reply(map[string]any{"tools": tools})
	case "tools/call":
		var p ccToolsCallParams
		_ = json.Unmarshal(msg.Params, &p)
		id := p.Meta.ToolUseID
		if id == "" {
			id = fmt.Sprintf("cc_%s_%s", m.callPrefix, requestID)
		}
		m.mu.Lock()
		m.pending[id] = ccPending{requestID: requestID, innerID: msg.ID}
		m.mu.Unlock()
		args := p.Arguments
		if args == nil {
			args = map[string]any{}
		}
		return &genai.FunctionCall{ID: id, Name: p.Name, Args: args}
	default:
		if len(msg.ID) == 0 {
			// notification (no id): ack the carrying control request.
			_ = conn.send(ccControlEnvelope{Type: "control_response", Response: map[string]any{
				"subtype": "success", "request_id": requestID,
				"response": map[string]any{"mcp_response": map[string]any{}},
			}})
		} else {
			_ = conn.send(ccControlEnvelope{Type: "control_response", Response: map[string]any{
				"subtype": "error", "request_id": requestID, "error": "unknown method " + msg.Method,
			}})
		}
	}
	return nil
}

// answerCall delivers a tool result back to the child as the reply to its
// pending tools/call, returning whether fr matched a pending call. Caller holds m.mu.
func (m *claudeCodeModel) answerCall(fr *genai.FunctionResponse) bool {
	p, ok := m.pending[fr.ID]
	if !ok || m.conn == nil {
		return false
	}
	delete(m.pending, fr.ID)
	text, isErr := cliToolResultText(fr.Response)
	if text == "" {
		text = "(no output)"
	}
	_ = m.conn.send(ccControlEnvelope{Type: "control_response", Response: map[string]any{
		"subtype": "success", "request_id": p.requestID,
		"response": map[string]any{"mcp_response": map[string]any{
			"jsonrpc": "2.0", "id": p.innerID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": text}},
				"isError": isErr,
			},
		}},
	}})
	return true
}

func (m *claudeCodeModel) interrupt() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.interruptLocked()
}

// interruptLocked sends an interrupt and fails every pending call so the child
// unwinds the turn. A turn it cuts short still ends with a result frame, which
// the next read must skip rather than take for its own. Caller holds m.mu.
func (m *claudeCodeModel) interruptLocked() {
	if m.conn == nil {
		return
	}
	_ = m.conn.send(ccControlEnvelope{Type: "control_request", RequestID: "int", Request: map[string]any{"subtype": "interrupt"}})
	if m.inTurn {
		m.inTurn = false
		m.staleResults++
	}
	for id, p := range m.pending {
		m.refuseCallLocked(m.conn, p)
		delete(m.pending, id)
	}
}

// refuseCallLocked answers a tool call nothing will run with an
// "interrupted" error. Caller holds m.mu.
func (m *claudeCodeModel) refuseCallLocked(conn ccConn, p ccPending) {
	_ = conn.send(ccControlEnvelope{Type: "control_response", Response: map[string]any{
		"subtype": "success", "request_id": p.requestID,
		"response": map[string]any{"mcp_response": map[string]any{
			"jsonrpc": "2.0", "id": p.innerID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "interrupted"}},
				"isError": true,
			},
		}},
	}})
}

// observeToolUses forwards native tool calls in an assistant frame to the sink
// and records their ids so the matching result can be surfaced. No-op without a
// sink.
func (m *claudeCodeModel) observeToolUses(raw json.RawMessage) {
	if m.sink == nil {
		return
	}
	for _, tu := range ccAssistantToolUses(raw) {
		m.nativeCalls[tu.ID] = tu.Name
		m.sink.ObservedToolCall(tu.ID, tu.Name, tu.Input)
	}
}

// observeToolResults forwards the results of native calls (matched by id) to
// the sink. Results for ids we did not surface (MCP tools, handled by the
// bridge) are ignored. No-op without a sink.
func (m *claudeCodeModel) observeToolResults(raw json.RawMessage) {
	if m.sink == nil {
		return
	}
	for _, tr := range ccUserToolResults(raw) {
		name, ok := m.nativeCalls[tr.ToolUseID]
		if !ok {
			continue
		}
		delete(m.nativeCalls, tr.ToolUseID)
		m.sink.ObservedToolResult(tr.ToolUseID, name, tr.Text, tr.IsError)
	}
}

func (m *claudeCodeModel) exitError() error {
	tail := ""
	if m.conn != nil {
		tail = m.conn.stderrTail()
	}
	if tail != "" {
		return fmt.Errorf("%w: %s", errChildExited, tail)
	}
	return errChildExited
}

// ---- writers (caller holds m.mu) ----

// writeUserContent writes c's text and images as one user frame. It reports
// false, writing nothing, when c carries neither.
func (m *claudeCodeModel) writeUserContent(c *genai.Content) (bool, error) {
	if c == nil {
		return false, nil
	}
	var blocks []ccBlock
	for _, p := range c.Parts {
		if p == nil {
			continue
		}
		switch {
		case p.Text != "":
			blocks = append(blocks, ccBlock{Type: "text", Text: p.Text})
		case p.InlineData != nil && len(p.InlineData.Data) > 0:
			blocks = append(blocks, ccBlock{Type: "image", Source: &ccImageSource{
				Type: "base64", MediaType: p.InlineData.MIMEType,
				Data: base64.StdEncoding.EncodeToString(p.InlineData.Data),
			}})
		}
	}
	if len(blocks) == 0 {
		return false, nil
	}
	m.inTurn = true
	return true, m.conn.send(ccUserFrame{Type: "user", Message: ccUserMessage{Role: "user", Content: blocks}})
}

func (m *claudeCodeModel) writeUserText(text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	m.inTurn = true
	return m.conn.send(ccUserFrame{Type: "user", Message: ccUserMessage{
		Role: "user", Content: []ccBlock{{Type: "text", Text: text}},
	}})
}

// partialResponse is a live streaming delta: display only, no usage.
func partialResponse(text, thought string) *model.LLMResponse {
	var parts []*genai.Part
	if thought != "" {
		parts = append(parts, &genai.Part{Thought: true, Text: thought})
	}
	if text != "" {
		parts = append(parts, &genai.Part{Text: text})
	}
	return &model.LLMResponse{
		Content: &genai.Content{Role: "model", Parts: parts},
		Partial: true,
	}
}

// finalResponse assembles a step's final LLMResponse: its content, the genai
// usage metadata of the step's last call, and the step's usage record, which
// carries the cost the CLI reported when one is due (see takeResult).
// fallback stands for the step's only call when the child reported no other
// usage for it (a result frame alone).
func (m *claudeCodeModel) finalResponse(text, thought string, calls []*genai.FunctionCall, step *ccStep, fallback *ccUsage) *model.LLMResponse {
	var parts []*genai.Part
	if thought != "" {
		parts = append(parts, &genai.Part{Thought: true, Text: thought})
	}
	if text != "" {
		parts = append(parts, &genai.Part{Text: text})
	}
	for _, c := range calls {
		parts = append(parts, &genai.Part{FunctionCall: c})
	}
	resp := &model.LLMResponse{
		Content:      &genai.Content{Role: "model", Parts: parts},
		Partial:      false,
		TurnComplete: true,
	}
	u, md, ok := step.usage(fallback)
	if ok {
		resp.UsageMetadata = md
	}
	if cost, pending := m.takeCost(); pending {
		u.CostUSD = cost
		u.CostSource = CostReported
		ok = true
	}
	if ok {
		u.Model = m.modelID
		AttachUsage(resp, u)
	}
	return resp
}

// takeResult accounts a result frame's cost and reports whether the frame is
// the late answer to an interrupt (so not the end of the turn being read).
// total_cost_usd is cumulative over the child's life, so a turn's cost is the
// difference from the last one seen.
func (m *claudeCodeModel) takeResult(total float64) (stale bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if total > m.costSeen {
		m.costCarry += total - m.costSeen
		m.costSeen = total
	}
	m.costPending = true
	if m.staleResults > 0 {
		m.staleResults--
		return true
	}
	m.inTurn = false
	return false
}

// takeCost hands over the reported cost waiting to be attached to a response.
func (m *claudeCodeModel) takeCost() (float64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cost, pending := m.costCarry, m.costPending || m.costCarry > 0
	m.costCarry, m.costPending = 0, false
	return cost, pending
}

// ccContextWindowFromModelUsage returns the largest contextWindow reported in a
// result frame's modelUsage map (the turn's primary model has the largest
// window; any smaller helper model the CLI used stays below it), or 0 if none.
func ccContextWindowFromModelUsage(mu map[string]ccModelUsage) int64 {
	var max int64
	for _, u := range mu {
		if u.ContextWindow > max {
			max = u.ContextWindow
		}
	}
	return max
}

var (
	_ model.LLM             = (*claudeCodeModel)(nil)
	_ HistoryRebaser        = (*claudeCodeModel)(nil)
	_ ContextWindowResolver = (*claudeCodeModel)(nil)
)
