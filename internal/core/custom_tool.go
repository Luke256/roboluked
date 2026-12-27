package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// CustomToolNamePrefix is prepended to every approved custom tool ID when exposed
	// to the LLM as a native Function Calling tool (e.g. "tool_sqlite_query").
	CustomToolNamePrefix = "tool_"

	toolApprovalTargetPrefix = "tool:"
)

var (
	ErrToolNotFound = errors.New("custom tool not found")
	ErrToolDisabled = errors.New("custom tool is not active")
	ErrToolInUse    = errors.New("custom tool is still referenced by jobs")

	validToolIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)
)

// ToolStatus represents the lifecycle status of a user-approved custom tool.
type ToolStatus string

const (
	ToolStatusDraft    ToolStatus = "draft"
	ToolStatusActive   ToolStatus = "active"
	ToolStatusDisabled ToolStatus = "disabled"
)

// ToolMeta matches tools/<tool_id>/meta.json.
type ToolMeta struct {
	ID                 string         `json:"id"`
	Name               string         `json:"name"`
	Description        string         `json:"description"`
	Status             ToolStatus     `json:"status"`
	Parameters         map[string]any `json:"parameters,omitempty"`
	AcceptsAttachments bool           `json:"accepts_attachments,omitempty"`
	Stores             []StoreAccess  `json:"stores,omitempty"`
	EnvKeys            []string       `json:"env_keys"`
	AllowedEvents      []string       `json:"allowed_events,omitempty"`
	TimeoutSeconds     int            `json:"timeout_seconds"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
}

// ValidateToolID ensures id is a safe directory name AND a valid LLM function name suffix.
func ValidateToolID(id string) error {
	if id == "" {
		return errors.New("tool id must not be empty")
	}
	if !validToolIDPattern.MatchString(id) {
		return fmt.Errorf("invalid tool id %q: must match ^[a-z][a-z0-9_]{0,47}$ (lowercase letters, digits, underscore)", id)
	}
	return nil
}

// ValidateToolStatus verifies that status is a recognized ToolStatus value.
func ValidateToolStatus(status ToolStatus) error {
	switch status {
	case "", ToolStatusDraft, ToolStatusActive, ToolStatusDisabled:
		return nil
	default:
		return fmt.Errorf("unsupported tool status %q", status)
	}
}

// NormalizeToolParameters validates and normalizes a tool's JSON Schema parameters object.
// Empty/nil parameters default to {"type":"object","properties":{}}.
func NormalizeToolParameters(params map[string]any) (map[string]any, error) {
	if len(params) == 0 {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}, nil
	}
	cloned := cloneJSONMap(params)
	if rawType, ok := cloned["type"]; ok {
		s, ok := rawType.(string)
		if !ok || strings.TrimSpace(s) != "object" {
			return nil, fmt.Errorf("tool parameters.type must be \"object\", got %v", rawType)
		}
	} else {
		cloned["type"] = "object"
	}
	if rawProps, ok := cloned["properties"]; ok && rawProps != nil {
		if _, ok := rawProps.(map[string]any); !ok {
			return nil, errors.New("tool parameters.properties must be a JSON object")
		}
	} else {
		cloned["properties"] = map[string]any{}
	}
	return cloned, nil
}

// CustomToolFunctionName returns the Function Calling tool name for a custom tool ID.
func CustomToolFunctionName(toolID string) string {
	return CustomToolNamePrefix + toolID
}

// ParseCustomToolFunctionName extracts the tool ID from a Function Calling tool name.
func ParseCustomToolFunctionName(name string) (string, bool) {
	if !strings.HasPrefix(name, CustomToolNamePrefix) {
		return "", false
	}
	id := strings.TrimPrefix(name, CustomToolNamePrefix)
	if err := ValidateToolID(id); err != nil {
		return "", false
	}
	return id, true
}

// ToolApprovalTarget encodes a custom tool ID into the approvals.job_id column.
func ToolApprovalTarget(toolID string) string {
	return toolApprovalTargetPrefix + toolID
}

// ParseToolApprovalTarget reports whether an approvals.job_id value refers to a custom tool.
func ParseToolApprovalTarget(target string) (string, bool) {
	if !strings.HasPrefix(target, toolApprovalTargetPrefix) {
		return "", false
	}
	id := strings.TrimPrefix(target, toolApprovalTargetPrefix)
	if err := ValidateToolID(id); err != nil {
		return "", false
	}
	return id, true
}

// LoadToolMeta reads and parses a tool meta.json file.
func LoadToolMeta(path string) (ToolMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ToolMeta{}, fmt.Errorf("read tool meta %q: %w", path, err)
	}
	var meta ToolMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return ToolMeta{}, fmt.Errorf("parse tool meta %q: %w", path, err)
	}
	if err := ValidateToolID(meta.ID); err != nil {
		return ToolMeta{}, err
	}
	return meta, nil
}

// SaveToolMeta writes a tool meta.json atomically.
func SaveToolMeta(path string, meta ToolMeta) error {
	if err := ValidateToolID(meta.ID); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := mkdirAllInheritOwner(dir, 0o755); err != nil {
		return fmt.Errorf("create tool dir %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal tool meta %q: %w", meta.ID, err)
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, 0o600)
}

func toolDisplayName(t ToolMeta) string {
	if strings.TrimSpace(t.Name) != "" {
		return t.Name
	}
	return t.ID
}

func cloneJSONMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		out := make(map[string]any, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}
