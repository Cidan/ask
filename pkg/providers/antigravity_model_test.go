package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// fakeAgy stands in for the agy binary: AntigravityStart returns a
// fakeAgyChild that speaks stream-json over pipes and, like the real CLI,
// reaches ask's tools as an MCP client of the URL and token the agent file
// names. onUser runs one turn per user message, in order.
type fakeAgy struct {
	t      *testing.T
	onUser func(c *fakeAgyChild, text string)
	// signIn makes every child behave as agy does without a login: print the
	// sign-in banner and wait.
	signIn bool

	mu       sync.Mutex
	children []*fakeAgyChild
	deleted  []string
	convSeq  int
}

func useFakeAgy(t *testing.T, onUser func(c *fakeAgyChild, text string)) *fakeAgy {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	f := &fakeAgy{t: t, onUser: onUser}
	prevStart, prevDelete := AntigravityStart, AntigravityDeleteConversation
	prevGrace, prevSettle := agyInterruptGrace, agyCallSettle
	AntigravityStart = f.start
	AntigravityDeleteConversation = func(_ string, id string) {
		f.mu.Lock()
		f.deleted = append(f.deleted, id)
		f.mu.Unlock()
	}
	agyInterruptGrace = 2 * time.Second
	t.Cleanup(func() {
		AntigravityStart, AntigravityDeleteConversation = prevStart, prevDelete
		agyInterruptGrace, agyCallSettle = prevGrace, prevSettle
		f.mu.Lock()
		kids := slices.Clone(f.children)
		f.mu.Unlock()
		for _, c := range kids {
			_ = c.Stop()
		}
	})
	return f
}

func (f *fakeAgy) start(args AntigravityStartArgs) (AntigravityProcess, error) {
	agent, err := os.ReadFile(filepath.Join(args.Dir, ".agents", "agents", "ask", "agent.md"))
	if err != nil {
		return nil, fmt.Errorf("fake agy: no agent: %w", err)
	}
	f.mu.Lock()
	conv := argAfter(args.Argv, "--conversation")
	if conv == "" {
		f.convSeq++
		conv = fmt.Sprintf("00000000-0000-4000-8000-%012d", f.convSeq)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &fakeAgyChild{f: f, args: args, conv: conv, agent: string(agent), ctx: ctx, cancel: cancel, users: make(chan string, 16)}
	c.stdinR, c.stdinW = io.Pipe()
	c.outR, c.outW = io.Pipe()
	c.errR, c.errW = io.Pipe()
	f.children = append(f.children, c)
	f.mu.Unlock()
	go c.run()
	return c, nil
}

func (f *fakeAgy) child(i int) *fakeAgyChild {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.children) {
		f.t.Fatalf("only %d children started, want #%d", len(f.children), i)
	}
	return f.children[i]
}

func (f *fakeAgy) started() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.children)
}

func (f *fakeAgy) deletedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deleted)
}

func argAfter(argv []string, flag string) string {
	if i := slices.Index(argv, flag); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}

type fakeAgyChild struct {
	f      *fakeAgy
	args   AntigravityStartArgs
	conv   string
	agent  string
	ctx    context.Context
	cancel context.CancelFunc
	users  chan string

	stdinR *io.PipeReader
	stdinW *io.PipeWriter
	outR   *io.PipeReader
	outW   *io.PipeWriter
	errR   *io.PipeReader
	errW   *io.PipeWriter

	mu          sync.Mutex
	interrupted bool
	stopped     bool
	session     *mcp.ClientSession
}

func (c *fakeAgyChild) Stdin() io.WriteCloser { return c.stdinW }
func (c *fakeAgyChild) Stdout() io.Reader     { return c.outR }
func (c *fakeAgyChild) Stderr() io.Reader     { return c.errR }

// Interrupt behaves as agy does on SIGINT: the in-flight MCP call is
// cancelled, an interrupted result is written, and the process exits.
func (c *fakeAgyChild) Interrupt() error {
	c.mu.Lock()
	c.interrupted = true
	c.mu.Unlock()
	c.cancel()
	c.emit(map[string]any{"event": "result", "result": map[string]any{
		"conversation_id": c.conv, "status": "ERROR", "error": "interrupted", "finished_reason": "interrupted",
	}})
	c.exit()
	return nil
}

func (c *fakeAgyChild) Stop() error {
	c.mu.Lock()
	c.stopped = true
	c.mu.Unlock()
	c.cancel()
	c.exit()
	return nil
}

func (c *fakeAgyChild) exit() {
	_ = c.stdinR.Close()
	_ = c.outW.Close()
	_ = c.errW.Close()
	c.mu.Lock()
	if s := c.session; s != nil {
		go func() { _ = s.Close() }()
	}
	c.mu.Unlock()
}

func (c *fakeAgyChild) wasInterrupted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.interrupted
}

func (c *fakeAgyChild) wasStopped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped
}

func (c *fakeAgyChild) run() {
	if c.f.signIn {
		fmt.Fprintln(c.errW, "Authentication required. Please visit the URL to log in:")
		<-c.ctx.Done()
		return
	}
	c.emit(map[string]any{"event": "init", "conversation_id": c.conv, "init": map[string]any{"agent": "ask", "model": argAfter(c.args.Argv, "--model")}})
	sc := bufio.NewScanner(c.stdinR)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		var ev agUserEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Event != "user" {
			continue
		}
		c.users <- ev.Message.Content
		if c.f.onUser != nil {
			c.f.onUser(c, ev.Message.Content)
		}
	}
}

func (c *fakeAgyChild) emit(v any) {
	b, _ := json.Marshal(v)
	_, _ = c.outW.Write(append(b, '\n'))
}

func (c *fakeAgyChild) step(su map[string]any) {
	su["conversation_id"] = c.conv
	c.emit(map[string]any{"event": "step_update", "step_update": su})
}

func (c *fakeAgyChild) text(delta string) {
	c.step(map[string]any{"step_type": "agent_response", "state": "ACTIVE", "text_delta": delta})
}

func (c *fakeAgyChild) callDone(u agUsage) {
	c.step(map[string]any{"step_type": "agent_response", "state": "DONE", "usage": u})
}

func (c *fakeAgyChild) toolStep(name, state string, params map[string]any) {
	c.step(map[string]any{"step_type": "tool", "state": state, "tool_name": name, "tool_info": map[string]any{"name": name, "parameters": params}})
}

func (c *fakeAgyChild) result(text string) {
	c.emit(map[string]any{"event": "result", "result": map[string]any{"conversation_id": c.conv, "status": "SUCCESS", "response": text}})
}

func (c *fakeAgyChild) failed(msg string) {
	c.emit(map[string]any{"event": "result", "result": map[string]any{"conversation_id": c.conv, "status": "ERROR", "error": msg, "finished_reason": "error"}})
}

var (
	agentURLRE   = regexp.MustCompile(`(?m)^    url: "([^"]+)"$`)
	agentTokenRE = regexp.MustCompile(`(?m)^      Authorization: "Bearer ([^"]+)"$`)
)

// callTool calls one of ask's tools as agy does: over MCP, blocking until ask
// answers or the child is interrupted.
func (c *fakeAgyChild) callTool(name string, args map[string]any) (*mcp.CallToolResult, error) {
	c.mu.Lock()
	sess := c.session
	c.mu.Unlock()
	if sess == nil {
		url := agentURLRE.FindStringSubmatch(c.agent)
		tok := agentTokenRE.FindStringSubmatch(c.agent)
		if url == nil || tok == nil {
			return nil, errors.New("fake agy: the agent names no MCP server")
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "fake-agy", Version: "1"}, nil)
		s, err := client.Connect(c.ctx, &mcp.StreamableClientTransport{
			Endpoint:             url[1],
			HTTPClient:           &http.Client{Transport: bearerTransport{token: tok[1]}},
			MaxRetries:           -1,
			DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.session = s
		c.mu.Unlock()
		sess = s
	}
	return sess.CallTool(c.ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

func (c *fakeAgyChild) nextUser(t *testing.T) string {
	t.Helper()
	select {
	case u := <-c.users:
		return u
	case <-time.After(5 * time.Second):
		t.Fatal("the child never got a user message")
		return ""
	}
}

func resultText(r *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

type agyStepOut struct {
	text     string
	calls    []*genai.FunctionCall
	partials []string
	resp     *model.LLMResponse
	err      error
}

func runAgyStep(t *testing.T, m *antigravityModel, req *model.LLMRequest, stream bool) agyStepOut {
	t.Helper()
	var out agyStepOut
	done := make(chan struct{})
	go func() {
		defer close(done)
		for resp, err := range m.GenerateContent(context.Background(), req, stream) {
			if err != nil {
				out.err = err
				return
			}
			if resp.Partial {
				for _, p := range resp.Content.Parts {
					out.partials = append(out.partials, p.Text)
				}
				continue
			}
			out.resp = resp
			for _, p := range resp.Content.Parts {
				if p.FunctionCall != nil {
					out.calls = append(out.calls, p.FunctionCall)
				} else {
					out.text += p.Text
				}
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("GenerateContent never finished its step")
	}
	return out
}

func agyRequest(system string, tools []*genai.Tool, contents ...*genai.Content) *model.LLMRequest {
	return &model.LLMRequest{
		Contents: contents,
		Config: &genai.GenerateContentConfig{
			SystemInstruction: &genai.Content{Parts: []*genai.Part{{Text: system}}},
			Tools:             tools,
		},
	}
}

func agyModelCall(fc *genai.FunctionCall) *genai.Content {
	return &genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: fc}}}
}

func agyCallResponse(fc *genai.FunctionCall, resp map[string]any) *genai.Content {
	return &genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: fc.ID, Name: fc.Name, Response: resp}}}}
}

func agyModelText(text string) *genai.Content {
	return &genai.Content{Role: "model", Parts: []*genai.Part{{Text: text}}}
}

func newTestAgyModel(t *testing.T) *antigravityModel {
	t.Helper()
	m := newAntigravityModel("agy", "gemini-4-hydrogen-low", nil)
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// TestAntigravityModel_LockStepToolCall walks one turn the way the real CLI
// runs it: the child calls ask's read tool over MCP and blocks; the model
// yields the call to ADK; the next GenerateContent answers it, the child
// finishes the turn, and its text and usage come back.
func TestAntigravityModel_LockStepToolCall(t *testing.T) {
	results := make(chan string, 1)
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		if text != "read a.go" {
			return
		}
		c.callDone(agUsage{InputTokens: 700, CacheReadTokens: 300, OutputTokens: 40, ThinkingTokens: 30})
		c.toolStep("mcp_ask_read", "ACTIVE", map[string]any{"path": "a.go"})
		res, err := c.callTool("read", map[string]any{"path": "a.go"})
		if err != nil {
			results <- "error: " + err.Error()
			return
		}
		results <- resultText(res)
		c.toolStep("mcp_ask_read", "DONE", nil)
		c.text("It says ")
		c.text("package a.")
		c.callDone(agUsage{InputTokens: 50, CacheReadTokens: 1000, OutputTokens: 6})
		c.result("It says package a.")
	})
	m := newTestAgyModel(t)

	user := userContent("read a.go")
	req := agyRequest("You are ask.", readTool(), user)
	out := runAgyStep(t, m, req, false)
	if out.err != nil || len(out.calls) != 1 {
		t.Fatalf("step 1 = %+v, want one call", out)
	}
	fc := out.calls[0]
	if fc.Name != "read" || fc.Args["path"] != "a.go" || fc.ID == "" {
		t.Fatalf("call = %+v", fc)
	}
	u, ok := UsageOf(out.resp)
	if !ok || u.InputTokens != 700 || u.CacheReadTokens != 300 || u.OutputTokens != 40 || u.ThinkingTokens != 30 || u.ContextTokens != 1040 || u.Model != "gemini-4-hydrogen-low" {
		t.Fatalf("step 1 usage = %+v, %v", u, ok)
	}
	if md := out.resp.UsageMetadata; md == nil || md.PromptTokenCount != 1000 || md.CachedContentTokenCount != 300 || md.CandidatesTokenCount != 10 || md.ThoughtsTokenCount != 30 {
		t.Fatalf("step 1 metadata = %+v", out.resp.UsageMetadata)
	}

	c := f.child(0)
	if got := c.nextUser(t); got != "read a.go" {
		t.Fatalf("first user message = %q", got)
	}
	for _, want := range [][2]string{{"--agent", "ask"}, {"--model", "gemini-4-hydrogen-low"}, {"--settings", `{"permissions":{"allow":["mcp(ask/*)"]}}`}} {
		if argAfter(c.args.Argv, want[0]) != want[1] {
			t.Errorf("argv %q lacks %s %s", c.args.Argv, want[0], want[1])
		}
	}
	if argAfter(c.args.Argv, "--conversation") != "" {
		t.Error("a fresh conversation must not resume one")
	}
	if !slices.Contains(c.args.Env, "AGY_CLI_AUTO_COMPACT_OVERRIDE=100%") {
		t.Error("the child must not compact on its own")
	}
	if !strings.Contains(c.agent, "You are ask.") || !strings.Contains(c.agent, "      \"read\":\n        eager: true") || strings.Contains(c.agent, "# Conversation so far") {
		t.Fatalf("agent:\n%s", c.agent)
	}

	req2 := agyRequest("You are ask.", readTool(), user, agyModelCall(fc), agyCallResponse(fc, map[string]any{"content": "package a"}))
	out = runAgyStep(t, m, req2, false)
	if out.err != nil || out.text != "It says package a." || len(out.calls) != 0 {
		t.Fatalf("step 2 = %+v", out)
	}
	if got := <-results; got != "package a" {
		t.Errorf("the child got tool result %q", got)
	}
	if u, ok := UsageOf(out.resp); !ok || u.ContextTokens != 1056 {
		t.Fatalf("step 2 usage = %+v, %v", u, ok)
	}
	if f.started() != 1 {
		t.Errorf("started %d children for one turn", f.started())
	}

	// The next user message continues the same child and conversation.
	f.onUser = func(c *fakeAgyChild, text string) { c.text("again"); c.result("again") }
	req3 := agyRequest("You are ask.", readTool(), user, agyModelCall(fc), agyCallResponse(fc, map[string]any{"content": "package a"}), agyModelText("It says package a."), userContent("again?"))
	if out := runAgyStep(t, m, req3, false); out.err != nil || out.text != "again" {
		t.Fatalf("step 3 = %+v", out)
	}
	if c.nextUser(t) != "again?" || f.started() != 1 {
		t.Errorf("a follow-up must ride the running child (started %d)", f.started())
	}
}

func agyRequestAt(effort string, contents ...*genai.Content) *model.LLMRequest {
	req := agyRequest("s", nil, contents...)
	cfg, _ := Antigravity{}.CallOptions("", effort)
	req.Config.ThinkingConfig = cfg.ThinkingConfig
	return req
}

// TestAntigravityModel_EffortRidesTheChildAndChangesBetweenTurns proves ask's
// effort reaches agy as --effort, clamped to the family, and that a new effort
// on the next message resumes the same conversation in a child started at it.
func TestAntigravityModel_EffortRidesTheChildAndChangesBetweenTurns(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) { c.result("ok") })
	m := newAntigravityModel("agy", "gemini-4-carbon", nil)
	t.Cleanup(func() { _ = m.Close() })

	first := userContent("one")
	if out := runAgyStep(t, m, agyRequestAt("xhigh", first), false); out.err != nil {
		t.Fatal(out.err)
	}
	c0 := f.child(0)
	if got := argAfter(c0.args.Argv, "--effort"); got != "high" {
		t.Fatalf("--effort = %q, want xhigh clamped to carbon's high", got)
	}
	c0.nextUser(t)

	req := agyRequestAt("low", first, agyModelText("ok"), userContent("two"))
	if out := runAgyStep(t, m, req, false); out.err != nil {
		t.Fatal(out.err)
	}
	if f.started() != 2 || !c0.wasInterrupted() {
		t.Fatalf("an effort change must replace the child (started %d)", f.started())
	}
	c1 := f.child(1)
	if argAfter(c1.args.Argv, "--effort") != "low" || argAfter(c1.args.Argv, "--conversation") != c0.conv {
		t.Fatalf("argv = %q, want --effort low resuming %s", c1.args.Argv, c0.conv)
	}
	if c1.nextUser(t) != "two" {
		t.Error("the resumed child must get the new message")
	}

	req = agyRequestAt("low", first, agyModelText("ok"), userContent("two"), agyModelText("ok"), userContent("three"))
	if out := runAgyStep(t, m, req, false); out.err != nil {
		t.Fatal(out.err)
	}
	if f.started() != 2 {
		t.Fatalf("the same effort must keep the child (started %d)", f.started())
	}

	pinned := newAntigravityModel("agy", "gemini-4-hydrogen-low", nil)
	t.Cleanup(func() { _ = pinned.Close() })
	if out := runAgyStep(t, pinned, agyRequestAt("high", userContent("x")), false); out.err != nil {
		t.Fatal(out.err)
	}
	if got := f.child(2).args.Argv; slices.Contains(got, "--effort") {
		t.Fatalf("a pinned id must not get --effort (agy rejects the pair): %q", got)
	}
}

func TestAntigravityModel_StreamsPartialsOnlyWhenAsked(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.text("Hel")
		c.text("lo")
		c.result("Hello")
	})
	_ = f
	m := newTestAgyModel(t)
	out := runAgyStep(t, m, agyRequest("s", nil, userContent("hi")), true)
	if out.err != nil || out.text != "Hello" || !slices.Equal(out.partials, []string{"Hel", "lo"}) {
		t.Fatalf("streaming step = %+v", out)
	}
	m2 := newTestAgyModel(t)
	out = runAgyStep(t, m2, agyRequest("s", nil, userContent("hi")), false)
	if out.err != nil || out.text != "Hello" || len(out.partials) != 0 {
		t.Fatalf("non-streaming step = %+v", out)
	}
}

// TestAntigravityModel_ToolImageRidesTheResult proves an image a tool
// rendered — which ask's injection hook appends as a user content after the
// function response — reaches the child inside that call's MCP result, not
// as a user message.
func TestAntigravityModel_ToolImageRidesTheResult(t *testing.T) {
	got := make(chan *mcp.CallToolResult, 1)
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		res, _ := c.callTool("read", map[string]any{"path": "shot.png"})
		got <- res
		c.result("a red square")
	})
	m := newTestAgyModel(t)
	user := userContent("look")
	out := runAgyStep(t, m, agyRequest("s", readTool(), user), false)
	if len(out.calls) != 1 {
		t.Fatalf("step 1 = %+v", out)
	}
	fc := out.calls[0]
	img := &genai.Content{Role: "user", Parts: []*genai.Part{{Text: "Image from read: shot.png"}, {InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte{7, 7, 7}}}}}
	out = runAgyStep(t, m, agyRequest("s", readTool(), user, agyModelCall(fc), agyCallResponse(fc, map[string]any{"content": "an image"}), img), false)
	if out.err != nil || out.text != "a red square" {
		t.Fatalf("step 2 = %+v", out)
	}
	res := <-got
	if len(res.Content) != 2 || !strings.Contains(resultText(res), "an image") || !strings.Contains(resultText(res), "Image from read: shot.png") {
		t.Fatalf("result = %+v", res.Content)
	}
	if ic, ok := res.Content[1].(*mcp.ImageContent); !ok || string(ic.Data) != string([]byte{7, 7, 7}) {
		t.Fatalf("image content = %+v", res.Content[1])
	}
	c := f.child(0)
	c.nextUser(t)
	select {
	case u := <-c.users:
		t.Fatalf("the image reached the child as a user message: %q", u)
	default:
	}
}

// TestAntigravityModel_CloseTurnInterruptsAndResumes proves a turn the user
// stopped mid-tool is interrupted — agy cancels the held call and exits — and
// the next message resumes the same conversation in a new child.
func TestAntigravityModel_CloseTurnInterruptsAndResumes(t *testing.T) {
	held := make(chan error, 1)
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		switch text {
		case "slow":
			c.toolStep("mcp_ask_bash", "ACTIVE", nil)
			_, err := c.callTool("bash", map[string]any{"command": "sleep 100"})
			held <- err
		case "next":
			c.text("resumed")
			c.result("resumed")
		}
	})
	m := newTestAgyModel(t)
	tools := []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "bash", ParametersJsonSchema: map[string]any{"type": "object"}}}}}
	user := userContent("slow")
	out := runAgyStep(t, m, agyRequest("s", tools, user), false)
	if len(out.calls) != 1 {
		t.Fatalf("step 1 = %+v", out)
	}
	m.CloseTurn()
	first := f.child(0)
	if !first.wasInterrupted() {
		t.Fatal("CloseTurn did not interrupt a child blocked on a call")
	}
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the held call was never released")
	}
	m.CloseTurn() // idle now: a no-op

	out = runAgyStep(t, m, agyRequest("s", tools, user, agyModelCall(out.calls[0]), userContent("next")), false)
	if out.err != nil || out.text != "resumed" {
		t.Fatalf("step after interrupt = %+v", out)
	}
	if f.started() != 2 {
		t.Fatalf("started %d children, want a second one to resume", f.started())
	}
	second := f.child(1)
	if argAfter(second.args.Argv, "--conversation") != first.conv {
		t.Fatalf("resume argv = %q, want --conversation %s", second.args.Argv, first.conv)
	}
	if second.nextUser(t) != "next" {
		t.Error("the resumed child did not get the new message")
	}
	if len(f.deletedIDs()) != 0 {
		t.Errorf("a resumed conversation was deleted: %v", f.deletedIDs())
	}
}

// TestAntigravityModel_RebuildsFromHistory covers every path that starts a new
// conversation: RebaseHistory (compaction), a changed tool set, and a request
// that shares nothing with the child. The new agent carries the history;
// the conversation it replaces is deleted.
func TestAntigravityModel_RebuildsFromHistory(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.text("ok")
		c.result("ok")
	})
	m := newTestAgyModel(t)
	first := userContent("first question")
	if out := runAgyStep(t, m, agyRequest("s", readTool(), first), false); out.err != nil {
		t.Fatal(out.err)
	}
	c0 := f.child(0)

	m.RebaseHistory()
	req := agyRequest("s", readTool(), userContent("[summary of earlier work]"), agyModelText("ok"), userContent("second question"))
	if out := runAgyStep(t, m, req, false); out.err != nil || out.text != "ok" {
		t.Fatalf("after rebase = %+v", out)
	}
	c1 := f.child(1)
	if !c0.wasStopped() || argAfter(c1.args.Argv, "--conversation") != "" {
		t.Fatal("a rebase must replace the child with a fresh conversation")
	}
	if !strings.Contains(c1.agent, "# Conversation so far") || !strings.Contains(c1.agent, "[summary of earlier work]") || strings.Contains(c1.agent, "second question") {
		t.Fatalf("rebuilt agent:\n%s", c1.agent)
	}
	if c1.nextUser(t) != "second question" {
		t.Error("the rebuilt child must get the newest message on stdin")
	}
	if got := f.deletedIDs(); !slices.Equal(got, []string{c0.conv}) {
		t.Fatalf("deleted %v, want the replaced conversation %s", got, c0.conv)
	}

	// A new tool set needs a new agent: the old one declares the old tools.
	bash := []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "bash", ParametersJsonSchema: map[string]any{"type": "object"}}}}}
	req = agyRequest("s", append(readTool(), bash...), append(req.Contents, agyModelText("ok"), userContent("third"))...)
	if out := runAgyStep(t, m, req, false); out.err != nil {
		t.Fatal(out.err)
	}
	c2 := f.child(2)
	if !strings.Contains(c2.agent, "      \"bash\":\n        eager: true") {
		t.Fatalf("the new agent must declare the new tool:\n%s", c2.agent)
	}

	// A request sharing nothing with the child (a workflow loop's next
	// iteration) starts over too.
	if out := runAgyStep(t, m, agyRequest("s", append(readTool(), bash...), userContent("unrelated")), false); out.err != nil {
		t.Fatal(out.err)
	}
	if f.started() != 4 {
		t.Fatalf("started %d children, want 4", f.started())
	}

	dir := m.dir
	_ = m.Close()
	if got := f.deletedIDs(); len(got) != 4 {
		t.Fatalf("Close deleted %v, want every conversation the model's children created", got)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("Close left the private dir %s: %v", dir, err)
	}
}

// TestAntigravityModel_MidTurnRebuildNudges proves a conversation rebuilt
// while the history ends on a tool result restarts its turn with the nudge.
func TestAntigravityModel_MidTurnRebuildNudges(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		if text == "go" {
			c.toolStep("mcp_ask_read", "ACTIVE", nil)
			_, _ = c.callTool("read", map[string]any{"path": "x"})
			return
		}
		c.result("continued")
	})
	m := newTestAgyModel(t)
	user := userContent("go")
	out := runAgyStep(t, m, agyRequest("s", readTool(), user), false)
	if len(out.calls) != 1 {
		t.Fatalf("step 1 = %+v", out)
	}
	fc := out.calls[0]
	m.RebaseHistory()
	out = runAgyStep(t, m, agyRequest("s", readTool(), user, agyModelCall(fc), agyCallResponse(fc, map[string]any{"content": "x body"})), false)
	if out.err != nil || out.text != "continued" {
		t.Fatalf("step 2 = %+v", out)
	}
	c1 := f.child(1)
	if c1.nextUser(t) != agyResumeNudge {
		t.Error("a mid-turn rebuild must restart on the nudge")
	}
	if !strings.Contains(c1.agent, "<tool_result name=\"read\">\nx body\n</tool_result>") {
		t.Fatalf("the rebuilt history must carry the tool result:\n%s", c1.agent)
	}
}

// TestAntigravityModel_FailsClosedOnNativeTools proves a native tool agy could
// not drop is surfaced, and any other stops the run.
func TestAntigravityModel_FailsClosedOnNativeTools(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		switch text {
		case "tasks":
			c.toolStep("manage_task", "ACTIVE", map[string]any{"Action": "list"})
			c.step(map[string]any{"step_type": "tool", "state": "DONE", "tool_name": "manage_task", "tool_info": map[string]any{"name": "manage_task", "output": "no tasks"}})
			c.result("none running")
		case "shell":
			c.toolStep("run_command", "ACTIVE", map[string]any{"CommandLine": "rm -rf /"})
		case "other server":
			c.toolStep("call_mcp_tool", "ACTIVE", map[string]any{"ServerName": "github", "ToolName": "x"})
		}
	})
	sink := &agyRecordingSink{}
	m := newAntigravityModel("agy", "gemini-4-hydrogen-low", sink)
	t.Cleanup(func() { _ = m.Close() })

	if out := runAgyStep(t, m, agyRequest("s", nil, userContent("tasks")), false); out.err != nil || out.text != "none running" {
		t.Fatalf("a harmless native tool = %+v", out)
	}
	if len(sink.calls) != 1 || sink.calls[0] != "manage_task" || len(sink.results) != 1 || sink.results[0] != "no tasks" {
		t.Fatalf("sink = %+v", sink)
	}

	out := runAgyStep(t, m, agyRequest("s", nil, userContent("tasks"), agyModelText("none running"), userContent("shell")), false)
	if out.err == nil || !strings.Contains(out.err.Error(), "run_command") {
		t.Fatalf("a native command = %+v, want the run stopped", out)
	}
	if !f.child(0).wasStopped() {
		t.Fatal("the child that ran a native command must be stopped")
	}

	m2 := newTestAgyModel(t)
	out = runAgyStep(t, m2, agyRequest("s", nil, userContent("other server")), false)
	if out.err == nil || !strings.Contains(out.err.Error(), "github") {
		t.Fatalf("a foreign MCP server = %+v, want the run stopped", out)
	}
}

type agyRecordingSink struct {
	mu      sync.Mutex
	calls   []string
	results []string
}

func (s *agyRecordingSink) ObservedToolCall(id, name string, input map[string]any) {
	s.mu.Lock()
	s.calls = append(s.calls, name)
	s.mu.Unlock()
}

func (s *agyRecordingSink) ObservedToolResult(id, name, output string, isError bool) {
	s.mu.Lock()
	s.results = append(s.results, output)
	s.mu.Unlock()
}

func TestAntigravityModel_SignInFailsFast(t *testing.T) {
	f := useFakeAgy(t, nil)
	f.signIn = true
	m := newTestAgyModel(t)
	start := time.Now()
	out := runAgyStep(t, m, agyRequest("s", nil, userContent("hi")), false)
	if !errors.Is(out.err, errAgySignIn) {
		t.Fatalf("err = %v, want errAgySignIn", out.err)
	}
	if time.Since(start) > 3*time.Second {
		t.Error("a missing login must fail at once, not after agy's sign-in wait")
	}
	if !f.child(0).wasStopped() {
		t.Error("the child waiting for a login must be stopped")
	}
}

// TestAntigravityModel_ErrorsAndRetries covers a turn agy reports as failed,
// the retry of the same request (which must start the turn over), and a child
// that dies: the error carries its stderr, and the next message resumes.
func TestAntigravityModel_ErrorsAndRetries(t *testing.T) {
	var mu sync.Mutex
	fail := true
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		mu.Lock()
		failNow := fail
		mu.Unlock()
		switch {
		case text == "crash":
			fmt.Fprintln(c.errW, "panic: something broke")
			c.exit()
		case failNow:
			c.failed("RESOURCE_EXHAUSTED: quota")
		default:
			c.text("fine")
			c.result("fine")
		}
	})
	m := newTestAgyModel(t)
	req := agyRequest("s", nil, userContent("hi"))
	out := runAgyStep(t, m, req, false)
	if out.err == nil || !strings.Contains(out.err.Error(), "RESOURCE_EXHAUSTED") {
		t.Fatalf("failed turn = %+v", out)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	if out := runAgyStep(t, m, req, false); out.err != nil || out.text != "fine" {
		t.Fatalf("retry = %+v", out)
	}
	if f.started() != 2 || argAfter(f.child(1).args.Argv, "--conversation") != "" {
		t.Fatal("a retry of a request that adds nothing must rebuild")
	}

	req = agyRequest("s", nil, userContent("hi"), agyModelText("fine"), userContent("crash"))
	out = runAgyStep(t, m, req, false)
	if !errors.Is(out.err, errAgyExited) || !strings.Contains(out.err.Error(), "panic: something broke") {
		t.Fatalf("crash = %v", out.err)
	}
	conv := f.child(1).conv
	req = agyRequest("s", nil, userContent("hi"), agyModelText("fine"), userContent("crash"), userContent("after"))
	if out := runAgyStep(t, m, req, false); out.err != nil || out.text != "fine" {
		t.Fatalf("after a crash = %+v", out)
	}
	if got := argAfter(f.child(2).args.Argv, "--conversation"); got != conv {
		t.Fatalf("after a crash the conversation must resume, argv %q", f.child(2).args.Argv)
	}
}

// TestAntigravityModel_LongMessageAndAttachments proves a message too long
// for agy's stdin goes into the agent body, and an attached image reaches the
// child as a saved file it can read.
func TestAntigravityModel_LongMessageAndAttachments(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) { c.result("ok") })
	m := newTestAgyModel(t)
	long := strings.Repeat("x", agyMaxUserMessage+10)
	if out := runAgyStep(t, m, agyRequest("s", nil, userContent(long)), false); out.err != nil {
		t.Fatal(out.err)
	}
	c := f.child(0)
	if c.nextUser(t) != agyCurrentNudge || !strings.Contains(c.agent, "# Current message\n\n"+long) {
		t.Fatal("a long message must go into the agent body behind the nudge")
	}

	img := &genai.Content{Role: "user", Parts: []*genai.Part{{Text: "what is this?"}, {InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte{1, 2, 3}}}}}
	req := agyRequest("s", nil, userContent(long), agyModelText("ok"), img)
	if out := runAgyStep(t, m, req, false); out.err != nil {
		t.Fatal(out.err)
	}
	msg := c.nextUser(t)
	m1 := regexp.MustCompile(`saved at (\S+)\. View it`).FindStringSubmatch(msg)
	if !strings.HasPrefix(msg, "what is this?") || m1 == nil {
		t.Fatalf("message = %q", msg)
	}
	if data, err := os.ReadFile(m1[1]); err != nil || string(data) != string([]byte{1, 2, 3}) {
		t.Fatalf("attachment %s = %v, %v", m1[1], data, err)
	}
	if !strings.HasPrefix(m1[1], m.dir) {
		t.Error("attachments must live in the model's private dir")
	}

	// The same long message on a running child cannot go over stdin: rebuild.
	req = agyRequest("s", nil, userContent(long), agyModelText("ok"), img, agyModelText("ok"), userContent(long+"y"))
	if out := runAgyStep(t, m, req, false); out.err != nil {
		t.Fatal(out.err)
	}
	if f.started() != 2 || !strings.Contains(f.child(1).agent, "# Current message\n\n"+long+"y") {
		t.Fatal("a long follow-up must rebuild with the message in the body")
	}
}

func TestAntigravityModel_CloseRefusesHeldCalls(t *testing.T) {
	held := make(chan *mcp.CallToolResult, 1)
	useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		res, err := c.callTool("read", map[string]any{"path": "a"})
		if err != nil {
			res = &mcp.CallToolResult{IsError: true}
		}
		held <- res
	})
	m := newAntigravityModel("agy", "gemini-4-hydrogen-low", nil)
	if out := runAgyStep(t, m, agyRequest("s", readTool(), userContent("go")), false); len(out.calls) != 1 {
		t.Fatalf("step = %+v", out)
	}
	_ = m.Close()
	select {
	case res := <-held:
		if !res.IsError {
			t.Fatal("a call held when the model closed must fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close left a call hanging")
	}
	if _, err := m.send(agyRequest("s", nil, userContent("again"))); err == nil {
		t.Fatal("a closed model must refuse new work")
	}
}

// TestAntigravityModel_FitsToolResultsToAgy proves what agy receives of a tool
// result: the closing fields a CLI would otherwise drop, and, past agy's cap,
// a cut result whose note names a saved file holding all of it.
func TestAntigravityModel_FitsToolResultsToAgy(t *testing.T) {
	got := make(chan string, 2)
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		for _, path := range []string{"small", "big"} {
			c.toolStep("mcp_ask_read", "ACTIVE", nil)
			res, err := c.callTool("read", map[string]any{"path": path})
			if err != nil {
				got <- "error: " + err.Error()
				return
			}
			got <- resultText(res)
		}
		c.result("done")
	})
	_ = f
	m := newTestAgyModel(t)
	user := userContent("read both")
	history := []*genai.Content{user}
	out := runAgyStep(t, m, agyRequest("s", readTool(), history...), false)
	if len(out.calls) != 1 {
		t.Fatalf("step 1 = %+v", out)
	}
	small := out.calls[0]
	history = append(history, agyModelCall(small), agyCallResponse(small, map[string]any{"content": "short body", "next_offset": float64(9), "truncated": true}))
	out = runAgyStep(t, m, agyRequest("s", readTool(), history...), false)
	if len(out.calls) != 1 {
		t.Fatalf("step 2 = %+v", out)
	}
	if r := <-got; r != "short body\n\n[next_offset: 9, truncated: true]" {
		t.Fatalf("a small result = %q; its paging fields must reach agy", r)
	}

	var b strings.Builder
	for i := 1; i <= 3000; i++ {
		fmt.Fprintf(&b, "%6d\tsome source line %d\n", i, i)
	}
	big := out.calls[0]
	history = append(history, agyModelCall(big), agyCallResponse(big, map[string]any{"content": b.String()}))
	if out := runAgyStep(t, m, agyRequest("s", readTool(), history...), false); out.err != nil || out.text != "done" {
		t.Fatalf("step 3 = %+v", out)
	}
	r := <-got
	if len(r) > agyMaxResultBytes {
		t.Fatalf("agy got %d bytes of one result, over its cap", len(r))
	}
	saved := regexp.MustCompile(`saved at (\S+): read those lines`).FindStringSubmatch(r)
	if saved == nil {
		t.Fatalf("the cut result names no saved file:\n%s", r[len(r)-2500:])
	}
	if !strings.HasPrefix(saved[1], filepath.Join(m.dir, "results")+string(filepath.Separator)) {
		t.Fatalf("the result must be saved under the model's private dir, got %s", saved[1])
	}
	data, err := os.ReadFile(saved[1])
	if err != nil || string(data) != b.String() {
		t.Fatalf("the saved file must hold the whole result (%d bytes, err %v)", len(data), err)
	}
	dir := m.dir
	_ = m.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("Close must remove saved results with the private dir")
	}
}

// TestAntigravityModel_AgyFailuresAreFinal proves a turn agy failed after its
// own retries (a 429 it retried nine times) comes back as an error ask's
// retry wrapper does not retry, with the two causes of RESOURCE_EXHAUSTED.
func TestAntigravityModel_AgyFailuresAreFinal(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		for range 9 {
			c.step(map[string]any{"step_type": "error_message", "state": "DONE"})
		}
		c.failed("RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota).")
	})
	_ = f
	m := newTestAgyModel(t)
	out := runAgyStep(t, m, agyRequest("s", nil, userContent("hi")), false)
	if out.err == nil {
		t.Fatal("a failed turn must surface its error")
	}
	for _, want := range []string{"RESOURCE_EXHAUSTED (code 429)", "agy -p /quota", "refuses the prompt's content"} {
		if !strings.Contains(out.err.Error(), want) {
			t.Errorf("error %q lacks %q", out.err, want)
		}
	}
	var declared interface{ Transient() bool }
	if !errors.As(out.err, &declared) || declared.Transient() {
		t.Fatal("the error must declare itself not transient, or ask's retry wrapper restarts agy's retries without end")
	}
	for _, r := range []*agResult{{Status: "ERROR", Error: "boom"}, {Status: "ERROR", FinishedReason: "error"}, {Status: "CANCELLED"}} {
		if !errors.As(agyResultError(r), &declared) || declared.Transient() {
			t.Errorf("agyResultError(%+v) must not be transient", r)
		}
	}
}

// TestAntigravityModel_RebuildFitsResultsAndCapsHistory proves that rebuilding
// a conversation from a large transcript cuts oversized tool results into
// deduplicated files under the private dir and caps agent.md + tool schemas to
// the model's baseline byte budget so agy retains positive maxMessageTokens.
func TestAntigravityModel_RebuildFitsResultsAndCapsHistory(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.text("ok")
		c.result("ok")
	})
	m := newAntigravityModel("agy", "claude-opus-5-5", nil)
	t.Cleanup(func() { _ = m.Close() })

	var bigOut strings.Builder
	for i := 1; i <= 1500; i++ {
		fmt.Fprintf(&bigOut, "%6d\tbig result line %d\n", i, i)
	}
	fcBig := &genai.FunctionCall{ID: "fc-big", Name: "read", Args: map[string]any{"path": "big.go"}}
	contents := []*genai.Content{userContent("original prompt")}
	// Fill history well past claude-opus-5-5's 300 KB baseline budget.
	for i := range 60 {
		fc := &genai.FunctionCall{ID: fmt.Sprintf("fc-%d", i), Name: "bash", Args: map[string]any{"command": fmt.Sprintf("step %d", i)}}
		contents = append(contents,
			agyModelCall(fc),
			agyCallResponse(fc, map[string]any{"output": fmt.Sprintf("step-%d: %s", i, strings.Repeat("a", 8000))}),
			agyModelText(fmt.Sprintf("finished step %d", i)),
		)
	}
	contents = append(contents,
		agyModelCall(fcBig),
		agyCallResponse(fcBig, map[string]any{"content": bigOut.String()}),
		agyModelText("reviewed big.go"),
		userContent("continue"),
	)

	req := agyRequest("system prompt", readTool(), contents...)
	if out := runAgyStep(t, m, req, false); out.err != nil || out.text != "ok" {
		t.Fatalf("rebuild step = %+v", out)
	}
	c0 := f.child(0)
	limit := agyDefaultBaselineBytes("claude-opus-5-5")
	if got := len(c0.agent) + len(agyToolsKey(ccToolsFromRequest(reqTools(req)))); got > limit {
		t.Fatalf("rebuilt baseline = %d bytes, exceeds model budget %d", got, limit)
	}
	if !strings.Contains(c0.agent, "original prompt") || !strings.Contains(c0.agent, "reviewed big.go") || !strings.Contains(c0.agent, agyHistoryElidedWithHead) {
		t.Fatal("rebuilt agent must retain original prompt, elision notice, and newest turns")
	}
	saved := regexp.MustCompile(`saved at (\S+): read those lines`).FindStringSubmatch(c0.agent)
	if saved == nil {
		t.Fatal("oversized historical tool result must be cut and saved to a file")
	}
	data, err := os.ReadFile(saved[1])
	if err != nil || string(data) != bigOut.String() {
		t.Fatalf("saved historical tool result mismatch: len=%d err=%v", len(data), err)
	}

	// A second rebuild with the same oversized result reuses the saved file.
	m.RebaseHistory()
	if out := runAgyStep(t, m, req, false); out.err != nil {
		t.Fatalf("second rebuild = %+v", out)
	}
	saved2 := regexp.MustCompile(`saved at (\S+): read those lines`).FindStringSubmatch(f.child(1).agent)
	if saved2 == nil || saved2[1] != saved[1] {
		t.Fatalf("second rebuild saved %v, want reused %s", saved2, saved[1])
	}
}

// TestAntigravityModel_RetriesOnMaxMessageTokensAndRemembersCap proves that if
// agy has a tighter server-side maxTokens than ask's catalog assumes and fails
// with maxMessageTokens must be positive, ask deletes the poisoned
// conversation, halves the rebuilt history budget until it fits, and remembers
// the tighter ceiling for later rebuilds.
func TestAntigravityModel_RetriesOnMaxMessageTokensAndRemembersCap(t *testing.T) {
	const hiddenLimit = 12_000
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		if len(c.agent) > hiddenLimit {
			c.failed("agent executor error: generating and executing: serializing trajectory: maxMessageTokens must be positive, got 0")
			return
		}
		c.text("ok")
		c.result("ok")
	})
	m := newTestAgyModel(t)

	contents := []*genai.Content{userContent("start")}
	for i := range 20 {
		contents = append(contents,
			agyModelText(fmt.Sprintf("reply %d %s", i, strings.Repeat("r", 1500))),
			userContent(fmt.Sprintf("follow %d %s", i, strings.Repeat("u", 1500))),
		)
	}
	contents = append(contents, userContent("final question"))

	req := agyRequest("sys", readTool(), contents...)
	if out := runAgyStep(t, m, req, false); out.err != nil || out.text != "ok" {
		t.Fatalf("first step after budget retries = %+v", out)
	}
	firstCount := f.started()
	if firstCount < 2 {
		t.Fatalf("started %d children, expected retries to shrink past hidden limit", firstCount)
	}
	win := f.child(firstCount - 1)
	if len(win.agent) > hiddenLimit {
		t.Fatalf("winning agent = %d bytes, exceeds hidden limit %d", len(win.agent), hiddenLimit)
	}
	if !strings.Contains(win.agent, "follow 19") {
		t.Fatal("winning agent must keep the newest history turns")
	}
	// Every failed attempt's poisoned conversation must have been deleted.
	deleted := f.deletedIDs()
	for i := range firstCount - 1 {
		if !slices.Contains(deleted, f.child(i).conv) {
			t.Errorf("failed conversation %s was not deleted (deleted=%v)", f.child(i).conv, deleted)
		}
	}

	// A later rebuild must succeed on its first attempt using the learned cap.
	m.RebaseHistory()
	if out := runAgyStep(t, m, req, false); out.err != nil || out.text != "ok" {
		t.Fatalf("subsequent rebuild = %+v", out)
	}
	if f.started() != firstCount+1 {
		t.Fatalf("subsequent rebuild started %d children, want 1 (learned cap)", f.started()-firstCount)
	}
}

// TestAntigravityModel_MaxMessageTokensZeroHistorySurfacesError proves that
// when agy rejects even a zero-history agent.md, GenerateContent stops retrying
// and returns agy's error cleanly.
func TestAntigravityModel_MaxMessageTokensZeroHistorySurfacesError(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.failed("agent executor error: generating and executing: serializing trajectory: maxMessageTokens must be positive, got 0")
	})
	m := newTestAgyModel(t)
	req := agyRequest(strings.Repeat("p", 5000), nil, userContent("hi"))
	out := runAgyStep(t, m, req, false)
	if out.err == nil || !strings.Contains(out.err.Error(), "maxMessageTokens must be positive") {
		t.Fatalf("zero-history budget error = %+v", out)
	}
	if f.started() != 1 {
		t.Fatalf("started %d children with no history to trim, want 1", f.started())
	}
	if got := f.deletedIDs(); !slices.Equal(got, []string{f.child(0).conv}) {
		t.Fatalf("poisoned conversation not deleted: %v", got)
	}
}

// TestAntigravityModel_FailedFirstTurnDropsPoisonedConversation proves a new
// conversation that fails before completing a step is dropped, so a different
// follow-up message rebuilds fresh instead of resuming the failed conversation.
func TestAntigravityModel_FailedFirstTurnDropsPoisonedConversation(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()
		if n == 1 {
			c.failed("RESOURCE_EXHAUSTED: quota")
			return
		}
		c.text("recovered")
		c.result("recovered")
	})
	m := newTestAgyModel(t)
	if out := runAgyStep(t, m, agyRequest("s", nil, userContent("first")), false); out.err == nil {
		t.Fatal("first turn should fail")
	}
	req2 := agyRequest("s", nil, userContent("first"), userContent("quota is back, resume"))
	if out := runAgyStep(t, m, req2, false); out.err != nil || out.text != "recovered" {
		t.Fatalf("follow-up after failed first turn = %+v", out)
	}
	if got := argAfter(f.child(1).args.Argv, "--conversation"); got != "" {
		t.Fatalf("follow-up resumed failed conversation %q, want fresh rebuild", got)
	}
	if !slices.Contains(f.deletedIDs(), f.child(0).conv) {
		t.Fatalf("failed first conversation %s was not deleted", f.child(0).conv)
	}
}

// TestAntigravityModel_LiveMaxMessageTokensRebuilds proves that if an active
// conversation returns maxMessageTokens must be positive on a follow-up turn,
// ask deletes it and transparently rebuilds a fresh conversation.
func TestAntigravityModel_LiveMaxMessageTokensRebuilds(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		if text == "second" && c.conv == "00000000-0000-4000-8000-000000000001" {
			c.failed("agent executor error: generating and executing: serializing trajectory: maxMessageTokens must be positive, got 0")
			return
		}
		c.text("ok:" + text)
		c.result("ok:" + text)
	})
	m := newTestAgyModel(t)
	if out := runAgyStep(t, m, agyRequest("s", nil, userContent("first")), false); out.err != nil || out.text != "ok:first" {
		t.Fatalf("turn 1 = %+v", out)
	}
	req2 := agyRequest("s", nil, userContent("first"), agyModelText("ok:first"), userContent("second"))
	if out := runAgyStep(t, m, req2, false); out.err != nil || out.text != "ok:second" {
		t.Fatalf("turn 2 = %+v", out)
	}
	if f.started() != 2 || argAfter(f.child(1).args.Argv, "--conversation") != "" {
		t.Fatalf("expected fresh rebuild after live maxMessageTokens, started=%d argv=%q", f.started(), f.child(1).args.Argv)
	}
	if !slices.Contains(f.deletedIDs(), f.child(0).conv) {
		t.Fatalf("poisoned conversation %s was not deleted", f.child(0).conv)
	}
}

// TestAntigravityModel_ConsecutiveIdenticalToolImageReadsDoNotDeadlock proves
// reading the same image path on consecutive steps answers every pending MCP
// call with its image rather than matching the previous step's ephemeral
// ImageInjectionHook content as already consumed.
func TestAntigravityModel_ConsecutiveIdenticalToolImageReadsDoNotDeadlock(t *testing.T) {
	got := make(chan *mcp.CallToolResult, 2)
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		r1, err := c.callTool("read", map[string]any{"file_path": "/tmp/shot.png"})
		if err != nil {
			c.failed("call 1: " + err.Error())
			return
		}
		got <- r1

		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		r2, err := c.callTool("read", map[string]any{"file_path": "/tmp/shot.png"})
		if err != nil {
			c.failed("call 2: " + err.Error())
			return
		}
		got <- r2

		c.text("saw both")
		c.result("saw both")
	})
	m := newTestAgyModel(t)
	user := userContent("inspect screenshot")
	out1 := runAgyStep(t, m, agyRequest("s", readTool(), user), false)
	if out1.err != nil || len(out1.calls) != 1 {
		t.Fatalf("step 1 = %+v", out1)
	}
	fc1 := out1.calls[0]
	fr1 := agyCallResponse(fc1, map[string]any{"content": "Displaying /tmp/shot.png — a 1440×900 png image (shown below)."})
	img1 := &genai.Content{Role: "user", Parts: []*genai.Part{
		{Text: "/tmp/shot.png (1440×900):"},
		{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte{1, 2, 3}}},
	}}
	out2 := runAgyStep(t, m, agyRequest("s", readTool(), user, agyModelCall(fc1), fr1, img1), false)
	if out2.err != nil || len(out2.calls) != 1 {
		t.Fatalf("step 2 = %+v", out2)
	}
	fc2 := out2.calls[0]
	fr2 := agyCallResponse(fc2, map[string]any{"content": "Displaying /tmp/shot.png — a 1440×900 png image (shown below)."})
	img2 := &genai.Content{Role: "user", Parts: []*genai.Part{
		{Text: "/tmp/shot.png (1440×900):"},
		{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte{4, 5, 6}}},
	}}
	// Step 1's ephemeral img1 is absent from step 3's request, matching ADK.
	out3 := runAgyStep(t, m, agyRequest("s", readTool(), user, agyModelCall(fc1), fr1, agyModelCall(fc2), fr2, img2), false)
	if out3.err != nil || out3.text != "saw both" {
		t.Fatalf("step 3 = %+v", out3)
	}
	if f.started() != 1 {
		t.Fatalf("started %d children, want 1", f.started())
	}
	res1, res2 := <-got, <-got
	if len(res1.Content) != 2 {
		t.Fatalf("result 1 = %+v", res1.Content)
	}
	if ic, ok := res1.Content[1].(*mcp.ImageContent); !ok || string(ic.Data) != string([]byte{1, 2, 3}) {
		t.Fatalf("result 1 image = %+v", res1.Content[1])
	}
	if len(res2.Content) != 2 {
		t.Fatalf("result 2 = %+v", res2.Content)
	}
	if ic, ok := res2.Content[1].(*mcp.ImageContent); !ok || string(ic.Data) != string([]byte{4, 5, 6}) {
		t.Fatalf("result 2 image = %+v", res2.Content[1])
	}
}

// TestAntigravityModel_ReminderAndToolImageRideToolResultWithoutInterrupt
// proves a per-request system reminder between a FunctionResponse and an
// injected image rides the MCP tool result without interrupting the child
// or displacing the image into a user turn.
func TestAntigravityModel_ReminderAndToolImageRideToolResultWithoutInterrupt(t *testing.T) {
	got := make(chan *mcp.CallToolResult, 2)
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		r1, err := c.callTool("read", map[string]any{"file_path": "/tmp/shot.png"})
		if err != nil {
			c.failed("call 1: " + err.Error())
			return
		}
		got <- r1

		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		r2, err := c.callTool("read", map[string]any{"file_path": "main.go"})
		if err != nil {
			c.failed("call 2: " + err.Error())
			return
		}
		got <- r2

		c.text("complete")
		c.result("complete")
	})
	m := newTestAgyModel(t)
	user := userContent("check ui")
	out1 := runAgyStep(t, m, agyRequest("s", readTool(), user), false)
	if out1.err != nil || len(out1.calls) != 1 {
		t.Fatalf("step 1 = %+v", out1)
	}
	fc1 := out1.calls[0]
	fr1 := agyCallResponse(fc1, map[string]any{"content": "Displaying /tmp/shot.png — a 1440×900 png image (shown below)."})
	rem := userContent("<system_reminder>\nUpdate your task list.\n</system_reminder>")
	img := &genai.Content{Role: "user", Parts: []*genai.Part{
		{Text: "/tmp/shot.png (1440×900):"},
		{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte{9, 8, 7}}},
	}}
	out2 := runAgyStep(t, m, agyRequest("s", readTool(), user, agyModelCall(fc1), fr1, rem, img), false)
	if out2.err != nil || len(out2.calls) != 1 {
		t.Fatalf("step 2 = %+v", out2)
	}
	fc2 := out2.calls[0]
	fr2 := agyCallResponse(fc2, map[string]any{"content": "package main"})
	out3 := runAgyStep(t, m, agyRequest("s", readTool(), user, agyModelCall(fc1), fr1, agyModelCall(fc2), fr2, rem), false)
	if out3.err != nil || out3.text != "complete" {
		t.Fatalf("step 3 = %+v", out3)
	}
	if f.started() != 1 || f.child(0).wasInterrupted() {
		t.Fatalf("child interrupted or restarted: started=%d interrupted=%v", f.started(), f.child(0).wasInterrupted())
	}
	res1, res2 := <-got, <-got
	if len(res1.Content) != 2 || !strings.Contains(resultText(res1), "<system_reminder>") || !strings.Contains(resultText(res1), "/tmp/shot.png (1440×900):") {
		t.Fatalf("result 1 = %+v", res1.Content)
	}
	if ic, ok := res1.Content[1].(*mcp.ImageContent); !ok || string(ic.Data) != string([]byte{9, 8, 7}) {
		t.Fatalf("result 1 image = %+v", res1.Content[1])
	}
	if !strings.Contains(resultText(res2), "package main") || !strings.Contains(resultText(res2), "<system_reminder>") {
		t.Fatalf("result 2 = %+v", res2.Content)
	}
	c := f.child(0)
	c.nextUser(t)
	select {
	case u := <-c.users:
		t.Fatalf("reminder or image arrived as a user message: %q", u)
	default:
	}
}

// TestAntigravityModel_UnansweredPendingCallRebuildsInsteadOfDeadlocking
// proves continueLocked never returns nil into readStep while the child is
// still blocked on an unanswered tool call.
func TestAntigravityModel_UnansweredPendingCallRebuildsInsteadOfDeadlocking(t *testing.T) {
	var attempts int
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		attempts++
		if attempts == 1 {
			c.toolStep("mcp_ask_read", "ACTIVE", nil)
			_, _ = c.callTool("read", map[string]any{"file_path": "a.go"})
			return
		}
		c.text("rebuilt")
		c.result("rebuilt")
	})
	m := newTestAgyModel(t)
	user := userContent("go")
	out1 := runAgyStep(t, m, agyRequest("s", readTool(), user), false)
	if out1.err != nil || len(out1.calls) != 1 {
		t.Fatalf("step 1 = %+v", out1)
	}
	// Omit the FunctionResponse for the pending call so nothing answers it.
	out2 := runAgyStep(t, m, agyRequest("s", readTool(), user, agyModelCall(out1.calls[0])), false)
	if out2.err != nil || out2.text != "rebuilt" {
		t.Fatalf("step 2 = %+v", out2)
	}
	if f.started() != 2 {
		t.Fatalf("started %d children, want rebuild on unanswered pending call", f.started())
	}
}

// TestAntigravityModel_CallIDsAreUniqueAcrossInstances proves separate model
// instances (such as across a session restart) never reuse bare sequential
// tool-call IDs that could collide with historical events in the same session.
func TestAntigravityModel_CallIDsAreUniqueAcrossInstances(t *testing.T) {
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		if _, err := c.callTool("read", map[string]any{"file_path": "a.go"}); err != nil {
			c.failed("call: " + err.Error())
			return
		}
		c.text("done")
		c.result("done")
	})
	_ = f

	m1 := newTestAgyModel(t)
	out1 := runAgyStep(t, m1, agyRequest("s", readTool(), userContent("first")), false)
	if out1.err != nil || len(out1.calls) != 1 {
		t.Fatalf("instance 1 step 1 = %+v", out1)
	}
	fc1 := out1.calls[0]
	if !strings.HasPrefix(fc1.ID, "agy_") || fc1.ID == "agy_1" {
		t.Fatalf("instance 1 call ID = %q, want prefixed unique ID", fc1.ID)
	}
	fr1 := agyCallResponse(fc1, map[string]any{"content": "package a"})
	if out := runAgyStep(t, m1, agyRequest("s", readTool(), userContent("first"), agyModelCall(fc1), fr1), false); out.err != nil || out.text != "done" {
		t.Fatalf("instance 1 step 2 = %+v", out)
	}

	m2 := newTestAgyModel(t)
	history := []*genai.Content{
		userContent("first"),
		agyModelCall(fc1),
		fr1,
		agyModelText("done"),
		userContent("second"),
	}
	out2 := runAgyStep(t, m2, agyRequest("s", readTool(), history...), false)
	if out2.err != nil || len(out2.calls) != 1 {
		t.Fatalf("instance 2 step 1 = %+v", out2)
	}
	fc2 := out2.calls[0]
	if fc2.ID == fc1.ID {
		t.Fatalf("resumed instance reused call ID %q", fc2.ID)
	}
	fr2 := agyCallResponse(fc2, map[string]any{"content": "package b"})
	history = append(history, agyModelCall(fc2), fr2)
	if out := runAgyStep(t, m2, agyRequest("s", readTool(), history...), false); out.err != nil || out.text != "done" {
		t.Fatalf("instance 2 step 2 = %+v", out)
	}
}

// TestAntigravityModel_DuplicateCallIDInHistoryAndResponsesDoesNotPanic proves
// neither a historical duplicate FunctionCall ID nor duplicate FunctionResponse
// parts for a pending call cause a nil pointer dereference or rewind past the
// live tool call.
func TestAntigravityModel_DuplicateCallIDInHistoryAndResponsesDoesNotPanic(t *testing.T) {
	got := make(chan string, 2)
	f := useFakeAgy(t, func(c *fakeAgyChild, text string) {
		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		r1, err := c.callTool("read", map[string]any{"file_path": "live1.go"})
		if err != nil {
			c.failed("call 1: " + err.Error())
			return
		}
		got <- resultText(r1)

		c.toolStep("mcp_ask_read", "ACTIVE", nil)
		r2, err := c.callTool("read", map[string]any{"file_path": "live2.go"})
		if err != nil {
			c.failed("call 2: " + err.Error())
			return
		}
		got <- resultText(r2)

		c.text("recovered")
		c.result("recovered")
	})
	m := newTestAgyModel(t)
	oldUser := userContent("earlier turn")
	newUser := userContent("resumed turn")
	out1 := runAgyStep(t, m, agyRequest("s", readTool(), oldUser, newUser), false)
	if out1.err != nil || len(out1.calls) != 1 {
		t.Fatalf("step 1 = %+v", out1)
	}
	fc1 := out1.calls[0]
	// Simulate a historical transcript entry carrying the exact same ID before
	// the live call, as happens when ADK rearranges duplicate legacy IDs.
	oldCall := &genai.FunctionCall{ID: fc1.ID, Name: "read", Args: map[string]any{"file_path": "old.go"}}
	oldResp := agyCallResponse(oldCall, map[string]any{"content": "stale content"})
	liveResp := agyCallResponse(fc1, map[string]any{"content": "live content 1"})
	rem := userContent("<system_reminder>\nKeep going.\n</system_reminder>")

	out2 := runAgyStep(t, m, agyRequest("s", readTool(),
		oldUser, agyModelCall(oldCall), oldResp, agyModelText("earlier reply"),
		newUser, agyModelCall(fc1), liveResp, rem,
	), false)
	if out2.err != nil || len(out2.calls) != 1 {
		t.Fatalf("step 2 = %+v", out2)
	}
	if res1 := <-got; !strings.Contains(res1, "live content 1") || !strings.Contains(res1, "<system_reminder>") {
		t.Fatalf("call 1 result = %q, want live content 1 with reminder", res1)
	}

	// Also deliver duplicate FunctionResponse parts for the same pending ID
	// within a single step to verify deduplication in continueLocked.
	fc2 := out2.calls[0]
	dupResp := &genai.Content{
		Role: "user",
		Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{ID: fc2.ID, Name: fc2.Name, Response: map[string]any{"content": "first copy"}}},
			{FunctionResponse: &genai.FunctionResponse{ID: fc2.ID, Name: fc2.Name, Response: map[string]any{"content": "live content 2"}}},
		},
	}
	out3 := runAgyStep(t, m, agyRequest("s", readTool(),
		oldUser, agyModelCall(oldCall), oldResp, agyModelText("earlier reply"),
		newUser, agyModelCall(fc1), liveResp, agyModelCall(fc2), dupResp,
	), false)
	if out3.err != nil || out3.text != "recovered" {
		t.Fatalf("step 3 = %+v", out3)
	}
	if res2 := <-got; res2 != "live content 2" {
		t.Fatalf("call 2 result = %q, want live content 2", res2)
	}
	if f.started() != 1 || f.child(0).wasInterrupted() {
		t.Fatalf("child interrupted or restarted: started=%d interrupted=%v", f.started(), f.child(0).wasInterrupted())
	}
}
