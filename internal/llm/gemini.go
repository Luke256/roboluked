package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultGeminiBaseURL  = "https://generativelanguage.googleapis.com"
	DefaultGeminiModel    = "gemini-2.5-flash"
	defaultGeminiTimeout  = 60 * time.Second
	flexGeminiTimeout     = 5 * time.Minute
	maxGeminiRespBytes    = 4 << 20 // 4 MiB
	defaultMaxRetries     = 4
	defaultRetryBaseDelay = 1 * time.Second
	defaultMaxRetryDelay  = 15 * time.Second
	flexMaxRetries        = 6
	flexRetryBaseDelay    = 2 * time.Second
	flexMaxRetryDelay     = 30 * time.Second
)

// GeminiClient is a lightweight HTTP client for the Gemini generateContent REST API.
type GeminiClient struct {
	apiKey              string
	model               string
	baseURL             string
	serviceTier         string
	httpClient          *http.Client
	customHTTPClient    bool
	maxRetries          int
	retryBaseDelay      time.Duration
	maxRetryDelay       time.Duration
	customRetryPolicy   bool
	customMaxRetryDelay bool
}

// GeminiOption customizes GeminiClient construction.
type GeminiOption func(*GeminiClient)

// WithBaseURL overrides the Gemini API base URL (useful for testing or proxies).
func WithBaseURL(baseURL string) GeminiOption {
	return func(c *GeminiClient) {
		if strings.TrimSpace(baseURL) != "" {
			c.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

// WithHTTPClient overrides the underlying *http.Client.
func WithHTTPClient(hc *http.Client) GeminiOption {
	return func(c *GeminiClient) {
		if hc != nil {
			c.httpClient = hc
			c.customHTTPClient = true
		}
	}
}

// WithServiceTier configures the Gemini API serviceTier ("flex", "priority", or "standard"/empty).
// When "flex" is selected and no custom HTTP client was provided, the default timeout is extended
// to accommodate variable Flex inference latency.
func WithServiceTier(tier string) GeminiOption {
	return func(c *GeminiClient) {
		switch strings.ToLower(strings.TrimSpace(tier)) {
		case "flex":
			c.serviceTier = "flex"
		case "priority":
			c.serviceTier = "priority"
		default:
			c.serviceTier = ""
		}
	}
}

// WithRetryPolicy overrides transient error retry count and initial backoff delay.
func WithRetryPolicy(maxRetries int, baseDelay time.Duration) GeminiOption {
	return func(c *GeminiClient) {
		if maxRetries >= 0 {
			c.maxRetries = maxRetries
			c.customRetryPolicy = true
		}
		if baseDelay >= 0 {
			c.retryBaseDelay = baseDelay
			c.customRetryPolicy = true
		}
	}
}

// WithMaxRetryDelay overrides the upper cap on a single backoff sleep between retry attempts.
func WithMaxRetryDelay(maxDelay time.Duration) GeminiOption {
	return func(c *GeminiClient) {
		if maxDelay >= 0 {
			c.maxRetryDelay = maxDelay
			c.customMaxRetryDelay = true
		}
	}
}

// NewGeminiClient constructs a GeminiClient using the provided API key and model.
// If model is empty, DefaultGeminiModel ("gemini-2.5-flash") is used.
func NewGeminiClient(apiKey, model string, opts ...GeminiOption) (*GeminiClient, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("gemini API key must not be empty")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = DefaultGeminiModel
	}
	c := &GeminiClient{
		apiKey:  apiKey,
		model:   model,
		baseURL: DefaultGeminiBaseURL,
		httpClient: &http.Client{
			Timeout: defaultGeminiTimeout,
		},
		maxRetries:     defaultMaxRetries,
		retryBaseDelay: defaultRetryBaseDelay,
		maxRetryDelay:  defaultMaxRetryDelay,
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.serviceTier == "flex" {
		if !c.customHTTPClient {
			c.httpClient.Timeout = flexGeminiTimeout
		}
		if !c.customRetryPolicy {
			c.maxRetries = flexMaxRetries
			c.retryBaseDelay = flexRetryBaseDelay
		}
		if !c.customMaxRetryDelay {
			c.maxRetryDelay = flexMaxRetryDelay
		}
	}
	return c, nil
}

type geminiRequest struct {
	SystemInstruction *geminiContent  `json:"systemInstruction,omitempty"`
	Contents          []geminiContent `json:"contents"`
	Tools             []geminiTool    `json:"tools,omitempty"`
	ServiceTier       string          `json:"serviceTier,omitempty"`
}

type geminiContent struct {
	Role  string            `json:"role,omitempty"`
	Parts []json.RawMessage `json:"parts"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiTool struct {
	FunctionDeclarations []ToolDef `json:"functionDeclarations,omitempty"`
	GoogleSearch         *struct{} `json:"google_search,omitempty"`
}

type geminiGroundingMetadata struct {
	GroundingChunks []struct {
		Web *struct {
			URI   string `json:"uri"`
			Title string `json:"title"`
		} `json:"web,omitempty"`
	} `json:"groundingChunks,omitempty"`
}

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Role  string            `json:"role,omitempty"`
			Parts []json.RawMessage `json:"parts"`
		} `json:"content"`
		GroundingMetadata *geminiGroundingMetadata `json:"groundingMetadata,omitempty"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
		TotalTokenCount         int `json:"totalTokenCount"`
	} `json:"usageMetadata,omitempty"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error,omitempty"`
}

// Generate sends a generateContent request to the Gemini API and decodes text/tool calls,
// preserving raw model parts (including thoughtSignature) for multi-turn tool calling.
func (c *GeminiClient) Generate(ctx context.Context, req GenerateRequest) (GenerateResponse, error) {
	payload := geminiRequest{
		Contents:    make([]geminiContent, 0, len(req.Messages)),
		ServiceTier: c.serviceTier,
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		rawPart, err := marshalPart(geminiPart{Text: req.SystemPrompt})
		if err != nil {
			return GenerateResponse{}, err
		}
		payload.SystemInstruction = &geminiContent{
			Parts: []json.RawMessage{rawPart},
		}
	}
	for _, msg := range req.Messages {
		gc, ok, err := toGeminiContent(msg)
		if err != nil {
			return GenerateResponse{}, err
		}
		if ok {
			payload.Contents = append(payload.Contents, gc)
		}
	}
	if req.GoogleSearch {
		payload.Tools = []geminiTool{{GoogleSearch: &struct{}{}}}
	} else if len(req.Tools) > 0 {
		payload.Tools = []geminiTool{{FunctionDeclarations: req.Tools}}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return GenerateResponse{}, fmt.Errorf("marshal gemini request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", c.baseURL, url.PathEscape(c.model))
	var (
		statusCode int
		respBytes  []byte
		decoded    geminiResponse
	)
	totalAttempts := c.maxRetries + 1
	if totalAttempts < 1 {
		totalAttempts = 1
	}

	for attempt := 0; attempt < totalAttempts; attempt++ {
		var (
			retryAfter time.Duration
			reqErr     error
		)
		statusCode, respBytes, retryAfter, reqErr = c.doGenerateOnce(ctx, endpoint, bodyBytes)
		if reqErr != nil {
			if ctx.Err() != nil {
				return GenerateResponse{}, reqErr
			}
			if attempt == totalAttempts-1 {
				return GenerateResponse{}, &TransientError{Err: reqErr}
			}
			wait := c.backoffDelay(attempt, 0)
			log.Printf("llm: gemini request error model=%s (attempt %d/%d), retrying in %s: %v", c.model, attempt+1, totalAttempts, wait, reqErr)
			if err := sleepWithContext(ctx, wait); err != nil {
				return GenerateResponse{}, err
			}
			continue
		}

		decoded = geminiResponse{}
		unmarshalErr := json.Unmarshal(respBytes, &decoded)
		if unmarshalErr != nil {
			if statusCode >= 400 {
				apiErr := fmt.Errorf("gemini API error (status %d): %s", statusCode, truncateErrBody(respBytes))
				if isRetryableGeminiStatus(statusCode) {
					if attempt < totalAttempts-1 {
						wait := c.backoffDelay(attempt, retryAfter)
						log.Printf("llm: gemini transient error model=%s (attempt %d/%d), retrying in %s: %v", c.model, attempt+1, totalAttempts, wait, apiErr)
						if err := sleepWithContext(ctx, wait); err != nil {
							return GenerateResponse{}, err
						}
						continue
					}
					return GenerateResponse{}, &TransientError{StatusCode: statusCode, Err: apiErr}
				}
				return GenerateResponse{}, apiErr
			}
			return GenerateResponse{}, fmt.Errorf("decode gemini response: %w", unmarshalErr)
		}

		if statusCode >= 400 || decoded.Error != nil {
			effectiveCode := statusCode
			var apiErr error
			if decoded.Error != nil {
				if effectiveCode < 400 && decoded.Error.Code >= 400 {
					effectiveCode = decoded.Error.Code
				}
				apiErr = fmt.Errorf("gemini API error (status %d, %s): %s", statusCode, decoded.Error.Status, decoded.Error.Message)
			} else {
				apiErr = fmt.Errorf("gemini API error (status %d): %s", statusCode, truncateErrBody(respBytes))
			}
			if isRetryableGeminiStatus(effectiveCode) {
				if attempt < totalAttempts-1 {
					wait := c.backoffDelay(attempt, retryAfter)
					log.Printf("llm: gemini transient error model=%s (attempt %d/%d), retrying in %s: %v", c.model, attempt+1, totalAttempts, wait, apiErr)
					if err := sleepWithContext(ctx, wait); err != nil {
						return GenerateResponse{}, err
					}
					continue
				}
				return GenerateResponse{}, &TransientError{StatusCode: effectiveCode, Err: apiErr}
			}
			return GenerateResponse{}, apiErr
		}

		break
	}

	var usage *Usage
	if um := decoded.UsageMetadata; um != nil {
		usage = &Usage{
			PromptTokens:  um.PromptTokenCount,
			OutputTokens:  um.CandidatesTokenCount,
			ThoughtTokens: um.ThoughtsTokenCount,
			CachedTokens:  um.CachedContentTokenCount,
			TotalTokens:   um.TotalTokenCount,
		}
	}

	if len(decoded.Candidates) == 0 {
		return GenerateResponse{Usage: usage}, nil
	}

	rawParts := decoded.Candidates[0].Content.Parts
	preserved := make([]json.RawMessage, 0, len(rawParts))
	var texts []string
	var thoughts []string
	var calls []ToolCall
	for i, raw := range rawParts {
		cp := append(json.RawMessage(nil), raw...)
		preserved = append(preserved, cp)

		var part geminiPart
		if err := json.Unmarshal(raw, &part); err != nil {
			continue
		}
		if part.Thought {
			if part.Text != "" {
				thoughts = append(thoughts, part.Text)
			}
			continue
		}
		if part.FunctionCall != nil {
			args := part.FunctionCall.Args
			if args == nil {
				args = map[string]any{}
			}
			calls = append(calls, ToolCall{
				ID:               fmt.Sprintf("call_%d", i),
				Name:             part.FunctionCall.Name,
				Args:             args,
				ThoughtSignature: part.ThoughtSignature,
			})
		} else if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}

	var sources []GroundingSource
	if gm := decoded.Candidates[0].GroundingMetadata; gm != nil {
		seen := make(map[string]bool, len(gm.GroundingChunks))
		for _, ch := range gm.GroundingChunks {
			if ch.Web == nil {
				continue
			}
			u := strings.TrimSpace(ch.Web.URI)
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			sources = append(sources, GroundingSource{
				Title: strings.TrimSpace(ch.Web.Title),
				URL:   u,
			})
		}
	}

	return GenerateResponse{
		Text:          strings.TrimSpace(strings.Join(texts, "\n")),
		Thoughts:      strings.TrimSpace(strings.Join(thoughts, "\n")),
		ToolCalls:     calls,
		ProviderParts: preserved,
		Sources:       sources,
		Usage:         usage,
	}, nil
}

func toGeminiContent(msg Message) (geminiContent, bool, error) {
	switch msg.Role {
	case RoleUser:
		if msg.Text == "" {
			return geminiContent{}, false, nil
		}
		raw, err := marshalPart(geminiPart{Text: msg.Text})
		if err != nil {
			return geminiContent{}, false, err
		}
		return geminiContent{
			Role:  "user",
			Parts: []json.RawMessage{raw},
		}, true, nil

	case RoleModel:
		// Replay exact raw Gemini parts when available to preserve thoughtSignature and other metadata.
		if len(msg.ProviderParts) > 0 {
			parts := make([]json.RawMessage, len(msg.ProviderParts))
			for i, p := range msg.ProviderParts {
				parts[i] = append(json.RawMessage(nil), p...)
			}
			return geminiContent{Role: "model", Parts: parts}, true, nil
		}
		parts := make([]json.RawMessage, 0, 1+len(msg.ToolCalls))
		if msg.Text != "" {
			raw, err := marshalPart(geminiPart{Text: msg.Text})
			if err != nil {
				return geminiContent{}, false, err
			}
			parts = append(parts, raw)
		}
		for _, tc := range msg.ToolCalls {
			args := tc.Args
			if args == nil {
				args = map[string]any{}
			}
			raw, err := marshalPart(geminiPart{
				ThoughtSignature: tc.ThoughtSignature,
				FunctionCall: &geminiFunctionCall{
					Name: tc.Name,
					Args: args,
				},
			})
			if err != nil {
				return geminiContent{}, false, err
			}
			parts = append(parts, raw)
		}
		if len(parts) == 0 {
			return geminiContent{}, false, nil
		}
		return geminiContent{Role: "model", Parts: parts}, true, nil

	case RoleTool:
		if len(msg.ToolResults) == 0 {
			return geminiContent{}, false, nil
		}
		parts := make([]json.RawMessage, 0, len(msg.ToolResults))
		for _, tr := range msg.ToolResults {
			content := tr.Content
			if content == nil {
				content = map[string]any{}
			}
			raw, err := marshalPart(geminiPart{
				FunctionResponse: &geminiFunctionResponse{
					Name:     tr.Name,
					Response: content,
				},
			})
			if err != nil {
				return geminiContent{}, false, err
			}
			parts = append(parts, raw)
		}
		// Gemini REST API expects functionResponse parts under role "user".
		return geminiContent{Role: "user", Parts: parts}, true, nil

	default:
		return geminiContent{}, false, nil
	}
}

func marshalPart(p geminiPart) (json.RawMessage, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("marshal gemini part: %w", err)
	}
	return json.RawMessage(b), nil
}

func truncateErrBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}

func (c *GeminiClient) doGenerateOnce(ctx context.Context, endpoint string, bodyBytes []byte) (int, []byte, time.Duration, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, nil, 0, fmt.Errorf("create gemini request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return 0, nil, 0, fmt.Errorf("gemini API request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxGeminiRespBytes))
	if err != nil {
		return resp.StatusCode, nil, 0, fmt.Errorf("read gemini response: %w", err)
	}
	return resp.StatusCode, respBytes, parseRetryAfter(resp.Header.Get("Retry-After")), nil
}

func isRetryableGeminiStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (c *GeminiClient) backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	maxDelay := c.maxRetryDelay
	if maxDelay <= 0 {
		maxDelay = defaultMaxRetryDelay
	}
	if retryAfter > 0 {
		if retryAfter > maxDelay {
			return maxDelay
		}
		return retryAfter
	}
	base := c.retryBaseDelay
	if base <= 0 {
		return 0
	}
	d := base
	for i := 0; i < attempt; i++ {
		if d >= maxDelay/2 {
			d = maxDelay
			break
		}
		d *= 2
	}
	if d > maxDelay {
		d = maxDelay
	}
	// Apply +/-25% jitter to spread concurrent retries during demand spikes.
	jitterSpan := d / 2
	if jitterSpan > 0 {
		d = d - d/4 + time.Duration(rand.Int64N(int64(jitterSpan)+1))
	}
	if d > maxDelay {
		return maxDelay
	}
	return d
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
