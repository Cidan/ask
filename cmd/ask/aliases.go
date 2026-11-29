package main

import (
	"fmt"
	"strings"

	"github.com/Cidan/ask/pkg/engine"
	"github.com/Cidan/ask/pkg/memory"
	"github.com/Cidan/ask/pkg/memory/llamacpp"
	"github.com/Cidan/ask/pkg/providers"
	"github.com/Cidan/ask/pkg/tools"
	"github.com/Cidan/ask/pkg/workflow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Workflow aliases
const (
	workflowSourceIssue = workflow.SourceKindIssue
	workflowSourceChat  = workflow.SourceKindChat
	workflowSourceText  = workflow.SourceKindText
)

type (
	workflowSource = workflow.Source
	chatTurn       = workflow.ChatTurn
	stepPromptCtx  = workflow.StepPromptCtx
	loopPromptCtx  = workflow.LoopPromptCtx
)

func toPkgWorkflowDef(d workflowDef) workflow.Def {
	return workflow.ConfigDefToDef(d)
}

func fromPkgWorkflowDef(d workflow.Def) workflowDef {
	return workflow.DefToConfigDef(d)
}

func issueWorkflowSource(it issueRef) workflowSource {
	return workflow.Source{
		Kind:         workflow.SourceKindIssue,
		IssueDisplay: it.Display(),
		IssueKey:     it.Key(),
	}
}

func chatWorkflowSource(originTabID int, turns any) workflowSource {
	switch t := turns.(type) {
	case []historyEntry:
		return workflow.NewChatSource(originTabID, chatTurnsFromHistory(t))
	case []chatTurn:
		return workflow.NewChatSource(originTabID, t)
	default:
		return workflow.NewChatSource(originTabID, nil)
	}
}

func textWorkflowSource(originTabID int, appendText string) workflowSource {
	return workflow.NewTextSource(originTabID, appendText)
}

func chatTurnsFromHistory(history []historyEntry) []chatTurn {
	var out []chatTurn
	for _, e := range history {
		var role string
		switch e.kind {
		case histUser:
			role = "user"
		case histResponse:
			role = "assistant"
		default:
			continue
		}
		txt := strings.TrimSpace(e.text)
		if txt == "" {
			continue
		}
		out = append(out, chatTurn{Role: role, Text: txt})
	}
	return out
}

func currentWorkflowStepMeta(r *workflowRunState) (name, provider, model string) {
	if r == nil || r.StepIdx < 0 || r.StepIdx >= len(r.Workflow.Steps) {
		return "", "", ""
	}
	top := r.Workflow.Steps[r.StepIdx]
	return top.Name, top.Provider, top.Model
}

func toPkgWorkflowStep(s workflowStep) workflow.Step {
	inner := make([]workflow.Step, len(s.Steps))
	for j, in := range s.Steps {
		inner[j] = workflow.Step{
			Name:          in.Name,
			Kind:          in.Kind,
			Provider:      in.Provider,
			Model:         in.Model,
			Prompt:        in.Prompt,
			MaxIterations: in.MaxIterations,
			ExitCondition: in.ExitCondition,
		}
	}
	return workflow.Step{
		Name:          s.Name,
		Kind:          s.Kind,
		Provider:      s.Provider,
		Model:         s.Model,
		Prompt:        s.Prompt,
		Steps:         inner,
		MaxIterations: s.MaxIterations,
		ExitCondition: s.ExitCondition,
	}
}

func buildWorkflowStepInstruction(step workflowStep, source workflowSource, pc *stepPromptCtx) string {
	return workflow.BuildStepInstruction(toPkgWorkflowStep(step), source, pc)
}

var (
	loopNoteLine = workflow.LoopNoteLine
)

func lastOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

// Tools aliases
const (
	mcpServerTypeHTTP  = tools.MCPServerTypeHTTP
	mcpServerTypeStdio = tools.MCPServerTypeStdio
	mcpServerTypeSSE   = tools.MCPServerTypeSSE
)

type (
	mcpManager               = tools.MCPManager
	mcpServerConfig          = tools.MCPServerConfig
	agentMCPServer           = tools.MCPServer
	agentFinalizedPlanParams = tools.FinalizedPlanParams
	resolvedMCPServer        = tools.ResolvedMCPServer
	mcpServerOrigin          = tools.MCPServerOrigin
	mcpStatus                = tools.MCPStatus
)

const (
	mcpOriginPlugin      = tools.MCPOriginPlugin
	mcpOriginProjectFile = tools.MCPOriginProjectFile
	mcpOriginUser        = tools.MCPOriginUser
	mcpOriginProject     = tools.MCPOriginProject

	mcpStatusConnected = tools.MCPStatusConnected
	mcpStatusNeedsAuth = tools.MCPStatusNeedsAuth
	mcpStatusError     = tools.MCPStatusError
)

const askSudoSocketEnv = tools.AskSudoSocketEnv

var (
	ensureSudoIPCServer = tools.EnsureSudoIPCServer
	closeSudoIPCServer  = tools.CloseSudoIPCServer
	isAskPassInvocation = tools.IsAskPassInvocation
)

var (
	newMCPManager            = tools.NewMCPManager
	resolveMCPServers        = tools.ResolveMCPServers
	listMCPServers           = tools.ListMCPServers
	authorizeMCPServer       = tools.AuthorizeMCPServer
	mcpServerAuthorized      = tools.MCPServerAuthorized
	forgetMCPServerAuth      = tools.ForgetMCPServerAuth
	unwrapInvokeToolCall     = tools.UnwrapInvokeToolCall
	runAskPassHelper         = tools.RunAskPassHelper
	applyBashFilter          = tools.ApplyBashFilter
	agentAskUserQuestionTool = tools.AskUserQuestionTool
	agentEndTurnTool         = tools.EndTurnTool
	agentFinalizedPlanTool   = tools.FinalizedPlanTool
	agentFinishWorkflowTool  = tools.FinishWorkflowTool
	agentBashTool            = tools.BashTool
	agentJobOutputTool       = tools.JobOutputTool
	agentJobKillTool         = tools.JobKillTool
	agentReadTool            = tools.ReadTool
	agentWriteTool           = tools.WriteTool
	agentEditTool            = tools.EditTool
	agentGlobTool            = tools.GlobTool
	agentGrepTool            = tools.GrepTool
	agentLsTool              = tools.LsTool
	agentFetchTool           = tools.FetchTool
	agentTodosTool           = tools.TodosTool
	agentWorkflowTools       = tools.WorkflowTools
	agentExtensionTools      = tools.ExtensionTools
	agentWatcherTools        = tools.WatcherTools
	agentSearchToolsTool     = tools.SearchToolsTool
	agentInvokeToolTool      = tools.InvokeToolTool
	agentWebSearchTool       = tools.WebSearchTool
	agentLoadMemoryTool      = tools.LoadMemoryTool
	agentPreloadMemoryTool   = tools.PreloadMemoryTool
	agentRenderDesignTool    = tools.RenderDesignTool
	agentDecideTool          = tools.DecideTool
	agentTodoReminderHook    = tools.NewTodoReminderHook
	agentImageInjectionHook  = tools.NewImageInjectionHook
	agentNewImageSink        = tools.NewImageSink
)

func errResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

func okResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

// Memory aliases

// openMemoryService loads the local llama.cpp embedding model, opens the
// concept store on it, and starts the background extractor that files
// finished turns into it.
func openMemoryService(cfg ...askConfig) error {
	if !memory.IsOpen() {
		modelPath, err := llamacpp.DefaultModelPath()
		if err != nil {
			return err
		}
		embedder, err := llamacpp.LoadEmbeddingModel(modelPath)
		if err != nil {
			return fmt.Errorf("failed to load embedding model: %w", err)
		}
		if err := memory.Open(memory.Options{Embedder: embedder}); err != nil {
			embedder.Close()
			return err
		}
	}
	engine.DebugLog = debugLog
	engine.EnsureMemoryExtractor()
	return nil
}

// closeMemoryService stops the extractor before the store so no job
// races the database going away.
func closeMemoryService() error {
	engine.CloseMemoryExtractor()
	return memory.Close()
}

func memoryServiceOpen() bool {
	return memory.IsOpen()
}

func wrapFileToolsWithMemory(ts []tools.Tool, cwd string) []tools.Tool {
	return tools.WrapFileToolsWithMemory(ts, cwd)
}

func agentMemoryTools(env *agentToolEnv) []tools.Tool {
	return tools.MemoryTools(env.Cwd, env.ApprovalDenied)
}

// Provider aliases
const (
	vertexProviderID   = providers.VertexProviderID
	vertexDefaultModel = providers.VertexDefaultModel
)

func vertexAgentProvider() agentAPIProvider {
	return agentAPIProvider{prov: providers.Vertex{}}
}

var (
	loadModelsDev            = providers.LoadModelsDev
	modelMetaFor             = providers.ModelMetaFor
	catalogModel             = providers.CatalogModel
	catalogContextWindow     = providers.CatalogContextWindow
	catalogDefaultMaxTokens  = providers.CatalogDefaultMaxTokens
	catalogClampEffort       = providers.CatalogClampEffort
	catalogResolveEffort     = providers.CatalogResolveEffort
	catalogSupportsImages    = providers.CatalogSupportsImages
	catalogModelIDs          = providers.CatalogModelIDs
	filterVertexModelOptions = providers.FilterVertexModelOptions
	globalEffortOptions      = providers.GlobalEffortOptions
)

func providerMeta(provider, model string) string {
	switch {
	case provider == "":
		return model
	case model == "":
		return provider
	default:
		return provider + "/" + model
	}
}

// Engine aliases
type (
	subagentDef = engine.SubagentDef
)

var (
	discoverSubagents     = engine.DiscoverSubagents
	discoverRules         = engine.DiscoverRules
	discoverSkills        = engine.DiscoverSkills
	wrapContextAwareTools = engine.WrapContextAwareTools
	expandSkillInvocation = engine.ExpandSkillInvocation
	agentGitStatus        = engine.AgentGitStatus
)

// subagentTools is what a named agent works with: the tools its definition
// grants, plus what every session gets whatever it is granted, as a tab
// does — file tools that recall memories about what they touch, memory
// recall on every turn (topic and onTopic may be nil) and lookup, and the
// images its reads produce.
func subagentTools(def subagentDef, env *agentToolEnv, deferred func() []tools.Tool, topic func() string, onTopic func(string)) []tools.Tool {
	if env.ImageSink == nil {
		env.ImageSink = agentNewImageSink()
	}
	available := map[string]tools.Tool{
		"read":         tools.ReadTool(env),
		"glob":         tools.GlobTool(env),
		"grep":         tools.GrepTool(env),
		"ls":           tools.LsTool(env),
		"write":        tools.WriteTool(env),
		"edit":         tools.EditTool(env),
		"bash":         tools.BashTool(env),
		"job_output":   tools.JobOutputTool(env),
		"job_kill":     tools.JobKillTool(env),
		"fetch":        tools.FetchTool(env),
		"todos":        tools.TodosTool(env),
		"web_search":   tools.WebSearchTool(env),
		"decide":       tools.DecideTool(env),
		"search_tools": tools.SearchToolsTool(deferred),
	}
	for _, wt := range tools.WorkflowTools(env) {
		available[wt.Name()] = wt
	}
	isCore := func(name string) bool {
		return available[name] != nil
	}
	available["invoke_tool"] = tools.InvokeToolTool(deferred, isCore, env)
	granted := wrapFileToolsWithMemory(engine.SubagentTools(def, available), env.Cwd)
	hasTodos := false
	for _, t := range granted {
		if t.Name() == "todos" {
			hasTodos = true
		}
	}
	granted = append(granted,
		agentLoadMemoryTool(env.Cwd),
		agentPreloadMemoryTool(env.Cwd, topic, onTopic, func(u providers.Usage) { env.RecordSpend(tools.SpendDecision, u) }),
	)
	if hasTodos {
		granted = append(granted, agentTodoReminderHook(env))
	}
	return append(granted, agentImageInjectionHook(env.ImageSink, env.SupportsImages))
}

// buildAgentSystemPrompt is the session's system prompt: ask's coding
// prompt, or for a session that runs as a named agent, the same prompt
// headed by that agent's own instructions.
func buildAgentSystemPrompt(args ProviderSessionArgs) string {
	opts := engine.PromptOptions{
		Cwd:         args.Cwd,
		InWorkflow:  args.InWorkflow,
		GitStatusFn: agentGitStatus,
	}
	if args.Agent != nil {
		opts.AgentInstructions = args.Agent.Prompt
	}
	prompt := engine.BuildSystemPrompt(opts)
	if args.Subagent != nil {
		prompt += "\n\n" + fmt.Sprintf(subagentPromptSection, args.Subagent.label)
	}
	return prompt
}
