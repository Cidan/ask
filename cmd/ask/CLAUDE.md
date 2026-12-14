# cmd/ask — the TUI

`package main`: one Bubble Tea v2 program. `app` (tabs.go) owns the
tabs; each tab is a `model` (types.go). Everything agent-side lives in
`pkg/`; this package adapts it to Bubble Tea messages and draws it.
Contracts owned elsewhere: providers → `.claude/rules/providers.md`,
tool surface → `.claude/rules/tools.md`, workflow graph →
`.claude/rules/workflows.md`, issues/PR kanban →
`.claude/rules/issues.md`, skills/plugins →
`.claude/rules/skills-plugins.md`.

## Bubble Tea wiring

- `app.Update` handles tab keys and sidebar focus, routes
  tab-addressed messages with `dispatchByTabID` and everything else
  with `broadcast` (each tab filters with `matchesTabID`,
  coordinator.go). `app.View` joins the active body with the sidebar
  (`joinBodySidebar`) and composites the full-frame overlays — model
  picker, skills browser, `/savings`, `/memory`, and `/config` — with
  `drawOverlayCentered` so they cover the sidebar. Every other overlay is
  drawn inside the tab. A toast is drawn inside the tab, under them, so a
  full-frame overlay reports outcomes on its own screen (`/config`'s
  notice line).
- `model.Update` is a value receiver; mutating helpers are pointer
  receivers (Go takes `&m` on the local copy). A deferred `layout()`
  runs after every Update.
- `model.View` builds the body (`viewBody` → session picker or
  `activeScreen().view`) and, only when an overlay is up (slash/path
  box, ask, approval, sudo, config, finalized plan, the confirms),
  draws body + overlay onto a `uv.ScreenBuffer`. Modals are drawn over
  the history, never returned alone.
- Screens (screens.go): `screenAsk`, `screenIssues`, `screenPRs`,
  `screenWorkflows`, `screenWatchers`; handlers are stateless (`screen`),
  state lives on `model` fields. `ActionScreen*` keys run before the screen's
  `updateKey` and are blocked while `modalOpen()`.
- Modes (`viewMode`): input, session picker, ask question, approval,
  config, model picker, finalized plan, sudo password, skills browser.
  `model.Update` dispatches modals first, then `workflowTabHandleKey`,
  then the screen.
- Popups are wide-and-flat. New boxes use `lipgloss.NormalBorder()`
  (square corners; `modelPickerBoxStyle` is the reference). The
  `RoundedBorder` styles still in themes.go predate the move — do not
  add to them.

### Chat viewport

- `m.chat` is `chatView` (chatview.go): offset and dimensions only.
  view.go renders lazily: `viewportContent` wraps the visible entries
  plus `renderAheadEntries` (10) each side through
  `ensureEntryWrapped`; off-screen entries cost `estimateEntryLines`.
  The per-entry cache is `historyEntry.wrapped`/`wrappedFor`; a width
  change re-renders glamour for response/user entries, re-renders
  `histDiff` entries (their solid backgrounds must span the current
  width), and re-wraps prerendered ones. Never render in per-frame paths.
- **A wrapped URL is one hyperlink.** Terminals detect URLs a row at a
  time, so `ensureEntryWrapped` passes every entry through `linkURLs`
  (hyperlinks.go) before `wrapStyledLines`: each http(s) URL in the
  entry's source gets an OSC 8 hyperlink to the whole URL on every row
  it was wrapped onto, matched across line breaks whose gap holds only
  non-URL characters (padding, indent, borders). Runs glamour already
  linked are left alone. Every other surface that wraps text which may
  carry a URL (glamour sites, the MCP auth modal) calls it on its output.
- The source of truth is `m.transcript []transcriptItem` (transcript.go):
  one typed, mode-independent item per user message, assistant block,
  tool call/result, diff, workflow summary, or prerendered banner.
  `m.history` is a *projection* of it: `projectItem`/`projectHistory`
  apply the view modes (quiet hides tool+diff items and shows assistant
  blocks live as separate entries; tool-output full/short/off; diffs
  on/off). Tool activity projects to three grouped kinds — `histToolCall`
  (per-tool header from the call input; see `renderToolCallBlock` /
  `toolPrimaryArg`), `histToolResult` (per-tool body from
  `renderToolResultBlock`, and mode-dependent: **short** keeps the header
  to one line — read → line count (a batched read: files · lines ·
  searches, `readResultSummary`), bash → `exit N` only, edit/write and
  every other tool (including errors) → nothing (the `▸` glyph carries the
  pass/fail signal); **full** adds the whole unclamped body), and `histDiff`
  (structured hunks, solid red/green backgrounds rendered
  at width in `renderDiffBlock`, hardcoded to bypass the theme). A tool
  call, its diff, and its result render as one tight block: `model.gapAfter`
  drops the blank separator row between adjacent members of a group. Arrival handlers `pushTranscript` (append + incremental
  project, preserving caches); mode toggles call `refreshHistory`
  (synchronous full re-project, so toggles are retroactive over the
  whole history — nothing is dropped at arrival time). `/resume` and
  cross-provider swap load the transcript and project through the same
  path, so replay can't drift from live. `m.history` is the persistent
  backing store view.go mutates in place; never rebuild it per frame.
- A call `decide` ran on the model's behalf arrives as a
  `toolCallMsg`/`toolResultMsg` with `nested` (its engine event carried a
  `Parent`); the transcript item and history entry keep it
  (`nested` / `toolNested`) and `nestToolBlock` indents the block under
  the decide — in the projection, `settleToolCall`, and the in-flight
  re-render. Inner calls never become session events, so `/resume`
  replays them from the session's decision records
  (`decisionsByCall(file.State)` → `loadTranscriptFromEvents`, inserted
  after the decide call with the matching function-call id).
- In-flight tool glyph: a `toolCallMsg` marks its `histToolCall` entry
  `toolInflight` and bumps `m.inflightToolCount`; the matching
  `toolResultMsg` calls `settleToolCall` (FIFO by tool name — the live
  path carries no tool-use id) to clear it and re-bake the header with its
  resting glyph color (`restingToolGlyphStyle`: accent, or red when the
  result errored). While `inflightToolCount > 0`, `contentFingerprint`
  folds in the spinner frame so the viewport cache misses each 60fps tick,
  and `ensureEntryWrapped` re-renders in-flight `histToolCall` entries
  through `inflightToolGlyphStyle(now)` so the `▸` pulses (the one
  sanctioned per-frame re-render of a history entry, bounded to one line).
- Stick-to-bottom: `layout()` reads `m.chat.AtBottom()` BEFORE
  `SetWidth`/`SetHeight`/`refreshChatTotals`, then `GotoBottom()` only
  if it was true. Reversing this leaves a resize off the bottom.
- `layout()` gives the chat `m.height-1-inputH-extra` rows, `extra =
  pendingBlockHeight + todoBlockHeight + spinnerBlockHeight +
  statusChipHeight`; `viewAskBody` emits exactly those blocks in that
  order (viewport, pending, todos, spinner, chip, input). Change both.
- Frame cache `frameCache{vpFP, vpView, vbFP, vbWithBar}` on `m.fc` is
  keyed by `contentFingerprint()` = `len(history) | width | shell
  output length | screen | issues cursor | loading frame | inflight
  pulse`. A body change that touches none of those terms must clear
  `m.lastContentFP` and `fc.vpFP`/`fc.vbFP`. Shell mode appends to one
  entry in place — hence its length in the key.
- The scrollbar is column `m.width-1`; content is laid out at
  `m.width-1`. Mouse on the ask screen: left-drag selects
  (selection.go), right-click copies (`copySelectionAndClear`; on macOS
  the drag's release copies), drag on the scrollbar column scrolls.
- **Selection is what the screen shows; copy is the raw text behind it.**
  `selAnchor` / `selFocus` are `selPos` — an entry, one of its wrapped
  lines, a screen column — taken from the cell under the pointer, so the
  highlight is pure geometry: a terminal-style stream from the press cell
  to the current one (`rowSelection`: the press row from its column to the
  row's text end, rows between whole, the end row through its column;
  never the gutter, never trailing padding). A separator or blank row
  below an entry is that entry's end; the padding row above the text is
  the first row's start; dragging below the chat runs to the end of its
  last row. Only right-click translates (`buildCopyText`): per entry, the
  first and last selected cells that draw a character of the entry's
  *copy source* (`entryCopySource` — what the user typed, the reply's
  markdown, a diff's unified text, a tool block's text without the
  margin) bound the copy, and the source between them is copied exactly —
  markup inside kept, none outside, no breaks the width put in. Which
  cell draws which source character is the `entryTextMap`
  (chat_textmap.go): both sides tokenized into graphemes with whitespace
  runs folded, paired by a longest common subsequence (`diff.Align`), with
  the glyphs glamour draws for markup comparing equal to it (`alignKey`:
  `•`/`─` ↔ `-*+`, `│`/`┼` ↔ `|>`, `✓` ↔ `x`). It is built only on copy
  and rebuilt whenever `wrapped` is. Images are not text. `selWidth` ties
  a selection to the width it was made at; a re-wrap drops it, as does a
  re-projection.
- **The mouse reads the frame the user sees.** `View` runs on a copy of
  the model, so a scroll offset the render clamped never reaches the
  model the mouse events go to. `viewportContent` records what each
  content row shows (`fc.chatRows`, a `rowRef` per row), and `posAt` and
  the highlight (`applySelectionHighlight`) read the screen through it
  (`screenRows`; `placeRows` only before the first frame). Every frame
  must also be one the next update reproduces: the draw replaces
  estimated entry heights with wrapped ones, so a chat pinned to the
  bottom is re-pinned after that wrap (as `layout()` pins it), never just
  clamped — a clamped frame after a resize showed rows the next update
  jumped away from, moving the text under the pointer mid-drag.

### Reactive flow for data-bearing screens

One source of truth on the state struct; `view()` is a pure
projection; handlers mutate state and the next render derives the
view; single-flight guards live on state, never on the view; a rebuilt
view re-derives from the cache. Kanban does not follow this yet —
`kanbanIssueView.columns` mirrors the cache and carry mutates both in
lockstep (`.claude/rules/issues.md`).

## App layer and tabs

- sidebar.go is the only tab presentation (`tabBarHeight` is 0): width
  terminal/5 clamped to [30,48]; cards of 5 fixed rows — title (a triage
  tab's `issueRef.Short() · <issue title>`, else `tabTitle` plus
  ` · tabTopic` when the memory topic is known, else short cwd) with `▸`
  on the active card and a badge (`attentionGlyph`: `⚠` needs input,
  `✗`/`✓` workflow failed/done, `●` busy, `✓` unread), provider/model,
  context % and session spend (`sidebarCost`), activity (workflow step,
  in_progress todo, stream status, `✓ unviewed output`, running sub-agents,
  idle) — plus one
  row per sub-agent (`sidebarSubagentRows`: all of them up to
  `sidebarMaxSubagentRows`, else the running ones and the latest to end,
  and a "more · open /jobs" row), drawn under the activity row before the
  separator. Cards are therefore of variable height
  (`sidebarCardHeightAt`); `sidebarCardsFitting`, `sidebarScrollOffset`
  (the first card from which the active one still fits), and
  `sidebarEntryAt` (card, sub-agent row, or more row under a screen row)
  derive the geometry from it.
- **Context and cost meters** (`sidebarCost`). Every model call's
  usage record (`providers.Usage`, attached by `engine.ModelBuilder`'s
  wrapper and read with `engine.ResponseUsage`) arrives as a `usageMsg`
  carrying its context reading, the provider/model that made it, and its
  cost. `lastUsageTokens` is divided by *that* reading's window
  (`contextLimit`): the one the record carries (`usageWindow`, from
  `Usage.ContextWindow` — restored with the reading on `/resume`, so a
  1M model is not measured against a 200k catalog guess before the
  provider relearns its window), else *that* model's
  (`usageProvider`/`usageModel`), so a workflow step on another model is
  measured against its own. A model swap keeps the reading as an
  estimate (`usageEstimated`, shown `~N%` against the new model's window)
  until the new model reports; a provider swap with no conversation to
  carry clears it. `/new` and `/clear` call `clearUsage`. Cost is the
  provider's reported figure, else the catalog price (cache and thinking
  rates included); `costKnownUpfront` shows `$0.00` from the start for a
  priceable model or a `providers.CostReporter` (Claude Code,
  OpenRouter). Calls made on the session's behalf outside its own model
  calls — sub-agents (`RunResult.Usage`), deslop, memory extraction, the
  tab title, compaction summaries (`chunkSummarizer`, kind `compaction`)
  — go through `agentSession.recordSpend` (or
  `appendSpendCmd`), which posts a `costMsg` and appends to the usage
  ledger, `<sessionID>.usage.json` beside the session file. `/resume`
  (`historyLoadedMsg.usage`, and the translation path's
  `virtualSessionMaterializedMsg.usage`) restores both meters through the
  `usageLoader` capability: the last recorded reading (estimated when it
  came from another model) and the sum of recorded costs. Sessions saved
  before usage records restore nothing — never a guess from raw provider
  counts.
- When the active tab runs a `providers.PlanUsageProvider` (`claude-code`
  or `antigravity`), a plan usage footer pins to the bottom of the column
  (`plan_usage.go`): colour-coded utilization percentages (`5h`, `wk`,
  plus Claude's `op`/`sn` and dollar budget, or Antigravity's `gem`/`3p`
  pools) and reset countdowns. Data comes from account-global caches via
  `providers.CachedPlanUsage(id)` (Claude's `/api/oauth/usage` and
  Antigravity's `agy usage --json`), refreshed off-thread by a perpetual
  `planUsageTickMsg` loop (armed in `app.Init`, re-armed in `app.Update`)
  for every open `PlanUsageProvider`, plus immediate refreshes on
  `openTab` and `applyProviderModelSwitch`. `sidebarUsageFooterHeight`
  returns the exact rendered row count and is reserved out of
  `sidebarVisibleCards`.
- Above it sits the watcher block (`watcher_sidebar.go`): one line per
  watcher drawn from the shared watcher state, its height
  (`sidebarWatcherFooterHeight`) reserved out of the cards the same way;
  a click on it opens `/watchers`. Watchers — the hub, its poll loop,
  background runs, parked approvals — are `.claude/rules/watchers.md`.
- The list cursor IS `app.active` plus the active tab's
  `viewingSubagent`. `ActionSidebarFocus` (Tab) takes
  focus only when `model.wantsTabKey()` is false; while focused,
  Up/Down/j/k step through cards and sub-agent rows (`moveSidebarCursor`,
  wrapping: a card shows its tab's chat, a row opens that sub-agent's
  view, leaving a tab returns it to its chat), a click on a row opens it
  and on the more row opens `/jobs`, a printable rune bounces focus
  back and types, Esc/Enter/Tab return, `ActionTabClose` closes. When
  the active tab has a modal open (one can arrive while the list has
  focus), focus drops and every key goes to the modal.
  `ActionTabPrevAlt`/`NextAlt` switch from anywhere; clicking a card
  switches; wheel over the column is absorbed.
- **Attention** (attention.go). `turnCompleteMsg` stamps
  `model.unreadAt`; a deferred step in `app.Update`, registered after
  the saved-tabs one so it runs first, calls `trackAttention` after
  every message: the active tab's `unreadAt` is cleared, every tab's
  `inputWaitSince` follows `needsUserInput` and `inputWaitSeen` records
  that the wait was on screen, and the active tab's `issues.triageMarks`
  is replaced (frame cache dropped) when the triage tabs' glyphs change.
  `ActionTabNextAttention` (default Ctrl+Q; Ctrl+N/P are picker list
  nav) runs `focusNextAttention`: never the active tab, ordered by
  `attentionRank` (unseen wait, unread, seen wait) then the older stamp,
  sidebar order on a tie; an empty queue toasts.
- No focus theft: `dispatchByTabID` parks ask/approval/sudo/plan
  requests on the target tab; a dead tab gets a cancelled/denied reply.
- The sudo prompt owns the keyboard until answered. Approval, ask,
  plan, MCP auth, and session-picker requests that arrive while it is up,
  and a sudo request that arrives while any modal or inline confirm is
  up (`modalOpen`), wait in `model.pendingModals`; a deferred step in
  `model.Update` opens the head once no modal is open. Queued requests
  count for the ⚠ badge, `drainPendingReplies` cancels them, a
  `sudoPasswordDismissMsg` (the askpass helper hung up) closes or
  unqueues its prompt, and `mcpAuthDismissMsg` drops queued MCP prompts.
- `openTab` reloads config from disk (a `/config` change applies to the
  next Ctrl+T). `focusTab`/`closeTab` chdir to the tab's cwd and clear
  its frame cache. Closing the last tab and `/quit` (`quitAppMsg` →
  `quitApp`) both run `teardown` on the tabs, leave them in `a.tabs`, and
  quit; the last frame prints `last session: <vsID>`
  (`resumableSessionID`) and the saved-tab count inline (`quitting`,
  `armQuitBanner`); Ctrl+Z suspends the same way (`suspending`).
- **Saved tabs** (tab_state.go): `~/.config/ask/tabs.json` is the open
  tabs (cwd, provider, model, effort, `resumableSessionID`, `unread`, and
  a triage tab's `issue` — `omitzero`, so `savedTab` stays comparable; a
  supplanted tab saves its snapshot's chat) plus the active index. Only a
  tab whose session survives restores its issue and unread. A bare `ask`
  claims it with a non-blocking flock on `tabs.json.lock` held for the
  process's life (`startSavedTabs` → `tabStore`); a second live ask, and
  every `ask resume`, has `tabStore == nil` and neither restores nor
  saves. A deferred step in `app.Update` saves `snapshotTabs()` after
  every message, writing only when it changed — continuous because
  SIGHUP kills ask without cleanup. A state that is not `restorable` (one
  tab, no session) removes the file, so the next ask starts in its launch
  directory. `restoreSavedTabs` builds each tab with `newTab` in its own
  directory (dropped when gone), applies the saved model/effort when the
  provider is still registered (`resolveStartupProvider` otherwise),
  drops session ids missing from sessions.json, and seeds
  `virtualSessionID` so `Init` resumes through `startupResumeMsg` like
  `ask resume`; the process ends in the active tab's directory. The
  first send pre-mints the session (`preMintNativeSessionIfNeeded`
  records the VS before the turn runs, so a quit mid-first-turn saves
  it); `sessionMinted` survives `killProc` because the runner gets or
  creates a `NewSessionID`, and `providerCwdMsg` re-records a minted
  session at its new worktree. A history load that fails with
  `engine.ErrSessionNotFound` (recorded, but its first start never ran)
  marks the tab's session minted instead of reporting an error, so the
  next start creates it under the recorded id.
- herdr (herdr.go, `pkg/herdr`): inside a herdr pane `main` sets
  `herdrPane` from the pane's env and releases it after the program
  exits. A deferred step in `app.Update` reports `app.herdrStatus()`
  after every message (the client sends only changes): blocked while any
  tab `needsUserInput` (the active tab's `herdrBlockedReason` first,
  prefixed with the tab title when there are several tabs), working while
  any tab is `busy`, idle otherwise; `ask resume <resumableSessionID>` of
  the active tab as herdr's resume command; the active tab's title and
  `tabs`/`model` tokens as display metadata. `tea.ResumeMsg` calls
  `Reclaim`, since herdr drops the agent while ask is suspended.
- **Sub-agents in the tab** (subagent_view.go). `model.subagents` is one
  `subagentView` per sub-agent of the tab's session, fed by
  `subagentMsg` through `routeSubagents` (the head of `model.Update`,
  before the type switch): its `info` drives the sidebar rows, the task
  block (`todoBlock` lists running sub-agents whether or not the tab is
  busy), the status chip, and `/jobs`; a run's end appends a settle line
  to the tab's transcript. Its `child` is a full chat `model`
  (`newSubagentChild`: negative id, the tab's toast, `subagentLink` set)
  built when the tab sees the sub-agent start — then it streams `inner`
  from the first turn, `proc` = `sessProc` so `matchesTabID` takes it —
  or when the user opens a restored one (`openSubagent` reads the stored
  transcript, `subagentTranscriptLoadedMsg`). While `viewingSubagent` is
  set and no modal is open on the tab, `View` returns the child's and
  keys, mouse, and paste go to it; Esc (no confirm, no shell mode) returns
  to the tab. `WindowSizeMsg` and spinner ticks go to every child. A
  child is a conversation, not a tab: `busy` is its sub-agent's state,
  Enter sends through the parent (`sendToSubagent` →
  `subagentUserSendMsg` → `Coordinator.EnsureSession` →
  `subagents.userSend`), cancel stops the sub-agent (`subagentStopMsg`),
  and it skips screens, slash commands, shell mode, pickers, tab close,
  tab titles, and virtual sessions. A resumed tab restores the rows from
  `historyLoadedMsg.subagents` (`loadSubagentsFor`); `/new` and `/clear`
  forget them. `/jobs` (jobs_panel.go) lists every sub-agent and the
  tab's live shell jobs (`bgTasks`, last output line read from the
  session's `JobManager`): Enter opens a sub-agent, k stops one or kills
  a job.
- Workflows supplant the origin tab (`app.supplantWorkflow`): the
  provider/session state goes into `workflowTabSnapshot`, the live
  session is killed, `workflowRun` is set, `skipAllPermissions` forced
  on. A busy tab defers through `pendingWorkflow`; a tab already
  running one, or streaming a shell command, refuses with a toast.
  `workflowTabHandleKey`: `ActionTabClose`/Enter after the run ends
  restore the chat (`restoreSupplantedTab`), scroll keys scroll,
  everything else reaches `updateInput` so typed text steers the
  running step. `askToolRequestMsg` on a workflow tab is answered
  `askReply{headless: true}`; approvals auto-deny; closing a running
  workflow tab marks the run failed.

## Provider adapter and session

- `agentAPIProvider` (agent_provider.go) is the one TUI `Provider`
  (provider.go) over every `providers.Provider`. `StartSession` builds
  the model through `engine.ModelBuilder` (a provider that cannot run
  fails here with its own message), creates an `agentSession`
  (agent_run.go), assembles tools (`setupAgentSessionTools`), attaches
  MCP, starts `session.run`. `providerProc.payload` is the session;
  `stdin.Close()` tears it down (`killProc`); `Interrupt` cancels the
  turn context. Any runner error once that context is cancelled ends the
  turn as a cancel, not a failure (see `pkg/engine/CLAUDE.md`, `Session`).
- `Coordinator` (`globalCoordinator`, coordinator.go) owns sessions by
  tab: `Dispatch` starts one or hands the message to
  `agentSession.submit`, which steers the running turn or starts the
  next one under the turn's own lock (`engine.TurnGate`, see
  `pkg/engine/CLAUDE.md`), attachments included either way. A stopped
  turn is not busy, so the next line is a turn of its own; `closeTurn`
  answers its orphaned tool calls and ends the model's own turn.
  `Cancel`, `Kill`, `RunWorkflow` → `runWorkflowGraph`
  (workflow_graph.go). `injectTabID` stamps every outgoing message. On a
  first start `Dispatch` runs `prepareProviderSession` (proc.go) before
  `StartSession` — this is the one place the worktree is created and
  `args.Cwd` repointed into it (a no-op when worktree mode is off or the
  cwd is not a repo); it then emits `providerCwdMsg` so the tab sets
  `m.worktreeName` and shows the `[🌳 name]` chip. `WorktreeName` on
  `ProviderSessionArgs` carries the tab's chosen worktree so a re-dispatch
  reuses it. This is provider-agnostic — never move it into a provider's
  `StartSession`.
- `ProviderSessionArgs.Background` is a session no tab shows (a watcher's
  run): `emit` keeps its messages on its channel and never calls
  `agentSendToProgram`, and its turns skip memory extraction and deslop.
  `ProviderSessionArgs.Agent` runs the session as a named agent — the
  tab's prompt headed by its own instructions (`buildAgentSystemPrompt`
  → `PromptOptions.AgentInstructions`), its name
  (`agentSession.agentName`), and its tool grants plus what every
  session gets (`subagentTools`). `ProviderSessionArgs.Subagent` makes the
  session a sub-agent of another (`.claude/rules/tools.md`, Sub-agents):
  `emit` hands everything to `subagent.observe` instead of the program,
  which folds it into the sub-agent's state and re-emits it through the
  parent session as a `subagentMsg`.
- The protocol every tab depends on (types.go; `emit` tags `proc` and
  tab): `streamStatusMsg`, `assistantTextMsg`,
  `toolCallMsg`/`toolResultMsg`, `toolDiffMsg`, `todoUpdatedMsg`,
  `usageMsg`/`costMsg`, `providerModelMsg`,
  `subagentMsg` (a sub-agent's state, and one message of its session's
  stream as `inner`, tagged with that session's `sessProc`) and
  `subagentNoteMsg`, `bgTaskStartedMsg`/`bgTaskEndedMsg` (shell jobs only:
  id, description, command; exit code), `queuedMessageDrainedMsg`, then
  `providerDoneMsg` BEFORE `turnCompleteMsg` (workflow_graph.go waits
  on that order), and `providerExitedMsg` + channel close on shutdown.
  `agentReportsMsg` opens a turn the session started itself to hand the
  model finished sub-agents' reports (`pendingAgentReports`, see
  `.claude/rules/tools.md`); the tab renders it as a `●` notice.
- `EngineEventToTeaMsg` (event_adapter.go) turns `engine.EngineEvent`s
  into those messages; `TUIInteractionHandler` (interaction_adapter.go)
  turns ask question, approval, finalized plan, and sudo password into
  `*RequestMsg`s with reply channels (shapes in ask_wire.go). Those
  two, via the swappable `agentSendToProgram`, are the only bridges
  from tool goroutines into the tea loop.
- agent_run.go `runTurn` builds an `llmagent` (`InstructionProvider`,
  core tools, MCP and skill toolsets) or uses `workflowAgent`, runs it
  with `engine.RunnerBuilder` over the file session service, and
  translates ADK events (registry calls unwrapped with
  `unwrapInvokeToolCall`). Loop detection: `agentLoopWindow` 10,
  `agentLoopMaxRepeats` 5.
- agent_session.go `agentSessionStore` wraps the engine session store:
  `~/.config/ask/agent-sessions/<provider>/`, `list`, `loadTranscript`
  (replay events into the faithful, mode-independent `[]transcriptItem`
  that the tab projects), `materialize` (seed a transcript from
  `NeutralTurn`s on a cross-provider swap). See transcript.go for the
  transcript/projection model. virtual_session.go: a
  `VirtualSession` (`~/.config/ask/sessions.json`) is one conversation
  mapped to per-provider native ids; `/resume` lists them per workspace,
  `recordVirtualSession` upserts after a turn, `Title` / `Topic` are the
  tab title and memory topic (`persistTabTitle` writes both; `/resume`
  rehydrates both). proc.go: `sessionArgs` builds `ProviderSessionArgs`
  (including `Topic`);
  `prepareProviderSessionAt` resolves the worktree cwd and runs
  `validateExecutorCwd`.

## Keys, input, overlays

- keymap.go defaults: Ctrl+I issues, Ctrl+R PRs (each toggles back to
  ask when pressed on its own screen), Ctrl+W workflows,
  Ctrl+G watchers, Ctrl+O ask, Ctrl+M model picker, Ctrl+S skills browser, Ctrl+F run a
  workflow on the chat, Ctrl+X task-list toggle, Ctrl+L worktree link
  (chat and shell input; worktree_link.go), Ctrl+T/Ctrl+D
  new/close tab, Ctrl+←/→ and Ctrl+↑/↓ tab nav, Tab sidebar focus,
  Ctrl+Z suspend; `ActionReload` ships unbound. `currentKeyMap()` is
  cached and invalidated when `/config → Keybindings`
  (config_keybindings.go) saves a capture. Per-screen keys stay inline.
- Chat input (`updateInput`, update.go): slash popover
  (`filterSlashCmds`, slashdescs.go), path picker on `cd `/`ls `/
  `/add-dir ` (paths.go, commands.go), prompt history, Ctrl+V image
  paste, `!` on an empty prompt enters shell mode. Ctrl+C or Esc while
  busy opens the cancel-turn confirm; Esc on an empty prompt opens the
  close-tab confirm; Ctrl+C/Ctrl+D twice on an empty prompt closes the
  tab. `sendToProvider`, slash dispatch, Ctrl+M and `Init` refuse when
  `validateAskCwd` fails.
- `/config` (config_modal.go state and keys, config_rows.go rows,
  config_modal_view.go drawing; `modeConfig`, `m.config`
  `*configScreenState`, composited in tabs.go like `/memory`): a
  full-frame two-pane settings screen. Sections down the left —
  Appearance, Session, Providers, Decisions, Memory, Web search,
  Project · <root>, Keybindings (`⚠` when one needs attention: the
  default provider unconfigured) — the focused section's rows on the
  right under group headings, and the focused row's description in the
  three lines below them. Rows are rebuilt from the saved config and the
  tab on every frame (`configSections`); the state holds only position,
  the filter, and what is in progress. Row kinds: toggle and choice
  (segmented `[current]`; Enter and ←/→ step), select (Enter opens a
  dropdown under the row — the theme list previews live and Esc reverts —
  ←/→ step), text (`settingRow` over a `providers.SettingField`, edited
  inline in a bubbles `textinput`, `EchoPassword` for secrets; Enter
  validates and saves, a failed `Validate` keeps the draft; Delete clears
  the stored value back to env/default; paste reaches the editor), action
  (deslop/extraction model pickers, which return to `/config` through
  `closeModelPickerToConfig` with `m.config` kept; Browse memories;
  Workflows), keybinding (Enter captures the next key — every key,
  Enter/Delete/r included, is a binding; Esc cancels; Ctrl+R restores the
  default; Delete unbinds), and list (`configList`: Enter opens the items
  under the row with an add row last — ↑↓ walk them, Enter edits the
  focused item or adds one in a `textinput`, Delete removes, Esc closes;
  while an item is entered, `row.complete` lists path completions beneath
  it — `completeDirEntries` in paths.go, shared with the chat path picker —
  Tab takes the highlighted one (a directory keeps its trailing slash to
  descend), ↑↓ move the highlight, Enter stores what is typed after
  `row.accept` cleans or refuses it, duplicates refused; every change saves
  through `row.saveList`). ↑↓ (and Ctrl+P/N) flow across section edges,
  Tab/Shift+Tab jump sections, Home/End/PgUp/PgDn; typing filters every
  section at once (label, group, section, description, value), Esc clears
  the filter then closes. Every save goes through `saveConfigWith` (the
  config lock) and acknowledges on the filter line (`say`). Saving a
  provider's field restarts the tab only when it runs on that provider;
  project credentials, GitHub auth, and skip-all-permissions always
  restart it; the global and project Worktree rows go through
  `applyEffectiveWorktree` (`config.WorktreeEnabled` is the only
  resolver), so the session restarts only when the effective value moved.
  The issue provider steps in either direction, skipping providers whose
  credentials are missing (`providerActivationReady`). `config_box.go`
  keeps the small list box the workflows builder's pickers still use.
- Model picker (model_picker.go, model_picker_view.go,
  model_catalog.go): one `NormalBorder` box, list ~38% / detail pane of
  `ModelMetaFor` facts; recents first, then per-provider natural sort;
  type to search, PgUp/PgDn scroll the detail, Ctrl+R forces a catalog
  refresh, Enter applies to the tab and persists the provider default.
  `providerNeedsAPIKey` drops into the inline key prompt; a custom-id
  row takes any id; `stepTarget` retargets Enter to the workflows
  builder. `modelCatalogRefreshCmd` is the single-flight catalog load.
- Skills browser (skills_browser.go, skills_browser_view.go): same box;
  Tab switches the Installed/Marketplace lens; plain keys type into the
  search; Enter acts on the row; Ctrl+G install, Ctrl+D or Delete
  remove (the one overlay where Ctrl+D is not close-tab), Ctrl+N/Ctrl+E
  hand create/edit to the agent, Ctrl+P publish, Ctrl+U pull, Ctrl+A
  add marketplace, Ctrl+X remove marketplace, Ctrl+R refresh. Ops are
  async cmds → `skillsBrowserOpDoneMsg`; `extensionsChangedMsg` is
  broadcast so every tab re-runs `ProbeInit`.
- Question modal (ask_question.go): `askToolRequestMsg` → `startAsk`;
  pick_one / pick_many / pick_diagram, an "Enter your own" row, a note.
  One at a time — a second request while `modeAskQuestion` is up is
  answered `cancelled: true`. Approval (approval.go): deny / allow /
  always (`permissionRuleFor`); Ctrl+C denies and kills the session. An
  approval borrowed from a watcher's run (`approvalWatcher` names it,
  opened from `/watchers`) names the watcher, and Ctrl+C only denies; the
  tab's own requests queue behind it in `pendingModals`.
  Finalized plan (finalized_plan.go): `finalizedPlanRequestMsg` renders
  the plan and offers execute-in-workflow, pick another workflow,
  execute inline, or talk more. Sudo (sudo_password.go): masked
  `textinput` that accepts paste (trailing newline dropped) and is
  cleared on close; "Incorrect password" shows only when the server
  flags the request as `retry` (same sudo asking again).
- toast.go (`m.toast.show`; each tab's toast has its own id, and
  `toastShowMsg` / `toastExpireMsg` carry it so `app.dispatchToast`
  delivers them to the owning tab only — never broadcast them; a show
  arms one expiry timer and bumps `tag`, so an earlier show's timer is a
  no-op), themes.go (16 themes in `themeRegistry`;
  `applyTheme` fills every style var), selection.go, list_nav.go
  (↑/↓ and Ctrl+P/N for popovers), tab_title.go (`fallbackTabTitle`
  seeds, `generateTabTitleCmd` refines through the swappable
  `generateTabTitleText` — the same call names the memory topic from the
  project's known topics, parsed by `splitTitleAndTopic`; a title-call
  topic only seeds an empty `tabTopic`, while `tabTopicMsg` from the
  session (the recall hook's inference each turn, the extractor's
  choice after it) always applies; `pushTopicToSession` hands the tab's
  topic to `agentSession.setTopic`), usage.go + usage_ledger.go (the
  context and cost meters; see "Context and cost meters" below).
  agent_run.go: a finished chat turn (not a workflow
  step) calls `enqueueMemoryTurn` → `engine.EnqueueMemoryTurn` with the
  prompt, answer, touched files, and topic. memory_screen.go: the
  `/memory` overlay (`modeMemory`, `memoryBrowserState`, composited in
  tabs.go like `/savings`) lists the project's and global concepts by
  weight — ↑↓, Enter expands the body, Tab cycles weight/recent/kind,
  type to filter, `+`/`-` reinforce/demote, Ctrl+X twice forgets,
  Ctrl+R reloads; a closed memory service toasts instead of opening.
  `/config → Memory` edits the extraction provider/model
  (`Config.Memory`, through the retargeted model picker) and the two
  decision-model toggles (`memory.extractGate`, `memory.recallFilter`).

## Shell mode (shell.go)

- `startShellCmd` forks `$SHELL -c '<input>\npwd > <tmpfile>'` with
  `Setpgid: true`; stdout/stderr scan into `shellLineMsg`s and
  `nextShellStreamCmd` drains up to 500 queued lines into one
  `shellBatchMsg` per render. Past `shellOutputCap` (100) the scanners
  keep draining so the child never blocks and emit one truncation
  marker through `CompareAndSwap`.
- Commands run in `shellDir()`: the tab's worktree when it has one on
  disk (`shellWorktree`), else `m.cwd`. The done handler reads the
  tmpfile: a pwd inside the worktree only sets `m.shellCwd` (ask's own
  cwd never enters a worktree — `validateAskCwd`), and `shellDir` honours
  it only while it is inside the *current* worktree, so a worktree change
  needs no reset; any other pwd that differs from `m.cwd` `os.Chdir`s and
  moves the tab's project as before. `killShellProc` SIGKILLs the
  process group.
- The input prompt's path is `promptPath()`: the project, plus `/subdir`
  when a shell cd went inside the tab's worktree (the worktree itself is
  on the status chip, never repeated here).
  `layout()` rebuilds it whenever `promptKey{cwd, worktreeName,
  shellCwd}` moves, and `providerCwdMsg` rebuilds it because the worktree
  directory may only appear on disk then.
- Never combine `Setpgid` with `Setsid` on one `SysProcAttr`: the
  child's `setpgid(2)` fails with EPERM on a session leader. Output is
  piped, so curses programs are not supported. The slash and path
  popovers are gated on `!m.shellMode`.

## Clipboard and images (clipboard.go, kitty.go)

- Text copy (`copyTextCmd` / `copyTextSilentCmd`) batches two cmds:
  `clipboardOSC52Cmd` hands OSC 52 for PRIMARY (`p`) then CLIPBOARD (`c`)
  to `tea.Raw` (kitty, foot and xterm paste PRIMARY on Shift+Insert /
  middle-click, and the terminal never fills it while ask owns the mouse;
  `c` goes last so emulators without PRIMARY cannot let `p` interfere
  with `c`); inside tmux (`TMUX` or `TERM=tmux*`) or GNU screen (`STY` or
  `TERM=screen*`), the plain sequences go out followed by each sequence
  in its own DCS passthrough envelope (`ansi.TmuxPassthrough` /
  `ansi.ScreenPassthrough`). `clipboardCopyText` runs a binary that
  writes both selections — `pbcopy` on macOS; `wl-copy`, `xclip`,
  `xsel` on Linux — and its result drives the toast. Under SSH
  (`SSH_TTY` / `SSH_CONNECTION` / `SSH_CLIENT`) the binaries are
  skipped: they would talk to the remote display, and OSC 52 is the
  copy. `clipboardGetenv` is the seam for both env probes. Right-clicks
  over the sidebar bypass sidebar card selection and reach the active
  tab, and `Ctrl+LeftClick` copies an active selection (macOS Ghostty
  forwards Ctrl+Click as `MouseLeft+ModCtrl` while mouse reporting is
  active).

## Desktop notifications (notify.go)

- `model.View` enables `v.ReportFocus = true`; `app.Init` probes focus
  reporting (`DECRQM 1004`) and Kitty OSC 99 (`p=?`, wrapped for
  tmux/screen). `app.Update` tracks `terminalFocused` from
  `tea.FocusMsg`/`tea.BlurMsg` and updates `notifyCaps` from
  `tea.ModeReportMsg` and `uv.UnknownOscEvent`.
- Triggers: turn completion (`turnCompleteMsg`, distinguishing
  completion vs error and skipping user cancellation / workflow steps),
  workflow completion/failure (`WorkflowDoneMsg` / `WorkflowFailedMsg`),
  and awaiting-input modals (`approvalRequestMsg`, `askToolRequestMsg`,
  `finalizedPlanRequestMsg`, `sudoPasswordRequestedMsg`,
  `mcpAuthPromptRequestedMsg`, plus watcher approvals parked on
  `globalWatcherHub`).
- Focus policy (`app.shouldNotify`): while focused, active-tab events
  and tab completions are suppressed; background tabs (and watchers)
  awaiting input still notify with `ForceShow: true` (`o=always` on OSC
  99). When unfocused, every event notifies.
- Backends (`notifier` interface, configured via `Config.UI.Notifications`
  / `/config → Session → Notifications`: `auto`, `native`, `osc`, `bell`,
  `off`): `auto` picks OSC over SSH and on macOS OSC-capable terminals
  (OSC 99 if probed, OSC 9 on iTerm2, else OSC 777, wrapped for
  tmux/screen), and local native (`notify-send` on Linux,
  `terminal-notifier`/`osascript` on macOS, falling back to OSC on
  error) locally when focus reporting is active or `ForceShow` is set.
  Seams: `notifyGOOS`, `notifyGetenv`, `notifyLookPath`, `notifyRun`
  (stubbed in `testmain_test.go` so tests never fork).
- Image paste: Linux reads `wl-paste --list-types` and the first
  accepted mime (png/jpeg/gif/webp), no X11 path; macOS coerces the
  pasteboard with `osascript`. Raw bytes go to the provider; a PNG
  thumbnail re-encode goes to Kitty.
- **Images stay in the chat** (chat_images.go). A sent message keeps the
  text as typed, and its attachments become `chatImage`s on the
  `trUser`/`trUserQueued` item (`sentImages`, reusing the image ids the
  pending area already uploaded); `renderUserEntry` draws them under the
  bar as bordered thumbnails, or a `[mime  size]` chip without Kitty or
  when a thumbnail would not fit the width (cutting placeholder cells
  breaks the image). On `/resume` and translation the replay
  (`loadTranscriptFromEvents`) records each user message's inline image
  parts — an image-only message included; `prepareTranscriptImages`
  builds their thumbnails off the UI goroutine and drops the raw bytes;
  `placeTranscriptImages` uploads each under a fresh id
  (`nextKittyImageID`). `kittyTransmitFn` is the upload seam.
- Kitty: `isKitty` (TERM kitty/ghostty or `KITTY_WINDOW_ID`);
  `kittyTransmitPNG` writes APC chunks straight to `/dev/tty` so the
  renderer cannot interleave; `kittyPlaceholderRows` emits `U+10EEEE`
  plus row/column diacritics with the image id in the foreground
  color. `kittyDiacritics` is the canonical 297-entry table — do not
  edit it.

## Worktrees and cwd guards (worktree.go)

- Detection, `validateAskCwd`, and `ensureWorktreeGitignore` alias
  pkg/config; lock/prune/create/jj-workspace machinery is TUI-only.
  Worktrees live in `.claude/worktrees/`, named from worktree_words.go
  (`ask-<provider>-<adjective>-<verb>-<noun>`, three lists of exactly
  50).
- `validateAskCwd` refuses to run inside `.claude/worktrees/<name>` or
  any subdirectory of a checkout. `validateExecutorCwd`
  (`prepareProviderSessionAt`) is the last-line guard: with worktree
  mode on at a checkout, `args.Cwd` must be inside `.claude/worktrees/`
  (a resumed session recorded at the project root is honored).
- **Links** (worktree_link.go): `ProjectConfig.Links` (`/config →
  Project → Link targets`, a list row completed by `linkTargetMatches` —
  directories and symlinks, each link with where it points — and checked
  by `acceptLinkTarget`, which refuses a real file or directory at the
  path or a missing folder; `~` and project-relative paths resolved by
  `resolveLinkTarget`) are symlinks something outside ask reads —
  a game's AddOns folder, a web root. `ActionWorktreeLink` (Ctrl+L) runs
  `toggleLinks` with no model call: every target goes to the tab's
  worktree (its project root when it has none), or back to the project
  root when all of them already point at that worktree. Only symlinks and
  missing paths are touched — a real file or directory at a target is
  reported and left alone, a missing parent is an error — and each swap
  renames a fresh symlink over the target (`swapLink`) so the target is
  never absent. A move broadcasts `worktreeLinksChangedMsg` so every tab
  re-runs `refreshLinked`, which sets `m.linkedWorktree` and the chip's
  `· linked` marker.
- `pruneWorktrees` ends with `relinkOrphanedLinks`: a target pointing
  into one of the project's worktrees that is no longer on disk (pruned
  just now, or deleted outside ask) goes back to the project root. Links
  into worktrees that still exist — another tab's, another live ask's, a
  dirty one prune kept — are never moved.

## File map

- App, tabs, layout: main.go, tabs.go, tab_state.go, types.go, update.go, view.go,
  transcript.go, chatview.go, screens.go, sidebar.go, attention.go, notify.go, keymap.go,
  themes.go, toast.go, selection.go, chat_textmap.go, hyperlinks.go, list_nav.go,
  util.go, debug.go, aliases.go, herdr.go.
- Chat and input: commands.go, paths.go, slashdescs.go, shell.go,
  clipboard.go, kitty.go, kitty_diacritics.go, chat_images.go,
  tool_output.go, tab_title.go, usage.go, plan_usage.go.
- Overlays: ask_question.go, ask_wire.go, approval.go,
  finalized_plan.go, sudo_password.go, config.go, config_modal.go,
  config_modal_view.go, config_rows.go, config_box.go,
  config_fields.go, config_project.go, config_keybindings.go,
  model_picker.go, model_picker_view.go, model_catalog.go,
  skills_browser.go, skills_browser_view.go.
- Provider and session: provider.go, agent_provider.go, agent_run.go,
  agent_session.go, proc.go, proc_stream.go, coordinator.go,
  event_adapter.go, interaction_adapter.go, virtual_session.go,
  worktree.go, worktree_link.go, worktree_words.go.
- Tool glue: agent_tools.go, agent_tools_task.go (task and the agent_*
  tools), agent_tools_bridge.go.
- Sub-agents: subagents.go (registry, runs, delivery, sidecar),
  subagent_view.go (rows, views, routing), jobs_panel.go (`/jobs`).
- Issues and PRs (`.claude/rules/issues.md`): issues.go,
  issue_search.go, issue_provider.go, issue_provider_github.go,
  issue_provider_linear.go, pr_provider_github.go, mcp_linear.go,
  mcp_linear_images.go.
- Workflows (`.claude/rules/workflows.md`): workflows.go,
  workflow_graph.go, workflow_store.go, workflows_screen.go,
  workflows_picker.go, chat_workflow.go.
- Watchers (`.claude/rules/watchers.md`): watcher_hub.go,
  watcher_sidebar.go, watchers_screen.go.

## Debugging

`ASK_DEBUG=1` appends to `/tmp/ask.log` through `debugLog` /
`debugTrace` (no-ops otherwise). Add a `debugLog` when crossing an
async boundary: paste cmd, MCP handler, provider stream, tool dispatch.
