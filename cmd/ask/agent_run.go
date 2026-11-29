package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/Cidan/ask/pkg/config"
	"github.com/Cidan/ask/pkg/engine"
	"github.com/Cidan/ask/pkg/memory"
	"github.com/Cidan/ask/pkg/providers"
	"github.com/Cidan/ask/pkg/tools"
	"github.com/Cidan/ask/pkg/workflow"
	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// Loop detection bounds
const (
	agentLoopWindow     = 10
	agentLoopMaxRepeats = 5
)

// agentTurn is one queued user submission.
type agentTurn struct {
	text  string
	files []engine.FilePart
}

// agentSession owns a GenAI agent session and the conversation history.
type agentSession struct {
	args            ProviderSessionArgs
	provider        providers.Provider
	model           adkmodel.LLM
	env             *agentToolEnv
	sysMu           sync.RWMutex
	system          string
	callOpts        *genai.GenerateContentConfig
	temperature     *float64
	contextWindow   int64
	maxOutputTokens int64
	modelID         string

	coreTools    []tools.Tool
	deferredBase []tools.Tool
	mcp          *mcpManager
	toolsMu      sync.Mutex
	tools        []tools.Tool
	deferred     []tools.Tool

	proc   *providerProc
	ch     chan tea.Msg
	sendCh chan agentTurn

	// chMu serializes sends to ch against its close. ch is closed by run()
	// on shutdown, but emit is called from background goroutines (post-turn
	// memory extraction, finished background jobs, subagent tasks) that can
	// outlive the turn. A plain `select { case ch <- msg: default: }` does
	// NOT guard against a closed channel — the default only covers a full
	// one — so an emit racing the close would panic with "send on closed
	// channel". The lock plus chClosed flag makes the two mutually exclusive.
	chMu     sync.Mutex
	chClosed bool

	// gate is the turn state: whether a turn runs and takes input, and
	// what the user sent it. See engine.TurnGate.
	gate engine.TurnGate

	// compactor trims the oldest turns out of the coder agent's outgoing
	// request when the conversation approaches the model's context window.
	// Workflow steps get their own (tuiWorkflowCompileConfig).
	// Nil-receiver-safe, so a session built without one (tests) simply never
	// compacts.
	compactor *engine.Compactor

	closed    chan struct{}
	closeOnce sync.Once

	// agentDone is signalled when a background sub-agent of this session
	// finishes, so an idle tab can hand the model its report.
	agentDone chan struct{}

	// subagents is the sub-agents this session started; nil for a session
	// that is itself a sub-agent.
	subagents *subagentRegistry

	sessionID string
	store     *agentSessionStore
	sessSvc   session.Service

	retryMaxRetries    int
	retryInitialDelay  time.Duration
	retryBackoffFactor float64

	// topic is the conversation's memory topic: the recall hook reads
	// it every turn and the hook's inference and the post-turn
	// extraction both update it (tabTopicMsg).
	topicMu sync.Mutex
	topic   string

	// workflowAgent, when set, replaces the ask_coder agent for this
	// session's turns: the session runs a compiled workflow graph
	// instead of a single coder agent. workflowProgress consumes the
	// same ADK event stream to drive the workflow tab's step log.
	workflowAgent    adkagent.Agent
	workflowProgress *workflow.Progress
}

func (s *agentSession) currentTopic() string {
	s.topicMu.Lock()
	defer s.topicMu.Unlock()
	return s.topic
}

// setTopic records a new topic and tells the tab; unchanged or empty
// topics are ignored.
func (s *agentSession) setTopic(topic string) {
	topic = memory.NormalizeTopic(topic)
	if topic == "" {
		return
	}
	s.topicMu.Lock()
	changed := topic != s.topic
	s.topic = topic
	s.topicMu.Unlock()
	if changed {
		s.emit(tabTopicMsg{topic: topic})
	}
}

func (s *agentSession) refreshToolset() {
	s.toolsMu.Lock()
	toolList := append([]tools.Tool(nil), s.coreTools...)
	deferred := append([]tools.Tool(nil), s.deferredBase...)
	s.toolsMu.Unlock()
	if s.mcp != nil {
		deferred = append(deferred, s.mcp.Tools()...)
	}
	s.toolsMu.Lock()
	s.tools = toolList
	s.deferred = deferred
	s.toolsMu.Unlock()
}

// reconcileMCP brings this session's live MCP manager in line with the
// current config (a browser toggle or a completed authorization), then
// refreshes the deferred toolset.
func (s *agentSession) reconcileMCP(cfg askConfig) {
	if s.mcp == nil {
		return
	}
	s.mcp.Reconcile(context.Background(), agentSessionMCPServers(s.args, cfg))
	s.refreshToolset()
}

func (s *agentSession) currentTools() []tools.Tool {
	s.toolsMu.Lock()
	defer s.toolsMu.Unlock()
	return append([]tools.Tool(nil), s.tools...)
}

func (s *agentSession) deferredTools() []tools.Tool {
	s.toolsMu.Lock()
	out := append([]tools.Tool(nil), s.deferred...)
	s.toolsMu.Unlock()
	if p := s.parentSession(); p != nil && p.mcp != nil {
		out = append(out, p.mcp.Tools()...)
	}
	return out
}

func (s *agentSession) isCoreToolName(name string) bool {
	s.toolsMu.Lock()
	defer s.toolsMu.Unlock()
	for _, t := range s.coreTools {
		if t.Name() == name {
			return true
		}
	}
	return false
}

type agentStdin struct{ s *agentSession }

func (w agentStdin) Write(p []byte) (int, error) { return len(p), nil }
func (w agentStdin) Close() error {
	w.s.shutdown()
	return nil
}

func (s *agentSession) shutdown() {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.interruptTurn()
		if s.model != nil {
			_ = engine.CloseModel(s.model)
		}
		_ = s.compactor.Close()
	})
}

// recordSpend adds calls made on the session's behalf outside its own model
// calls — sub-agents, deslop, memory extraction — to the tab's cost meter and
// to the session's usage ledger, so /resume restores the whole spend.
func (s *agentSession) recordSpend(kind string, records ...providers.Usage) {
	var cost float64
	known := false
	entries := make([]usageLedgerEntry, 0, len(records))
	for _, u := range records {
		if u.CostKnown() {
			cost += u.CostUSD
			known = true
		}
		entries = append(entries, usageLedgerEntry{Kind: kind, Usage: u})
	}
	if known {
		s.emit(costMsg{costUSD: cost})
	}
	if a := s.args.Subagent; a != nil && a.reg.parent != nil {
		a.reg.parent.recordSpend(spendSubagent, records...)
	}
	if s.store == nil {
		return
	}
	if err := s.store.appendUsageLedger(s.sessionID, s.args.Cwd, entries...); err != nil {
		debugLog("usage ledger %s: %v", s.sessionID, err)
	}
}

func (s *agentSession) interruptTurn() bool {
	return s.gate.Interrupt()
}

// isBusy reports whether a turn is running and taking input. A turn stopped
// with Esc is not, while it unwinds: what the user sends next is a turn of
// its own.
func (s *agentSession) isBusy() bool {
	return s.gate.Busy()
}

func (s *agentSession) emit(msg tea.Msg) {
	switch m := msg.(type) {
	case streamStatusMsg:
		m.proc = s.proc
		msg = m
	case assistantTextMsg:
		m.proc = s.proc
		msg = m
	case toolCallMsg:
		m.proc = s.proc
		msg = m
	case toolResultMsg:
		m.proc = s.proc
		msg = m
	case toolDiffMsg:
		m.proc = s.proc
		msg = m
	case usageMsg:
		m.proc = s.proc
		msg = m
	case costMsg:
		m.proc = s.proc
		msg = m
	case providerModelMsg:
		m.proc = s.proc
		msg = m
	case providerCwdMsg:
		m.proc = s.proc
		msg = m
	case todoUpdatedMsg:
		m.proc = s.proc
		msg = m
	case bgTaskStartedMsg:
		m.proc = s.proc
		msg = m
	case bgTaskEndedMsg:
		m.proc = s.proc
		msg = m
	case providerDoneMsg:
		m.proc = s.proc
		msg = m
	case providerExitedMsg:
		m.proc = s.proc
		msg = m
	case turnCompleteMsg:
		m.proc = s.proc
		msg = m
	case queuedMessageDrainedMsg:
		m.proc = s.proc
		msg = m
	case contextCompactedMsg:
		m.proc = s.proc
		msg = m
	case agentReportsMsg:
		m.proc = s.proc
		msg = m
	case tabTopicMsg:
		m.proc = s.proc
		msg = m
	case subagentMsg:
		m.proc = s.proc
		msg = m
	case subagentNoteMsg:
		m.proc = s.proc
		msg = m
	}
	msg = injectTabID(msg, s.args.TabID)
	if a := s.args.Subagent; a != nil {
		a.observe(msg)
		return
	}
	s.chMu.Lock()
	if !s.chClosed {
		select {
		case s.ch <- msg:
		default:
		}
	}
	s.chMu.Unlock()
	if !s.args.Background {
		agentSendToProgram(msg)
	}
}

// agentName is the name the session's agent runs under: a named agent's
// own, else ask's coding agent.
func (s *agentSession) agentName() string {
	if s.args.Agent != nil && s.args.Agent.Name != "" {
		return s.args.Agent.Name
	}
	return "ask_coder"
}

// submit hands the session a message from the user: it steers the turn that
// is running — that turn's next model call takes it, attachments included —
// or, when no turn is taking input, runs as a turn of its own. The choice is
// made under the turn's own lock, so a message sent as a turn ends, or right
// after Esc, is never stranded between the two.
func (s *agentSession) submit(text string, files []engine.FilePart) error {
	if s.gate.Steer(engine.TurnInput{Text: text, Files: files}) {
		return nil
	}
	return s.queueTurn(text, files)
}

func (s *agentSession) queueTurn(text string, files ...[]engine.FilePart) error {
	turn := agentTurn{text: text}
	for _, f := range files {
		turn.files = append(turn.files, f...)
	}
	select {
	case <-s.closed:
		return errors.New("agent session is closed")
	default:
	}
	select {
	case s.sendCh <- turn:
		return nil
	case <-s.closed:
		return errors.New("agent session is closed")
	}
}

func (s *agentSession) run() {
	defer func() {
		s.chMu.Lock()
		s.chClosed = true
		close(s.ch)
		s.chMu.Unlock()
	}()
	first := true
	runTurns := func(turn agentTurn) {
		if first {
			s.emit(providerModelMsg{model: s.modelID})
			first = false
		}
		for {
			s.runTurn(turn)
			left, ok := s.gate.End()
			if !ok {
				break
			}
			// What the user sent that the turn never took runs next,
			// ahead of anything sent after it.
			s.emit(queuedMessageDrainedMsg{text: left.Text})
			turn = agentTurn{text: left.Text, files: left.Files}
		}
	}
	for {
		select {
		case turn := <-s.sendCh:
			if a := s.args.Subagent; a != nil {
				if a.turnTaken() {
					runTurns(turn)
				}
				a.turnsSettled()
			} else {
				runTurns(turn)
			}
		case <-s.agentDone:
		case <-s.closed:
			if s.subagents != nil {
				s.subagents.closeAll()
			}
			if s.env != nil && s.env.Jobs != nil {
				s.env.Jobs.KillAll()
			}
			if s.mcp != nil {
				s.mcp.Close()
			}
			s.emit(providerExitedMsg{})
			return
		}
		for {
			turn, ok := s.pendingAgentReports()
			if !ok {
				break
			}
			runTurns(turn)
		}
	}
}

// agentFinished tells the session a background sub-agent of it finished.
func (s *agentSession) agentFinished() {
	select {
	case s.agentDone <- struct{}{}:
	default:
	}
}

// pendingAgentReports is the turn that hands the model the reports of the
// sub-agents it started and never collected, once the last of them has
// finished. The run loop asks only between turns, so a report goes either
// to agent_status inside a turn or here, never both. Only a chat tab gets
// it: a watcher run waits for its agents itself, and a workflow run's turns
// belong to its graph.
func (s *agentSession) pendingAgentReports() (agentTurn, bool) {
	if s.args.InWorkflow || s.workflowAgent != nil || s.args.Background || s.subagents == nil {
		return agentTurn{}, false
	}
	agents := s.subagents.undelivered()
	if len(agents) == 0 || !allSettled(agents) {
		return agentTurn{}, false
	}
	summary := fmt.Sprintf("reports from %d finished sub-agents delivered to the model", len(agents))
	if len(agents) == 1 {
		summary = "report from finished sub-agent " + agents[0].label + " delivered to the model"
	}
	text := subagentReportsTurn(agents)
	debugLog("tab %d: handing %d sub-agent reports to the model", s.args.TabID, len(agents))
	s.emit(agentReportsMsg{summary: summary})
	return agentTurn{text: text}, true
}

// parentSession is the session this one is a sub-agent of, or nil.
func (s *agentSession) parentSession() *agentSession {
	if a := s.args.Subagent; a != nil {
		return a.reg.parent
	}
	return nil
}

type streamToADKModel struct {
	modelID string
	client  *genai.Client
}

func (m *streamToADKModel) Name() string { return m.modelID }

func (m *streamToADKModel) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, stream bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		for chunk, err := range engine.GenerateStream(ctx, m.client, m.modelID, req.Contents, req.Config) {
			if err != nil {
				yield(nil, err)
				return
			}
			if chunk == nil {
				continue
			}
			var parts []*genai.Part
			for _, c := range chunk.Candidates {
				if c.Content != nil {
					parts = append(parts, c.Content.Parts...)
				}
			}
			resp := &adkmodel.LLMResponse{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: parts,
				},
				UsageMetadata: chunk.UsageMetadata,
				Partial:       stream,
			}
			if !yield(resp, nil) {
				return
			}
		}
	}
}

func (s *agentSession) beforeModelCallback(ctx adkagent.Context, req *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
	taken := s.gate.Take(ctx)
	if s.subagents != nil && ctx.Err() == nil {
		if notes := s.subagents.takeNotices(); len(notes) > 0 {
			taken = append([]engine.TurnInput{{Text: strings.Join(notes, "\n\n")}}, taken...)
		}
	}
	if len(taken) == 0 {
		return nil, nil
	}
	in := engine.JoinTurnInputs(taken)
	combined := in.Text
	req.Contents = append(req.Contents, in.Content())

	if s.sessSvc != nil && s.sessionID != "" {
		if getResp, err := s.sessSvc.Get(ctx, &session.GetRequest{
			AppName:   "ask",
			UserID:    "user",
			SessionID: s.sessionID,
		}); err == nil && getResp.Session != nil {
			s.sessSvc.AppendEvent(ctx, getResp.Session, &session.Event{
				LLMResponse: adkmodel.LLMResponse{
					Content: in.Content(),
				},
				Author: "user",
			})
		}
	}

	s.emit(queuedMessageDrainedMsg{text: combined})
	return nil, nil
}

// newCompactor builds a context compactor for one agent of this session — the
// coder, or one workflow step — calling llm with the given window. Every
// provider compacts the same way; a model that holds its own history is
// rebuilt from the cut view (providers.HistoryRebaser). What a cut drops goes
// into history, summarized at the cut by summarizer; the compactor owns
// history and closes it.
func (s *agentSession) newCompactor(window int64, llm adkmodel.LLM, history *engine.HistoryArchive, summarizer engine.ChunkSummarizer) *engine.Compactor {
	return engine.NewCompactor(engine.CompactOptions{
		ContextWindow: window,
		Model:         llm,
		History:       history,
		Summarizer:    summarizer,
		Notify: func(r engine.CompactionResult) {
			s.emit(contextCompactedMsg{summary: engine.CompactionSummary(r)})
		},
		OnSummarize: func(_ int, running bool) {
			s.emit(streamStatusMsg{status: engine.CompactionStatus(running)})
		},
	})
}

// chunkSummarizer summarizes this session's archived history on prov and
// modelID — the model of the agent whose history it is — charging the calls
// to the session. Nil without a provider.
func (s *agentSession) chunkSummarizer(prov providers.Provider, modelID string) engine.ChunkSummarizer {
	if prov == nil {
		return nil
	}
	return engine.ModelChunkSummarizer{
		Provider: prov,
		ModelID:  modelID,
		Effort:   s.args.Effort,
		LoadConfig: func() (config.Config, error) {
			cfg, err := loadConfig()
			return toPkgConfig(cfg), err
		},
		OnUsage: func(u providers.Usage) {
			s.recordSpend(spendCompaction, u)
		},
	}
}

// compactCallbacks adapts c to an llmagent. The before-callback keeps the
// outgoing request inside the model's context window; register it after
// beforeModelCallback: the drain appends a steering message to the end of
// req.Contents and compaction trims the front, so the two never contend, and
// draining first means a message queued this instant is measured by the cut
// rather than smuggled past it. The after-callback feeds c the model's usage.
//
// The config is read per call, the way the deslop gate in runTurn is, so
// flipping auto-compaction in /config takes effect on a live session instead
// of waiting for a restart — including a workflow graph, whose agents are
// compiled once at workflow start. Switched off, a standing cut is dropped so
// the whole history goes out again.
func compactCallbacks(c *engine.Compactor) (llmagent.BeforeModelCallback, llmagent.AfterModelCallback) {
	before := func(ctx adkagent.Context, req *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
		if cfg, _ := loadConfig(); !engine.AutoCompactEnabled(toPkgConfig(cfg)) {
			c.Reset()
			return nil, nil
		}
		return c.BeforeModel(ctx, req)
	}
	return before, c.AfterModel
}

func (s *agentSession) runTurn(turn agentTurn) {
	ctx, cancel := context.WithCancel(context.Background())
	s.gate.Begin(cancel)
	defer cancel()
	if a := s.args.Subagent; a != nil && a.stoppingRun() {
		s.gate.Interrupt()
	}

	s.emit(streamStatusMsg{status: "thinking…"})

	if expanded, ok := expandSkillInvocation(s.args.Cwd, turn.text); ok {
		turn.text = expanded
	}
	// Notices pending when the turn starts go in the turn's own message: a
	// second user content on the first call reaches a model that holds its
	// own history (claude-code) as a separate message it defers.
	if s.subagents != nil {
		if notes := s.subagents.takeNotices(); len(notes) > 0 {
			turn.text = strings.Join(append(notes, turn.text), "\n\n")
		}
	}

	activeTools := s.currentTools()
	adkTools, err := engine.AsADKTools(activeTools)
	if err != nil {
		s.emit(providerDoneMsg{
			res: providerResult{SessionID: s.sessionID, IsError: true, Result: err.Error()},
			err: err,
		})
		s.emit(turnCompleteMsg{})
		return
	}

	genaiConfig := &genai.GenerateContentConfig{}
	if s.maxOutputTokens > 0 {
		genaiConfig.MaxOutputTokens = int32(s.maxOutputTokens)
	}
	if s.callOpts != nil && s.callOpts.ThinkingConfig != nil {
		genaiConfig.ThinkingConfig = s.callOpts.ThinkingConfig
	}

	instructionProvider := engine.BuildInstructionProvider(engine.PromptOptions{
		Cwd:          s.args.Cwd,
		InWorkflow:   s.args.InWorkflow,
		SystemPrompt: s.system,
	})

	llm := s.model
	if llm == nil {
		cfg, _ := loadConfig()
		if s.provider != nil {
			built, err := engine.ModelBuilder(ctx, s.provider, toPkgConfig(cfg), s.modelID)
			if err != nil {
				s.emit(providerDoneMsg{
					res: providerResult{SessionID: s.sessionID, IsError: true, Result: err.Error()},
					err: err,
				})
				s.emit(turnCompleteMsg{})
				return
			}
			llm = built
			s.model = built
		}
	}
	if llm == nil {
		// No provider (tests): the engine.GenerateStream seam stands in
		// for the model. A real session always carries a provider.
		llm = &streamToADKModel{modelID: s.modelID}
	}

	// Display-time deslop: when enabled, each user-facing assistant block is
	// rewritten through a secondary model before it reaches the UI. The raw
	// ADK transcript is left untouched; a sidecar keyed by block hash lets
	// /resume show the same cleaned text later. Skipped when off, unconfigured,
	// or pointed at this session's own model. Fail-open: a build error here
	// just leaves deslop off for the turn.
	var (
		deslopLLM      adkmodel.LLM
		deslopProvider string
		deslopModelID  string
		deslopNew      map[string]string
	)
	if dc, _ := loadConfig(); !s.args.Background && engine.DeslopEnabled(toPkgConfig(dc)) {
		dprov, dmodel := engine.DeslopModel(toPkgConfig(dc))
		sessProv := ""
		if s.provider != nil {
			sessProv = s.provider.ID()
		}
		if dprov != "" && !engine.SameModel(dprov, dmodel, sessProv, s.modelID) {
			if p, ok := providers.Get(dprov); ok {
				if built, berr := engine.ModelBuilder(ctx, p, toPkgConfig(dc), dmodel); berr == nil {
					deslopLLM = built
					deslopProvider, deslopModelID = dprov, dmodel
					deslopNew = make(map[string]string)
					defer engine.CloseModel(deslopLLM)
				} else {
					debugLog("deslop build: %v", berr)
				}
			}
		}
	}

	var toolsets []adktool.Toolset
	if skillTS, err := engine.NewSkillToolset(ctx, s.args.Cwd); err == nil && skillTS != nil {
		toolsets = append(toolsets, skillTS)
	}

	var agentInstance adkagent.Agent
	if s.workflowAgent != nil {
		agentInstance = s.workflowAgent
	} else {
		compactBefore, compactAfter := compactCallbacks(s.compactor)
		agentInstance, err = llmagent.New(llmagent.Config{
			Name:                  s.agentName(),
			Model:                 llm,
			InstructionProvider:   instructionProvider,
			Tools:                 adkTools,
			Toolsets:              toolsets,
			GenerateContentConfig: genaiConfig,
			BeforeModelCallbacks: []llmagent.BeforeModelCallback{
				s.beforeModelCallback,
				compactBefore,
			},
			AfterModelCallbacks: []llmagent.AfterModelCallback{compactAfter},
		})
	}
	if err != nil {
		s.emit(providerDoneMsg{
			res: providerResult{SessionID: s.sessionID, IsError: true, Result: err.Error()},
			err: err,
		})
		s.emit(turnCompleteMsg{})
		return
	}

	if s.sessSvc == nil {
		providerID := providers.DefaultProviderID()
		if s.provider != nil {
			providerID = s.provider.ID()
		}
		s.sessSvc = engine.NewFileSessionService(providerID, s.args.Cwd)
	}

	r, err := engine.RunnerBuilder(agentInstance, s.sessSvc)
	if err != nil {
		s.emit(providerDoneMsg{
			res: providerResult{SessionID: s.sessionID, IsError: true, Result: err.Error()},
			err: err,
		})
		s.emit(turnCompleteMsg{})
		return
	}

	adkUserMsg := engine.TurnInput{Text: turn.text, Files: turn.files}.Content()

	var finalResponseText strings.Builder
	var lastMessage string
	var latestThoughtSig []byte
	var touchedFiles []string
	invocationID := ""

	displayNames := make(map[string]string)
	backgroundCalls := make(map[string]bool)

	for event, err := range r.Run(ctx, "user", s.sessionID, adkUserMsg, adkagent.RunConfig{}) {
		if err != nil {
			s.closeTurn(llm, invocationID, false)
			// A cancelled turn is not always reported as context.Canceled:
			// ADK can end it with a panic it recovered from its own node.
			if ctx.Err() != nil || isAgentCancel(err) {
				s.emit(providerDoneMsg{res: providerResult{SessionID: s.sessionID, Final: lastMessage}})
				s.emit(turnCompleteMsg{})
				return
			}
			s.emit(providerDoneMsg{
				res: providerResult{SessionID: s.sessionID, IsError: true, Result: err.Error()},
				err: err,
			})
			s.emit(turnCompleteMsg{})
			return
		}
		if event == nil {
			continue
		}
		if event.InvocationID != "" {
			invocationID = event.InvocationID
		}
		s.workflowProgress.Observe(event)

		// Every final model response carries its usage record, priced for
		// the provider and model that made it — which, in a workflow, is the
		// step's, not the session's.
		if u, ok := engine.ResponseUsage(&event.LLMResponse); ok && !event.Partial {
			s.emit(usageMsg{
				tokens:    u.ContextTokens,
				window:    u.ContextWindow,
				provider:  u.Provider,
				model:     u.Model,
				costUSD:   u.CostUSD,
				costKnown: u.CostKnown(),
				usage:     u,
			})
		}

		if event.LLMResponse.Content != nil {
			// The deslop unit is the whole event's assistant block — the
			// trimmed join of its non-thought text parts — which is exactly
			// what /resume reconstructs (loadTranscriptFromEvents), so the
			// live rewrite and the replay lookup share one key. Emit the
			// rewritten block once, at the first text part's position, so a
			// preamble still lands before its tool call.
			var deslopBlock string
			if deslopLLM != nil {
				var b strings.Builder
				for _, part := range event.LLMResponse.Content.Parts {
					if part != nil && !part.Thought && part.Text != "" {
						b.WriteString(part.Text)
					}
				}
				deslopBlock = strings.TrimSpace(b.String())
			}
			deslopEmitted := false
			for _, part := range event.LLMResponse.Content.Parts {
				if part == nil {
					continue
				}
				if part.Thought {
					if len(part.ThoughtSignature) > 0 {
						latestThoughtSig = part.ThoughtSignature
					}
					s.emit(streamStatusMsg{status: "thinking…"})
				} else if part.Text != "" {
					if deslopLLM != nil && deslopBlock != "" {
						if !deslopEmitted {
							deslopEmitted = true
							cleaned, dusage, derr := engine.Deslop(ctx, deslopLLM, deslopModelID, deslopBlock)
							if derr != nil {
								debugLog("deslop: %v", derr)
							}
							s.recordSpend(spendDeslop, engine.StampUsage(dusage, deslopProvider, deslopModelID))
							if cleaned != deslopBlock {
								deslopNew[deslopBlockKey(deslopBlock)] = cleaned
							}
							s.emit(assistantTextMsg{text: cleaned})
						}
					} else {
						s.emit(assistantTextMsg{text: part.Text})
					}
				}
				if part.FunctionCall != nil {
					inputMap := part.FunctionCall.Args
					name := part.FunctionCall.Name
					if engine.IsConfirmationCall(part.FunctionCall) {
						if origCall, err := engine.UnwrapConfirmationCall(part.FunctionCall); err == nil && origCall != nil {
							name = origCall.Name
							inputMap = origCall.Args
						}
					} else if name == "invoke_tool" {
						name, inputMap = unwrapInvokeToolCall(inputMap)
					}
					displayNames[part.FunctionCall.Name] = name
					touchedFiles = engine.AppendTouchedFile(touchedFiles, name, inputMap)
					bg, _ := inputMap["run_in_background"].(bool)
					if bg {
						backgroundCalls[part.FunctionCall.Name] = true
					}

					s.emit(toolCallMsg{
						name:       name,
						input:      inputMap,
						background: bg,
					})
					status := "Running…"
					if phrase := toolCallPhrase(inputMap); phrase != "" {
						status = capitalizeFirst(phrase)
					}
					s.emit(streamStatusMsg{status: status})
				}
				if part.FunctionResponse != nil {
					resStr, isErr := engine.ToolResultText(part.FunctionResponse.Response)
					dispName := part.FunctionResponse.Name
					if dn, ok := displayNames[part.FunctionResponse.Name]; ok {
						dispName = dn
					}
					exitCode, hasExit := extractExitCode(part.FunctionResponse.Response)
					s.emit(toolResultMsg{
						name:        dispName,
						output:      resStr,
						isError:     isErr,
						exitCode:    exitCode,
						hasExitCode: hasExit,
						background:  backgroundCalls[part.FunctionResponse.Name],
					})
				}
			}

			// Accumulate the turn's final result text one block per
			// non-partial event, joined with a newline — matching the
			// engine's aggregation (session.go) so a preamble and the
			// answer don't scrunch together in providerResult.Result
			// (workflow step capture, the done message).
			if !event.LLMResponse.Partial {
				var blockText strings.Builder
				answers := false
				for _, part := range event.LLMResponse.Content.Parts {
					if part != nil && !part.Thought && part.Text != "" {
						blockText.WriteString(part.Text)
					}
					if part != nil && part.FunctionResponse != nil {
						answers = true
					}
				}
				if txt := blockText.String(); txt != "" {
					if finalResponseText.Len() > 0 {
						finalResponseText.WriteString("\n")
					}
					finalResponseText.WriteString(txt)
				}
				// Every model message replaces the last, text or not: a
				// final one with no text leaves no message, never the
				// preamble of an earlier tool call.
				if event.LLMResponse.Content.Role != genai.RoleUser && !answers {
					lastMessage = strings.TrimSpace(blockText.String())
				}
			}
		}
	}

	_ = latestThoughtSig

	// Persist the turn's raw→desloped map next to the raw session file so
	// /resume can replay the cleaned display text. The session .json itself is
	// never touched by this.
	if len(deslopNew) > 0 && s.store != nil {
		if err := s.store.mergeDeslop(s.sessionID, s.args.Cwd, deslopNew); err != nil {
			debugLog("deslop sidecar save: %v", err)
		}
	}

	respText := strings.TrimSpace(finalResponseText.String())
	s.closeTurn(llm, invocationID, ctx.Err() == nil)
	s.emit(providerDoneMsg{
		res: providerResult{
			SessionID: s.sessionID,
			Result:    respText,
			Final:     lastMessage,
		},
	})
	s.emit(turnCompleteMsg{})
	if !s.args.InWorkflow && s.workflowAgent == nil && !s.args.Background {
		s.enqueueMemoryTurn(turn.text, respText, touchedFiles)
	}
}

// closeTurn leaves the coder's model and history as a turn that is over. A
// model that runs a turn of its own (Claude Code's child) is told it ended,
// so the next message does not resume what the user stopped; and when this
// turn stopped before finishing — Esc, or a failure — every tool call it left
// without a result is answered as interrupted, so the next request is one
// every provider accepts. A workflow run's steps own their models.
func (s *agentSession) closeTurn(llm adkmodel.LLM, invocationID string, finished bool) {
	if s.workflowAgent != nil {
		return
	}
	providers.CloseTurn(llm)
	if finished {
		return
	}
	responses, err := engine.CloseInterruptedCalls(context.Background(), s.sessSvc, s.sessionID, invocationID)
	if err != nil {
		debugLog("close interrupted calls %s: %v", s.sessionID, err)
	}
	for _, fr := range responses {
		s.emit(toolResultMsg{name: fr.Name, output: engine.ToolInterruptedError, isError: true})
	}
}

// enqueueMemoryTurn hands the finished turn to the background concept
// extractor. The extraction call's spend lands on the tab's cost meter
// and the topic it settles on becomes the tab's.
func (s *agentSession) enqueueMemoryTurn(prompt, response string, files []string) {
	providerID := providers.DefaultProviderID()
	if s.provider != nil {
		providerID = s.provider.ID()
	}
	engine.EnqueueMemoryTurn(engine.MemoryTurn{
		Cwd:      s.args.Cwd,
		Prompt:   prompt,
		Response: response,
		Topic:    s.currentTopic(),
		Files:    files,
		Provider: providerID,
		OnUsage: func(u providers.Usage) {
			s.recordSpend(spendMemory, u)
		},
		OnTopic: s.setTopic,
	})
}

func isAgentCancel(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled) || strings.Contains(strings.ToLower(err.Error()), "cancel")
}

func stepSignatureFromToolCalls(calls []engine.ToolCallPart) [32]byte {
	h := sha256.New()
	for _, c := range calls {
		h.Write([]byte(c.Name))
		if b, err := json.Marshal(c.Args); err == nil {
			h.Write(b)
		}
	}
	var sig [32]byte
	copy(sig[:], h.Sum(nil))
	return sig
}

func checkLoopDetection(sigs [][32]byte) bool {
	if len(sigs) < agentLoopMaxRepeats {
		return false
	}
	window := sigs
	if len(window) > agentLoopWindow {
		window = window[len(window)-agentLoopWindow:]
	}
	counts := make(map[[32]byte]int)
	for _, sig := range window {
		counts[sig]++
		if counts[sig] >= agentLoopMaxRepeats {
			return true
		}
	}
	return false
}

func capitalizeFirst(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(s)
	r[0] = []rune(strings.ToUpper(string(r[0])))[0]
	return string(r)
}
