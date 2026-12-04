package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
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
	Type  string `json:"type"`
	Expr  string `json:"expr,omitempty"`
	At    string `json:"at,omitempty"`
	After string `json:"after,omitempty"`
	Name  string `json:"name,omitempty"`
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
	UseDB                  bool           `json:"use_db"`
	EnvKeys                []string       `json:"env_keys"`
	TimeoutSeconds         int            `json:"timeout_seconds"`
	MaxConsecutiveFailures int            `json:"max_consecutive_failures"`
	State                  JobState       `json:"state"`
	CreatedAt              time.Time      `json:"created_at"`
	UpdatedAt              time.Time      `json:"updated_at"`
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
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create job dir %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal job meta %q: %w", meta.ID, err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".meta-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp meta file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write temp meta file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp meta file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename meta file %q: %w", path, err)
	}
	return nil
}
