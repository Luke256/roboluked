package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrUnsupportedProvider is returned when config llm.provider is not supported.
var ErrUnsupportedProvider = errors.New("unsupported llm provider")

// TransientError wraps a temporary/retryable LLM failure (such as HTTP 503 UNAVAILABLE
// during high demand, HTTP 429 rate limits, 5xx responses, or transient transport errors)
// so callers (Agent fallback, Engine job retry) can distinguish it from permanent errors.
type TransientError struct {
	StatusCode int
	Err        error
}

func (e *TransientError) Error() string {
	if e == nil || e.Err == nil {
		return "transient llm error"
	}
	return e.Err.Error()
}

func (e *TransientError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsTransientError reports whether err (or any wrapped error in its chain) represents
// a temporary/retryable LLM failure rather than a permanent client or configuration error.
func IsTransientError(err error) bool {
	if err == nil {
		return false
	}
	var te *TransientError
	return errors.As(err, &te)
}

// Role identifies the speaker of a message in an LLM conversation.
type Role string

const (
	RoleUser  Role = "user"
	RoleModel Role = "model"
	RoleTool  Role = "tool"
)

// ToolDef declares a callable tool using a JSON Schema object for Parameters.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ToolCall represents a function call requested by the model.
type ToolCall struct {
	ID               string         `json:"id,omitempty"`
	Name             string         `json:"name"`
	Args             map[string]any `json:"args,omitempty"`
	ThoughtSignature string         `json:"thoughtSignature,omitempty"`
}

// ToolResult holds the structured output returned from executing a ToolCall.
type ToolResult struct {
	CallID  string         `json:"call_id,omitempty"`
	Name    string         `json:"name"`
	Content map[string]any `json:"content"`
}

// Message is one turn in an LLM conversation (user text, model text/tool calls, or tool responses).
// ProviderParts optionally carries opaque provider-native model parts (such as Gemini thoughtSignature)
// so multi-turn tool-calling round-trips preserve provider metadata without loss.
type Message struct {
	Role          Role
	Text          string
	ToolCalls     []ToolCall
	ToolResults   []ToolResult
	ProviderParts []json.RawMessage
}

// GenerateRequest is the provider-agnostic input to an LLM call.
type GenerateRequest struct {
	SystemPrompt string
	Messages     []Message
	Tools        []ToolDef
	// GoogleSearch enables built-in Google Search grounding as a standalone call
	// (mutually exclusive with custom function declarations in Tools).
	GoogleSearch bool
}

// GroundingSource represents a web citation returned by grounded search generation.
type GroundingSource struct {
	Title string `json:"title,omitempty"`
	URL   string `json:"url"`
}

// Usage holds token counts reported by the LLM provider for a single Generate call.
type Usage struct {
	PromptTokens  int `json:"prompt_tokens,omitempty"`
	OutputTokens  int `json:"output_tokens,omitempty"`
	ThoughtTokens int `json:"thought_tokens,omitempty"`
	CachedTokens  int `json:"cached_tokens,omitempty"`
	TotalTokens   int `json:"total_tokens,omitempty"`
}

// GenerateResponse is the provider-agnostic output of an LLM call.
type GenerateResponse struct {
	Text          string
	Thoughts      string
	ToolCalls     []ToolCall
	ProviderParts []json.RawMessage
	Sources       []GroundingSource
	Usage         *Usage
}

// Client is the minimal interface implemented by LLM providers and test mocks.
type Client interface {
	Generate(ctx context.Context, req GenerateRequest) (GenerateResponse, error)
}

// NewClient constructs an LLM Client for the configured provider.
// Currently only "gemini" is supported; any other provider returns ErrUnsupportedProvider.
func NewClient(provider, apiKey, model string, opts ...GeminiOption) (Client, error) {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch p {
	case "gemini":
		return NewGeminiClient(apiKey, model, opts...)
	default:
		return nil, fmt.Errorf("%w: %q (only \"gemini\" is supported)", ErrUnsupportedProvider, provider)
	}
}
