package tools

import (
	"github.com/Cidan/ask/pkg/engine"
	"github.com/Cidan/ask/pkg/providers"
)

func init() {
	engine.RegisterToolFactory(func(args engine.ToolFactoryArgs) []engine.Tool {
		coreTools := BuildCoreTools(args, args.AttachWebSearch)
		out := make([]engine.Tool, len(coreTools))
		for i, t := range coreTools {
			out[i] = t
		}
		return out
	})
}

// BuildCoreTools constructs standard core wire tools for the provided engine arguments.
func BuildCoreTools(args engine.ToolFactoryArgs, attachWebSearch bool) []Tool {
	env := NewToolEnv(
		args.Cwd,
		args.TabID,
		args.SkipPermissions,
		args.EventListener,
		args.InteractionHandler,
	)
	env.SupportsImages = args.SupportsImages
	env.OutputLimit = args.OutputLimit
	registry := append(ExtensionTools(env), MemoryTools(env.Cwd, env.ApprovalDenied)...)
	registry = append(registry, WatcherTools(env)...)
	registryFunc := func() []Tool {
		return registry
	}
	core := CoreTools(env, registryFunc, attachWebSearch)
	if args.WorkflowStep {
		// end_turn records each step's workflow-log summary, so it is only
		// on the wire during a workflow run — never in an ordinary turn.
		core = append(core, EndTurnTool(env))
		core = append(core, WorkflowStepTools(env, args.WorkflowFinalStep)...)
	}
	core = withProjectContext(core, env.Cwd)
	env.Tools = SessionTools{Core: func() []Tool { return core }, Registry: registryFunc}
	return core
}

// withProjectContext gives a headless session's tools what a tab's have:
// file tools that recall memories about the files they touch, and reads
// that bring in the rules and instruction files scoped to what is read.
func withProjectContext(ts []Tool, cwd string) []Tool {
	ts = WrapFileToolsWithMemory(ts, cwd)
	return engine.WrapContextAwareTools(ts, cwd, engine.DiscoverRules(cwd))
}

// BuildSubagentTools constructs the centralized toolset configured for an isolated subagent session.
func BuildSubagentTools(args engine.ToolFactoryArgs, attachWebSearch bool) []Tool {
	env := NewToolEnv(
		args.Cwd,
		args.TabID,
		true, // SkipPermissions: subagents bypass interactive prompts
		args.EventListener,
		args.InteractionHandler,
	)
	env.IsSubagent = true
	env.SupportsImages = args.SupportsImages
	env.OutputLimit = args.OutputLimit
	registryFunc := func() []Tool {
		return nil
	}
	core := withProjectContext(CoreTools(env, registryFunc, attachWebSearch), env.Cwd)
	env.Tools = SessionTools{Core: func() []Tool { return core }, Registry: registryFunc}
	return core
}

// CoreTools returns the standard core wire tools for an agent session.
func CoreTools(env *ToolEnv, registry func() []Tool, attachWebSearch bool) []Tool {
	var isCore func(string) bool

	if env.ImageSink == nil {
		env.ImageSink = NewImageSink()
	}
	tools := []Tool{
		ReadTool(env),
		WriteTool(env),
		EditTool(env),
		GlobTool(env),
		GrepTool(env),
		LsTool(env),
		BashTool(env),
		JobOutputTool(env),
		JobKillTool(env),
		FetchTool(env),
		TodosTool(env),
		LoadMemoryTool(env.Cwd),
		PreloadMemoryTool(env.Cwd, nil, nil, func(u providers.Usage) { env.RecordSpend(SpendDecision, u) }),
		DecideTool(env),
		RenderDesignTool(env.ImageSink),
		NewTodoReminderHook(env),
		NewImageInjectionHook(env.ImageSink, env.SupportsImages),
		SearchToolsTool(registry),
	}

	// Add workflow tools
	tools = append(tools, WorkflowTools(env)...)

	if attachWebSearch {
		tools = append(tools, WebSearchTool(env))
	}

	coreMap := make(map[string]bool, len(tools)+1)
	for _, t := range tools {
		coreMap[t.Name()] = true
	}
	coreMap["invoke_tool"] = true

	isCore = func(name string) bool {
		return coreMap[name]
	}

	tools = append(tools, InvokeToolTool(registry, isCore, env))
	return tools
}

// IsCoreTool reports whether a tool name belongs to the core toolset.
func IsCoreTool(name string) bool {
	switch name {
	case "read", "write", "edit", "glob", "grep", "ls", "bash", "job_output", "job_kill",
		"fetch", "todos", "task", "end_turn", "search_tools", "invoke_tool",
		"web_search", "workflow_list", "workflow_get", "workflow_create", "workflow_edit",
		"workflow_delete", "workflow_copy", "load_memory", "preload_memory",
		"render_design", "remind_todos", "inject_tool_images", "decide":
		return true
	default:
		return false
	}
}
