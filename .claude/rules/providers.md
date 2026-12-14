---
paths:
  - "pkg/providers/**"
  - "pkg/config/**"
  - "pkg/engine/run.go"
  - "pkg/engine/retry.go"
  - "pkg/engine/session.go"
  - "pkg/engine/workflow_run.go"
  - "cmd/ask/agent_provider.go"
  - "cmd/ask/agent_run.go"
  - "cmd/ask/config_fields.go"
  - "cmd/ask/config_modal.go"
  - "cmd/ask/config_rows.go"
  - "pkg/engine/decision.go"
  - "cmd/ask/model_catalog.go"
  - "cmd/ask/model_picker.go"
  - "cmd/ask/model_picker_view.go"
  - "cmd/ask/tab_title.go"
  - "cmd/ask/usage.go"
  - "cmd/ask/workflow_graph.go"
  - "cmd/ask/agent_tools_task.go"
---
# LLM providers

`pkg/providers/provider.go` is the single contract for an LLM provider.
Everything provider-shaped in the TUI and the engine is generated from
the registry; nothing outside `pkg/providers` may name a provider.

## The contract

- `providers.Provider` is a Go **interface**. Every method is required.
  Optional behaviour is a separate interface discovered by type
  assertion (`ModelLister`, `NativeWebSearchProvider`, `CheapModeler`
  today; `CheapModeler` names the cheapest model for background calls
  such as memory extraction when the catalog carries no prices —
  `providers.CheapestModel` consults it before list prices). Never model
  a provider as a struct
  of func fields with nil-means-default — that is the design this
  replaced, and it produced the same field nil-checked in one caller
  and called blind in another.
- `CostReporter` marks a provider whose calls report what they cost
  (Claude Code, OpenRouter); `providers.ReportsCost(id)` reads it so the
  sidebar shows a cost from the start even for a model the catalog cannot
  price.
- Models have three optional capabilities of their own. `HistoryRebaser`,
  for a model that holds the conversation outside the request (Claude
  Code's child): auto-compaction applies to every provider alike and calls
  `providers.RebaseHistory(m)` whenever it moves its cut; such a model
  must then rebuild what it holds from its next request. There is no
  per-provider compaction opt-out. `ContextWindowResolver`, for a model
  whose window is learned after it was built (Claude Code's CLI probe,
  OpenRouter's live listing): `providers.ResolveContextWindow(ctx, m)`
  asks it on every call — it may block, bounded by `ctx`, while the window
  is being learned — so the compactor never measures against the window
  it started with. `engine.ModelBuilder`'s usage wrapper implements it for
  every model (the inner model's answer, else the provider's current
  `ContextWindow`). `TurnCloser`, for a model that runs a turn of its own
  between `GenerateContent` calls (Claude Code's child, blocked on the tool
  results ADK owes it): every session calls `providers.CloseTurn(m)` when
  its turn ends, and a model whose own turn is still open — the user
  stopped it, or it failed mid-tool — ends it, so the next message starts a
  turn rather than steering the stopped one. Wrappers (`retryingModel`,
  the usage wrapper) forward all three.
- `ToolOutputLimiter` marks a provider whose model takes at most a given
  number of bytes of one tool result (Antigravity).
  `providers.ToolOutputLimit(p)` reads it into `ToolEnv.OutputLimit` for a
  tab (`setupAgentSessionTools`), a headless run (`ToolFactoryArgs`), and
  a headless workflow step (its own provider's). A TUI workflow step runs
  on the chat session's tools, so it pages to the chat provider's limit;
  the provider cuts anything still too long on its own side.
- Pin every implementation: `var _ Provider = Name{}` (and
  `var _ ModelLister = Name{}` when it lists models).
- `Register` panics on a malformed provider (empty id; a setting key
  that is empty, duplicated, or one of `config.ProviderConfigReservedKeys`).
  That is a programming error and must stay a panic.

## Providers today

`builtin` in provider.go is `[]Provider{Vertex{}, OpenRouter{},
ClaudeCode{}, Antigravity{}}`; Vertex is `DefaultProviderID()`. All four
implement `ModelLister`.

- **Vertex** (`vertex.go`): Gemini through ADK's `gemini.NewModel` with
  `genai.BackendVertexAI`. Settings `project` (env `GOOGLE_CLOUD_PROJECT`,
  required — `BuildModel` fails without it), `location` (default
  `global`), `serviceAccountKey` (env `GOOGLE_APPLICATION_CREDENTIALS`,
  tilde-expanded; blank = ADC). `VertexPrepareCredentials` loads the key
  into `genai.ClientConfig.Credentials` — never mutate the process env.
  Default model `VertexDefaultModel` (`gemini-3.7-flash`). `ListVertexModels`
  and `FilterVertexModelOptions` drop Claude/Anthropic ids. Seams:
  `VertexCredentialsLoader`, `VertexPrepareCredentials`, `VertexModel`,
  `VertexNewClient`, `ListVertexModels`.
- **OpenRouter** (`openrouter.go`): thin config over `openai_compat.go`
  (`NewOpenAICompatModel`, the official `openai-go/v3` SDK speaking Chat
  Completions). Settings `apiKey` (Secret, env `OPENROUTER_API_KEY`) and
  `baseURL` (default `https://openrouter.ai/api/v1`). `ListOpenRouterModels`
  also caches each model's live metadata (`cacheOpenRouterMeta`) for
  capabilities and the reasoning encoder. Any future OpenAI-protocol
  provider is another thin config over `OpenAICompatConfig` — do not
  write a second Chat Completions translator.
- **Claude Code** (`claudecode.go`, `claudecode_wire.go`,
  `claudecode_child.go`, `claudecode_model.go`, `claudecode_seed.go`,
  `claudecode_accounting.go`): forks `claude -p` in
  stream-json mode and runs it with ask's tools, not Claude's. Not the
  Anthropic API — a subprocess. Setting `binary` (env `ASK_CLAUDE_BIN`,
  default `claude`); no `Secret` field — auth lives in the binary
  (Claude subscription login, or `ANTHROPIC_API_KEY` in the child's env,
  which passes through). `Configured` = the binary resolves on PATH.
  `BuildModel` returns `claudeCodeModel`, a `model.LLM` that spawns one
  child on the first `GenerateContent` and runs it in lock-step with
  ADK's function-call loop. Invariants: `--tools ""` strips every
  built-in (AskUserQuestion included); ask is an sdk-type MCP server over
  the child's stdio (`--mcp-config … --strict-mcp-config --allowedTools
  mcp__ask`), so every `tools/call` is answered by ADK executing ask's
  tool and the reply riding the next `GenerateContent`'s
  `FunctionResponse`. **Native web-search fallback**: Claude Code implements
  `providers.NativeWebSearchProvider`. When no Brave key is configured
  (`ModelBuilder` records this via `WithWebSearchAvailable`, read in
  `BuildModel`), ask's own Brave-backed `web_search` is *unavailable*, so
  the session omits it (`nativeWebSearchActive` in
  `cmd/ask/agent_observed_tools.go`) and `ccArgv` instead makes the child's
  built-in `WebSearch` available and pre-approved (`--tools WebSearch
  --allowedTools mcp__ask,WebSearch`); a Brave key flips it back off. That
  one tool runs *inside* the child, not over the MCP bridge, so the model
  observes its `tool_use` (assistant frame, name not `mcp__…`) and
  `tool_result` (user frame) off the stream and forwards them to an
  `ObservedToolSink` (injected at build time via `WithObservedToolSink`;
  the session renders them as ordinary `toolCallMsg`/`toolResultMsg`). It
  is observe-only: not gated by ask's approval modal (read-only search),
  and native tokens are already billed into the turn `usage`. The sink is
  wired for the interactive session (`StartSession`); tab-title and
  workflow-step children build without one, so their native calls run but
  aren't rendered. Claude's own CLAUDE.md/auto-memory/skills are
  switched off (`--setting-sources "" --settings
  '{"autoMemoryEnabled":false}'`) so only ask's `BuildSystemPrompt`
  reaches the model. **The CLI's own compaction is off**
  (`DISABLE_COMPACT=1` in `ccSessionEnv`): `--setting-sources ""` does
  not stop it reading `autoCompactEnabled` from the legacy
  `~/.claude.json`, and a child that compacted itself would hold a history
  ask never sent. **History:** the child runs `--no-session-persistence`
  and holds the conversation in memory; a running child is sent only
  what follows the last request content it was sent (`consumed`, a mark
  keyed on role + first part, because request hooks add one-off contents
  and parts that the next request no longer carries — falling back to
  the child's latest reply). Whenever it must start from history — the
  first call of a resumed or materialized session, a request sharing
  nothing with the child (a workflow loop's next iteration), or the call
  after `RebaseHistory` (ask's compaction moved its cut) — the old child
  is killed and a new one is started with `--resume <tmp>.jsonl`: the
  request history written as a Claude Code transcript
  (`writeClaudeSeedFile`; lines need only `type`, `uuid`, `parentUuid`,
  `sessionId`, `timestamp`, `message`), with real `tool_use` /
  `tool_result` blocks, tool ids minted fresh and paired, thoughts
  dropped (no signatures), consecutive user contents merged tool-results
  first. The newest user content starts the turn over stdin; a history
  ending mid-turn on a tool result is seeded whole and restarted with
  `ccSeedNudge` — an unanswered `tool_use` at the end of a seed is re-run
  by the CLI, never answered. The child is
  killed through the `io.Closer` capability (`engine.CloseModel`, forwarded
  by `retryingModel`); the system-prompt and seed temp files go with it.
  `ListModels` forks a short-lived child, reads the
  account's models out of the `initialize` control response's `models`
  array (`probeClaudeCodeModels`), and caches each model's live metadata
  (`cacheClaudeCodeMeta`, layered by `ModelMetaFor` through
  `mergeProviderNative`); it falls back to the static catalog on a probe
  failure so the picker is never empty. **Context window:** the static
  catalog can only guess it (an alias's window moves with the model
  behind it; a full model id is not listed at all), so `BuildModel` starts
  a background probe (`startClaudeCodeWindowProbe`, once per model id per
  process; a failed probe is retried by the next build): a short-lived
  child on `--model <id>` answers a `get_context_usage` control request,
  and its `rawMaxTokens` (else `maxTokens`) is cached as the model's
  window. No turn runs. `claudeCodeModel.ResolveContextWindow` waits for
  the probe, bounded by the call's `ctx`; every turn's result frame
  (`modelUsage`), an interrupted one's included, also records the window.
  Seams: `ccDial` (swap for a
  scripted `ccConn` in tests — frame level, no process) and
  `ClaudeCodeStart` (swap for a fake `ClaudeCodeProcess` speaking NDJSON —
  what `pkg/engine`'s end-to-end compaction test uses). Opt-in live tests
  (`ASK_CC_LIVE=1`, run against the real `$HOME` via
  `testhome.UseRealHome`) cover a real rebuild mid-turn and the usage and
  cost accounting against the CLI's own. Known v1 limits: the
  system prompt is captured at spawn (a mid-session change — only
  workflow state blocks — is not restarted; each workflow step gets a
  fresh child anyway); tab-title and workflow-step children are closed
  by their run, chat/session children by `Session.Close`.
- **Antigravity** (`antigravity.go`, `antigravity_wire.go`,
  `antigravity_child.go`, `antigravity_proc_{unix,windows}.go`,
  `antigravity_agent.go`, `antigravity_mcp.go`, `antigravity_model.go`):
  forks Google's `agy` CLI in `--input-format stream-json --output-format
  stream-json` mode (never `-p`, which eats the next flag as its prompt)
  and runs it with ask's tools. Setting `binary` (env `ASK_AGY_BIN`,
  default `agy`); no `Secret` — auth is whatever `agy` is signed in as; a
  child with no login prints `Authentication required` on stderr, which
  `readStep` turns into `errAgySignIn` at once instead of agy's 60s
  browser wait. **Models and effort:** `agy models` lists one id per
  effort (`gemini-4-carbon-low`, `-medium`, `-high`); `ListModels` folds
  them into families (`groupAntigravityModels`) and caches each family's
  name and levels for `ModelMetaFor`, so the picker shows
  `gemini-4-carbon` and `/effort` picks the level. A model listed without
  an effort suffix (the orchestrators) is a family with no levels.
  `EffortOptions` is `low medium high xhigh max`; `CallOptions` rides the
  effort on a `ThinkingLevel` (as Claude Code's), and `agyEffortFlag`
  turns it into `--effort`, clamped to the family's levels (agy rejects a
  level the family lacks — carbon has no `xhigh`), omitted when unset, for
  a family with no levels, and for a pinned id (`agySplitEffort`: agy
  rejects `--effort` beside `gemini-4-hydrogen-low`), passed through for a
  family no listing describes. A child keeps its effort; a request at
  another effort resumes the conversation (`--conversation`) in a child
  started at the new one, at the next user message (the TUI restarts the
  session on `/effort` anyway). Default `gemini-4-carbon` (agy's own
  default effort is medium), `CheapModel` the pinned
  `gemini-4-hydrogen-low`, so background calls never inherit `/effort`.
  Limits come from the family's catalog entry, for a pinned id too
  (`antigravityCatalogID`), else by prefix (`antigravityFamilyWindow`).
  **Tool output cap:** agy passes its model about 10,160 bytes of one MCP
  result's text (after a 78-byte timestamp header of its own) and cuts
  the middle out of a longer one; no setting raises it (`--settings`
  rejects unknown keys; the MCP server keys are `command args env cwd url
  serverUrl headers oauth authProviderType disabled enabledTools
  disabledTools tools timeoutSeconds variables description`). ask fits
  results itself: `Antigravity` implements `ToolOutputLimiter`
  (`AntigravityToolOutputLimit`, 7,000), so the session's `read` pages to
  that (`ToolEnv.OutputLimit`), and `fitResultLocked` cuts any result past
  `agyMaxResultBytes` (10,000) at line boundaries — head, then a note
  naming the cut lines, the saved file under `<private dir>/results/`,
  and the `offset`/`limit` that reads them, then a 2,000-byte tail. A read
  with a long rule appended is cut that way too. Results reach both CLIs
  through `cliToolResultText`: the text, then every other field of the
  result (`next_offset`, `truncated`, `exit_code`, `raw_path`) on a closing
  line — the text field alone dropped them. **No
  built-ins:** each child runs a generated custom agent,
  `<private dir>/workspace/.agents/agents/ask/agent.md` (`--agent ask`),
  with `excludeDefaultComponents`, `inheritMcp: false`,
  `inheritCustomizations: false`, `mainAgent: true`. agy cannot drop
  `list_resources`, `read_resource`, `manage_task` (`agyNativeTools`, none
  can write or run anything): a step using one is surfaced through the
  `ObservedToolSink`; any other native tool, or `call_mcp_tool` aimed at a
  server other than `ask`, stops the child with an error (fail closed).
  **Tools:** agy speaks MCP only over stdio or Streamable HTTP, so each
  model runs `agyMCP`, a go-sdk server on `127.0.0.1:0` that admits only
  `Authorization: Bearer <token>` (random per model; constant-time check;
  any `Origin` header refused). The agent's one MCP server is that URL and
  header, `timeoutSeconds: 86400` (agy's default 3-minute call timeout is
  shorter than ask's sub-agents and waits), and every tool listed by name
  as `eager: true` — a lazy tool is only reachable through
  `call_mcp_tool` with no schema the model sees, and neither
  `forceAllToolsEager` nor a `"*"` key works. agy names them
  `mcp_ask_<tool>`; the agent body adds `agyToolNote` mapping those back.
  The permission rule `mcp(ask/*)` rides `--settings`. **Lock-step:** a
  `tools/call` handler hands the call to the model (`agyMCP.calls`) and
  blocks until the next `GenerateContent`'s `FunctionResponse` answers it;
  `readStep` yields once each held call's `tool` step ACTIVE event has
  been read (the model call's usage comes just before it), else after
  `agyCallSettle`. agy dispatches calls one at a time, so a response with
  several calls becomes several steps. A tool-rendered image (the image
  hook's user content after the function response) rides that call's MCP
  result as `ImageContent`; agy's stdin is text only, so a user-attached
  image is saved under the private dir and named in the message for the
  `read` tool. **History:** the child holds the conversation;
  `continueLocked` sends only what follows the `consumed` mark (as Claude
  Code's). A conversation keeps the agent it was created with — resuming
  ignores a rewritten `agent.md` — so a changed tool set, `RebaseHistory`,
  the first call, a request sharing nothing with the child, a stdin
  message over `agyMaxUserMessage` (agy silently truncates past ~192,000
  characters), or a retry that adds nothing all start a new conversation
  (`rebuildLocked`): ask's prompt plus the history as text
  (`agyTranscriptFit`) in the agent body, the newest
  user message on stdin (or `agyResumeNudge` mid-turn, `agyCurrentNudge`
  for an over-long one, which goes into the body). Rebuilt transcripts pass
  tool results through `fitResultLocked` (deduplicated by hash across live
  calls and rebuilds) and cap `agent.md` plus eager tool schema bytes to
  `agyMaxBaselineRatio` (50%) of the model's context window at agy's
  3-byte-per-token estimator (`ByteApproximationTokenCounter`: `(len+2)/3`)
  — dropping the oldest turns at valid cut points (preserving the original
  request when it fits within half the budget) so agy's trajectory
  serializer (`maxMessageTokens = maxTokens - baselineTokens`) stays
  positive with headroom for new turns. If agy still returns
  `maxMessageTokens must be positive` (a tighter server-side limit than the
  catalog assumes, or a live conversation hitting the cap), `readStep`
  drops and deletes the poisoned conversation and `GenerateContent` halves
  the history budget and retries automatically (remembering the lowered
  ceiling in `maxBaselineBytes` for subsequent rebuilds). A brand-new
  conversation that fails before completing any response or tool call
  (`!convReady`) is also dropped and deleted so the next message rebuilds
  rather than resuming a dead conversation. The replaced
  conversation is deleted. **Interrupts:** stream-json has no in-band
  interrupt; `CloseTurn` and a cancelled ctx send SIGINT (agy ends the
  turn, cancels its in-flight MCP call, and exits), refuse the held calls
  *before* waiting for the exit (a dying client can block on them), and
  the next message resumes with `--conversation <id>`; a child that exits
  on its own resumes the same way. stdin writes go through `writeLoop`, so
  a child not reading stdin never blocks the model. agy's own compaction
  is moved to the full window (`AGY_CLI_AUTO_COMPACT_OVERRIDE=100%`).
  **Cleanup:** every child records its conversation id; `Close` (and each
  rebuild) deletes only those ids — `agy conversations clean --yes <id>`
  plus `~/.gemini/antigravity-cli/brain/<id>/`, which clean leaves — so
  other sessions and other ask processes are untouched; the private dir
  (agent, `agy.log`, attachments) is removed. A killed ask orphans its
  child until agy sees stdin EOF. **Failures:** agy retries a failing
  model call itself — nine attempts over about two minutes, each an
  `error_message` step with no text — then ends the turn with an `ERROR`
  result. `agyResultError` returns `agyError`, whose `Transient()` is
  false: `retryingModel` retries a transient error without bound, and an
  agy error's text ("RESOURCE_EXHAUSTED (code 429)") reads as transient,
  so each retry ran agy's two minutes again and the turn never ended. A
  `RESOURCE_EXHAUSTED` error names both causes: a used-up quota (`agy -p
  /quota`), or content the backend refuses to serve. **Backend filter:**
  Google's backend answers some prompt text with that disguised
  `RESOURCE_EXHAUSTED` — the dual-use sentence of `AgentCoderPrompt`
  spells out "command-and-control" for that reason
  (`TestAgentCoderPrompt_PassesAntigravitysFilter`). Seams:
  `AntigravityStart` (a fake `AntigravityProcess`; `fakeAgy` in
  `antigravity_model_test.go` also calls ask's tools as a real MCP
  client of the agent's URL), `AntigravityDeleteConversation`,
  `AntigravityListModels`. Opt-in live tests: `ASK_AGY_LIVE=1`
  (`antigravity_live_test.go`, real `$HOME`).

## Decision providers (`decision.go`, `gemini_decisions.go`)

A decision model answers closed-set questions about one input with
probabilities and writes no text, so it is not a `Provider` (it cannot be
a `model.LLM`). The contract is its own:

- **Question shapes** are the three every decision model answers:
  `QuestionYesNo` (optional `Yes`/`No` descriptions; answer `Yes` =
  p(yes)), `QuestionChoice` (`Options` key → when it applies; answer
  `Choice` + `Probabilities`), `QuestionScore` (`Levels`, lowest first;
  answer `Score` = expected level index, `Levels` = per-level
  probabilities, `Level()` = argmax). Every answer has `Confidence`.
  `DecisionRequest{Input []*genai.Part, Questions map[key]Question}`;
  `Validate` checks the shape every model shares, a provider enforces its
  own limits (key format, question count). A refusal is
  `*DecisionBlockedError`.
- `Decider.Decide(ctx, req) (DecisionResult{Answers, Usage}, error)`.
  `DecisionProvider` = `ID`, `DisplayName`, `Settings`, `Configured`,
  `DecisionModels` (catalog, first is the default; `DecisionModel` carries
  `InputUSDPerMTok`, `ContextWindow`, `MaxQuestions`), `BuildDecider`.
  It shares `Provider`'s identity, `SettingField`s, and the
  `Config.Providers[id]` block on purpose: a provider that serves both
  (Vertex, once Google ships decisions there) implements both interfaces
  under one id and one set of credentials, and is registered in both
  registries. The method names differ from `Provider`'s
  (`DecisionModels`, not `ModelOptions`/`DefaultModel`) so one type can.
- Registry: `builtinDecisionProviders` (`GeminiAPI{}` today),
  `RegisterDecisionProvider` (panics like `Register`, and on an empty
  catalog), `GetDecisionProvider`, `DecisionProviders`.
- `ResolveDecisionTarget(cfg)`: `Config.Decisions.{provider,model}` when
  set (and configured), else the first registered decision provider with
  credentials on its default model; `DecisionModelFor` keeps an unlisted
  model id usable with unknown price. `DecisionUsage` prices input only
  (decision models write no output); an unpriced model leaves the cost
  unknown. Build deciders only through `engine.DeciderBuilder`.
- **Gemini API** (`GeminiAPI`, id `gemini`): the Gemini Developer API
  (AI Studio) by API key — setting `apiKey` (Secret, env `GEMINI_API_KEY`).
  Model `gemini-decision-1` ($0.10/M input, 262,144-token window, 1000
  questions). It calls `client.Decisions.Create` of go-genai's
  interactions client with `APIVersion: "v1beta"` (the SDK's Gemini API
  default is v1, which has no Decisions endpoint); go-genai is pinned to a
  main-branch commit for it until a release ships it. Adjacent text parts
  are merged with a blank line (the API joins text blocks with no
  separator); media goes by MIME prefix to image/audio/video blocks, the
  rest to document blocks. The SDK retries 408/409/429/5xx itself. Seam:
  `GeminiBaseURL` (an httptest server). Not on Vertex yet — Google lists it
  as coming soon; the interactions client already builds Vertex's
  `projects/<p>/locations/<l>` path, so Vertex support is `Vertex`
  implementing `DecisionProvider`.

## Usage and cost (`usage.go`)

- **Every adapter fills genai usage metadata with Gemini's semantics**:
  `PromptTokenCount` counts every input token, cached ones included;
  `CachedContentTokenCount` is the cached-read subset;
  `CandidatesTokenCount` excludes thinking, which is
  `ThoughtsTokenCount` (billed as output); `TotalTokenCount` is the
  context the model holds after the call. `UsageFromMetadata` reads that
  into a `providers.Usage`.
- `providers.Usage` is the one accounting record: `Provider`/`Model`,
  `ContextTokens`, `ContextWindow` (the window that reading is measured
  against, stamped by `engine.ModelBuilder`'s wrapper from the model's
  `ResolveContextWindow` — the compactor's own — when the adapter set
  none, so a resumed meter shows what the live one did before the
  provider relearns the window), `InputTokens` (full-rate input only),
  `CacheReadTokens`, `CacheWriteTokens`, `OutputTokens` (thinking
  included), `ThinkingTokens`, `CostUSD` + `CostSource` (`reported` by the
  provider — authoritative; `priced` from the catalog; empty = unknown).
  It rides `LLMResponse.CustomMetadata` (`AttachUsage` / `UsageOf`, which
  also decodes it back from a stored event). An adapter that knows more
  than the metadata can hold attaches its own; `engine.ModelBuilder`'s
  wrapper completes and prices the rest.
- `StepCostUSD` / `PriceUsage` price cache reads and writes at their own
  rates; a model that lists none is charged the input rate for them,
  never nothing.
- **OpenRouter** (`openai_compat.go`): usage always carries `cost` (USD
  credits) and `prompt_tokens_details.cache_write_tokens`; both land in
  the record (reported cost). Completion tokens include reasoning, so
  candidates are completion − reasoning.
- **Claude Code** (`claudecode_accounting.go`): a step's calls are read
  off the stream — `message_start` for input and cache buckets,
  `message_delta` for the real output count (assistant frames carry a
  1–3 token placeholder). A step sums its calls; its context is the last
  call's input plus output. `result.total_cost_usd` is cumulative over
  the child's life; each turn is charged the difference (`takeResult`),
  as a reported cost on the turn's final response. **Interrupts**, as the
  real CLI behaves (2.1.x, probed): an interrupt mid-turn is answered with
  the rest of the turn's frames — the partial reply it had streamed
  (`assistant`), a `notifications/cancelled` for a pending MCP call, the
  `[Request interrupted by user]` echo — and then a `result` frame
  (`error_during_execution`, empty text); an interrupt while idle gets only
  its `control_response`; a user message sent mid-turn is folded into the
  running turn (one result for both). `interruptLocked` counts an
  interrupted turn (`staleResults`, only when `inTurn`), and while any is
  outstanding `readStep` discards every frame up to its result
  (`discardFrame`) — none of it belongs to the step being read: before
  this the partial reply, its thinking, and its usage leaked into the next
  turn's first step. A stale `tools/call` is refused on its own
  (`refuseCallLocked`), never with another interrupt, which would land on
  the turn now running. `CloseTurn` interrupts a child whose turn is still
  open when ask's ended (Esc mid-tool, a failure), so its pending calls are
  refused rather than answered by the next request. Its cost is carried
  to the next response. Replacing a
  child (`stopLocked(settle)`) interrupts a turn in progress and reads its
  result first, so a rebuilt child's predecessor's spend is not lost.
  The context reading is the CLI's own count
  (`get_context_usage`) plus the call's reply.

## Retry

`engine.ModelBuilder` wraps every model in `retryingModel`
(`pkg/engine/retry.go`). Transient failures (429, 5xx, overload, network,
timeouts, and OpenRouter's HTTP 400 `Provider returned error` wrapper)
retry without a bound, backoff from `config.AgentRetryOptions` capped at
`retryMaxDelay` (30s), until success, cancellation, or a non-transient
error. 400/401/403/404, bad key, context-length errors, and unknown
errors surface at once. A retry only happens before any content was
streamed. `isTransientError` is the one classifier — extend it, do not
add retry loops elsewhere. An error that implements `Transient() bool`
decides for itself ahead of the text rules: a provider whose backend
already retried (Antigravity's `agyError`) reports its failure as final.

## Model metadata

`ModelMetaFor(providerID, modelID)` (`model_meta.go`) layers, lowest
first, each layer overwriting only the fields it actually knows (`merge`):

1. static catalog (`catalog.go`, `CatalogModel`): built-in ids (default
   first), context window, max output, image support, reasoning levels,
   list price. Offline floor. Strict on provider id.
2. models.dev (`modelsdev.go`, `ModelsDevMeta`): `LoadModelsDev` =
   memory → disk cache `~/.config/ask/cache/models-dev.json`
   (`ModelsDevCacheTTL` 24h) → network, with a stale-cache fallback on a
   failed fetch; only the providers in `modelsDevProviderIDs`
   (`vertex`→`google-vertex`, `openrouter`) are parsed. Seams:
   `ModelsDevURL`, `ModelsDevHTTPClient`, `ModelsDevCachePath`.
3. the provider's live listing, merged through `mergeProviderNative`
   (OpenRouter, Claude Code, Antigravity).

Standing precedence policy, for every provider:

- **Descriptions: models.dev first; provider text only fills a gap.**
  OpenRouter truncates descriptions server-side and Vertex publishes none.
- **Every other fact** (limits, pricing, modalities, reasoning levels,
  dates) — live listing wins over models.dev, which wins over the static
  catalog. A new provider's native layer goes through
  `mergeProviderNative` and inherits both rules; never special-case a
  provider's description. Wrong models.dev data is fixed upstream.
- Vertex's API returns nothing beyond an id, so models.dev is its only
  source of descriptions, limits, and prices.

`StepCostUSD` prices token usage through `ModelMetaLookup` (the test
seam) against the same data, so the cost meter (`cmd/ask/usage.go`) and
the picker detail pane never disagree. Unknown price ⇒ `ok=false`, never
a fake $0.

## Catalog cache (cmd/ask)

`model_catalog.go` holds the process-wide cache behind the picker and the
workflows builder. `modelCatalogRefreshCmd(force)` is single-flight and
re-runs only on `force` or while models.dev has never loaded;
`loadModelCatalogCmd` fetches models.dev and every `ModelLister`
concurrently, installs ids + per-provider error notes
(`cacheModelOptions`, `modelCatalogNotes`), then broadcasts
`modelCatalogLoadedMsg`. Triggered by Ctrl+M, Ctrl+R in the picker, and
entering the workflows screen.

## Steering prompt

`SteeringPrompt(SteeringOptions{InWorkflow, Cwd})` (`steering.go`) is the
coder prompt tail; the in-workflow variant drops the confirmation gates
and adds the `end_turn` requirement, and a `.claude/worktrees/` cwd adds
the stay-inside-the-worktree clause. Every variant (tab, workflow step,
named agent) carries `<use_parallel_tool_calls>`, Anthropic's stronger
parallel-tool-use prompt adapted to ask's batched read; it is the one
place the harness asks for independent calls in one response. With
`Decisions` (a decision model can run — `engine.DecisionsAvailable`) every
variant also carries `<use_decide>`, which steers the model toward
`decide` for judgments over many things and toward gathering inside it
so bulk output stays out of context.

## Adding a provider

1. `pkg/providers/<name>.go`: a type implementing `Provider`. Declare
   its configuration as `[]SettingField{Key, Title, Hint, Secret,
   EnvKey, Default, Validate}`. The credential is the one `Secret`
   field; env fallbacks go on `EnvKey`; defaults on `Default`; input
   checks on `Validate` (keep validators in the provider file, exported
   `Validate<Name><Field>`). Read fields with `SettingValue(pc, field)`
   — stored → env → default — never with `pc.Fields[...]` directly.
2. Add it to `builtin` in `provider.go`. Order is the registration
   order; the first entry is `DefaultProviderID()`.
3. Tests: identity/options/limits, `Configured`, `BuildModel`
   fail-fast without credentials, settings order, validators — see
   `vertex_test.go` / `openrouter_test.go` for the shape.

That is the whole change. If adding a provider needs an edit in
`cmd/ask` or `pkg/config`, the abstraction has regressed — fix the
abstraction, do not add the edit.

## Configuration

- A provider's block lives at `Config.Providers[<id>]`
  (`config.ProviderConfig`: `Model`, `SlashCommands`, and `Fields` by
  setting key). On disk it is flat: `"providers": {"vertex": {"model":
  "…", "project": "…"}}`. Do not add per-provider fields to
  `config.Config`.
- Read/write through `cfg.ProviderConfig(id)`, `cfg.SetProviderConfig`,
  `pc.WithField` (copy-on-write), `providers.LoadSettings` /
  `providers.SaveSettings`. Effort is global (`Config.Effort`).
- Legacy top-level `vertex` / `openrouter` blocks are migrated by
  `MigrateLegacyProviderBlocks`; do not extend that list for new
  providers — they never had a legacy block.

## Resolving provider and model

- Never write a provider id literal as a fallback. Use
  `providers.DefaultProviderID()`.
- Never call a provider-specific canonicalizer (`CanonicalVertexModelID`)
  from generic code. Use `p.CanonicalModelID` or, for the
  explicit → configured → default chain, `providers.ResolveModelID`.
- Build models only through `engine.ModelBuilder` — it applies the
  transient-retry decorator and is the test seam. `StartSession` builds
  the model up front so a provider that cannot run fails at session
  start with its own message.
- There is no genai client on the contract. Anything that needs a
  model (tab titles, sub-agents, workflow steps) takes the ADK
  `model.LLM` from `ModelBuilder`.

## UI

- `/config` (`cmd/ask/config_rows.go`) generates a provider's rows from
  `providers.All()` and `p.Settings()` (Providers section, one group per
  provider with its ready/not-configured status) and a decision
  provider's from `providers.DecisionProviders()` (Decisions section,
  skipping one that is also an LLM provider — its settings are already
  under Providers). `settingRow` is the one text row over a
  `SettingField`; a new provider adds no UI code.
- The model picker's key prompt is `providers.SecretField(p)`; a
  provider without a `Secret` setting never prompts.
- `ProviderConfigured(cfg, id)` is the one gate for "can this provider
  run" (workflow steps, the ⚠ in the skills browser, the `/config`
  row summary).
