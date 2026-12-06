package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RunningJobIDs returns the sorted list of job IDs currently executing.
func (e *Engine) RunningJobIDs() []string {
	if e == nil {
		return nil
	}
	e.runningMu.Lock()
	defer e.runningMu.Unlock()
	if len(e.running) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(e.running))
	for id, active := range e.running {
		if active {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// IsJobRunning reports whether jobID is currently executing.
func (e *Engine) IsJobRunning(jobID string) bool {
	if e == nil {
		return false
	}
	e.runningMu.Lock()
	defer e.runningMu.Unlock()
	return e.running[jobID]
}

// RedactString masks any secret values loaded from job_secrets.env with "[REDACTED]".
func (e *Engine) RedactString(s string) string {
	if e == nil || e.cfg == nil || s == "" {
		return s
	}
	secretVals := loadSecretValuesForRedaction(e.cfg.Paths.JobSecretsFile)
	if len(secretVals) == 0 {
		return s
	}
	out := s
	for _, sec := range secretVals {
		if strings.Contains(out, sec) {
			out = strings.ReplaceAll(out, sec, redactedPlaceholder)
		}
	}
	return out
}

// RedactAny masks secret values from job_secrets.env inside a JSON-compatible value tree.
func (e *Engine) RedactAny(v any) any {
	if e == nil || e.cfg == nil || v == nil {
		return v
	}
	secretVals := loadSecretValuesForRedaction(e.cfg.Paths.JobSecretsFile)
	if len(secretVals) == 0 {
		return v
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return v
	}
	return redactValue(generic, secretVals)
}

// JobFileFlags reports lightweight presence flags for draft/backup/log files of a job.
type JobFileFlags struct {
	HasDraftMeta   bool `json:"has_draft_meta"`
	HasDraftScript bool `json:"has_draft_script"`
	HasPrev        bool `json:"has_prev"`
	HasLastRunLog  bool `json:"has_last_run_log"`
	HasDataDB      bool `json:"has_data_db"`
}

// JobFileFlags inspects which auxiliary files exist in jobs/<jobID>/.
func (e *Engine) JobFileFlags(jobID string) JobFileFlags {
	if e == nil || e.jobs == nil {
		return JobFileFlags{}
	}
	dir, err := e.jobs.JobDir(jobID)
	if err != nil {
		return JobFileFlags{}
	}
	return JobFileFlags{
		HasDraftMeta:   fileExists(filepath.Join(dir, "meta.draft.json")),
		HasDraftScript: fileExists(filepath.Join(dir, "script.draft.py")),
		HasPrev:        fileExists(filepath.Join(dir, "meta.json.prev")) || fileExists(filepath.Join(dir, "script.py.prev")),
		HasLastRunLog:  fileExists(filepath.Join(dir, "last_run.log")),
		HasDataDB:      fileExists(filepath.Join(dir, "data.db")),
	}
}

// JobFilesSnapshot holds redacted metadata, scripts, draft files, and last_run.log for a job.
type JobFilesSnapshot struct {
	Meta           JobMeta  `json:"meta"`
	HasDraftMeta   bool     `json:"has_draft_meta"`
	DraftMeta      *JobMeta `json:"draft_meta,omitempty"`
	HasScript      bool     `json:"has_script"`
	Script         string   `json:"script,omitempty"`
	HasDraftScript bool     `json:"has_draft_script"`
	DraftScript    string   `json:"draft_script,omitempty"`
	HasPrev        bool     `json:"has_prev"`
	PrevScript     string   `json:"prev_script,omitempty"`
	HasLastRunLog  bool     `json:"has_last_run_log"`
	LastRunLog     string   `json:"last_run_log,omitempty"`
	HasDataDB      bool     `json:"has_data_db"`
	DataDBBytes    int64    `json:"data_db_bytes,omitempty"`
	IsRunning      bool     `json:"is_running"`
}

const maxInspectFileBytes = 256 << 10 // 256 KiB cap for dashboard code/log viewer

// InspectJobFiles loads a job's metadata, scripts, draft versions, and last_run.log with secrets redacted.
func (e *Engine) InspectJobFiles(jobID string) (JobFilesSnapshot, error) {
	meta, err := e.jobs.GetJob(jobID)
	if err != nil {
		return JobFilesSnapshot{}, err
	}
	dir, err := e.jobs.JobDir(jobID)
	if err != nil {
		return JobFilesSnapshot{}, err
	}

	snap := JobFilesSnapshot{
		Meta:      meta,
		IsRunning: e.IsJobRunning(jobID),
	}

	if dm, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
		snap.HasDraftMeta = true
		snap.DraftMeta = &dm
	}
	if txt, ok := e.readRedactedFile(filepath.Join(dir, "script.py"), maxInspectFileBytes); ok {
		snap.HasScript = true
		snap.Script = txt
	}
	if txt, ok := e.readRedactedFile(filepath.Join(dir, "script.draft.py"), maxInspectFileBytes); ok {
		snap.HasDraftScript = true
		snap.DraftScript = txt
	}
	if txt, ok := e.readRedactedFile(filepath.Join(dir, "script.py.prev"), maxInspectFileBytes); ok {
		snap.HasPrev = true
		snap.PrevScript = txt
	} else if fileExists(filepath.Join(dir, "meta.json.prev")) {
		snap.HasPrev = true
	}
	if txt, ok := e.readRedactedFile(filepath.Join(dir, "last_run.log"), maxInspectFileBytes); ok {
		snap.HasLastRunLog = true
		snap.LastRunLog = txt
	}
	if info, err := os.Stat(filepath.Join(dir, "data.db")); err == nil && !info.IsDir() {
		snap.HasDataDB = true
		snap.DataDBBytes = info.Size()
	}
	return snap, nil
}

// ToolFileFlags reports lightweight presence flags for draft/backup/log files of a custom tool.
type ToolFileFlags struct {
	HasDraftMeta   bool `json:"has_draft_meta"`
	HasDraftScript bool `json:"has_draft_script"`
	HasPrev        bool `json:"has_prev"`
	HasLastRunLog  bool `json:"has_last_run_log"`
}

// ToolFileFlags inspects which auxiliary files exist in tools/<toolID>/.
func (e *Engine) ToolFileFlags(toolID string) ToolFileFlags {
	if e == nil || e.customTools == nil {
		return ToolFileFlags{}
	}
	dir, err := e.customTools.ToolDir(toolID)
	if err != nil {
		return ToolFileFlags{}
	}
	return ToolFileFlags{
		HasDraftMeta:   fileExists(filepath.Join(dir, "meta.draft.json")),
		HasDraftScript: fileExists(filepath.Join(dir, "script.draft.py")),
		HasPrev:        fileExists(filepath.Join(dir, "meta.json.prev")) || fileExists(filepath.Join(dir, "script.py.prev")),
		HasLastRunLog:  fileExists(filepath.Join(dir, "last_run.log")),
	}
}

// ToolFilesSnapshot holds redacted metadata, scripts, draft files, and last_run.log for a custom tool.
type ToolFilesSnapshot struct {
	Meta           ToolMeta  `json:"meta"`
	HasDraftMeta   bool      `json:"has_draft_meta"`
	DraftMeta      *ToolMeta `json:"draft_meta,omitempty"`
	HasScript      bool      `json:"has_script"`
	Script         string    `json:"script,omitempty"`
	HasDraftScript bool      `json:"has_draft_script"`
	DraftScript    string    `json:"draft_script,omitempty"`
	HasPrev        bool      `json:"has_prev"`
	PrevScript     string    `json:"prev_script,omitempty"`
	HasLastRunLog  bool      `json:"has_last_run_log"`
	LastRunLog     string    `json:"last_run_log,omitempty"`
}

// InspectToolFiles loads a custom tool's metadata, scripts, draft versions, and last_run.log with secrets redacted.
func (e *Engine) InspectToolFiles(toolID string) (ToolFilesSnapshot, error) {
	meta, err := e.customTools.GetTool(toolID)
	if err != nil {
		return ToolFilesSnapshot{}, err
	}
	dir, err := e.customTools.ToolDir(toolID)
	if err != nil {
		return ToolFilesSnapshot{}, err
	}

	snap := ToolFilesSnapshot{
		Meta: meta,
	}
	if dm, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
		snap.HasDraftMeta = true
		snap.DraftMeta = &dm
	}
	if txt, ok := e.readRedactedFile(filepath.Join(dir, "script.py"), maxInspectFileBytes); ok {
		snap.HasScript = true
		snap.Script = txt
	}
	if txt, ok := e.readRedactedFile(filepath.Join(dir, "script.draft.py"), maxInspectFileBytes); ok {
		snap.HasDraftScript = true
		snap.DraftScript = txt
	}
	if txt, ok := e.readRedactedFile(filepath.Join(dir, "script.py.prev"), maxInspectFileBytes); ok {
		snap.HasPrev = true
		snap.PrevScript = txt
	} else if fileExists(filepath.Join(dir, "meta.json.prev")) {
		snap.HasPrev = true
	}
	if txt, ok := e.readRedactedFile(filepath.Join(dir, "last_run.log"), maxInspectFileBytes); ok {
		snap.HasLastRunLog = true
		snap.LastRunLog = txt
	}
	return snap, nil
}

func (e *Engine) readRedactedFile(path string, maxBytes int) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	truncated := false
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[:maxBytes]
		truncated = true
	}
	text := e.RedactString(string(data))
	if truncated {
		text += "\n... (truncated)"
	}
	return text, true
}
