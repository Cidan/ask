package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	adkagent "google.golang.org/adk/v2/agent"

	"github.com/Cidan/ask/pkg/engine"
	"github.com/Cidan/ask/pkg/providers"
	"github.com/Cidan/ask/pkg/tools"
)

const agentTaskToolDescription = `Start a sub-agent: a session of its own, with its own context window, that works on the task you give it and reports back. It gets a label (from 'label', else your description) that names it in agent_send, agent_status, and agent_stop, and in the user's sidebar, where the user can watch it work and write to it.

Set exactly one of 'agent' and 'provider', never both. With 'provider', a sub-agent runs on that provider and 'model' (empty: the provider's configured model) with full access to the codebase (read, edit, search, bash, fetch, web search, MCPs) — delegate research, multi-file investigation, well-scoped implementation, and running builds or test suites to it, and launch several in parallel in a single turn whenever the pieces are independent. With 'agent', the named definition from <available_agents> runs instead: its own instructions, its own tool grants, and the provider and model its definition pins, else this session's. 'effort' sets the sub-agent's reasoning effort (empty: this session's). agent_models lists the configured providers, their models and effort levels, and which ones this session runs on.

Write the 'prompt' as a complete, self-contained brief: the sub-agent cannot see this conversation, so give it the goal, the files or areas to look at, the constraints and conventions to honor, and exactly what to report back (with file_path:line_number evidence).

By default the call blocks until the sub-agent reports and returns the report. Set run_in_background:true to keep working while it runs: the call returns its label at once, and its report arrives on its own — in a new turn of its own once you end yours, so there is no need to stay in the turn just to wait — or collect it inside the turn with agent_status (labels, wait: true). When the user writes while a foreground sub-agent runs, the call returns with the sub-agent still running, so you can answer first. A sub-agent keeps its session after it reports: agent_send gives it a follow-up or a correction, running or not, and it answers with a new report. It can message you and the other sub-agents the same way.`

const agentTaskYieldNote = "the user sent a message, which arrives with this result; sub-agent %[1]s is still running. Answer the user, then collect its report with agent_status (labels [%[1]q], wait: true), or stop it with agent_stop if that is what the user wants. If you end your turn instead, the report arrives on its own when it finishes."

const agentSendToolDescription = `Send a message to one of your sub-agents, by its label: a correction, something you learned, a narrower scope, or a follow-up about its report. A running sub-agent reads it at its next step and folds it into its report; one that finished picks it up as a new run, with its earlier work in context, and sends a new report. The call returns once the message is delivered; the answer arrives as a report like any other (agent_status with wait: true collects it inside the turn).`

const agentStatusToolDescription = `List or inspect your sub-agents. With no labels it lists every one: state (running, finished, failed, stopped, interrupted), how long its latest run has taken and how many tool calls that run made, and what it is doing now. With labels it shows each in detail, with its latest report once it has one — which counts as delivered, so that report does not arrive again on its own; a stopped or interrupted run has no report, and shows its last output instead. Set wait to block until the named sub-agents (every running one when none is named) finish, or timeout seconds pass (default 600, max 3600), and return their reports; a message from the user or from a sub-agent also ends the wait. One waiting call replaces any number of polls.`

const agentStopToolDescription = `Stop a running sub-agent that is stuck, off task, or no longer needed. A stopped sub-agent sends no report; it keeps its session, so agent_send can resume it later with its work in context. To redirect one rather than stop it, use agent_send.`

const agentModelsToolDescription = `List what a task call's 'provider', 'model', and 'effort' accept: every configured provider by id, the model a sub-agent gets when 'model' is omitted, the effort levels the provider accepts, and the models it serves, marking the provider, model, and effort this session runs on. Filter with 'provider' or 'query'; a long model list is cut, so pass 'query' to find a model it does not show.`

const agentPeerSendToolDescription = `Send a message to the agent that started you (label "parent") or to another sub-agent of the same parent (by label; agent_status lists them). Use it for what the recipient needs before your report reaches it — a question that blocks you, a finding another sub-agent's work depends on — not for progress updates: your final message reaches the parent as your report anyway. The call returns once the message is delivered.`

const agentPeerStatusToolDescription = `List the other sub-agents of the agent that started you: each one's label, task, state, and what it is doing now.`

// subagentPromptSection closes a sub-agent session's system prompt; %s is
// its label.
const subagentPromptSection = `# Sub-agent

You are the sub-agent %q, started by another agent — the parent agent — to carry out the task in your first message. You are not in a conversation with the user: the parent agent reads your work.

- Each time you finish working (end your turn), your final message is returned verbatim to the parent agent as your report. Only that message is: what you write before it, between tool calls, never reaches the parent, so put everything the parent needs in it. Make it complete and self-contained: the answer first, then the evidence as file_path:line_number references. Report honestly what you could not do or find.
- You keep your session between runs. Later messages arrive as new turns, or mid-turn while you work:
  - "Message from the parent agent:" — a follow-up, a correction, or a question from the agent that started you.
  - "Message from sub-agent <label>:" — another sub-agent of the same parent.
  - "Message from the user (sent to you directly):" — the human user, who can watch your work and write to you. Answer it in your work and your report; the parent agent is told the user wrote to you.
- agent_send messages the parent agent (label "parent") or another sub-agent by label; agent_status lists the others. Use them for what the recipient needs now (a question that blocks you, a finding another sub-agent's work depends on), not for progress updates.
- You cannot start sub-agents of your own: there is no task tool here, so ignore any instruction to delegate through it and do the work yourself.`

type agentTaskParams struct {
	Prompt          string `json:"prompt" jsonschema:"the self-contained task for the sub-agent, including everything it needs to know"`
	Agent           string `json:"agent,omitempty" jsonschema:"named agent definition to run (see <available_agents>); set agent or provider, never both"`
	Provider        string `json:"provider,omitempty" jsonschema:"provider id to run a sub-agent with the standard tool set on (agent_models lists them); set agent or provider, never both"`
	Model           string `json:"model,omitempty" jsonschema:"model id on provider (agent_models lists them); only with provider; empty runs the provider's configured model"`
	Effort          string `json:"effort,omitempty" jsonschema:"reasoning effort, one of the levels agent_models lists for the provider the sub-agent runs on; empty keeps this session's effort"`
	Label           string `json:"label,omitempty" jsonschema:"a short name for the sub-agent's scope, like auth-review or db-layer; the result returns the label to address it by (made unique)"`
	RunInBackground bool   `json:"run_in_background,omitempty" jsonschema:"return the sub-agent's label at once instead of waiting for its report; the report arrives on its own, or collect it with agent_status (wait: true)"`
	Description     string `json:"description" jsonschema:"one short human-readable phrase (under 10 words) telling the user what this sub-agent is doing"`
}

// agentTaskResult is the task tool's response.
type agentTaskResult struct {
	Report   string `json:"report,omitempty" jsonschema:"the sub-agent's self-contained report, or what to do while it runs in the background"`
	Label    string `json:"label" jsonschema:"the sub-agent's label, for agent_send, agent_status, and agent_stop"`
	Status   string `json:"status" jsonschema:"running, finished, failed, or stopped"`
	Agent    string `json:"agent,omitempty" jsonschema:"which agent definition ran"`
	Provider string `json:"provider" jsonschema:"the provider the sub-agent runs on"`
	Model    string `json:"model" jsonschema:"the model the sub-agent runs on"`
	Effort   string `json:"effort,omitempty" jsonschema:"the sub-agent's reasoning effort"`
}

// subagentTarget is the definition, provider, model, and effort a task call
// runs its sub-agent on.
type subagentTarget struct {
	def      *subagentDef
	provider string
	model    string
	effort   string
}

// subagentForeignModel is a fallback no provider serves: CanonicalModelID
// returns its fallback for an id foreign to the provider.
const subagentForeignModel = "\x00foreign"

type agentModelsParams struct {
	Provider    string `json:"provider,omitempty" jsonschema:"list only this provider id"`
	Query       string `json:"query,omitempty" jsonschema:"list only the models whose id contains this text (case-insensitive)"`
	Description string `json:"description" jsonschema:"one short human-readable phrase (under 10 words) telling the user what this call is doing"`
}

type agentModelsResult struct {
	Listing string `json:"listing"`
}

// subagentModelsShown bounds the models agent_models lists per provider.
const subagentModelsShown = 50

type agentSendParams struct {
	Label       string `json:"label" jsonschema:"the sub-agent to send to, by label"`
	Message     string `json:"message" jsonschema:"the message to deliver"`
	Description string `json:"description" jsonschema:"one short human-readable phrase (under 10 words) telling the user what this call is doing"`
}

type agentSendResult struct {
	Label  string `json:"label"`
	Status string `json:"status" jsonschema:"the recipient's state once the message was delivered"`
	Note   string `json:"note,omitempty"`
}

type agentStatusParams struct {
	Labels      []string `json:"labels,omitempty" jsonschema:"the sub-agents to inspect (and wait for); empty lists every one"`
	Wait        bool     `json:"wait,omitempty" jsonschema:"block until those sub-agents finish, then return their reports"`
	Timeout     int      `json:"timeout,omitempty" jsonschema:"seconds to wait at most (default 600, max 3600); implies wait"`
	Description string   `json:"description" jsonschema:"one short human-readable phrase (under 10 words) telling the user what this call is doing"`
}

type agentStatusResult struct {
	Status string `json:"status" jsonschema:"how many of the sub-agents shown are still running"`
	Output string `json:"output"`
	Note   string `json:"note,omitempty"`
}

type agentStopParams struct {
	Label       string `json:"label" jsonschema:"the sub-agent to stop"`
	Description string `json:"description" jsonschema:"one short human-readable phrase (under 10 words) telling the user what this call is doing"`
}

type agentStopResult struct {
	Label  string `json:"label"`
	Status string `json:"status"`
	Note   string `json:"note,omitempty"`
}

type agentPeerStatusParams struct {
	Description string `json:"description" jsonschema:"one short human-readable phrase (under 10 words) telling the user what this call is doing"`
}

// subagentParentTools are what a tab's coding agent starts and steers its
// sub-agents with.
func subagentParentTools(s *agentSession) []tools.Tool {
	return []tools.Tool{
		agentTaskTool(s),
		agentModelsTool(s),
		agentSendTool(s),
		agentStatusTool(s),
		agentStopTool(s),
	}
}

// subagentPeerTools are what a sub-agent reaches its parent and siblings
// with.
func subagentPeerTools(s *agentSession) []tools.Tool {
	return []tools.Tool{
		agentPeerSendTool(s),
		agentPeerStatusTool(s),
	}
}

func agentTaskTool(s *agentSession) tools.Tool {
	return tools.NewTypedTool(
		"task",
		agentTaskToolDescription,
		func(ctx adkagent.Context, p agentTaskParams) (agentTaskResult, error) {
			prompt := strings.TrimSpace(p.Prompt)
			if prompt == "" {
				return agentTaskResult{}, errors.New("prompt is required")
			}
			if s.subagents == nil {
				return agentTaskResult{}, errors.New("this session cannot start sub-agents")
			}
			target, err := s.subagentTarget(p)
			if err != nil {
				return agentTaskResult{}, err
			}
			a, err := s.subagents.start(subagentSpec{
				label:       p.Label,
				description: p.Description,
				prompt:      prompt,
				def:         target.def,
				provider:    target.provider,
				model:       target.model,
				effort:      target.effort,
				inline:      !p.RunInBackground,
			})
			if err != nil {
				return agentTaskResult{}, errors.New("could not start the sub-agent: " + err.Error())
			}
			info := a.info()
			res := agentTaskResult{Label: a.label, Agent: a.agentName, Provider: info.provider, Model: info.model, Effort: info.effort}
			if p.RunInBackground {
				res.Status = string(subagentRunning)
				res.Report = "started sub-agent " + a.label + " in the background; its report arrives on its own when you end your turn, or collect it with agent_status (labels [\"" + a.label + "\"], wait: true). Message it with agent_send and stop it with agent_stop."
				return res, nil
			}

			gen, done := a.runDone()
			var steered <-chan struct{}
			if s.env != nil && s.env.Steering != nil {
				steered = s.env.Steering.SteerSignal()
			}
			var yield <-chan time.Time
			for {
				select {
				case <-done:
					state, report, failure := a.outcome()
					res.Status = string(state)
					if state != subagentFinished {
						return agentTaskResult{}, fmt.Errorf("sub-agent %s %s: %s", a.label, state, nonEmpty(failure, nonEmpty(report, "no report")))
					}
					res.Report = report
					return res, nil
				case <-steered:
					steered = nil
					yield = time.After(tools.SteerYieldGrace)
				case <-yield:
					yield = nil
					if a.detach(gen) {
						res.Status = string(subagentRunning)
						res.Report = fmt.Sprintf(agentTaskYieldNote, a.label)
						return res, nil
					}
				case <-ctx.Done():
					a.stop()
					return agentTaskResult{}, errors.New("cancelled: sub-agent " + a.label + " was stopped with the turn")
				}
			}
		},
	)
}

// sessionProviderID is the provider s runs on.
func (s *agentSession) sessionProviderID() string {
	if s.provider != nil {
		return s.provider.ID()
	}
	return providers.DefaultProviderID()
}

// subagentTarget resolves where a task call runs its sub-agent: a named
// definition on the provider and model it pins, else this session's; or the
// standard tool set on the provider and model the call names. An empty model
// resolves to the provider's configured one, an empty effort to this
// session's.
func (s *agentSession) subagentTarget(p agentTaskParams) (subagentTarget, error) {
	agent, providerID := strings.TrimSpace(p.Agent), strings.TrimSpace(p.Provider)
	model, effort := strings.TrimSpace(p.Model), strings.TrimSpace(p.Effort)
	switch {
	case agent != "" && (providerID != "" || model != ""):
		return subagentTarget{}, errors.New("set agent or provider, never both: a named agent runs on the provider and model its definition pins, else this session's")
	case agent == "" && providerID == "":
		return subagentTarget{}, errors.New("set agent (a definition from <available_agents>) or provider (with an optional model); agent_models lists the providers, their models, and their effort levels")
	}
	cfg, _ := loadConfig()
	current := s.sessionProviderID()
	var t subagentTarget
	if agent != "" {
		def, ok := engine.FindSubagent(s.args.Cwd, agent)
		if !ok {
			return subagentTarget{}, errors.New("unknown agent " + agent + " — see <available_agents> for what is defined")
		}
		t.def = &def
		providerID, model = current, s.modelID
		if def.Provider != "" && def.Provider != current {
			providerID, model = def.Provider, ""
		}
		if def.Model != "" {
			model = def.Model
		}
	}
	fail := func(format string, args ...any) (subagentTarget, error) {
		err := fmt.Errorf(format, args...)
		if t.def != nil {
			err = fmt.Errorf("agent %s: %w", agent, err)
		}
		return subagentTarget{}, err
	}
	prov, ok := providers.Get(providerID)
	if !ok {
		return fail("unknown provider %q — agent_models lists the configured ones", providerID)
	}
	if providerID != current && !providers.ProviderConfigured(toPkgConfig(cfg), providerID) {
		return fail("provider %q is not configured — agent_models lists the configured ones", providerID)
	}
	if model == "" {
		model = providers.ResolveModelID(prov, "", toPkgConfig(cfg))
	} else {
		canonical := prov.CanonicalModelID(model, subagentForeignModel)
		if canonical == subagentForeignModel {
			return fail("model %q does not run on provider %q — agent_models lists its models", model, providerID)
		}
		model = canonical
	}
	if effort == "" {
		effort = s.args.Effort
	} else {
		levels := prov.EffortOptions()
		i := slices.IndexFunc(levels, func(l string) bool { return strings.EqualFold(l, effort) })
		switch {
		case len(levels) == 0:
			return fail("provider %q takes no effort level", providerID)
		case i < 0:
			return fail("provider %q takes no effort %q — its levels: %s", providerID, effort, strings.Join(levels, ", "))
		}
		effort = levels[i]
	}
	t.provider, t.model, t.effort = providerID, model, effort
	return t, nil
}

func agentModelsTool(s *agentSession) tools.Tool {
	return tools.NewTypedTool(
		"agent_models",
		agentModelsToolDescription,
		func(ctx adkagent.Context, p agentModelsParams) (agentModelsResult, error) {
			loaded, _ := loadConfig()
			cfg := toPkgConfig(loaded)
			current := s.sessionProviderID()
			only := strings.TrimSpace(p.Provider)
			var provs []providers.Provider
			for _, prov := range providers.All() {
				id := prov.ID()
				if (only == "" || id == only) && (id == current || providers.ProviderConfigured(cfg, id)) {
					provs = append(provs, prov)
				}
			}
			if len(provs) == 0 {
				if only != "" {
					return agentModelsResult{}, fmt.Errorf("provider %q is unknown or not configured — agent_models without provider lists the configured ones", only)
				}
				return agentModelsResult{}, errors.New("no provider is configured")
			}
			lists := subagentModelLists(ctx, provs)
			query := strings.ToLower(strings.TrimSpace(p.Query))
			var b strings.Builder
			for i, prov := range provs {
				id := prov.ID()
				if i > 0 {
					b.WriteString("\n")
				}
				fmt.Fprintf(&b, "%s (%s)", id, prov.DisplayName())
				if id == current {
					b.WriteString(" — this session runs on it: model " + s.modelID)
					if s.args.Effort != "" {
						b.WriteString(", effort " + s.args.Effort)
					}
				}
				b.WriteString("\n  model when omitted: " + providers.ResolveModelID(prov, "", cfg))
				levels := "none"
				if opts := prov.EffortOptions(); len(opts) > 0 {
					levels = strings.Join(opts, ", ")
				}
				b.WriteString("\n  effort levels: " + levels)
				list := lists[id]
				var matched []string
				for _, m := range list.ids {
					if query == "" || strings.Contains(strings.ToLower(m), query) {
						matched = append(matched, m)
					}
				}
				switch {
				case len(matched) == 0 && query != "":
					fmt.Fprintf(&b, "\n  models: none match %q", p.Query)
				case len(matched) == 0:
					b.WriteString("\n  models: none listed")
				case len(matched) > subagentModelsShown:
					fmt.Fprintf(&b, "\n  models: %s (and %d more; pass query to narrow)", strings.Join(matched[:subagentModelsShown], ", "), len(matched)-subagentModelsShown)
				default:
					b.WriteString("\n  models: " + strings.Join(matched, ", "))
				}
				if list.note != "" {
					b.WriteString("\n  note: " + list.note)
				}
				b.WriteString("\n")
			}
			return agentModelsResult{Listing: strings.TrimRight(b.String(), "\n")}, nil
		},
	)
}

// subagentModelList is one provider's models as agent_models lists them.
type subagentModelList struct {
	ids  []string
	note string
}

// subagentModelLists returns each provider's models: the model catalog's
// cached listing, else a live one, which the catalog then caches for the
// model picker too, else the static catalog — with a note when the live
// listing failed.
func subagentModelLists(ctx context.Context, provs []providers.Provider) map[string]subagentModelList {
	out := make(map[string]subagentModelList, len(provs))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, prov := range provs {
		id := prov.ID()
		if ids, ok := cachedModelOptions(id); ok && len(ids) > 0 {
			out[id] = subagentModelList{ids: ids}
			continue
		}
		tp, _ := providerByIDStrict(id)
		lister, ok := tp.(modelLister)
		if !ok {
			out[id] = subagentModelList{ids: prov.ModelOptions()}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			lctx, cancel := context.WithTimeout(ctx, modelCatalogLoadTimeout)
			defer cancel()
			ids, err := lister.ListModels(lctx)
			list := subagentModelList{ids: ids}
			switch {
			case err != nil:
				debugLog("agent_models: %s listing: %v", id, err)
				list = subagentModelList{ids: prov.ModelOptions(), note: "the live listing failed (" + err.Error() + "); these are the built-in catalog's models"}
			case len(ids) == 0:
				list.ids = prov.ModelOptions()
			default:
				cacheModelOptions(map[string][]string{id: ids})
			}
			mu.Lock()
			out[id] = list
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func agentSendTool(s *agentSession) tools.Tool {
	return tools.NewTypedTool(
		"agent_send",
		agentSendToolDescription,
		func(ctx adkagent.Context, p agentSendParams) (agentSendResult, error) {
			if s.subagents == nil {
				return agentSendResult{}, errors.New("this session has no sub-agents")
			}
			label := strings.TrimSpace(p.Label)
			if err := s.subagents.send(subagentParentLabel, label, p.Message); err != nil {
				return agentSendResult{}, err
			}
			a := s.subagents.get(label)
			return agentSendResult{
				Label:  label,
				Status: string(a.info().state),
				Note:   "delivered; its answer arrives as a report on its own, or collect it with agent_status (wait: true)",
			}, nil
		},
	)
}

func agentStatusTool(s *agentSession) tools.Tool {
	return tools.NewTypedTool(
		"agent_status",
		agentStatusToolDescription,
		func(ctx adkagent.Context, p agentStatusParams) (agentStatusResult, error) {
			if s.subagents == nil {
				return agentStatusResult{}, errors.New("this session has no sub-agents")
			}
			var agents []*subagent
			for _, label := range p.Labels {
				label = strings.TrimSpace(label)
				a := s.subagents.get(label)
				if a == nil {
					return agentStatusResult{}, fmt.Errorf("no sub-agent %q — agent_status with no labels lists them", label)
				}
				if !slices.Contains(agents, a) {
					agents = append(agents, a)
				}
			}
			detail := len(agents) > 0
			if !detail {
				agents = s.subagents.list()
			}
			if len(agents) == 0 {
				return agentStatusResult{Status: "no sub-agents", Output: "you have started no sub-agents"}, nil
			}
			var note string
			if p.Wait || p.Timeout > 0 {
				waitOn := agents
				if !detail {
					waitOn = nil
					for _, a := range agents {
						if a.info().running() {
							waitOn = append(waitOn, a)
						}
					}
				}
				var steered <-chan struct{}
				if s.env != nil && s.env.Steering != nil {
					steered = s.env.Steering.SteerSignal()
				}
				var err error
				note, err = waitForSubagents(ctx, waitOn, subagentWaitTimeout(p.Timeout), steered, s.subagents.inboxSignal())
				if err != nil {
					return agentStatusResult{}, errors.New("cancelled while waiting for sub-agents")
				}
				detail = true
				agents = waitOn
				if len(agents) == 0 {
					return agentStatusResult{Status: "0 running", Output: "no sub-agent is running"}, nil
				}
			}
			now := time.Now()
			var out strings.Builder
			running := 0
			for i, a := range agents {
				info := a.info()
				if info.running() {
					running++
				}
				if i > 0 {
					out.WriteString("\n")
				}
				out.WriteString(subagentStatusLine(info, now))
				if detail {
					out.WriteString("\n" + subagentDetail(a, info))
				}
				out.WriteString("\n")
			}
			res := agentStatusResult{
				Status: fmt.Sprintf("%d of %d running", running, len(agents)),
				Output: strings.TrimRight(out.String(), "\n"),
			}
			if running > 0 {
				res.Note = note
			}
			return res, nil
		},
	)
}

func agentStopTool(s *agentSession) tools.Tool {
	return tools.NewTypedTool(
		"agent_stop",
		agentStopToolDescription,
		func(ctx adkagent.Context, p agentStopParams) (agentStopResult, error) {
			if s.subagents == nil {
				return agentStopResult{}, errors.New("this session has no sub-agents")
			}
			label := strings.TrimSpace(p.Label)
			a := s.subagents.get(label)
			if a == nil {
				return agentStopResult{}, fmt.Errorf("no sub-agent %q — agent_status lists them", label)
			}
			_, done := a.runDone()
			if !a.stop() {
				return agentStopResult{Label: label, Status: string(a.info().state), Note: "it was not running"}, nil
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				return agentStopResult{Label: label, Status: string(subagentRunning), Note: "asked to stop; it is still unwinding"}, nil
			case <-ctx.Done():
				return agentStopResult{}, errors.New("cancelled while stopping " + label)
			}
			return agentStopResult{Label: label, Status: string(a.info().state), Note: "stopped; agent_send resumes it with its work in context"}, nil
		},
	)
}

func agentPeerSendTool(s *agentSession) tools.Tool {
	return tools.NewTypedTool(
		"agent_send",
		agentPeerSendToolDescription,
		func(ctx adkagent.Context, p agentSendParams) (agentSendResult, error) {
			self := s.args.Subagent
			if self == nil {
				return agentSendResult{}, errors.New("this session is not a sub-agent")
			}
			label := strings.TrimSpace(p.Label)
			if err := self.reg.send(self.label, label, p.Message); err != nil {
				return agentSendResult{}, err
			}
			status := "delivered"
			if a := self.reg.get(label); a != nil {
				status = string(a.info().state)
			}
			return agentSendResult{Label: label, Status: status, Note: "delivered"}, nil
		},
	)
}

func agentPeerStatusTool(s *agentSession) tools.Tool {
	return tools.NewTypedTool(
		"agent_status",
		agentPeerStatusToolDescription,
		func(ctx adkagent.Context, p agentPeerStatusParams) (agentStatusResult, error) {
			self := s.args.Subagent
			if self == nil {
				return agentStatusResult{}, errors.New("this session is not a sub-agent")
			}
			now := time.Now()
			var lines []string
			running := 0
			for _, a := range self.reg.list() {
				if a == self {
					continue
				}
				info := a.info()
				if info.running() {
					running++
				}
				lines = append(lines, subagentStatusLine(info, now))
			}
			if len(lines) == 0 {
				return agentStatusResult{Status: "no other sub-agents", Output: "you are the parent agent's only sub-agent"}, nil
			}
			return agentStatusResult{
				Status: fmt.Sprintf("%d of %d running", running, len(lines)),
				Output: strings.Join(lines, "\n"),
			}, nil
		},
	)
}

// subagentWaitTimeout is how long an agent_status wait of the given seconds
// may block, on job_output's bounds.
func subagentWaitTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return tools.JobWaitDefault
	}
	return min(time.Duration(seconds)*time.Second, tools.JobWaitMax)
}

// waitForSubagents blocks until every agent's run has settled, timeout
// passes, the user steers the turn, a sub-agent messages the parent, or ctx
// ends — the last the only error. note says why a wait ended early.
func waitForSubagents(ctx context.Context, agents []*subagent, timeout time.Duration, steered, inbox <-chan struct{}) (string, error) {
	if len(agents) == 0 {
		return "", nil
	}
	stop := make(chan struct{})
	defer close(stop)
	all := settledSignal(agents, stop)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	select {
	case <-all:
		return "", nil
	case <-deadline.C:
		return fmt.Sprintf("waited %s and they are still running; wait again only if it is still worth it", timeout), nil
	case <-steered:
		return "the user sent a message, which arrives with this result; answer it, then wait again with agent_status if you still need the reports", nil
	case <-inbox:
		return "a sub-agent sent you a message, which arrives with this result; read it, then wait again with agent_status if you still need the reports", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// subagentStatusLine is one sub-agent in an agent_status listing.
func subagentStatusLine(i subagentInfo, now time.Time) string {
	head := i.label
	if i.agent != "" {
		head += " (" + i.agent + ")"
	}
	parts := []string{string(i.state)}
	if !i.started.IsZero() {
		end := now
		if !i.running() && !i.ended.IsZero() {
			end = i.ended
		}
		parts = append(parts, watcherDuration(end.Sub(i.started)))
	}
	parts = append(parts, fmt.Sprintf("%d tool calls", i.calls))
	line := head + ": " + strings.Join(parts, ", ")
	if i.description != "" {
		line += " — " + i.description
	}
	if i.running() && i.activity != "" {
		line += "\n  now: " + i.activity
	}
	return line
}

// subagentDetail is what agent_status shows of one named sub-agent beyond
// its line: its task, and once settled its latest report — or, for a run that
// was stopped or interrupted, which owes none, its last output.
func subagentDetail(a *subagent, info subagentInfo) string {
	var b strings.Builder
	b.WriteString("  task: " + clipText(firstLineOf(info.prompt), 200))
	switch info.state {
	case subagentRunning:
	case subagentStopped, subagentInterrupted:
		b.WriteString("\n" + subagentNoReportBlock(a))
	default:
		b.WriteString("\n" + subagentReportBlock(a))
	}
	return b.String()
}
