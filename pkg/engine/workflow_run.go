package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Cidan/ask/pkg/config"
	"github.com/Cidan/ask/pkg/providers"
	"github.com/Cidan/ask/pkg/workflow"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// WorkflowStepInstructions is the InstructionBuilder every workflow step
// runs on, TUI and headless alike: the step's own instruction, then what
// any session in cwd is told — the environment, the project context
// (ProjectContext), and the workflow steering. The shared part is built
// once per run.
func WorkflowStepInstructions(cwd string) func(workflow.Step, workflow.Source, *workflow.StepPromptCtx) string {
	var parts []string
	for _, p := range []string{
		EnvBlock(cwd, nil),
		ProjectContext(cwd),
		providers.SteeringPrompt(providers.SteeringOptions{InWorkflow: true, Cwd: cwd, Decisions: DecisionsAvailable()}),
	} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	shared := strings.Join(parts, "\n\n")
	return func(step workflow.Step, src workflow.Source, pc *workflow.StepPromptCtx) string {
		return workflow.BuildStepInstruction(step, src, pc) + "\n\n" + shared
	}
}

// WorkflowCompileConfig builds the compile-time wiring for a workflow
// run: how each step resolves its model and tool surface. Shared by the
// headless engine and the TUI so both compile identical graphs.
func WorkflowCompileConfig(e *Engine, cwd string, tabID int, def workflow.Def, src workflow.Source) workflow.WorkflowAgentConfig {
	return workflow.WorkflowAgentConfig{
		Def:                def,
		Source:             src,
		Cwd:                cwd,
		TabID:              tabID,
		InstructionBuilder: WorkflowStepInstructions(cwd),
		ModelBuilder: func(ctx context.Context, step workflow.Step) (adkmodel.LLM, error) {
			return buildStepModel(ctx, e, step)
		},
		ToolsBuilder: func(ctx context.Context, step workflow.Step, role workflow.StepRole) ([]tool.Tool, error) {
			var agentTools []Tool
			if tf := GetDefaultToolFactory(); tf != nil {
				var limit int
				if prov, _, err := stepTarget(e, step); err == nil {
					limit = providers.ToolOutputLimit(prov)
				}
				agentTools = tf(ToolFactoryArgs{
					Cwd:                cwd,
					TabID:              tabID,
					SkipPermissions:    true,
					EventListener:      e.opts.EventListener,
					InteractionHandler: e.opts.InteractionHandler,
					AttachWebSearch:    true,
					WorkflowStep:       true,
					WorkflowFinalStep:  role.IsFinal,
					OutputLimit:        limit,
				})
			}
			return AsADKTools(agentTools)
		},
		ToolsetsBuilder: func(ctx context.Context, step workflow.Step, role workflow.StepRole) ([]tool.Toolset, error) {
			var toolsets []tool.Toolset
			if skillTS, err := NewSkillToolset(ctx, cwd); err == nil && skillTS != nil {
				toolsets = append(toolsets, skillTS)
			}
			return toolsets, nil
		},
		ModelCallbacksBuilder: func(step workflow.Step, llm adkmodel.LLM) workflow.StepModelHooks {
			emit := func(ev EngineEvent) {
				if e.opts.EventListener != nil {
					e.opts.EventListener(ev)
				}
			}
			// A step's session is the run's in-memory one, so its archive
			// lives in memory for the run too.
			opts := CompactOptions{
				Disabled: !AutoCompactEnabled(e.opts.Config),
				Model:    llm,
				History:  NewMemoryHistoryArchive(),
				Notify: func(r CompactionResult) {
					emit(NewContextCompactedEvent(tabID, r))
				},
				OnSummarize: func(_ int, running bool) {
					emit(StatusEvent{BaseEvent: BaseEvent{TabID: tabID}, Status: CompactionStatus(running)})
				},
			}
			if prov, modelID, err := stepTarget(e, step); err == nil {
				opts.ContextWindow = prov.ContextWindow(modelID)
				opts.Summarizer = ModelChunkSummarizer{
					Provider:   prov,
					ModelID:    modelID,
					LoadConfig: func() (config.Config, error) { return e.opts.Config, nil },
					OnUsage: func(u providers.Usage) {
						if u.CostKnown() {
							emit(CostEvent{BaseEvent: BaseEvent{TabID: tabID}, CostUSD: u.CostUSD})
						}
					},
				}
			}
			c := NewCompactor(opts)
			return workflow.StepModelHooks{
				Before: []llmagent.BeforeModelCallback{c.BeforeModel},
				After:  []llmagent.AfterModelCallback{c.AfterModel},
				Closer: c,
			}
		},
	}
}

// stepTarget resolves the provider and model a workflow step runs on: the
// step's own, else the engine config's, else the default provider.
func stepTarget(e *Engine, step workflow.Step) (providers.Provider, string, error) {
	providerID := step.Provider
	if providerID == "" {
		providerID = e.opts.Config.Provider
	}
	if providerID == "" {
		providerID = providers.DefaultProviderID()
	}
	prov, ok := providers.Get(providerID)
	if !ok {
		return nil, "", fmt.Errorf("unknown provider %q", providerID)
	}
	return prov, providers.ResolveModelID(prov, step.Model, e.opts.Config), nil
}

func buildStepModel(ctx context.Context, e *Engine, step workflow.Step) (adkmodel.LLM, error) {
	prov, modelID, err := stepTarget(e, step)
	if err != nil {
		return nil, err
	}
	return ModelBuilder(ctx, prov, e.opts.Config, modelID)
}

// CompileWorkflow compiles a workflow definition into an executable ADK
// graph using the engine's model and tool wiring.
func (e *Engine) CompileWorkflow(ctx context.Context, cwd string, tabID int, def workflow.Def, src workflow.Source) (*workflow.Compiled, error) {
	return workflow.CompileWorkflow(ctx, WorkflowCompileConfig(e, cwd, tabID, def, src))
}

// WorkflowGraphAgent wraps a compiled workflow so it can be handed to an
// ADK runner. *workflow.Workflow is not itself an agent.Agent — the
// interface has an unexported method — but its Run has the agent Run
// shape, so agent.New adopts it directly.
func WorkflowGraphAgent(name string, compiled *workflow.Compiled) (agent.Agent, error) {
	if compiled == nil || compiled.Workflow == nil {
		return nil, errors.New("workflow graph agent: nil compiled workflow")
	}
	return agent.New(agent.Config{
		Name:        "workflow_" + compiled.Workflow.Name(),
		Description: name,
		Run:         compiled.Workflow.Run,
	})
}

// RunWorkflow compiles def and drives it to completion on ADK's workflow
// scheduler, translating the event stream into both agent events (tool
// calls, text) and workflow progress callbacks.
func (e *Engine) RunWorkflow(ctx context.Context, cwd string, tabID int, def workflow.Def, src workflow.Source) error {
	listener := engineWorkflowListener{tabID: tabID, listener: e.opts.EventListener}

	compiled, err := e.CompileWorkflow(ctx, cwd, tabID, def, src)
	if err != nil {
		listener.OnWorkflowFailed(tabID, err.Error())
		return err
	}
	defer compiled.Close() // release per-step models (Claude Code children)
	agentInstance, err := WorkflowGraphAgent(def.Name, compiled)
	if err != nil {
		listener.OnWorkflowFailed(tabID, err.Error())
		return err
	}

	// Workflow runs are not resumable across restarts today (that is
	// what workflow.Persistence buys, once ask surfaces pause/resume),
	// so the graph gets a session of its own rather than the project's
	// on-disk transcript.
	sessSvc := session.InMemoryService()
	r, err := RunnerBuilder(agentInstance, sessSvc)
	if err != nil {
		listener.OnWorkflowFailed(tabID, err.Error())
		return err
	}

	progress := workflow.NewProgress(compiled, def, src, cwd, tabID, listener, workflow.GlobalTracker())
	sessionID := "wf-" + src.Key()
	userMsg := genai.NewContentFromText(src.Display(), genai.RoleUser)

	for event, err := range r.Run(ctx, "user", sessionID, userMsg, agent.RunConfig{}) {
		if err != nil {
			progress.Finish(err)
			return err
		}
		if event == nil {
			continue
		}
		emitAgentEvent(e.opts.EventListener, tabID, event)
		progress.Observe(event)
	}

	progress.Finish(nil)
	IngestWorkflowMemory(ctx, sessSvc, sessionID, cwd)
	return nil
}

// toolResponseText is ToolResultText, kept as a package-local alias for
// the workflow event adapter.
func toolResponseText(resp map[string]any) (string, bool) {
	return ToolResultText(resp)
}

// emitAgentEvent translates one ADK event into the agent-level events a
// UI renders (text, tool calls, tool results, usage).
func emitAgentEvent(listener EventListener, tabID int, event *session.Event) {
	if listener == nil || event == nil {
		return
	}
	if u, ok := ResponseUsage(&event.LLMResponse); ok && !event.Partial {
		listener(NewUsageEvent(tabID, u))
	}
	if event.LLMResponse.Content == nil {
		return
	}
	for _, part := range event.LLMResponse.Content.Parts {
		if part == nil || part.Thought {
			continue
		}
		if part.Text != "" {
			listener(TextDeltaEvent{BaseEvent: BaseEvent{TabID: tabID}, Delta: part.Text})
		}
		if part.FunctionCall != nil {
			name, input := part.FunctionCall.Name, part.FunctionCall.Args
			if IsConfirmationCall(part.FunctionCall) {
				if orig, err := UnwrapConfirmationCall(part.FunctionCall); err == nil && orig != nil {
					name, input = orig.Name, orig.Args
				}
			}
			listener(ToolCallEvent{BaseEvent: BaseEvent{TabID: tabID}, ToolName: name, Input: input})
		}
		if part.FunctionResponse != nil {
			res, isErr := toolResponseText(part.FunctionResponse.Response)
			listener(ToolResultEvent{
				BaseEvent: BaseEvent{TabID: tabID},
				ToolName:  part.FunctionResponse.Name,
				Output:    res,
				IsError:   isErr,
			})
		}
	}
}
