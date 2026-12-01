package main

import (
	"context"
	"errors"
	"fmt"
)

// issueRef is the provider-neutral identity of an issue. Used by the
// workflow runtime to build a stable session key and the prompt
// reference appended to a workflow step. Provider is the
// IssueProvider id (e.g. "github") so different backends can never
// collide on the same Key. Project is the provider-natural project
// scope ("owner/repo" for github, the team key like "ENG" for
// linear). Number is the issue number. Separator is the visual
// glue between Project and Number in Display() — empty defaults to
// "#" (github's `owner/repo#42`); linear sets it to "-" so the
// rendered ref matches Linear's canonical "ENG-42".
type issueRef struct {
	Provider  string
	Project   string
	Number    int
	Separator string
}

// Key is the canonical session-map key — "<provider>:<project>#<n>".
// Stable across processes, so disk-persisted workflowSession entries
// re-bind to the right issue on subsequent runs. The separator stays
// "#" regardless of provider so the key is deterministic and never
// surfaces to humans.
func (r issueRef) Key() string {
	return fmt.Sprintf("%s:%s#%d", r.Provider, r.Project, r.Number)
}

// Display is the short, user-facing reference appended to a workflow
// step's prompt — "<project><sep><n>". GitHub: "charmbracelet/bubbletea#42";
// Linear: "ENG-42". Deliberately omits the provider prefix because the
// LLM has the matching issues backend wired in and just needs enough
// text to call the lookup tool.
func (r issueRef) Display() string {
	sep := r.Separator
	if sep == "" {
		sep = "#"
	}
	return fmt.Sprintf("%s%s%d", r.Project, sep, r.Number)
}

// Short is the reference as the tracker writes it inside its project:
// "#42" for the "#" separator, else Display ("ENG-42"), because a Linear
// number without its team key is ambiguous.
func (r issueRef) Short() string {
	if r.Separator == "" || r.Separator == "#" {
		return fmt.Sprintf("#%d", r.Number)
	}
	return r.Display()
}

// IssueProvider is the abstraction over remote issue-tracking
// backends. The first two concrete implementations are the GitHub
// MCP server (wire protocol: MCP streamable HTTP) and Linear's
// GraphQL API (raw HTTP, no MCP). ClickUp / GitLab plug in alongside
// as they land — the interface is wire-protocol-agnostic.
//
// We don't go through the agent for issue ops — the
// whole point is to avoid spending a turn on something the user
// can do directly. The methods below are the typed surface a
// per-provider client implements; the rest of the app is
// provider-agnostic.
//
// Cancellation: every method takes a context.Context. The issues
// screen wires it to a per-load handle so ctrl+o / tab close /
// /clear can interrupt an in-flight network round trip without
// stranding goroutines.
//
// Query model (v1): IssueQuery is an opaque interface{} value
// that providers parse from / format to user-facing text. The
// rest of the app shuffles the value through verbatim — no
// inspection, no inference. Provider-specific filter taxonomies
// (GitHub's `is:open label:bug`, ClickUp's status ids, Linear's
// state filters, …) all stay inside their providers.
type IssueProvider interface {
	// ID returns the stable identifier used in the on-disk config
	// (e.g. "github", "clickup", "none"). MUST be lowercase, kebab-
	// or snake-cased — written into JSON.
	ID() string
	// DisplayName is the human-facing label shown in the /config
	// picker and the issues-screen header.
	DisplayName() string
	// Configured reports whether the provider has enough config
	// (token, endpoint, repo identity, …) to actually serve a list
	// request from cwd. The /config picker uses this to decide
	// whether the "configured" badge lights up; the issues screen
	// uses it to decide between rendering data and showing the
	// "Issues not configured for this project" toast.
	Configured(cfg projectConfig, cwd string) bool
	// ParseQuery converts the user's typed text into a provider-
	// specific IssueQuery. Empty input returns a nil query, which
	// the rest of the app treats as "default" — providers SHOULD
	// behave the same way they used to before pagination landed
	// when handed a nil query.
	ParseQuery(text string) (IssueQuery, error)
	// FormatQuery renders an IssueQuery back to canonical text.
	// ParseQuery(FormatQuery(q)) MUST round-trip equivalently
	// (token order may normalise). nil → empty string.
	FormatQuery(q IssueQuery) string
	// QuerySyntaxHelp returns a short non-empty user-facing string
	// describing the recognised filter tokens. Rendered under the
	// search box.
	QuerySyntaxHelp() string
	// KanbanColumns returns the canonical column taxonomy for the
	// kanban view. Each spec carries a label and a pre-parsed
	// IssueQuery. Order is stable; the picker iterates these in
	// order and dispatches one ListIssues per column.
	KanbanColumns() []KanbanColumnSpec
	// ListIssues returns the requested chunk of issues for the
	// project rooted at cwd, filtered by query. The provider is
	// responsible for resolving cwd → backend identity (e.g.
	// github needs owner/repo from `git remote get-url origin`)
	// and for routing the call to whichever backend tool best
	// matches the query shape.
	//
	// Pagination is cursor-based. Cursor=="" requests the first
	// chunk; otherwise the provider feeds the cursor verbatim back
	// to its backend (e.g. GitHub's `after=<endCursor>`). The
	// returned page carries NextCursor/HasMore so the caller can
	// dispatch the next chunk without inventing its own offset.
	// The cursor is opaque outside the provider — callers MUST NOT
	// inspect or mutate it.
	ListIssues(ctx context.Context, cfg projectConfig, cwd string, query IssueQuery, page IssuePagination) (IssueListPage, error)
	// GetIssue returns one issue with description + comments
	// hydrated. Called when the user hits Enter on a list row to
	// open the detail view.
	GetIssue(ctx context.Context, cfg projectConfig, cwd string, number int) (issue, error)
	// MoveIssue mutates the issue's status so that a subsequent
	// ListIssues call against target.Query would return it. Called
	// by the kanban carry-and-drop flow after the user lands a
	// carried card in a different column. Providers translate the
	// target's IssueQuery into whatever backend op encodes the
	// transition (close, reopen, set state_reason, …) and return
	// the resulting error verbatim. Same-column drops short-circuit
	// at the call site and never reach this method.
	MoveIssue(ctx context.Context, cfg projectConfig, cwd string, it issue, target KanbanColumnSpec) error
	// KanbanIssueStatus is the canonical issue.status string an issue
	// living in target should report. Used by the carry-and-drop
	// flow to keep the locally-cached issue's status field in sync
	// with the backend semantics implied by the column it's now in,
	// so the detail view / future renderers don't go stale until the
	// next reload. Empty string when the column has no canonical
	// status (e.g. the unconfigured "none" provider).
	KanbanIssueStatus(target KanbanColumnSpec) string
	// IssueRef returns the provider-neutral identity for `it` rooted
	// at cwd. Used by the workflow runtime to build a session key
	// and the prompt reference. Returns an error when cwd doesn't
	// resolve to a valid backend project (e.g. github needs
	// owner/repo from `git remote get-url origin`).
	IssueRef(cfg projectConfig, cwd string, it issue) (issueRef, error)
	// SupportsCarry reports whether this provider participates in the
	// kanban carry-and-drop status switcher (Space pickup, Tab move,
	// Space drop). Issue providers typically return true so users can
	// move cards between Open / Closed columns; PR providers return
	// false because PRs don't drag — Open → Merged is an explicit
	// merge action, not a column drag.
	SupportsCarry() bool
}

// IssueMerger is an optional capability interface providers can
// implement when their items support a merge action (PRs in
// practice). The PR kanban screen probes the active provider via
// type assertion: when it's an IssueMerger the `m` keybind on a
// focused card runs the two-step flow (Mergeable pre-flight, then
// Merge once the user confirms).
//
// Mergeable is a pre-flight check — providers consult their backend
// for the latest "can this be merged" signal and return a
// mergeableState that the screen translates into either a confirmation
// modal (canMerge=true) or a refusal toast carrying the reason
// (canMerge=false).
//
// Merge attempts the actual merge. On success the screen reloads the
// affected columns; on error the screen surfaces the error verbatim
// and leaves the row in place.
type IssueMerger interface {
	Mergeable(ctx context.Context, cfg projectConfig, cwd string, it issue) (mergeableState, error)
	Merge(ctx context.Context, cfg projectConfig, cwd string, it issue) error
}

// mergeableState captures the pre-flight result returned by
// IssueMerger.Mergeable. canMerge=true means the merge can be
// attempted; canMerge=false means reason carries a human-readable
// explanation (merge conflict, draft, blocked by branch protection,
// behind base, …) the UI surfaces verbatim in a toast.
//
// state is the raw provider-side label (github's mergeable_state
// string) preserved so tests and future renderers can branch on the
// canonical token instead of the human-readable reason.
type mergeableState struct {
	canMerge bool
	reason   string
	state    string
}

// issueMCPServer is the MCP server descriptor ask injects into the
// chat agent. Name is the server key (and the prefix the agent sees
// for tools, e.g. `mcp__github__list_issues`). URL is the streamable
// HTTP endpoint;
// Headers carries any auth headers the server needs (typically
// `Authorization: Bearer <pat>`). Headers MUST NOT be logged — they
// hold the user's credential.
type issueMCPServer struct {
	Name    string
	URL     string
	Headers map[string]string
}

// IssueQuery is an opaque, provider-defined filter value. The
// picker carries this through ListIssues / KanbanColumnSpec /
// loadIssuesPageCmd without inspecting it; only the producing
// provider knows its shape. nil is the canonical "default
// filter" sentinel — providers SHOULD treat a nil query the
// same way they used to before pagination landed.
type IssueQuery interface{}

// IssuePagination is the chunk request. Cursor is the opaque
// cursor handed back by the previous response (empty string
// means "first chunk"); PerPage is a soft hint backends with
// server-side paging honour and others ignore. Providers MUST
// treat Cursor as opaque — never parse, never reinterpret —
// because GitHub-style cursors are not stable identifiers.
type IssuePagination struct {
	Cursor  string
	PerPage int
}

// IssueListPage is the result of one cursor-based ListIssues
// call. Issues is the chunk contents in order. NextCursor is
// the cursor to feed back in the next IssuePagination.Cursor
// to fetch the following chunk; empty string with HasMore=false
// means end-of-data. HasMore reports whether another chunk is
// available — providers without an authoritative signal degrade
// to (len(issues)==perPage) and leave NextCursor blank.
type IssueListPage struct {
	Issues     []issue
	NextCursor string
	HasMore    bool
}

// KanbanColumnSpec is one column of the kanban view. Label is
// the user-facing tab text. Query is the pre-parsed filter the
// kanban view passes to ListIssues for that column.
type KanbanColumnSpec struct {
	Label string
	Query IssueQuery
}

// errIssueProviderNotConfigured is the canonical error returned by
// ListIssues / GetIssue when the project has no configured
// provider, or when the configured provider lacks credentials. The
// issues screen translates this specific error into the
// "Issues not configured for this project" toast — other errors
// surface verbatim so the user can see actual network / auth
// failures instead of a confusing "not configured" message.
var errIssueProviderNotConfigured = errors.New("issues not configured for this project")

// issueProviderRegistry is the canonical list of provider
// implementations available for the /config picker. Order matters:
// it's the order rows render in. "none" is always first so the
// picker can default-highlight it for unconfigured projects. New
// backends append to this slice.
var issueProviderRegistry = []IssueProvider{
	noneIssueProvider{},
	&githubIssueProvider{},
	&linearIssueProvider{},
}

var githubPRScreenProvider IssueProvider = &githubPRProvider{}

// issueProviderByID returns the registered provider with the given
// id, or noneIssueProvider when nothing matches (including the
// empty string for unconfigured projects). Never returns nil — the
// "none" instance handles every unconfigured-path call cleanly.
func issueProviderByID(id string) IssueProvider {
	for _, p := range issueProviderRegistry {
		if p.ID() == id {
			return p
		}
	}
	return noneIssueProvider{}
}

// activeIssueProvider is the convenience accessor the issues screen
// uses on every load: read the saved per-project config, look up
// the matching provider, return it. Always non-nil.
func activeIssueProvider(cfg askConfig, cwd string) (IssueProvider, projectConfig) {
	pc := loadProjectConfig(cfg, cwd)
	return issueProviderByID(pc.Issues.Provider), pc
}

func activePRProvider(cfg askConfig, cwd string) (IssueProvider, projectConfig) {
	pc := loadProjectConfig(cfg, cwd)
	return githubPRScreenProvider, pc
}

// noneIssueProvider is the explicit "issues are not configured"
// implementation. ID is the empty string so it matches the default
// projectConfig.Issues.Provider, which means a fresh project with
// no on-disk entry routes to this without any extra plumbing.
type noneIssueProvider struct{}

func (noneIssueProvider) ID() string                            { return "" }
func (noneIssueProvider) DisplayName() string                   { return "None (issues disabled)" }
func (noneIssueProvider) Configured(projectConfig, string) bool { return false }
func (noneIssueProvider) ParseQuery(string) (IssueQuery, error) { return nil, nil }
func (noneIssueProvider) FormatQuery(IssueQuery) string         { return "" }
func (noneIssueProvider) QuerySyntaxHelp() string               { return "No syntax — issues disabled." }
func (noneIssueProvider) KanbanColumns() []KanbanColumnSpec     { return nil }
func (noneIssueProvider) ListIssues(context.Context, projectConfig, string, IssueQuery, IssuePagination) (IssueListPage, error) {
	return IssueListPage{}, errIssueProviderNotConfigured
}
func (noneIssueProvider) GetIssue(context.Context, projectConfig, string, int) (issue, error) {
	return issue{}, errIssueProviderNotConfigured
}
func (noneIssueProvider) MoveIssue(context.Context, projectConfig, string, issue, KanbanColumnSpec) error {
	return errIssueProviderNotConfigured
}
func (noneIssueProvider) KanbanIssueStatus(KanbanColumnSpec) string { return "" }
func (noneIssueProvider) IssueRef(projectConfig, string, issue) (issueRef, error) {
	return issueRef{}, errIssueProviderNotConfigured
}
func (noneIssueProvider) SupportsCarry() bool { return false }
