package providers

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/genai"
)

// agyMCP is the MCP server ask runs for one Antigravity model: Streamable
// HTTP on a loopback port, every request authorized by a bearer token only
// ask and its agy child know (agy keeps the agent's headers in its 0600
// conversation store, never in its logs). agy's MCP client speaks stdio or
// HTTP and nothing in-band, so this is how ask's tools reach it without a
// helper process.
//
// A tools/call is held open: its handler hands the call to the model, which
// yields it to ADK as a FunctionCall, and returns the result ADK sends back
// on the next GenerateContent. agy waits on the call the whole time — the
// lock-step the Claude Code provider runs over its control channel.
type agyMCP struct {
	server  *mcp.Server
	httpSrv *http.Server
	url     string
	token   string
	prefix  string

	calls     chan *agyCall
	closed    chan struct{}
	closeOnce sync.Once
	seq       atomic.Int64

	mu    sync.Mutex
	tools map[string]bool
}

// agyCall is one tools/call agy is blocked on.
type agyCall struct {
	id    string
	name  string
	args  map[string]any
	reply chan agyCallResult
}

// agyCallResult is what ask answers a held call with.
type agyCallResult struct {
	text   string
	isErr  bool
	images []*genai.Blob
}

func newAgyMCP() (*agyMCP, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("antigravity: listen for the MCP server: %w", err)
	}
	s := &agyMCP{
		token:  rand.Text() + rand.Text(),
		prefix: rand.Text()[:12],
		calls:  make(chan *agyCall, 16),
		closed: make(chan struct{}),
		tools:  map[string]bool{},
		url:    "http://" + l.Addr().String() + "/mcp",
	}
	s.server = mcp.NewServer(&mcp.Implementation{Name: "ask", Version: "1"}, nil)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.server }, &mcp.StreamableHTTPOptions{JSONResponse: true})
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.authorize(handler))
	s.httpSrv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.httpSrv.Serve(l) }()
	return s, nil
}

// authorize admits a request only with the bearer token, and never one a
// browser sent (any Origin header): the port is reachable by every local
// process, the token only by ask and its child.
func (s *agyMCP) authorize(next http.Handler) http.Handler {
	want := []byte("Bearer " + s.token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setTools makes tools the server's tool set.
func (s *agyMCP) setTools(tools []ccTool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := make(map[string]bool, len(tools))
	for _, t := range tools {
		keep[t.Name] = true
		schema := t.InputSchema
		if schema == nil {
			schema = map[string]any{}
		}
		if schema["type"] != "object" {
			schema = cloneSchema(schema)
			schema["type"] = "object"
		}
		tool := &mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: schema}
		if ro, _ := t.Annotations["readOnlyHint"].(bool); ro {
			tool.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
		}
		s.server.AddTool(tool, s.handler(t.Name))
	}
	var gone []string
	for n := range s.tools {
		if !keep[n] {
			gone = append(gone, n)
		}
	}
	if len(gone) > 0 {
		s.server.RemoveTools(gone...)
	}
	s.tools = keep
}

func cloneSchema(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

var errAgyMCPClosed = errors.New("antigravity: the session's MCP server is closed")

func (s *agyMCP) handler(name string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := map[string]any{}
		if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return agyErrorResult("invalid arguments: " + err.Error()), nil
			}
			if args == nil {
				args = map[string]any{}
			}
		}
		call := &agyCall{
			id:    fmt.Sprintf("agy_%s_%d", s.prefix, s.seq.Add(1)),
			name:  name,
			args:  args,
			reply: make(chan agyCallResult, 1),
		}
		select {
		case s.calls <- call:
		case <-ctx.Done():
			return agyErrorResult("cancelled"), nil
		case <-s.closed:
			return agyErrorResult(errAgyMCPClosed.Error()), nil
		}
		select {
		case r := <-call.reply:
			return agyToolResult(r), nil
		case <-ctx.Done():
			return agyErrorResult("cancelled"), nil
		case <-s.closed:
			return agyErrorResult(errAgyMCPClosed.Error()), nil
		}
	}
}

func agyToolResult(r agyCallResult) *mcp.CallToolResult {
	text := r.text
	if text == "" && len(r.images) == 0 {
		text = "(no output)"
	}
	var content []mcp.Content
	if text != "" {
		content = append(content, &mcp.TextContent{Text: text})
	}
	for _, img := range r.images {
		if img == nil || len(img.Data) == 0 {
			continue
		}
		content = append(content, &mcp.ImageContent{Data: img.Data, MIMEType: img.MIMEType})
	}
	return &mcp.CallToolResult{Content: content, IsError: r.isErr}
}

func agyErrorResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: true}
}

// refuseQueued answers every call still waiting in the queue — the calls of
// a child that was stopped before the model read them.
func (s *agyMCP) refuseQueued(text string) {
	for {
		select {
		case c := <-s.calls:
			c.reply <- agyCallResult{text: text, isErr: true}
		default:
			return
		}
	}
}

func (s *agyMCP) close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		_ = s.httpSrv.Close()
	})
}
