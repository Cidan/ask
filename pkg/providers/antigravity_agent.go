package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"google.golang.org/genai"
)

// An agy child runs a custom agent ask writes into a private workspace
// (<dir>/workspace/.agents/agents/ask/agent.md, selected with --agent):
//
//   - excludeDefaultComponents drops agy's default prompt sections and every
//     built-in tool but three it cannot remove (list_resources, read_resource,
//     manage_task — none can write a file or run a command);
//   - inheritMcp/inheritCustomizations keep the user's own agy MCP servers,
//     skills, rules, and plugins out;
//   - its one MCP server is ask's loopback server, every tool marked eager so
//     the model gets a real function declaration (a lazy tool is only
//     reachable through call_mcp_tool, with no schema the model can see);
//   - its Markdown body is the system prompt: ask's, then — for a child
//     rebuilt from history — the conversation so far. The body takes far more
//     than a stdin message does (594 KB arrived whole in testing).
//
// A conversation keeps the agent it was created with: resuming it with
// --conversation ignores a rewritten agent.md. So a change of prompt or tools
// starts a new conversation from history, and the MCP URL and token in the
// file stay valid for the model's whole life.

const (
	agyAgentName     = "ask"
	agyMCPServerName = "ask"
	// agyMCPToolPrefix is how agy names an eager tool of ask's server.
	agyMCPToolPrefix = "mcp_" + agyMCPServerName + "_"
	// agyToolTimeoutSeconds lifts agy's 3-minute MCP call timeout: ask's
	// tools include sub-agents and waits that run far longer.
	agyToolTimeoutSeconds = 86400
	// agyMaxUserMessage is the longest text ask sends as a stdin message.
	// agy cuts a message at about 192,000 characters without saying so; a
	// longer one goes into the agent body instead.
	agyMaxUserMessage = 180_000
	// agyBytesPerToken matches agy's ByteApproximationTokenCounter: (len+2)/3.
	agyBytesPerToken = 3
	// agyMaxBaselineRatio is the largest share of the model's context window a
	// rebuilt agent.md and its tool schemas may occupy (in agy's 3-byte tokens).
	// agy's trajectory serializer computes maxMessageTokens = maxTokens -
	// baselineTokens and fails if the remainder is <= 0; reserving half the
	// window clears output reserves and tighter server-side input caps while
	// leaving room for new turns after a rebuild.
	agyMaxBaselineRatio = 0.50
)

// agyToolNote maps the names agy gives ask's tools back to the names ask's
// prompt uses for them.
const agyToolNote = "# Tools\n\nEvery tool these instructions describe is available to you as a function whose name carries the prefix `" + agyMCPToolPrefix + "`: `" + agyMCPToolPrefix + "read` is the `read` tool, `" + agyMCPToolPrefix + "bash` is the `bash` tool, and so on. Call them as functions; never write a tool call as text.\n"

const agyHistoryNote = "The conversation below took place before this session started, and you are the assistant in it. Its tool calls and results are shown as text, but every tool is still available to you as a function: call tools as functions, never write a tool call as text. Continue from where it ends."

// agyHistoryHeaderLen is the exact framing added by agyAgentMarkdown around a
// non-empty History section.
var agyHistoryHeaderLen = len("\n# Conversation so far\n\n") + len(agyHistoryNote) + len("\n\n\n")

const (
	agyHistoryElidedWithHead = "<user>\n[Earlier turns in this conversation were elided to fit the model's context budget. " +
		"The first message above is the original request; everything between it and this point was omitted, " +
		"including tool outputs from that span. Run a tool again if you need its output rather than guessing.]\n</user>\n"
	agyHistoryElidedHeadless = "<user>\n[Earlier turns in this conversation were elided to fit the model's context budget, " +
		"including the original request and earlier tool outputs. Continue from the remaining context below; " +
		"run a tool again or ask the user rather than guessing at omitted details.]\n</user>\n"
)

// agyDefaultBaselineBytes is the default byte budget for a rebuilt agent.md
// plus its eager tool schemas on modelID.
func agyDefaultBaselineBytes(modelID string) int {
	w := (Antigravity{}).ContextWindow(modelID)
	if w <= 0 {
		w = AntigravityContextWindow
	}
	return int(float64(w) * agyMaxBaselineRatio * agyBytesPerToken)
}

// agyResumeNudge restarts a turn a rebuilt child was in the middle of: agy
// only runs on a user message.
const agyResumeNudge = "[The conversation so far is in your instructions, under \"Conversation so far\". You were in the middle of a task: carry on from where it ends.]"

// agyCurrentNudge stands in on stdin for a user message too long to send
// there; the message itself is in the agent body.
const agyCurrentNudge = "[The user's message is in your instructions, under \"Current message\". Respond to it.]"

// agyAgentSpec is what one generated agent declares.
type agyAgentSpec struct {
	Prompt  string
	History string
	Current string
	MCPURL  string
	Token   string
	Tools   []string
}

func agyAgentPath(dir string) string {
	return filepath.Join(agyWorkspace(dir), ".agents", "agents", agyAgentName, "agent.md")
}

func agyWorkspace(dir string) string { return filepath.Join(dir, "workspace") }

func writeAgyAgent(dir string, spec agyAgentSpec) error {
	return writeAgyAgentMarkdown(dir, agyAgentMarkdown(spec))
}

func writeAgyAgentMarkdown(dir, md string) error {
	path := agyAgentPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("antigravity: agent dir: %w", err)
	}
	if err := os.WriteFile(path, []byte(md), 0o600); err != nil {
		return fmt.Errorf("antigravity: write agent: %w", err)
	}
	return nil
}

// agyAgentMarkdown renders the agent file. Every free-form scalar is written
// as a JSON string, which is also a valid YAML double-quoted scalar.
func agyAgentMarkdown(s agyAgentSpec) string {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %s\n", agyAgentName)
	fmt.Fprintf(&b, "description: %s\n", agyYAMLString("The model inside ask; ask runs every tool."))
	b.WriteString("excludeDefaultComponents: true\n")
	b.WriteString("inheritMcp: false\n")
	b.WriteString("inheritCustomizations: false\n")
	b.WriteString("mainAgent: true\n")
	b.WriteString("subagent: false\n")
	b.WriteString("mcpServers:\n")
	fmt.Fprintf(&b, "  - name: %s\n", agyMCPServerName)
	fmt.Fprintf(&b, "    url: %s\n", agyYAMLString(s.MCPURL))
	b.WriteString("    headers:\n")
	fmt.Fprintf(&b, "      Authorization: %s\n", agyYAMLString("Bearer "+s.Token))
	fmt.Fprintf(&b, "    timeoutSeconds: %d\n", agyToolTimeoutSeconds)
	if len(s.Tools) > 0 {
		b.WriteString("    tools:\n")
		names := slices.Clone(s.Tools)
		slices.Sort(names)
		for _, n := range names {
			fmt.Fprintf(&b, "      %s:\n        eager: true\n", agyYAMLString(n))
		}
	}
	b.WriteString("---\n")
	if p := strings.TrimSpace(s.Prompt); p != "" {
		b.WriteString(p)
		b.WriteString("\n\n")
	}
	b.WriteString(agyToolNote)
	if h := strings.TrimSpace(s.History); h != "" {
		b.WriteString("\n# Conversation so far\n\n")
		b.WriteString(agyHistoryNote)
		b.WriteString("\n\n")
		b.WriteString(h)
		b.WriteString("\n")
	}
	if c := strings.TrimSpace(s.Current); c != "" {
		b.WriteString("\n# Current message\n\n")
		b.WriteString(c)
		b.WriteString("\n")
	}
	return b.String()
}

func agyYAMLString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// agyImageSaver writes an image to the private attachments directory and
// returns its path: agy's stdin takes text only, so an image the user
// attached reaches the model as a file it reads with ask's read tool.
type agyImageSaver func(*genai.Blob) string

// agyResultFitter trims an oversized tool result to agy's per-result cap,
// saving the full output under the private directory when available.
type agyResultFitter func(tool, text string) string

// agyUserText renders a user content as the text of one stdin message: its
// text parts, and a pointer to each image saved as a file.
func agyUserText(c *genai.Content, save agyImageSaver) string {
	if c == nil {
		return ""
	}
	var parts []string
	for _, p := range c.Parts {
		if p == nil {
			continue
		}
		switch {
		case p.Text != "" && !p.Thought:
			parts = append(parts, p.Text)
		case p.InlineData != nil && len(p.InlineData.Data) > 0:
			if path := save(p.InlineData); path != "" {
				parts = append(parts, "[The user attached an image, saved at "+path+". View it with your read tool.]")
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// agyTranscript renders contents as the text a rebuilt child reads in its
// instructions: every message in order, tool calls and results included.
// Thoughts are dropped; images are saved as files and referenced by path.
func agyTranscript(contents []*genai.Content, save agyImageSaver) string {
	return agyTranscriptFit(contents, -1, save, nil)
}

type agyTranscriptEntry struct {
	text     string
	cutPoint bool
}

// agyTranscriptFit renders contents for a rebuilt agent body within maxBytes
// (negative disables the cap). Oversized tool results pass through fit when
// set, matching what agy sees on live MCP turns. When the rendered transcript
// exceeds maxBytes, the oldest turns are dropped at valid cut points (never
// starting the retained suffix on a bare tool result), preserving the original
// request when it fits within half the budget.
func agyTranscriptFit(contents []*genai.Content, maxBytes int, save agyImageSaver, fit agyResultFitter) string {
	if len(contents) == 0 || maxBytes == 0 {
		return ""
	}
	const (
		convOpen  = "<conversation>\n"
		convClose = "</conversation>"
		wrapLen   = len(convOpen) + len(convClose)
	)
	entries := make([]agyTranscriptEntry, 0, len(contents))
	total := wrapLen
	for _, c := range contents {
		if c == nil {
			continue
		}
		var b strings.Builder
		if isModelContent(c) {
			agyTranscriptAssistant(&b, c)
		} else {
			agyTranscriptUser(&b, c, save, fit)
		}
		if b.Len() == 0 {
			continue
		}
		s := b.String()
		entries = append(entries, agyTranscriptEntry{
			text:     s,
			cutPoint: !hasFunctionResponses(c),
		})
		total += len(s)
	}
	if len(entries) == 0 {
		return ""
	}
	if maxBytes < 0 || total <= maxBytes {
		var b strings.Builder
		b.Grow(total)
		b.WriteString(convOpen)
		for _, e := range entries {
			b.WriteString(e.text)
		}
		b.WriteString(convClose)
		return b.String()
	}
	if maxBytes <= wrapLen {
		return ""
	}

	suffix := make([]int, len(entries)+1)
	for i := len(entries) - 1; i >= 0; i-- {
		suffix[i] = suffix[i+1] + len(entries[i].text)
	}

	findStart := func(rem int, requireCutPoint bool) int {
		for i := 1; i < len(entries); i++ {
			if requireCutPoint && !entries[i].cutPoint {
				continue
			}
			if suffix[i] <= rem {
				return i
			}
		}
		return -1
	}

	if len(entries) > 1 {
		availWithHead := maxBytes - wrapLen - len(agyHistoryElidedWithHead)
		if availWithHead > 0 && len(entries[0].text) <= availWithHead/2 {
			rem := availWithHead - len(entries[0].text)
			start := findStart(rem, true)
			if start < 0 {
				start = findStart(rem, false)
			}
			if start > 0 {
				var b strings.Builder
				b.Grow(maxBytes)
				b.WriteString(convOpen)
				b.WriteString(entries[0].text)
				b.WriteString(agyHistoryElidedWithHead)
				for _, e := range entries[start:] {
					b.WriteString(e.text)
				}
				b.WriteString(convClose)
				return b.String()
			}
		}
	}

	rem := maxBytes - wrapLen - len(agyHistoryElidedHeadless)
	if rem <= 0 {
		return ""
	}
	start := findStart(rem, true)
	if start < 0 {
		start = findStart(rem, false)
	}
	if start > 0 {
		var b strings.Builder
		b.Grow(maxBytes)
		b.WriteString(convOpen)
		b.WriteString(agyHistoryElidedHeadless)
		for _, e := range entries[start:] {
			b.WriteString(e.text)
		}
		b.WriteString(convClose)
		return b.String()
	}

	if rem <= 64 {
		return ""
	}
	tail := agyTrimTail(entries[len(entries)-1].text, rem)
	if tail == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(wrapLen + len(agyHistoryElidedHeadless) + len(tail))
	b.WriteString(convOpen)
	b.WriteString(agyHistoryElidedHeadless)
	b.WriteString(tail)
	b.WriteString(convClose)
	return b.String()
}

// agyTrimTail returns the longest valid UTF-8 suffix of s within limit bytes,
// advancing to a line boundary in the first half when one exists.
func agyTrimTail(s string, limit int) string {
	if limit <= 1 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	start := len(s) - limit
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	if i := strings.IndexByte(s[start:], '\n'); i >= 0 && i < (len(s)-start)/2 {
		start += i + 1
	}
	if start >= len(s) {
		return ""
	}
	return s[start:]
}

func agyTranscriptAssistant(b *strings.Builder, c *genai.Content) {
	var body []string
	for _, p := range c.Parts {
		if p == nil || p.Thought {
			continue
		}
		switch {
		case p.FunctionCall != nil:
			args, _ := json.Marshal(p.FunctionCall.Args)
			body = append(body, fmt.Sprintf("<tool_call name=%q>%s</tool_call>", p.FunctionCall.Name, args))
		case p.Text != "":
			body = append(body, p.Text)
		}
	}
	if len(body) == 0 {
		return
	}
	b.WriteString("<assistant>\n")
	b.WriteString(strings.Join(body, "\n"))
	b.WriteString("\n</assistant>\n")
}

func agyTranscriptUser(b *strings.Builder, c *genai.Content, save agyImageSaver, fit agyResultFitter) {
	var text []string
	for _, p := range c.Parts {
		if p == nil {
			continue
		}
		switch {
		case p.FunctionResponse != nil:
			out, isErr := cliToolResultText(p.FunctionResponse.Response)
			if out == "" {
				out = "(no output)"
			} else if fit != nil {
				out = fit(p.FunctionResponse.Name, out)
			}
			attr := ""
			if isErr {
				attr = ` error="true"`
			}
			fmt.Fprintf(b, "<tool_result name=%q%s>\n%s\n</tool_result>\n", p.FunctionResponse.Name, attr, out)
		case p.Text != "" && !p.Thought:
			text = append(text, p.Text)
		case p.InlineData != nil && len(p.InlineData.Data) > 0:
			if path := save(p.InlineData); path != "" {
				text = append(text, "[image, saved at "+path+"]")
			}
		}
	}
	if len(text) == 0 {
		return
	}
	b.WriteString("<user>\n")
	b.WriteString(strings.Join(text, "\n\n"))
	b.WriteString("\n</user>\n")
}

// agyToolNames lists the tool names an agent declares eager.
func agyToolNames(tools []ccTool) []string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return names
}

// agyToolsKey identifies a tool set by its names and schemas, so a change in
// either starts a new conversation.
func agyToolsKey(tools []ccTool) string {
	b, _ := json.Marshal(tools)
	return string(b)
}

// agyImageExt is the file extension an attachment of mime type m is saved
// under.
func agyImageExt(m string) string {
	switch strings.ToLower(m) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "application/pdf":
		return ".pdf"
	default:
		return ".bin"
	}
}
