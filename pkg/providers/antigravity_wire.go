package providers

// The Antigravity provider drives `agy --input-format stream-json
// --output-format stream-json`: newline-delimited JSON in both directions.
// Input is one `user` event per turn, text only — agy rejects image blocks
// and truncates a message past about 192,000 characters without saying so.
// Output is a closed vocabulary of `init`, `step_update`, and `result`
// events; anything else decodes into agEvent and is ignored.

// agEvent is the outer envelope of every line agy writes.
type agEvent struct {
	Event          string        `json:"event"`
	ConversationID string        `json:"conversation_id,omitempty"`
	Init           *agInit       `json:"init,omitempty"`
	StepUpdate     *agStepUpdate `json:"step_update,omitempty"`
	Result         *agResult     `json:"result,omitempty"`
}

// agInit is the init event agy writes once it has booted, before it reads
// stdin. Its tools list is the CLI's whole registry whatever the agent, so ask
// does not read it.
type agInit struct {
	Model          string `json:"model,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	Agent          string `json:"agent,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
}

// agStepUpdate reports one step of the conversation as it changes state.
type agStepUpdate struct {
	ConversationID string      `json:"conversation_id,omitempty"`
	StepIndex      int         `json:"step_index"`
	State          string      `json:"state,omitempty"`
	StepType       string      `json:"step_type,omitempty"`
	TextDelta      string      `json:"text_delta,omitempty"`
	ToolName       string      `json:"tool_name,omitempty"`
	ToolInfo       *agToolInfo `json:"tool_info,omitempty"`
	Usage          *agUsage    `json:"usage,omitempty"`
}

const (
	agStepAgentResponse = "agent_response"
	agStepTool          = "tool"

	agStateActive = "ACTIVE"
	agStateDone   = "DONE"
	agStateError  = "ERROR"
)

type agToolInfo struct {
	Name       string         `json:"name,omitempty"`
	Parameters map[string]any `json:"parameters,omitempty"`
	Output     string         `json:"output,omitempty"`
	Error      *agToolError   `json:"error,omitempty"`
}

type agToolError struct {
	Type    string `json:"type,omitempty"`
	Message string `json:"message,omitempty"`
}

// agResult ends a turn. Usage is the turn's total; each model call's own
// usage rides its agent_response step's DONE update.
type agResult struct {
	ConversationID string   `json:"conversation_id,omitempty"`
	Status         string   `json:"status,omitempty"`
	Response       string   `json:"response,omitempty"`
	Error          string   `json:"error,omitempty"`
	NumTurns       int      `json:"num_turns,omitempty"`
	Usage          *agUsage `json:"usage,omitempty"`
	FinishedReason string   `json:"finished_reason,omitempty"`
}

const agStatusSuccess = "SUCCESS"

// agUsage is one call's (or one turn's) token accounting. input_tokens
// excludes cache reads; output_tokens includes thinking.
type agUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
	TotalTokens     int `json:"total_tokens"`
}

// agUserEvent is the ask → agy turn.
type agUserEvent struct {
	Event   string        `json:"event"` // "user"
	Message agUserMessage `json:"message"`
}

type agUserMessage struct {
	Role    string `json:"role"` // "user"
	Content string `json:"content"`
}
