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
}

// GenerateResponse is the provider-agnostic output of an LLM call.
type GenerateResponse struct {
	Text          string
	ToolCalls     []ToolCall
	ProviderParts []json.RawMessage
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
