package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// CoreEventPrefix is the reserved namespace for built-in Core action signal endpoints
	// (e.g. "core.send_message").
	CoreEventPrefix = "core."

	// AdapterEventPrefix is the reserved namespace for adapter-specific signal endpoints
	// exposed by frontends (e.g. "adapter.discord.<action>", "adapter.traq.<action>").
	AdapterEventPrefix = "adapter."

	// CoreEventSendMessage is the unified Core signal endpoint for sending a message
	// through Dispatcher to one or more configured logical channels.
	CoreEventSendMessage = "core.send_message"
)

var (
	ErrEndpointEventForbidden = errors.New("event name uses core. or adapter. prefix which is forbidden from external webhooks")
	ErrUnknownEventEndpoint   = errors.New("unknown signal event endpoint")
	ErrEventNotAllowed        = errors.New("event is not allowed (declare it in meta.allowed_events)")

	validCoreEventNamePattern    = regexp.MustCompile(`^core\.[a-z][a-z0-9_.-]*$`)
	validAdapterEventNamePattern = regexp.MustCompile(`^adapter\.[a-z][a-z0-9_-]*\.[a-z][a-z0-9_.-]*$`)
)

// EventEndpointValidator synchronously validates an incoming event payload before async dispatch.
type EventEndpointValidator func(ctx context.Context, payload map[string]any) error

// EventEndpointHandler executes a Core or adapter action triggered by a signal/event.
type EventEndpointHandler func(ctx context.Context, eventName string, payload map[string]any) error

// EventEndpoint describes a signal endpoint registered by Core or an adapter (e.g. Discord or traQ).
type EventEndpoint struct {
	Name          string                 `json:"name"`
	Adapter       string                 `json:"adapter"`
	Description   string                 `json:"description"`
	PayloadSchema map[string]any         `json:"payload_schema,omitempty"`
	Validate      EventEndpointValidator `json:"-"`
	Handler       EventEndpointHandler   `json:"-"`
}

// EventEndpointRegistrar may be implemented by adapters (such as FrontendSinks) so that
// Engine.RegisterSink automatically registers their adapter-specific signal endpoints.
type EventEndpointRegistrar interface {
	EventEndpoints() []EventEndpoint
}

// EmitResult describes the targets dispatched for a single emitted event/signal.
type EmitResult struct {
	Event              string   `json:"event"`
	TriggeredJobs      []string `json:"triggered_jobs,omitempty"`
	TriggeredEndpoints []string `json:"triggered_endpoints,omitempty"`
}

type signalCaller struct {
	Kind            string // "agent", "job", "tool"
	ID              string // job ID or tool ID when Kind is "job" or "tool"
	AllowedChannels []string
	OriginSource    string
}

type signalCallerKey struct{}

func withSignalCaller(ctx context.Context, caller signalCaller) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, signalCallerKey{}, caller)
}

func signalCallerFromContext(ctx context.Context) signalCaller {
	if ctx == nil {
		return signalCaller{}
	}
	if c, ok := ctx.Value(signalCallerKey{}).(signalCaller); ok {
		return c
	}
	return signalCaller{}
}

// IsCoreEvent reports whether eventName targets a built-in Core signal endpoint ("core.*").
func IsCoreEvent(eventName string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(eventName)), CoreEventPrefix)
}

// IsAdapterEvent reports whether eventName targets an adapter signal endpoint ("adapter.*").
func IsAdapterEvent(eventName string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(eventName)), AdapterEventPrefix)
}

// IsEndpointEvent reports whether eventName targets a Core or adapter signal endpoint ("core.*" or "adapter.*").
func IsEndpointEvent(eventName string) bool {
	return IsCoreEvent(eventName) || IsAdapterEvent(eventName)
}

// ValidateEventEndpointName validates a Core ("core.<action>") or adapter ("adapter.<adapter>.<action>")
// endpoint name.
func ValidateEventEndpointName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("event endpoint name must not be empty")
	}
	if validCoreEventNamePattern.MatchString(trimmed) || validAdapterEventNamePattern.MatchString(trimmed) {
		return nil
	}
	return fmt.Errorf("invalid signal event endpoint name %q: must match core.<action> or adapter.<adapter>.<action>", name)
}

// ValidateAllowedEvents normalizes and validates a job's or custom tool's meta.allowed_events list.
// Reserved system.* names are rejected to prevent spoofing internal engine events.
func ValidateAllowedEvents(events []string) ([]string, error) {
	if len(events) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(events))
	out := make([]string, 0, len(events))
	for _, raw := range events {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, errors.New("allowed_events must not contain empty event names")
		}
		if strings.ContainsAny(name, " \t\r\n") {
			return nil, fmt.Errorf("allowed_events contains invalid event name %q", name)
		}
		if IsReservedSystemEvent(name) {
			return nil, fmt.Errorf("allowed_events cannot include reserved system.* event %q", name)
		}
		if IsEndpointEvent(name) {
			if err := ValidateEventEndpointName(name); err != nil {
				return nil, fmt.Errorf("allowed_events: %w", err)
			}
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out, nil
}

// normalizeEventPayloadMap converts payload into an isolated JSON object copy suitable for
// endpoint validation and async execution.
func normalizeEventPayloadMap(payload any) (map[string]any, error) {
	if payload == nil {
		return map[string]any{}, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal event payload: %w", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("event payload must be a JSON object")
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if strings.TrimSpace(item) == target {
			return true
		}
	}
	return false
}
