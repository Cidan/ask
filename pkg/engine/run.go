package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"strings"
	"sync"

	"github.com/Cidan/ask/pkg/config"
	pkgmemory "github.com/Cidan/ask/pkg/memory"
	"github.com/Cidan/ask/pkg/providers"
	"github.com/google/uuid"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/artifact"
	adkmemory "google.golang.org/adk/v2/memory"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// GenerateStreamFunc defines the signature for streaming content generation from GenAI.
type GenerateStreamFunc func(ctx context.Context, client *genai.Client, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error]

// GenerateStream is the streaming generation hook, swappable in tests.
var GenerateStream GenerateStreamFunc = func(ctx context.Context, client *genai.Client, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	if client == nil {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			yield(nil, errors.New("genai client is nil"))
		}
	}
	return client.Models.GenerateContentStream(ctx, model, contents, config)
}

// RunOptions defines the input parameters for executing an ask agent turn.
type RunOptions struct {
	// Prompt is the user query, instruction, or task description.
	Prompt string `json:"prompt"`

	// SessionID is the unique session identifier. If empty, a new session is created.
	// If provided, prior conversation turns and tool calls are loaded from disk.
	SessionID string `json:"session_id,omitempty"`

	// Cwd is the target working directory. Defaults to os.Getwd().
	Cwd string `json:"cwd,omitempty"`

	// Config optionally overrides default configuration (~/.config/ask/ask.json).
	Config config.Config `json:"config,omitempty"`

	// Provider optionally overrides the LLM provider (e.g. "vertex"); empty
	// means Config.Provider, then the first registered provider.
	Provider string `json:"provider,omitempty"`

	// Model optionally overrides the default model for the selected provider.
	Model string `json:"model,omitempty"`

	// SystemPrompt, when set, is the whole system prompt, verbatim, in place
	// of the one BuildSystemPrompt assembles (ask's coding prompt, project
	// instructions, memory, skills, agents, steering).
	SystemPrompt string `json:"system_prompt,omitempty"`

	// AgentInstructions runs the turn as a named agent: its own
	// instructions head a prompt that still carries everything a session
	// in Cwd knows about the project (PromptOptions.AgentInstructions).
	AgentInstructions string `json:"agent_instructions,omitempty"`

	// AgentName, when set, is the agent's name — what it is told it is
	// called, and the author of its events — in place of "ask_coder": a
	// named sub-agent's definition name. A session is resumed under the name
	// it ran under; events by any other name read as another agent's.
	AgentName string `json:"agent_name,omitempty"`

	// Effort optionally sets reasoning/thinking effort level.
	Effort string `json:"effort,omitempty"`

	// Files provides optional image/media attachments for models with vision.
	Files []FilePart `json:"files,omitempty"`

	// Tools optionally overrides or augments the default toolset.
	Tools []Tool `json:"-"`

	// EventListener receives real-time streaming deltas, tool calls, and lifecycle events.
	EventListener EventListener `json:"-"`

	// InteractionHandler manages tool approval prompts and user questions.
	// Defaults to HeadlessInteractionHandler{AutoApproveTools: true}.
	InteractionHandler InteractionHandler `json:"-"`

	// SkipAllPermissions bypasses confirmation prompts for all tools.
	SkipAllPermissions bool `json:"skip_all_permissions,omitempty"`

	// SkipMemory leaves the finished turn out of concept extraction. Set
	// for sub-agent runs, whose turns are not the user's conversation.
	SkipMemory bool `json:"skip_memory,omitempty"`
}

// RunResult contains the outcome of the agent turn.
type RunResult struct {
	// SessionID is the session identifier used for this turn (persisted on disk).
	SessionID string `json:"session_id"`

	// Response is the final assistant text output.
	Response string `json:"response"`

	// Messages contains the complete message history up to this point.
	Messages []Message `json:"messages"`

	// IsError indicates whether the turn failed.
	IsError bool `json:"is_error"`

	// Error contains the failure error, if any.
	Error error `json:"error,omitempty"`

	// Usage is every model call's accounting, in order. CostUSD sums the
	// calls' known costs; CostKnown reports whether any call had one.
	Usage     []providers.Usage `json:"usage,omitempty"`
	CostUSD   float64           `json:"cost_usd,omitempty"`
	CostKnown bool              `json:"cost_known,omitempty"`
}

// ToolFactoryArgs provides configuration parameters to construct the agent toolset.
type ToolFactoryArgs struct {
	Cwd                string
	TabID              int
	SkipPermissions    bool
	EventListener      EventListener
	InteractionHandler InteractionHandler
	AttachWebSearch    bool
	// SupportsImages reports whether the run's model can see images; it
	// gates feeding tool-rendered images back to the model. Nil is treated
	// as capable.
	SupportsImages func() bool
	// OutputLimit is the most bytes one tool result should carry to the
	// model (providers.ToolOutputLimit); 0 leaves the tools' own caps.
	OutputLimit int
	// WorkflowStep attaches the workflow-step tools (save_artifact,
	// load_artifacts) so a step can pass data to a later one.
	WorkflowStep bool
	// WorkflowFinalStep also attaches finish_workflow, which reports the
	// run's outcome and created artifacts to the user. Only meaningful
	// with WorkflowStep.
	WorkflowFinalStep bool
}

// ToolFactory builds a slice of Tools for an engine turn.
type ToolFactory func(args ToolFactoryArgs) []Tool

var (
	toolFactoryMu      sync.RWMutex
	defaultToolFactory ToolFactory
)

// RegisterToolFactory registers the global default tool factory.
func RegisterToolFactory(factory ToolFactory) {
	toolFactoryMu.Lock()
	defer toolFactoryMu.Unlock()
	defaultToolFactory = factory
}

// GetDefaultToolFactory retrieves the currently registered default tool factory.
func GetDefaultToolFactory() ToolFactory {
	toolFactoryMu.RLock()
	defer toolFactoryMu.RUnlock()
	return defaultToolFactory
}

// ModelBuilder builds the ADK LLM for a provider and wraps it in the usage
// wrapper (usage.go), which completes and prices every response's usage
// record, and the transient-error retry decorator. Swappable so tests can hand
// back a scripted model.
var ModelBuilder = func(ctx context.Context, p providers.Provider, cfg config.Config, modelID string) (model.LLM, error) {
	if p == nil {
		return nil, errors.New("provider is nil")
	}
	// Tell the provider whether ask's own web_search can run (Brave key set),
	// so a provider with a native fallback (Claude Code) only enables it when
	// ask's tool is unavailable.
	ctx = providers.WithWebSearchAvailable(ctx, config.ResolveBraveAPIKey(cfg.WebSearch) != "")
	llm, err := p.BuildModel(ctx, cfg.ProviderConfig(p.ID()), modelID)
	if err != nil {
		return nil, err
	}
	if llm == nil {
		return nil, fmt.Errorf("provider %s built no model for %q", p.ID(), modelID)
	}
	_, initialDelay, backoff := config.AgentRetryOptions(cfg)
	return newRetryingModel(newUsageModel(llm, p.ID(), modelID), initialDelay, backoff), nil
}

// RunnerBuilder allows customizing or mocking the ADK runner in tests.
type RunnerBuilderFunc func(agentInstance agent.Agent, sessSvc session.Service) (*runner.Runner, error)

var RunnerBuilder RunnerBuilderFunc = func(agentInstance agent.Agent, sessSvc session.Service) (*runner.Runner, error) {
	var memSvc adkmemory.Service
	if pkgMem := pkgmemory.Default(); pkgMem != nil && pkgMem.IsOpen() {
		memSvc = pkgMem
	} else {
		memSvc = adkmemory.InMemoryService()
	}
	return runner.New(runner.Config{
		AppName:           "ask",
		Agent:             agentInstance,
		SessionService:    sessSvc,
		AutoCreateSession: true,
		MemoryService:     memSvc,
		ArtifactService:   artifact.InMemoryService(),
		PluginConfig: runner.PluginConfig{
			Plugins: DefaultPlugins(),
		},
	})
}

// Run executes an ask agent turn with the provided options using default engine settings.
func Run(ctx context.Context, opts RunOptions) (*RunResult, error) {
	eng := New(Options{
		Config:             opts.Config,
		InteractionHandler: opts.InteractionHandler,
		EventListener:      opts.EventListener,
	})
	return eng.Run(ctx, opts)
}

// Run executes an ask agent turn on the Engine instance.
func (e *Engine) Run(ctx context.Context, opts RunOptions) (*RunResult, error) {
	if opts.Cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			opts.Cwd = wd
		} else {
			opts.Cwd = "."
		}
	}

	if opts.Config.Provider == "" {
		if loadedCfg, err := config.Load(); err == nil && loadedCfg.Provider != "" {
			opts.Config = loadedCfg
		}
	}

	if opts.InteractionHandler == nil {
		if e.opts.InteractionHandler != nil {
			opts.InteractionHandler = e.opts.InteractionHandler
		} else {
			opts.InteractionHandler = HeadlessInteractionHandler{
				AutoApproveTools: opts.SkipAllPermissions,
			}
		}
	}

	if opts.EventListener == nil {
		opts.EventListener = e.opts.EventListener
	}

	providerID := strings.TrimSpace(opts.Provider)
	if providerID == "" {
		providerID = strings.TrimSpace(opts.Config.Provider)
	}
	if providerID == "" {
		providerID = providers.DefaultProviderID()
	}

	prov, ok := providers.Get(providerID)
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", providerID)
	}

	modelID := providers.ResolveModelID(prov, opts.Model, opts.Config)

	effort := strings.TrimSpace(opts.Effort)
	if effort == "" {
		effort = strings.TrimSpace(opts.Config.Effort)
	}
	if effort == "" {
		effort = "medium"
	}

	sessionID := strings.TrimSpace(opts.SessionID)
	if sessionID == "" {
		sessionID = uuid.New().String()
	}

	sessSvc := NewFileSessionService(providerID, opts.Cwd)

	llm, err := ModelBuilder(ctx, prov, opts.Config, modelID)
	if err != nil {
		return nil, fmt.Errorf("failed to build model for provider %s: %w", providerID, err)
	}
	// A one-shot headless run (a sub-agent, a workflow step) owns its model
	// for the duration of the run; close it so a subprocess-backed provider
	// does not leak a child past the return.
	defer CloseModel(llm)

	var spend RunResult
	var spendMu sync.Mutex
	addSpend := func(u providers.Usage) {
		spendMu.Lock()
		defer spendMu.Unlock()
		spend.Usage = append(spend.Usage, u)
		if u.CostKnown() {
			spend.CostUSD += u.CostUSD
			spend.CostKnown = true
		}
	}
	toolListener := func(ev EngineEvent) {
		if s, ok := ev.(SpendEvent); ok {
			addSpend(s.Usage)
		}
		if opts.EventListener != nil {
			opts.EventListener(ev)
		}
	}

	var agentTools []Tool
	if len(opts.Tools) > 0 {
		agentTools = append(agentTools, opts.Tools...)
	} else if tf := GetDefaultToolFactory(); tf != nil {
		agentTools = tf(ToolFactoryArgs{
			Cwd:                opts.Cwd,
			TabID:              0,
			SkipPermissions:    opts.SkipAllPermissions,
			EventListener:      toolListener,
			InteractionHandler: opts.InteractionHandler,
			AttachWebSearch:    true,
			SupportsImages:     func() bool { return prov.SupportsImages(modelID) },
			OutputLimit:        providers.ToolOutputLimit(prov),
		})
	}

	adkTools, err := AsADKTools(agentTools)
	if err != nil {
		return nil, fmt.Errorf("failed to convert tools to ADK: %w", err)
	}

	var toolsets []tool.Toolset
	if skillTS, err := NewSkillToolset(ctx, opts.Cwd); err == nil && skillTS != nil {
		toolsets = append(toolsets, skillTS)
	}

	// Built once and reused verbatim on every call, so prefix caching hits.
	systemPrompt := opts.SystemPrompt
	if systemPrompt == "" {
		systemPrompt = BuildSystemPrompt(PromptOptions{
			Cwd:                 opts.Cwd,
			InWorkflow:          false,
			DisableSkillsPrompt: len(toolsets) > 0,
			AgentInstructions:   opts.AgentInstructions,
		})
	}
	instructionProvider := func(ctx agent.ReadonlyContext) (string, error) {
		return systemPrompt, nil
	}

	genConfig := &genai.GenerateContentConfig{
		MaxOutputTokens: int32(providers.MaxOutputTokensGemini),
	}
	if callOpts, _ := prov.CallOptions(modelID, effort); callOpts != nil {
		if callOpts.ThinkingConfig != nil {
			genConfig.ThinkingConfig = callOpts.ThinkingConfig
		}
		if callOpts.MaxOutputTokens > 0 {
			genConfig.MaxOutputTokens = callOpts.MaxOutputTokens
		}
	}

	compact := CompactOptions{
		ContextWindow: prov.ContextWindow(modelID),
		Disabled:      !AutoCompactEnabled(opts.Config),
		Model:         llm,
		Notify: func(r CompactionResult) {
			if opts.EventListener != nil {
				opts.EventListener(NewContextCompactedEvent(0, r))
			}
		},
		OnSummarize: func(_ int, running bool) {
			if opts.EventListener != nil {
				opts.EventListener(StatusEvent{BaseEvent: BaseEvent{TabID: 0}, Status: CompactionStatus(running)})
			}
		},
		Summarizer: ModelChunkSummarizer{
			Provider:   prov,
			ModelID:    modelID,
			Effort:     effort,
			LoadConfig: func() (config.Config, error) { return opts.Config, nil },
			OnUsage:    addSpend,
		},
	}
	if path, err := HistoryArchivePath(sessSvc, opts.Cwd, sessionID); err == nil {
		compact.History = NewHistoryArchive(path)
	}
	compactor := NewCompactor(compact)
	defer compactor.Close()

	agentName := strings.TrimSpace(opts.AgentName)
	if agentName == "" {
		agentName = "ask_coder"
	}
	if agentName == "user" {
		return nil, errors.New(`agent name "user" is reserved for the user's own messages`)
	}

	agentInstance, err := llmagent.New(llmagent.Config{
		Name:                  agentName,
		Model:                 llm,
		InstructionProvider:   instructionProvider,
		Tools:                 adkTools,
		Toolsets:              toolsets,
		GenerateContentConfig: genConfig,
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{
			compactor.BeforeModel,
		},
		AfterModelCallbacks: []llmagent.AfterModelCallback{compactor.AfterModel},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create ADK agent: %w", err)
	}

	r, err := RunnerBuilder(agentInstance, sessSvc)
	if err != nil {
		return nil, fmt.Errorf("failed to create ADK runner: %w", err)
	}

	userMsg := genai.NewContentFromText(opts.Prompt, genai.RoleUser)
	for _, f := range opts.Files {
		if len(f.Data) > 0 {
			userMsg.Parts = append(userMsg.Parts, genai.NewPartFromBytes(f.Data, f.MIMEType))
		}
	}

	if opts.EventListener != nil {
		opts.EventListener(ModelInfoEvent{
			BaseEvent: BaseEvent{TabID: 0},
			Model:     modelID,
		})
		opts.EventListener(StatusEvent{
			BaseEvent: BaseEvent{TabID: 0},
			Status:    "thinking…",
		})
	}

	var finalResponseText strings.Builder
	var touchedFiles []string

	for event, err := range r.Run(ctx, "user", sessionID, userMsg, agent.RunConfig{}) {
		if err != nil {
			if opts.EventListener != nil {
				opts.EventListener(DoneEvent{
					BaseEvent: BaseEvent{TabID: 0},
					Result: ResultSummary{
						SessionID: sessionID,
						IsError:   true,
						Result:    err.Error(),
					},
					Error: err,
				})
				opts.EventListener(TurnCompleteEvent{BaseEvent: BaseEvent{TabID: 0}})
			}
			var errMessages []Message
			if getResp, gErr := sessSvc.Get(ctx, &session.GetRequest{AppName: "ask", UserID: "user", SessionID: sessionID}); gErr == nil && getResp.Session != nil {
				var events []*session.Event
				for e := range getResp.Session.Events().All() {
					events = append(events, e)
				}
				errMessages = MessagesFromEvents(events)
			}
			return &RunResult{
				SessionID: sessionID,
				IsError:   true,
				Error:     err,
				Messages:  errMessages,
				Usage:     spend.Usage,
				CostUSD:   spend.CostUSD,
				CostKnown: spend.CostKnown,
			}, err
		}
		if event == nil {
			continue
		}

		if u, ok := ResponseUsage(&event.LLMResponse); ok && !event.Partial {
			addSpend(u)
			if opts.EventListener != nil {
				opts.EventListener(NewUsageEvent(0, u))
			}
		}

		if event.LLMResponse.Content != nil {
			for _, part := range event.LLMResponse.Content.Parts {
				if part == nil {
					continue
				}
				if part.Thought {
					// Thought part
				} else if part.Text != "" {
					if event.LLMResponse.Partial {
						if opts.EventListener != nil {
							opts.EventListener(TextDeltaEvent{
								BaseEvent: BaseEvent{TabID: 0},
								Delta:     part.Text,
							})
						}
					}
				}
				if part.FunctionCall != nil {
					toolName := part.FunctionCall.Name
					toolInput := part.FunctionCall.Args
					if IsConfirmationCall(part.FunctionCall) {
						if orig, err := UnwrapConfirmationCall(part.FunctionCall); err == nil && orig != nil {
							toolName = orig.Name
							toolInput = orig.Args
						}
					}
					touchedFiles = AppendTouchedFile(touchedFiles, toolName, toolInput)
					if opts.EventListener != nil {
						opts.EventListener(ToolCallEvent{
							BaseEvent: BaseEvent{TabID: 0},
							ToolName:  toolName,
							Input:     toolInput,
						})
					}
				}
				if part.FunctionResponse != nil {
					resStr, isErr := ToolResultText(part.FunctionResponse.Response)
					if rt, ok := part.FunctionResponse.Response["response_type"].(string); ok && rt == "ERROR_HANDLED_BY_REFLECT_AND_RETRY_PLUGIN" {
						isErr = true
					}
					if opts.EventListener != nil {
						opts.EventListener(ToolResultEvent{
							BaseEvent: BaseEvent{TabID: 0},
							ToolName:  part.FunctionResponse.Name,
							Output:    resStr,
							IsError:   isErr,
						})
					}
				}
			}
		}

		if !event.LLMResponse.Partial && event.LLMResponse.Content != nil {
			var nonPartialText strings.Builder
			for _, part := range event.LLMResponse.Content.Parts {
				if part != nil && !part.Thought && part.Text != "" {
					nonPartialText.WriteString(part.Text)
				}
			}
			txt := nonPartialText.String()
			if txt != "" {
				if finalResponseText.Len() > 0 {
					finalResponseText.WriteString("\n")
				}
				finalResponseText.WriteString(txt)
				if opts.EventListener != nil {
					opts.EventListener(AssistantTextEvent{
						BaseEvent: BaseEvent{TabID: 0},
						Text:      txt,
					})
				}
			}
		}
	}

	var resultMessages []Message
	if getResp, err := sessSvc.Get(ctx, &session.GetRequest{AppName: "ask", UserID: "user", SessionID: sessionID}); err == nil && getResp.Session != nil {
		var events []*session.Event
		for e := range getResp.Session.Events().All() {
			events = append(events, e)
		}
		resultMessages = MessagesFromEvents(events)
	}

	respText := finalResponseText.String()
	if opts.EventListener != nil {
		opts.EventListener(DoneEvent{
			BaseEvent: BaseEvent{TabID: 0},
			Result: ResultSummary{
				SessionID: sessionID,
				Result:    respText,
			},
		})
		opts.EventListener(TurnCompleteEvent{BaseEvent: BaseEvent{TabID: 0}})
	}
	if !opts.SkipMemory {
		EnqueueMemoryTurn(MemoryTurn{
			Cwd:      opts.Cwd,
			Prompt:   opts.Prompt,
			Response: respText,
			Files:    touchedFiles,
			Provider: providerID,
		})
	}

	return &RunResult{
		SessionID: sessionID,
		Response:  respText,
		Messages:  resultMessages,
		IsError:   false,
		Usage:     spend.Usage,
		CostUSD:   spend.CostUSD,
		CostKnown: spend.CostKnown,
	}, nil
}

// CloseModel releases any resources a model.LLM holds — a
// subprocess-backed provider (Claude Code) forks a child on first use and
// implements io.Closer to terminate it. Building a model through
// ModelBuilder wraps it in retryingModel, which forwards Close, so callers
// close whatever ModelBuilder returned. A no-op for in-process models.
func CloseModel(m model.LLM) error {
	if c, ok := m.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
