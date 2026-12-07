package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestSharedDailyLimiterAndRouter(t *testing.T) {
	jst, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	now := func() time.Time { return time.Date(2026, 12, 5, 11, 0, 0, 0, jst) }

	limiter := NewDailyLimiter(2, jst, now)
	fastInner := &stubClient{}
	strongInner := &stubClient{}

	router, err := NewRouter(
		map[string]ModelTarget{
			"fast":   {Provider: "gemini", Model: "gemini-3.5-flash-lite", Client: limiter.Wrap(fastInner)},
			"strong": {Provider: "gemini", Model: "gemini-3.8-flash", Client: limiter.Wrap(strongInner)},
		},
		map[string]string{
			"chat":         "fast",
			"ambient_chat": "fast",
			"auto_job":     "fast",
			"llm_wrap":     "fast",
		},
		"strong",
	)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	chatTarget, err := router.ForMode("chat")
	if err != nil || chatTarget.Profile != "fast" || chatTarget.Model != "gemini-3.5-flash-lite" {
		t.Fatalf("ForMode(chat) = (%+v, %v)", chatTarget, err)
	}
	escTarget, ok := router.EscalateTarget("fast")
	if !ok || escTarget.Profile != "strong" || escTarget.Model != "gemini-3.8-flash" {
		t.Fatalf("EscalateTarget(fast) = (%+v, %t)", escTarget, ok)
	}
	if _, ok := router.EscalateTarget("strong"); ok {
		t.Fatalf("EscalateTarget(strong) should be false when already on escalate profile")
	}

	// Shared daily limit across fast and strong (limit = 2).
	ctx := context.Background()
	if _, err := chatTarget.Client.Generate(ctx, GenerateRequest{}); err != nil {
		t.Fatalf("fast call 1: %v", err)
	}
	if _, err := escTarget.Client.Generate(ctx, GenerateRequest{}); err != nil {
		t.Fatalf("strong call 2: %v", err)
	}
	if _, err := chatTarget.Client.Generate(ctx, GenerateRequest{}); !errors.Is(err, ErrDailyCallLimitExceeded) {
		t.Fatalf("call 3 err = %v, want ErrDailyCallLimitExceeded", err)
	}
	if limiter.DailyCount() != 2 || fastInner.calls.Load() != 1 || strongInner.calls.Load() != 1 {
		t.Fatalf("unexpected shared limiter counts: daily=%d fast=%d strong=%d", limiter.DailyCount(), fastInner.calls.Load(), strongInner.calls.Load())
	}

	if summary := router.Summary(); !strings.Contains(summary, "fast=gemini/gemini-3.5-flash-lite") || !strings.Contains(summary, "escalate->strong") {
		t.Errorf("unexpected Summary(): %s", summary)
	}
}

func TestGeminiClientRetriesTransientErrors(t *testing.T) {
	t.Run("retries 503 and succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n <= 2 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE","message":"high demand"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered"}]}}]}`))
		}))
		defer srv.Close()

		client, err := NewGeminiClient("test-key", "gemini-2.5-flash",
			WithBaseURL(srv.URL),
			WithRetryPolicy(3, 5*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("NewGeminiClient: %v", err)
		}
		resp, err := client.Generate(context.Background(), GenerateRequest{
			Messages: []Message{{Role: RoleUser, Text: "hi"}},
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "recovered" {
			t.Fatalf("Text = %q, want recovered", resp.Text)
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
	})

	t.Run("does not retry 400 client errors", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"bad request"}}`))
		}))
		defer srv.Close()

		client, err := NewGeminiClient("test-key", "gemini-2.5-flash",
			WithBaseURL(srv.URL),
			WithRetryPolicy(3, 5*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("NewGeminiClient: %v", err)
		}
		if _, err := client.Generate(context.Background(), GenerateRequest{
			Messages: []Message{{Role: RoleUser, Text: "hi"}},
		}); err == nil {
			t.Fatalf("expected 400 error")
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (400 must not be retried)", attempts.Load())
		}
	})

	t.Run("returns error after exhausting retries", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE","message":"still busy"}}`))
		}))
		defer srv.Close()

		client, err := NewGeminiClient("test-key", "gemini-2.5-flash",
			WithBaseURL(srv.URL),
			WithRetryPolicy(2, 5*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("NewGeminiClient: %v", err)
		}
		_, err = client.Generate(context.Background(), GenerateRequest{
			Messages: []Message{{Role: RoleUser, Text: "hi"}},
		})
		if err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("expected 503 error, got %v", err)
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3 (1 initial + 2 retries)", attempts.Load())
		}
	})
}

func TestGeminiClientGoogleSearchGrounding(t *testing.T) {
	var capturedBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		capturedBody = b
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {
					"role": "model",
					"parts": [{"text": "東京の天気は晴れです。"}]
				},
				"groundingMetadata": {
					"groundingChunks": [
						{"web": {"uri": "https://example.com/weather", "title": "気象庁"}},
						{"web": {"uri": "https://example.com/weather", "title": "重複"}},
						{"web": {"uri": "https://example.com/news", "title": "天気ニュース"}}
					]
				}
			}]
		}`))
	}))
	defer srv.Close()

	client, err := NewGeminiClient("test-key", "gemini-4-hydrogen", WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewGeminiClient: %v", err)
	}
	resp, err := client.Generate(context.Background(), GenerateRequest{
		SystemPrompt: "search",
		Messages:     []Message{{Role: RoleUser, Text: "東京の天気"}},
		Tools:        []ToolDef{{Name: "ignored_custom_tool", Description: "must not be mixed"}},
		GoogleSearch: true,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Text != "東京の天気は晴れです。" {
		t.Fatalf("Text = %q", resp.Text)
	}
	if len(resp.Sources) != 2 || resp.Sources[0].URL != "https://example.com/weather" || resp.Sources[0].Title != "気象庁" || resp.Sources[1].URL != "https://example.com/news" {
		t.Fatalf("Sources = %+v", resp.Sources)
	}
	bodyStr := string(capturedBody)
	if !strings.Contains(bodyStr, `"google_search":{}`) {
		t.Fatalf("request body missing google_search tool: %s", bodyStr)
	}
	if strings.Contains(bodyStr, "functionDeclarations") {
		t.Fatalf("request body must not mix functionDeclarations with google_search: %s", bodyStr)
	}
}

func TestRouterSearchFallback(t *testing.T) {
	fast := &stubClient{}
	strong := &stubClient{}
	searcher := &stubClient{}

	// 1. No explicit search route -> falls back to "fast" even when escalate is configured.
	r1, err := NewRouter(
		map[string]ModelTarget{
			"fast":   {Provider: "gemini", Model: "fast-m", Client: fast},
			"strong": {Provider: "gemini", Model: "strong-m", Client: strong},
		},
		map[string]string{"chat": "fast"},
		"strong",
	)
	if err != nil {
		t.Fatalf("NewRouter r1: %v", err)
	}
	got, err := r1.ForMode("search")
	if err != nil || got.Profile != "fast" {
		t.Fatalf("r1.ForMode(search) = (%+v, %v), want fast", got, err)
	}

	// 2. Neither search nor escalate -> falls back to "fast".
	r2, err := NewRouter(
		map[string]ModelTarget{
			"fast": {Provider: "gemini", Model: "fast-m", Client: fast},
		},
		map[string]string{"chat": "fast"},
		"",
	)
	if err != nil {
		t.Fatalf("NewRouter r2: %v", err)
	}
	got, err = r2.ForMode("search")
	if err != nil || got.Profile != "fast" {
		t.Fatalf("r2.ForMode(search) = (%+v, %v), want fast", got, err)
	}

	// 3. Explicit search route overrides escalate.
	r3, err := NewRouter(
		map[string]ModelTarget{
			"fast":   {Provider: "gemini", Model: "fast-m", Client: fast},
			"strong": {Provider: "gemini", Model: "strong-m", Client: strong},
			"search": {Provider: "gemini", Model: "search-m", Client: searcher},
		},
		map[string]string{"chat": "fast", "search": "search"},
		"strong",
	)
	if err != nil {
		t.Fatalf("NewRouter r3: %v", err)
	}
	got, err = r3.ForMode("search")
	if err != nil || got.Profile != "search" {
		t.Fatalf("r3.ForMode(search) = (%+v, %v), want search", got, err)
	}
	if !strings.Contains(r3.Summary(), "search->search") {
		t.Errorf("Summary() = %q, want search->search", r3.Summary())
	}

	got, err = r3.ForProfile("strong")
	if err != nil || got.Profile != "strong" || got.Model != "strong-m" {
		t.Fatalf("r3.ForProfile(strong) = (%+v, %v), want strong/strong-m", got, err)
	}
	if _, err := r3.ForProfile("unknown"); err == nil {
		t.Errorf("expected error for unknown profile")
	}
	if _, err := r3.ForProfile(" "); err == nil {
		t.Errorf("expected error for empty profile")
	}
}

func TestGeminiClientServiceTier(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`))
	}))
	defer srv.Close()

	// Flex tier: sends serviceTier="FLEX" and extends default timeout.
	flexClient, err := NewGeminiClient("test-key", "gemini-4-hydrogen", WithBaseURL(srv.URL), WithServiceTier("flex"))
	if err != nil {
		t.Fatalf("NewGeminiClient flex: %v", err)
	}
	if flexClient.httpClient.Timeout != flexGeminiTimeout {
		t.Fatalf("flex default timeout = %s, want %s", flexClient.httpClient.Timeout, flexGeminiTimeout)
	}
	if _, err := flexClient.Generate(context.Background(), GenerateRequest{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	}); err != nil {
		t.Fatalf("flex Generate: %v", err)
	}

	// Standard/empty tier: omits serviceTier and keeps default timeout.
	stdClient, err := NewGeminiClient("test-key", "gemini-4-hydrogen", WithBaseURL(srv.URL), WithServiceTier("standard"))
	if err != nil {
		t.Fatalf("NewGeminiClient standard: %v", err)
	}
	if stdClient.httpClient.Timeout != defaultGeminiTimeout {
		t.Fatalf("standard default timeout = %s, want %s", stdClient.httpClient.Timeout, defaultGeminiTimeout)
	}
	if _, err := stdClient.Generate(context.Background(), GenerateRequest{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	}); err != nil {
		t.Fatalf("standard Generate: %v", err)
	}

	if len(bodies) != 2 {
		t.Fatalf("captured %d request bodies, want 2", len(bodies))
	}
	if !strings.Contains(bodies[0], `"serviceTier":"flex"`) {
		t.Errorf("flex request body missing serviceTier=flex: %s", bodies[0])
	}
	if strings.Contains(bodies[1], "serviceTier") {
		t.Errorf("standard request body must omit serviceTier: %s", bodies[1])
	}
}

func TestRouterSkipsEscalationForSameModelDifferentTier(t *testing.T) {
	router, err := NewRouter(
		map[string]ModelTarget{
			"fast":        {Provider: "gemini", Model: "gemini-3.5-flash-lite", Client: &stubClient{}},
			"strong":      {Provider: "gemini", Model: "gemini-4-hydrogen", Client: &stubClient{}},
			"strong_flex": {Provider: "gemini", Model: "gemini-4-hydrogen", ServiceTier: "flex", Client: &stubClient{}},
		},
		map[string]string{"chat": "fast", "auto_job": "strong_flex"},
		"strong",
	)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	if _, ok := router.EscalateTarget("fast"); !ok {
		t.Fatalf("EscalateTarget(fast) = false, want true")
	}
	if _, ok := router.EscalateTarget("strong_flex"); ok {
		t.Fatalf("EscalateTarget(strong_flex) = true, want false (same underlying model as escalate target)")
	}
	if s := router.Summary(); !strings.Contains(s, "strong_flex=gemini/gemini-4-hydrogen[flex]") {
		t.Errorf("Summary() = %q, want strong_flex tier annotation", s)
	}
}
