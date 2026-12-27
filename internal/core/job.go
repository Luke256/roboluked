package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"roboluked/internal/config"
)

type JobStatus string

const (
	JobStatusDraft    JobStatus = "draft"
	JobStatusActive   JobStatus = "active"
	JobStatusPaused   JobStatus = "paused"
	JobStatusBroken   JobStatus = "broken"
	JobStatusArchived JobStatus = "archived"
)

// Trigger defines when a job should execute (schedule, once, or event).
type Trigger struct {
	Type      string `json:"type"`
	Expr      string `json:"expr,omitempty"`
	At        string `json:"at,omitempty"`
	After     string `json:"after,omitempty"`
	OnApprove bool   `json:"on_approve,omitempty"`
	Name      string `json:"name,omitempty"`
}

// JobState holds mutable runtime state persisted in meta.json.
type JobState struct {
	ConsecutiveFailures int        `json:"consecutive_failures"`
	NextRunAt           *time.Time `json:"next_run_at"`
	LastRunAt           *time.Time `json:"last_run_at"`
}

// JobMeta matches the jobs/<job_id>/meta.json schema from SPEC.md.
type JobMeta struct {
	ID                     string         `json:"id"`
	Name                   string         `json:"name"`
	Description            string         `json:"description"`
	Status                 JobStatus      `json:"status"`
	Triggers               []Trigger      `json:"triggers"`
	Args                   map[string]any `json:"args"`
	Stores                 []StoreAccess  `json:"stores,omitempty"`
	EnvKeys                []string       `json:"env_keys"`
	AttachmentIDs          []string       `json:"attachment_ids,omitempty"`
	AllowedChannels        []string       `json:"allowed_channels,omitempty"`
	AllowedTools           []string       `json:"allowed_tools,omitempty"`
	AllowedEvents          []string       `json:"allowed_events,omitempty"`
	ModelProfile           string         `json:"model_profile,omitempty"`
	TimeoutSeconds         int            `json:"timeout_seconds"`
	MaxConsecutiveFailures int            `json:"max_consecutive_failures"`
	State                  JobState       `json:"state"`
	CreatedAt              time.Time      `json:"created_at"`
	UpdatedAt              time.Time      `json:"updated_at"`
}

var reservedEnvKeys = map[string]struct{}{
	"PATH":                       {},
	"PYTHONPATH":                 {},
	"PYTHONUTF8":                 {},
	"PYTHONIOENCODING":           {},
	"TZ":                         {},
	"UV_CACHE_DIR":               {},
	"UV_PYTHON_INSTALL_DIR":      {},
	"HOME":                       {},
	"JOB_ID":                     {},
	"JOB_DB_PATH":                {},
	"TOOL_ID":                    {},
	"ROBOLUKE_TOOL_BRIDGE_URL":   {},
	"ROBOLUKE_TOOL_BRIDGE_TOKEN": {},
	"USERPROFILE":                {},
	"TEMP":                       {},
	"TMP":                        {},
	"SYSTEMROOT":                 {},
}

// ValidateJobID ensures a job ID is safe to use as a single directory name.
func ValidateJobID(id string) error {
	if id == "" {
		return errors.New("job id must not be empty")
	}
	if id == "." || id == ".." {
		return fmt.Errorf("invalid job id %q", id)
	}
	if strings.ContainsAny(id, `/\`) || filepath.Base(id) != id {
		return fmt.Errorf("invalid job id %q: must not contain path separators", id)
	}
	return nil
}

// ValidateEnvKeys checks that env_keys contains no reserved runtime environment variables
// and normalizes whitespace and duplicates.
func ValidateEnvKeys(envKeys []string) ([]string, error) {
	if len(envKeys) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(envKeys))
	out := make([]string, 0, len(envKeys))
	for _, raw := range envKeys {
		key := strings.TrimSpace(raw)
		if key == "" {
			return nil, errors.New("env_keys must not contain empty key names")
		}
		if _, reserved := reservedEnvKeys[strings.ToUpper(key)]; reserved {
			return nil, fmt.Errorf("env_keys contains reserved variable %q", key)
		}
		if strings.ContainsAny(key, "=\r\n") {
			return nil, fmt.Errorf("env_keys contains invalid variable name %q", key)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out, nil
}

// ValidateAllowedChannels normalizes and validates a job's allowed logical channels.
// When cfg defines top-level channels, every listed name must exist in cfg.AllLogicalChannels().
func ValidateAllowedChannels(channels []string, cfg *config.Config) ([]string, error) {
	if len(channels) == 0 {
		return nil, nil
	}
	var known map[string]config.ChannelConfig
	if cfg != nil && cfg.HasConfiguredChannels() {
		known = cfg.AllLogicalChannels()
	}
	seen := make(map[string]struct{}, len(channels))
	out := make([]string, 0, len(channels))
	for _, raw := range channels {
		ch := strings.TrimSpace(raw)
		if ch == "" {
			return nil, errors.New("allowed_channels must not contain empty channel names")
		}
		if strings.ContainsAny(ch, "\r\n") {
			return nil, fmt.Errorf("allowed_channels contains invalid channel name %q", ch)
		}
		if known != nil {
			if _, ok := known[ch]; !ok {
				return nil, fmt.Errorf("allowed_channels references unknown logical channel %q", ch)
			}
		}
		if _, dup := seen[ch]; dup {
			continue
		}
		seen[ch] = struct{}{}
		out = append(out, ch)
	}
	return out, nil
}

// ValidateAllowedTools normalizes and validates a job's allowed custom tool IDs.
func ValidateAllowedTools(tools []string) ([]string, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(tools))
	out := make([]string, 0, len(tools))
	for _, raw := range tools {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, errors.New("allowed_tools must not contain empty tool ids")
		}
		if err := ValidateToolID(id); err != nil {
			return nil, fmt.Errorf("allowed_tools: %w", err)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// ValidateModelProfile normalizes and validates an optional per-job model profile override.
// An empty value means "use the default auto_job route". When cfg defines llm.models,
// any non-empty profile name must exist in cfg.LLM.Models.
func ValidateModelProfile(profile string, cfg *config.Config) (string, error) {
	p := strings.TrimSpace(profile)
	if p == "" {
		return "", nil
	}
	if cfg != nil && len(cfg.LLM.Models) > 0 {
		if _, ok := cfg.LLM.Models[p]; !ok {
			return "", fmt.Errorf("model_profile references unknown llm profile %q", p)
		}
	}
	return p, nil
}

// ValidateJobStatus verifies that status is a recognized JobStatus value.
func ValidateJobStatus(status JobStatus) error {
	switch status {
	case "", JobStatusDraft, JobStatusActive, JobStatusPaused, JobStatusBroken, JobStatusArchived:
		return nil
	default:
		return fmt.Errorf("unsupported job status %q", status)
	}
}

// LoadJobMeta reads and parses a meta.json file.
func LoadJobMeta(path string) (JobMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return JobMeta{}, fmt.Errorf("read job meta %q: %w", path, err)
	}
	var meta JobMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return JobMeta{}, fmt.Errorf("parse job meta %q: %w", path, err)
	}
	if err := ValidateJobID(meta.ID); err != nil {
		return JobMeta{}, err
	}
	return meta, nil
}

// SaveJobMeta writes meta.json atomically via a temporary file in the same directory.
func SaveJobMeta(path string, meta JobMeta) error {
	if err := ValidateJobID(meta.ID); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := mkdirAllInheritOwner(dir, 0o755); err != nil {
		return fmt.Errorf("create job dir %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal job meta %q: %w", meta.ID, err)
	}
	data = append(data, '\n')

	return writeFileAtomic(path, data, 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := mkdirAllInheritOwner(dir, 0o755); err != nil {
		return fmt.Errorf("create dir %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		// Best-effort on platforms that ignore POSIX mode bits.
		_ = err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp file: %w", err)
	}
	inheritFileOwner(tmpName, path)
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename %q: %w", path, err)
	}
	return nil
}

// NormalizeTriggers validates triggers and converts any `once.after` relative duration
// into an absolute RFC3339 timestamp in `once.at`, as required by SPEC.md Section 6.
func NormalizeTriggers(triggers []Trigger, now time.Time, loc *time.Location) ([]Trigger, error) {
	if loc == nil {
		loc = time.UTC
	}
	out := make([]Trigger, len(triggers))
	for i, tr := range triggers {
		switch tr.Type {
		case "schedule":
			if strings.TrimSpace(tr.Expr) == "" {
				return nil, fmt.Errorf("trigger[%d]: schedule expr must not be empty", i)
			}
			if _, err := parseSchedule(tr.Expr, loc); err != nil {
				return nil, fmt.Errorf("trigger[%d]: invalid schedule expr %q: %w", i, tr.Expr, err)
			}
		case "once":
			hasAt := strings.TrimSpace(tr.At) != ""
			hasAfter := strings.TrimSpace(tr.After) != ""
			if tr.OnApprove {
				if hasAt || hasAfter {
					return nil, fmt.Errorf("trigger[%d]: once trigger with on_approve cannot specify 'at' or 'after'", i)
				}
				tr.At = ""
				tr.After = ""
				out[i] = tr
				continue
			}
			if !hasAt && !hasAfter {
				return nil, fmt.Errorf("trigger[%d]: once trigger requires 'at', 'after', or 'on_approve'", i)
			}
			if hasAt && hasAfter {
				return nil, fmt.Errorf("trigger[%d]: once trigger cannot specify both 'at' and 'after'", i)
			}
			var target time.Time
			if hasAfter {
				d, err := time.ParseDuration(strings.TrimSpace(tr.After))
				if err != nil {
					return nil, fmt.Errorf("trigger[%d]: invalid once after %q: %w", i, tr.After, err)
				}
				if d < 0 {
					return nil, fmt.Errorf("trigger[%d]: once after must be non-negative", i)
				}
				target = now.Add(d).In(loc)
			} else {
				parsed, err := parseTimestamp(strings.TrimSpace(tr.At))
				if err != nil {
					return nil, fmt.Errorf("trigger[%d]: invalid once at %q: %w", i, tr.At, err)
				}
				target = parsed.In(loc)
			}
			tr.At = formatRFC3339(target)
			tr.After = ""
		case "event":
			if strings.TrimSpace(tr.Name) == "" {
				return nil, fmt.Errorf("trigger[%d]: event name must not be empty", i)
			}
			tr.Name = strings.TrimSpace(tr.Name)
		default:
			return nil, fmt.Errorf("trigger[%d]: unsupported trigger type %q", i, tr.Type)
		}
		out[i] = tr
	}
	return out, nil
}

// ResolveOnApproveTriggers converts any `once` trigger marked `on_approve: true` into an
// immediate absolute `at` timestamp at approval/activation time.
func ResolveOnApproveTriggers(triggers []Trigger, now time.Time, loc *time.Location) []Trigger {
	if loc == nil {
		loc = time.UTC
	}
	out := make([]Trigger, len(triggers))
	for i, tr := range triggers {
		if tr.Type == "once" && tr.OnApprove {
			tr.At = formatRFC3339(now.In(loc))
			tr.After = ""
			tr.OnApprove = false
		}
		out[i] = tr
	}
	return out
}

// IsOnceOnlyTriggers reports whether triggers is non-empty and consists solely of `once` triggers.
func IsOnceOnlyTriggers(triggers []Trigger) bool {
	if len(triggers) == 0 {
		return false
	}
	for _, tr := range triggers {
		if tr.Type != "once" {
			return false
		}
	}
	return true
}

func parseTimestamp(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported ISO8601 timestamp %q", raw)
}

func formatRFC3339(t time.Time) string {
	if t.Nanosecond() == 0 {
		return t.Format(time.RFC3339)
	}
	return t.Format(time.RFC3339Nano)
}
