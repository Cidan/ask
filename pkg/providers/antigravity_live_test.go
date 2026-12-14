package providers

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cidan/ask/internal/testhome"
	"github.com/Cidan/ask/pkg/config"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// The live tests drive a real `agy` signed in as the developer. They are
// opt-in (ASK_AGY_LIVE=1) because they start the CLI and spend real quota;
// every other test uses the scripted fake.
//
//	ASK_AGY_LIVE=1 go test ./pkg/providers/ -run AntigravityLive -v

const agyLiveModel = "gemini-4-hydrogen"

func agyLive(t *testing.T) {
	t.Helper()
	if os.Getenv("ASK_AGY_LIVE") != "1" {
		t.Skip("set ASK_AGY_LIVE=1 to run the live agy tests")
	}
	testhome.UseRealHome(t)
	if _, err := exec.LookPath("agy"); err != nil {
		t.Skip("agy is not on PATH")
	}
}

func agyLiveStep(t *testing.T, ctx context.Context, m *antigravityModel, req *model.LLMRequest) (string, []*genai.FunctionCall, *model.LLMResponse) {
	t.Helper()
	var text string
	var calls []*genai.FunctionCall
	var last *model.LLMResponse
	for resp, err := range m.GenerateContent(ctx, req, true) {
		if err != nil {
			t.Fatalf("GenerateContent: %v", err)
		}
		if resp == nil || resp.Content == nil || resp.Partial {
			continue
		}
		last = resp
		for _, p := range resp.Content.Parts {
			switch {
			case p.FunctionCall != nil:
				calls = append(calls, p.FunctionCall)
			case p.Text != "":
				text += p.Text
			}
		}
	}
	return text, calls, last
}

// agyLiveRequest is a request at effort, the way a session builds one.
func agyLiveRequest(sys string, tools []*genai.Tool, effort string, contents ...*genai.Content) *model.LLMRequest {
	req := agyRequest(sys, tools, contents...)
	cfg, _ := Antigravity{}.CallOptions(agyLiveModel, effort)
	req.Config.ThinkingConfig = cfg.ThinkingConfig
	return req
}

// TestAntigravityLive_Session runs one model through what a tab does: a tool
// turn in lock-step, a follow-up on the same child, an interrupt mid-tool
// with the next message resuming the conversation, an effort change that
// resumes it at the new effort, a compaction rebuild that carries the
// history, a tool-rendered image, and Close deleting every conversation its
// children saved.
func TestAntigravityLive_Session(t *testing.T) {
	agyLive(t)
	m := newAntigravityModel("agy", agyLiveModel, nil)
	t.Cleanup(func() { _ = m.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	tools := []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{
		{
			Name:        "lookup_code",
			Description: "Returns the secret code for a name.",
			ParametersJsonSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
				"required":   []any{"name"},
			},
		},
		{
			Name:                 "show_picture",
			Description:          "Shows a picture. Its result is an image.",
			ParametersJsonSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}}}
	sys := "You are a terse test agent. Use your tools exactly as asked and answer in one short sentence."
	effort := "low"

	history := []*genai.Content{userContent("Look up the secret code for Ada with lookup_code, then tell me the code.")}
	_, calls, resp := agyLiveStep(t, ctx, m, agyLiveRequest(sys, tools, effort, history...))
	if len(calls) != 1 || calls[0].Name != "lookup_code" {
		t.Fatalf("turn 1 calls = %+v", calls)
	}
	if u, ok := UsageOf(resp); !ok || u.ContextTokens == 0 {
		t.Errorf("turn 1 usage = %+v, %v", u, ok)
	}
	history = append(history, &genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: calls[0]}}},
		&genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: calls[0].ID, Name: calls[0].Name, Response: map[string]any{"content": "The code for Ada is PELICAN-7."}}}}})
	text, calls, _ := agyLiveStep(t, ctx, m, agyLiveRequest(sys, tools, effort, history...))
	if len(calls) != 0 || !strings.Contains(text, "PELICAN") {
		t.Fatalf("turn 1 final = %q, %+v", text, calls)
	}
	firstConv := m.conversation
	t.Logf("turn 1: %q (conversation %s)", text, firstConv)

	history = append(history, agyModelText(text), userContent("Look up the code for Grace with lookup_code."))
	_, calls, _ = agyLiveStep(t, ctx, m, agyLiveRequest(sys, tools, effort, history...))
	if len(calls) != 1 {
		t.Fatalf("turn 2 calls = %+v", calls)
	}
	m.CloseTurn()
	if m.conn != nil {
		t.Fatal("CloseTurn left the child running mid-tool")
	}
	history = append(history, &genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: calls[0]}}},
		userContent("Never mind Grace. What was Ada's code? Answer without tools."))
	text, _, _ = agyLiveStep(t, ctx, m, agyLiveRequest(sys, tools, effort, history...))
	if !strings.Contains(text, "PELICAN") || m.conversation != firstConv {
		t.Fatalf("after the interrupt: %q in %s, want the resumed conversation %s", text, m.conversation, firstConv)
	}
	t.Logf("resumed: %q", text)

	effort = "high"
	history = append(history, agyModelText(text), userContent("Repeat Ada's code once more, without tools."))
	text, _, _ = agyLiveStep(t, ctx, m, agyLiveRequest(sys, tools, effort, history...))
	if !strings.Contains(text, "PELICAN") || m.conversation != firstConv || m.childEffort != "high" {
		t.Fatalf("after an effort change: %q in %s at %q, want %s at high", text, m.conversation, m.childEffort, firstConv)
	}
	t.Logf("at high effort: %q", text)
	effort = "low"

	m.RebaseHistory()
	history = append(history, agyModelText(text), userContent("Call show_picture and tell me the dominant color of the image it returns, in one word."))
	_, calls, _ = agyLiveStep(t, ctx, m, agyLiveRequest(sys, tools, effort, history...))
	if len(calls) != 1 || calls[0].Name != "show_picture" {
		t.Fatalf("rebuilt turn calls = %+v", calls)
	}
	if m.conversation == firstConv {
		t.Fatal("a rebase must start a new conversation")
	}
	pic := agyLiveRedPNG(t)
	history = append(history, &genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: calls[0]}}},
		&genai.Content{Role: "user", Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: calls[0].ID, Name: calls[0].Name, Response: map[string]any{"content": "rendered"}}}}},
		&genai.Content{Role: "user", Parts: []*genai.Part{{InlineData: &genai.Blob{MIMEType: "image/png", Data: pic}}}})
	text, _, _ = agyLiveStep(t, ctx, m, agyLiveRequest(sys, tools, effort, history...))
	if !strings.Contains(strings.ToLower(text), "red") {
		t.Fatalf("image turn = %q, want red", text)
	}
	t.Logf("image: %q", text)

	created := append([]string(nil), m.created...)
	_ = m.Close()
	home, _ := os.UserHomeDir()
	for _, id := range created {
		for _, p := range []string{
			filepath.Join(home, ".gemini", "antigravity-cli", "conversations", id+".db"),
			filepath.Join(home, ".gemini", "antigravity-cli", "conversations", id+".pb"),
			filepath.Join(home, ".gemini", "antigravity-cli", "brain", id),
		} {
			if _, err := os.Stat(p); err == nil {
				t.Errorf("Close left %s", p)
			}
		}
	}
}

func TestAntigravityLive_ListModels(t *testing.T) {
	agyLive(t)
	ids, err := Antigravity{}.ListModels(context.Background(), config.ProviderConfig{})
	if err != nil || len(ids) == 0 {
		t.Fatalf("ListModels = %v, %v", ids, err)
	}
	t.Logf("%d models: %v", len(ids), ids)
}

func TestAntigravityLive_PlanUsage(t *testing.T) {
	agyLive(t)
	resetAntigravityUsageCache()
	t.Cleanup(resetAntigravityUsageCache)
	err := Antigravity{}.RefreshPlanUsage(context.Background(), config.ProviderConfig{})
	if err != nil {
		t.Fatalf("RefreshPlanUsage: %v", err)
	}
	u, ok := CachedPlanUsage(AntigravityProviderID)
	if !ok || len(u.Groups) == 0 {
		t.Fatalf("CachedPlanUsage = %+v, %v; want populated groups", u, ok)
	}
	for _, g := range u.Groups {
		t.Logf("group kind=%q name=%q buckets=%+v", g.Kind, g.Name, g.Buckets)
	}
}

// agyLiveRedPNG is a 32x32 solid red PNG.
func agyLiveRedPNG(t *testing.T) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			img.Set(x, y, color.RGBA{R: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
