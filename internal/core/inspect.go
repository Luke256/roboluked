package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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

// RedactString masks any secret values (from job_secrets.env and Core secrets) with "[REDACTED]".
func (e *Engine) RedactString(s string) string {
	if e == nil || s == "" {
		return s
	}
	return redactStringWithSecrets(s, e.redactionSecrets())
}

// RedactAny masks secret values (from job_secrets.env and Core secrets) inside a JSON-compatible value tree.
func (e *Engine) RedactAny(v any) any {
	if e == nil || v == nil {
		return v
	}
	secretVals := e.redactionSecrets()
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
	}
}

// JobFilesSnapshot holds redacted metadata, scripts, draft files, and last_run.log for a job.
// When HasMeta is false, the job is an unpromoted draft-only job whose Meta is synthesized from
// meta.draft.json (or a minimal draft placeholder when only script.draft.py exists).
type JobFilesSnapshot struct {
	HasMeta        bool     `json:"has_meta"`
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
	IsRunning      bool     `json:"is_running"`
}

const maxInspectFileBytes = 256 << 10 // 256 KiB cap for dashboard code/log viewer

// DraftOnlyJobs returns metadata for jobs under jobs_dir that have draft files
// (meta.draft.json and/or script.draft.py) but no production meta.json yet, sorted by ID.
func (e *Engine) DraftOnlyJobs() ([]JobMeta, error) {
	if e == nil || e.jobs == nil || e.cfg == nil {
		return []JobMeta{}, nil
	}
	entries, err := os.ReadDir(e.cfg.Paths.JobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []JobMeta{}, nil
		}
		return nil, fmt.Errorf("read jobs dir: %w", err)
	}
	var out []JobMeta
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		jobID := entry.Name()
		if err := ValidateJobID(jobID); err != nil {
			continue
		}
		dir := filepath.Join(e.cfg.Paths.JobsDir, jobID)
		if fileExists(filepath.Join(dir, "meta.json")) {
			continue
		}
		metaDraftPath := filepath.Join(dir, "meta.draft.json")
		scriptDraftPath := filepath.Join(dir, "script.draft.py")
		hasMetaDraft := fileExists(metaDraftPath)
		hasScriptDraft := fileExists(scriptDraftPath)
		if !hasMetaDraft && !hasScriptDraft {
			continue
		}
		var meta JobMeta
		if hasMetaDraft {
			loaded, err := LoadJobMeta(metaDraftPath)
			if err == nil {
				meta = loaded
			}
		}
		meta.ID = jobID
		if meta.Status == "" {
			meta.Status = JobStatusDraft
		}
		if meta.UpdatedAt.IsZero() {
			if info, err := os.Stat(scriptDraftPath); err == nil {
				meta.UpdatedAt = info.ModTime()
				if meta.CreatedAt.IsZero() {
					meta.CreatedAt = info.ModTime()
				}
			}
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// InspectJobFiles loads a job's metadata, scripts, draft versions, and last_run.log with secrets redacted.
// It also succeeds for newly created draft-only jobs that have meta.draft.json and/or script.draft.py
// without a production meta.json yet.
func (e *Engine) InspectJobFiles(jobID string) (JobFilesSnapshot, error) {
	dir, err := e.jobs.JobDir(jobID)
	if err != nil {
		return JobFilesSnapshot{}, err
	}

	snap := JobFilesSnapshot{
		IsRunning: e.IsJobRunning(jobID),
	}

	meta, err := e.jobs.GetJob(jobID)
	switch {
	case err == nil:
		snap.HasMeta = true
		snap.Meta = meta
	case errors.Is(err, ErrJobNotFound) || errors.Is(err, os.ErrNotExist):
		hasMetaDraft := fileExists(filepath.Join(dir, "meta.draft.json"))
		hasScriptDraft := fileExists(filepath.Join(dir, "script.draft.py"))
		if !hasMetaDraft && !hasScriptDraft {
			return JobFilesSnapshot{}, fmt.Errorf("%w: %s", ErrJobNotFound, jobID)
		}
		snap.HasMeta = false
		snap.Meta = JobMeta{
			ID:     jobID,
			Status: JobStatusDraft,
		}
	default:
		return JobFilesSnapshot{}, err
	}

	if dm, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
		snap.HasDraftMeta = true
		snap.DraftMeta = &dm
		if !snap.HasMeta {
			snap.Meta = dm
			snap.Meta.ID = jobID
			if snap.Meta.Status == "" {
				snap.Meta.Status = JobStatusDraft
			}
		}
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

// ToolJobReference identifies a job (production or draft) that references a custom tool in allowed_tools.
type ToolJobReference struct {
	JobID  string `json:"job_id"`
	Name   string `json:"name,omitempty"`
	Status string `json:"status"`
	Draft  bool   `json:"draft,omitempty"`
}

// CollectToolJobReferences scans all production and draft job metadata under jobs_dir
// and returns a map of tool_id -> sorted list of referencing jobs.
func (e *Engine) CollectToolJobReferences() map[string][]ToolJobReference {
	refs := make(map[string][]ToolJobReference)
	if e == nil || e.cfg == nil {
		return refs
	}
	entries, err := os.ReadDir(e.cfg.Paths.JobsDir)
	if err != nil {
		return refs
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		jobID := entry.Name()
		if err := ValidateJobID(jobID); err != nil {
			continue
		}
		dir := filepath.Join(e.cfg.Paths.JobsDir, jobID)
		addedForJob := make(map[string]bool)
		if prodMeta, err := LoadJobMeta(filepath.Join(dir, "meta.json")); err == nil {
			for _, tid := range prodMeta.AllowedTools {
				if addedForJob[tid] {
					continue
				}
				addedForJob[tid] = true
				refs[tid] = append(refs[tid], ToolJobReference{
					JobID:  prodMeta.ID,
					Name:   prodMeta.Name,
					Status: string(prodMeta.Status),
					Draft:  false,
				})
			}
		}
		if draftMeta, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			for _, tid := range draftMeta.AllowedTools {
				if addedForJob[tid] {
					continue
				}
				addedForJob[tid] = true
				st := string(draftMeta.Status)
				if st == "" {
					st = string(JobStatusDraft)
				}
				refs[tid] = append(refs[tid], ToolJobReference{
					JobID:  jobID,
					Name:   draftMeta.Name,
					Status: st,
					Draft:  true,
				})
			}
		}
	}
	for tid := range refs {
		sort.Slice(refs[tid], func(i, j int) bool {
			return refs[tid][i].JobID < refs[tid][j].JobID
		})
	}
	return refs
}

// ToolJobReferences returns all jobs (production or draft) referencing toolID in allowed_tools.
func (e *Engine) ToolJobReferences(toolID string) []ToolJobReference {
	if e == nil {
		return nil
	}
	list := e.CollectToolJobReferences()[toolID]
	if len(list) == 0 {
		return nil
	}
	return list
}

// ToolFilesSnapshot holds redacted metadata, scripts, draft files, and last_run.log for a custom tool.
// When HasMeta is false, the tool is an unpromoted draft-only tool whose Meta is synthesized from
// meta.draft.json (or a minimal draft placeholder when only script.draft.py exists).
type ToolFilesSnapshot struct {
	HasMeta          bool               `json:"has_meta"`
	Meta             ToolMeta           `json:"meta"`
	HasDraftMeta     bool               `json:"has_draft_meta"`
	DraftMeta        *ToolMeta          `json:"draft_meta,omitempty"`
	HasScript        bool               `json:"has_script"`
	Script           string             `json:"script,omitempty"`
	HasDraftScript   bool               `json:"has_draft_script"`
	DraftScript      string             `json:"draft_script,omitempty"`
	HasPrev          bool               `json:"has_prev"`
	PrevScript       string             `json:"prev_script,omitempty"`
	HasLastRunLog    bool               `json:"has_last_run_log"`
	LastRunLog       string             `json:"last_run_log,omitempty"`
	ReferencedByJobs []ToolJobReference `json:"referenced_by_jobs,omitempty"`
}

// DraftOnlyTools returns metadata for custom tools under tools_dir that have draft files
// (meta.draft.json and/or script.draft.py) but no production meta.json yet, sorted by ID.
func (e *Engine) DraftOnlyTools() ([]ToolMeta, error) {
	if e == nil || e.customTools == nil || e.cfg == nil {
		return []ToolMeta{}, nil
	}
	toolsDir := e.cfg.ToolsDir()
	entries, err := os.ReadDir(toolsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ToolMeta{}, nil
		}
		return nil, fmt.Errorf("read tools dir: %w", err)
	}
	var out []ToolMeta
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		toolID := entry.Name()
		if err := ValidateToolID(toolID); err != nil {
			continue
		}
		dir := filepath.Join(toolsDir, toolID)
		if fileExists(filepath.Join(dir, "meta.json")) {
			continue
		}
		metaDraftPath := filepath.Join(dir, "meta.draft.json")
		scriptDraftPath := filepath.Join(dir, "script.draft.py")
		hasMetaDraft := fileExists(metaDraftPath)
		hasScriptDraft := fileExists(scriptDraftPath)
		if !hasMetaDraft && !hasScriptDraft {
			continue
		}
		var meta ToolMeta
		if hasMetaDraft {
			loaded, err := LoadToolMeta(metaDraftPath)
			if err == nil {
				meta = loaded
			}
		}
		meta.ID = toolID
		if meta.Status == "" {
			meta.Status = ToolStatusDraft
		}
		if meta.UpdatedAt.IsZero() {
			if info, err := os.Stat(scriptDraftPath); err == nil {
				meta.UpdatedAt = info.ModTime()
				if meta.CreatedAt.IsZero() {
					meta.CreatedAt = info.ModTime()
				}
			}
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// InspectToolFiles loads a custom tool's metadata, scripts, draft versions, and last_run.log with secrets redacted.
// It also succeeds for newly created draft-only tools that have meta.draft.json and/or script.draft.py
// without a production meta.json yet.
func (e *Engine) InspectToolFiles(toolID string) (ToolFilesSnapshot, error) {
	dir, err := e.customTools.ToolDir(toolID)
	if err != nil {
		return ToolFilesSnapshot{}, err
	}

	var snap ToolFilesSnapshot
	meta, err := e.customTools.GetTool(toolID)
	switch {
	case err == nil:
		snap.HasMeta = true
		snap.Meta = meta
	case errors.Is(err, ErrToolNotFound) || errors.Is(err, os.ErrNotExist):
		hasMetaDraft := fileExists(filepath.Join(dir, "meta.draft.json"))
		hasScriptDraft := fileExists(filepath.Join(dir, "script.draft.py"))
		if !hasMetaDraft && !hasScriptDraft {
			return ToolFilesSnapshot{}, fmt.Errorf("%w: %s", ErrToolNotFound, toolID)
		}
		snap.HasMeta = false
		snap.Meta = ToolMeta{
			ID:     toolID,
			Status: ToolStatusDraft,
		}
	default:
		return ToolFilesSnapshot{}, err
	}

	if dm, err := LoadToolMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
		snap.HasDraftMeta = true
		snap.DraftMeta = &dm
		if !snap.HasMeta {
			snap.Meta = dm
			snap.Meta.ID = toolID
			if snap.Meta.Status == "" {
				snap.Meta.Status = ToolStatusDraft
			}
		}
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
	snap.ReferencedByJobs = e.ToolJobReferences(toolID)
	return snap, nil
}

// BuildLiveApprovalFileDiffs computes redacted file diffs directly from disk for a job or tool's
// current draft files (used as a fallback for pending approvals created before file_diffs snapshots).
func (e *Engine) BuildLiveApprovalFileDiffs(kind, targetID string) []ApprovalFileDiff {
	if e == nil {
		return nil
	}
	var (
		dir string
		err error
	)
	switch kind {
	case "tool":
		if e.customTools == nil {
			return nil
		}
		dir, err = e.customTools.ToolDir(targetID)
	default:
		if e.jobs == nil {
			return nil
		}
		dir, err = e.jobs.JobDir(targetID)
	}
	if err != nil {
		return nil
	}
	hasMetaDraft := fileExists(filepath.Join(dir, "meta.draft.json"))
	hasScriptDraft := fileExists(filepath.Join(dir, "script.draft.py"))
	if !hasMetaDraft && !hasScriptDraft {
		return nil
	}
	return buildDraftFileDiffs(e.cfg, e.coreSecretValues, dir, hasMetaDraft, hasScriptDraft)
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
