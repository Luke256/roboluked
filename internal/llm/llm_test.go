package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGeminiClientRequestAndToolCallParsing(t *testing.T) {
	var gotURL string
	var gotAPIKey string
	var gotBody geminiRequest

	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotURL = r.URL.String()
			gotAPIKey = r.Header.Get("x-goog-api-key")
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(b, &gotBody); err != nil {
				return nil, err
			}
			respJSON := `{
				"candidates": [{
					"content": {
						"role": "model",
						"parts": [
							{"text": "internal reasoning", "thought": true},
							{"functionCall": {"name": "list_jobs", "args": {"only_active": true}}}
						]
					}
				}],
				"usageMetadata": {
					"promptTokenCount": 120,
					"candidatesTokenCount": 35,
					"thoughtsTokenCount": 18,
					"cachedContentTokenCount": 40,
					"totalTokenCount": 173
				}
			}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewBufferString(respJSON)),
			}, nil
		}),
	}

	client, err := NewGeminiClient("secret-key-123", "", WithHTTPClient(hc))
	if err != nil {
		t.Fatalf("NewGeminiClient: %v", err)
	}

	resp, err := client.Generate(context.Background(), GenerateRequest{
		SystemPrompt: "You are a helpful companion.",
		Messages: []Message{
			{Role: RoleUser, Text: "ジョブ一覧見せて"},
			{Role: RoleTool, ToolResults: []ToolResult{{Name: "ping", Content: map[string]any{"ok": true}}}},
		},
		Tools: []ToolDef{
			{Name: "list_jobs", Description: "List jobs"},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if !strings.HasSuffix(gotURL, "/v1beta/models/gemini-2.5-flash:generateContent") {
		t.Errorf("unexpected endpoint URL: %s", gotURL)
	}
	if strings.Contains(gotURL, "secret-key-123") {
		t.Errorf("API key must not be embedded in URL: %s", gotURL)
	}
	if gotAPIKey != "secret-key-123" {
		t.Errorf("x-goog-api-key = %q, want secret-key-123", gotAPIKey)
	}
	if gotBody.SystemInstruction == nil || len(gotBody.Tools) != 1 {
		t.Errorf("unexpected gemini request payload: %+v", gotBody)
	}
	if len(gotBody.Contents) != 2 || gotBody.Contents[1].Role != "user" {
		t.Errorf("tool response mapping mismatch: %+v", gotBody.Contents)
	}
	var toolPart geminiPart
	if err := json.Unmarshal(gotBody.Contents[1].Parts[0], &toolPart); err != nil || toolPart.FunctionResponse == nil {
		t.Errorf("expected functionResponse part, got %s (err=%v)", string(gotBody.Contents[1].Parts[0]), err)
	}
	if resp.Text != "" {
		t.Errorf("thought text should be ignored in Text, got %q", resp.Text)
	}
	if resp.Thoughts != "internal reasoning" {
		t.Errorf("Thoughts = %q, want %q", resp.Thoughts, "internal reasoning")
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 120 || resp.Usage.OutputTokens != 35 || resp.Usage.ThoughtTokens != 18 || resp.Usage.CachedTokens != 40 || resp.Usage.TotalTokens != 173 {
		t.Errorf("unexpected Usage: %+v", resp.Usage)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "list_jobs" || resp.ToolCalls[0].Args["only_active"] != true {
		t.Errorf("unexpected ToolCalls: %+v", resp.ToolCalls)
	}
}

func TestNewClientRejectsUnsupportedProvider(t *testing.T) {
	for _, provider := range []string{"", "openai_compatible", "anthropic"} {
		if _, err := NewClient(provider, "key-123", "model-x"); !errors.Is(err, ErrUnsupportedProvider) {
			t.Errorf("NewClient(%q) err = %v, want ErrUnsupportedProvider", provider, err)
		}
	}
	if _, err := NewClient("gemini", "key-123", "gemini-2.5-flash"); err != nil {
		t.Errorf("NewClient(gemini) unexpected error: %v", err)
	}
}

func TestGeminiClientPreservesThoughtSignatureRoundTrip(t *testing.T) {
	var turn2Body []byte
	callNum := 0

	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			callNum++
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if callNum == 1 {
				respJSON := `{
					"candidates": [{
						"content": {
							"role": "model",
							"parts": [
								{"text": "thinking...", "thought": true, "thoughtSignature": "sig_thought_0"},
								{"functionCall": {"name": "list_jobs", "args": {}}, "thoughtSignature": "sig_fc_abc123"}
							]
						}
					}]
				}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(respJSON)),
				}, nil
			}
			turn2Body = body
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewBufferString(`{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]}}]}`)),
			}, nil
		}),
	}

	client, err := NewGeminiClient("secret-key", "gemini-2.5-flash", WithHTTPClient(hc))
	if err != nil {
		t.Fatalf("NewGeminiClient: %v", err)
	}

	resp1, err := client.Generate(context.Background(), GenerateRequest{
		Messages: []Message{{Role: RoleUser, Text: "list jobs"}},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if len(resp1.ToolCalls) != 1 || resp1.ToolCalls[0].ThoughtSignature != "sig_fc_abc123" {
		t.Fatalf("turn 1 ToolCalls = %+v, want ThoughtSignature sig_fc_abc123", resp1.ToolCalls)
	}
	if len(resp1.ProviderParts) != 2 {
		t.Fatalf("ProviderParts len = %d, want 2", len(resp1.ProviderParts))
	}

	// Send turn 2 replaying the model message with ProviderParts + tool response.
	_, err = client.Generate(context.Background(), GenerateRequest{
		Messages: []Message{
			{Role: RoleUser, Text: "list jobs"},
			{Role: RoleModel, Text: resp1.Text, ToolCalls: resp1.ToolCalls, ProviderParts: resp1.ProviderParts},
			{Role: RoleTool, ToolResults: []ToolResult{{Name: "list_jobs", Content: map[string]any{"jobs": []any{}}}}},
		},
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	sent := string(turn2Body)
	if !strings.Contains(sent, `"thoughtSignature":"sig_fc_abc123"`) || !strings.Contains(sent, `"thoughtSignature":"sig_thought_0"`) {
		t.Fatalf("turn 2 request lost thoughtSignature: %s", sent)
	}
}

type stubClient struct {
	calls atomic.Int32
}

func (s *stubClient) Generate(_ context.Context, _ GenerateRequest) (GenerateResponse, error) {
	s.calls.Add(1)
	return GenerateResponse{Text: "ok"}, nil
}

func TestRateLimitedClientDailyCircuitBreaker(t *testing.T) {
	jst, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	var mu sync.Mutex
	cur := time.Date(2026, 12, 4, 23, 50, 0, 0, jst)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}

	inner := &stubClient{}
	rl := NewRateLimitedClient(inner, 2, jst, now)
	ctx := context.Background()

	if _, err := rl.Generate(ctx, GenerateRequest{}); err != nil {
		t.Fatalf("call 1: %v", err)
	}
	if _, err := rl.Generate(ctx, GenerateRequest{}); err != nil {
		t.Fatalf("call 2: %v", err)
	}
	if _, err := rl.Generate(ctx, GenerateRequest{}); !errors.Is(err, ErrDailyCallLimitExceeded) {
		t.Fatalf("call 3 err = %v, want ErrDailyCallLimitExceeded", err)
	}
	if inner.calls.Load() != 2 {
		t.Fatalf("inner calls = %d, want 2 (blocked call must not reach provider)", inner.calls.Load())
	}

	// Cross midnight in Asia/Tokyo -> daily counter resets.
	mu.Lock()
	cur = time.Date(2026, 12, 5, 0, 1, 0, 0, jst)
	mu.Unlock()

	if _, err := rl.Generate(ctx, GenerateRequest{}); err != nil {
		t.Fatalf("next-day call err = %v", err)
	}
	if rl.DailyCount() != 1 {
		t.Errorf("DailyCount = %d, want 1", rl.DailyCount())
	}
}
