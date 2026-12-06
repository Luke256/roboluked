package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
)

const defaultMaxConsecutiveFailures = 3

var (
	ErrJobNotFound  = errors.New("job not found")
	ErrNoDraft      = errors.New("no draft files found for job")
	ErrNoBackup     = errors.New("no previous backup files found for job")
	ErrDraftChanged = errors.New("draft files changed since approval was requested")
)

type draftHashes struct {
	ScriptSHA256 string `json:"script_sha256"`
	MetaSHA256   string `json:"meta_sha256"`
}

// DraftChangeSummary captures non-sensitive metadata describing what a draft approval
// will create or modify when promoted to production.
type DraftChangeSummary struct {
	Action          string   `json:"action"` // "create" or "update"
	ChangedFiles    []string `json:"changed_files"`
	Changes         []string `json:"changes,omitempty"`
	AttachmentIDs   []string `json:"attachment_ids,omitempty"`
	ScriptPreview   string   `json:"script_preview,omitempty"`
	ScriptTruncated bool     `json:"script_truncated,omitempty"`
}

// JobManager manages job metadata files (meta.json), drafts (*.draft.*),
// backups (*.prev), failure counters, and atomic approval promotion.
type JobManager struct {
	cfg *config.Config
	db  *db.DB
	loc *time.Location
	now func() time.Time
	mu  sync.Mutex
}

// NewJobManager constructs a JobManager rooted at cfg.Paths.JobsDir.
func NewJobManager(cfg *config.Config, coreDB *db.DB, now func() time.Time) (*JobManager, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", cfg.Timezone, err)
	}
	if now == nil {
		now = time.Now
	}
	return &JobManager{
		cfg: cfg,
		db:  coreDB,
		loc: loc,
		now: now,
	}, nil
}

// JobDir returns the directory path for a given job ID.
func (jm *JobManager) JobDir(jobID string) (string, error) {
	if err := ValidateJobID(jobID); err != nil {
		return "", err
	}
	return filepath.Join(jm.cfg.Paths.JobsDir, jobID), nil
}

// ListJobs returns all jobs that have a production meta.json, sorted by ID.
func (jm *JobManager) ListJobs() ([]JobMeta, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	entries, err := os.ReadDir(jm.cfg.Paths.JobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []JobMeta{}, nil
		}
		return nil, fmt.Errorf("read jobs dir: %w", err)
	}

	var jobs []JobMeta
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		metaPath := filepath.Join(jm.cfg.Paths.JobsDir, e.Name(), "meta.json")
		if _, err := os.Stat(metaPath); errors.Is(err, os.ErrNotExist) {
			continue
		}
		meta, err := LoadJobMeta(metaPath)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, meta)
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })
	return jobs, nil
}

// GetJob loads a single job's production meta.json.
func (jm *JobManager) GetJob(jobID string) (JobMeta, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.getJobLocked(jobID)
}

func (jm *JobManager) getJobLocked(jobID string) (JobMeta, error) {
	dir, err := jm.JobDir(jobID)
	if err != nil {
		return JobMeta{}, err
	}
	metaPath := filepath.Join(dir, "meta.json")
	meta, err := LoadJobMeta(metaPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return JobMeta{}, fmt.Errorf("%w: %s", ErrJobNotFound, jobID)
		}
		return JobMeta{}, err
	}
	return meta, nil
}

// SaveJob normalizes triggers (converting once.after to absolute once.at),
// sets timestamps/defaults, and atomically writes meta.json.
func (jm *JobManager) SaveJob(meta JobMeta) (JobMeta, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	if err := ValidateJobID(meta.ID); err != nil {
		return JobMeta{}, err
	}
	if err := ValidateJobStatus(meta.Status); err != nil {
		return JobMeta{}, err
	}
	if meta.TimeoutSeconds < 0 {
		return JobMeta{}, fmt.Errorf("timeout_seconds must be non-negative: %d", meta.TimeoutSeconds)
	}
	if meta.MaxConsecutiveFailures < 0 {
		return JobMeta{}, fmt.Errorf("max_consecutive_failures must be non-negative: %d", meta.MaxConsecutiveFailures)
	}
	envKeys, err := ValidateEnvKeys(meta.EnvKeys)
	if err != nil {
		return JobMeta{}, err
	}
	meta.EnvKeys = envKeys
	attIDs, err := ValidateAttachmentIDs(meta.AttachmentIDs)
	if err != nil {
		return JobMeta{}, err
	}
	meta.AttachmentIDs = attIDs
	allowedChs, err := ValidateAllowedChannels(meta.AllowedChannels, jm.cfg)
	if err != nil {
		return JobMeta{}, err
	}
	meta.AllowedChannels = allowedChs
	modelProfile, err := ValidateModelProfile(meta.ModelProfile, jm.cfg)
	if err != nil {
		return JobMeta{}, err
	}
	meta.ModelProfile = modelProfile
	now := jm.now().In(jm.loc)
	normalized, err := NormalizeTriggers(meta.Triggers, now, jm.loc)
	if err != nil {
		return JobMeta{}, err
	}
	meta.Triggers = ResolveOnApproveTriggers(normalized, now, jm.loc)
	if meta.Status == "" {
		meta.Status = JobStatusDraft
	}
	if meta.MaxConsecutiveFailures <= 0 {
		meta.MaxConsecutiveFailures = defaultMaxConsecutiveFailures
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = now
	}
	meta.UpdatedAt = now

	dir, err := jm.JobDir(meta.ID)
	if err != nil {
		return JobMeta{}, err
	}
	if err := SaveJobMeta(filepath.Join(dir, "meta.json"), meta); err != nil {
		return JobMeta{}, err
	}
	return meta, nil
}

// SaveDraft writes meta.draft.json and/or script.draft.py for jobID.
// If meta != nil, triggers are normalized before saving. If script != nil, script.draft.py is written.
func (jm *JobManager) SaveDraft(jobID string, meta *JobMeta, script *string) error {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return err
	}
	if meta == nil && script == nil {
		return errors.New("SaveDraft requires at least meta or script")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create job dir %q: %w", dir, err)
	}

	if meta != nil {
		m := *meta
		m.ID = jobID
		if err := ValidateJobStatus(m.Status); err != nil {
			return err
		}
		if m.TimeoutSeconds < 0 {
			return fmt.Errorf("timeout_seconds must be non-negative: %d", m.TimeoutSeconds)
		}
		if m.MaxConsecutiveFailures < 0 {
			return fmt.Errorf("max_consecutive_failures must be non-negative: %d", m.MaxConsecutiveFailures)
		}
		envKeys, err := ValidateEnvKeys(m.EnvKeys)
		if err != nil {
			return err
		}
		m.EnvKeys = envKeys
		attIDs, err := ValidateAttachmentIDs(m.AttachmentIDs)
		if err != nil {
			return err
		}
		m.AttachmentIDs = attIDs
		allowedChs, err := ValidateAllowedChannels(m.AllowedChannels, jm.cfg)
		if err != nil {
			return err
		}
		m.AllowedChannels = allowedChs
		modelProfile, err := ValidateModelProfile(m.ModelProfile, jm.cfg)
		if err != nil {
			return err
		}
		m.ModelProfile = modelProfile
		now := jm.now().In(jm.loc)
		normalized, err := NormalizeTriggers(m.Triggers, now, jm.loc)
		if err != nil {
			return err
		}
		m.Triggers = normalized
		if m.Status == "" {
			m.Status = JobStatusDraft
		}
		if m.MaxConsecutiveFailures <= 0 {
			m.MaxConsecutiveFailures = defaultMaxConsecutiveFailures
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = now
		}
		m.UpdatedAt = now
		if err := SaveJobMeta(filepath.Join(dir, "meta.draft.json"), m); err != nil {
			return err
		}
	}

	if script != nil {
		if err := writeFileAtomic(filepath.Join(dir, "script.draft.py"), []byte(*script), 0o600); err != nil {
			return fmt.Errorf("write script.draft.py: %w", err)
		}
	}
	return nil
}

// SaveDraftPatch safely creates or updates a job's draft files.
// When metaPatch is provided and replaceMeta is false, fields in metaPatch are merged
// on top of the existing draft (meta.draft.json) or production metadata (meta.json),
// preserving omitted fields and protecting runtime-managed state/timestamps.
func (jm *JobManager) SaveDraftPatch(jobID string, metaPatch map[string]any, script *string, replaceMeta bool) (JobMeta, []string, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return JobMeta{}, nil, err
	}
	if metaPatch == nil && script == nil {
		return JobMeta{}, nil, errors.New("save_draft requires at least meta or script")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return JobMeta{}, nil, fmt.Errorf("create job dir %q: %w", dir, err)
	}

	now := jm.now().In(jm.loc)
	var (
		resultingMeta JobMeta
		changedFields []string
	)

	if metaPatch != nil {
		metaDraftPath := filepath.Join(dir, "meta.draft.json")
		metaProdPath := filepath.Join(dir, "meta.json")

		var base JobMeta
		fromExistingProd := false
		if !replaceMeta {
			if fileExists(metaDraftPath) {
				loaded, err := LoadJobMeta(metaDraftPath)
				if err != nil {
					return JobMeta{}, nil, fmt.Errorf("load existing meta.draft.json: %w", err)
				}
				base = loaded
			} else if fileExists(metaProdPath) {
				loaded, err := LoadJobMeta(metaProdPath)
				if err != nil {
					return JobMeta{}, nil, fmt.Errorf("load existing meta.json: %w", err)
				}
				base = loaded
				fromExistingProd = true
			}
		}

		base.ID = jobID
		base.State = JobState{}
		if base.Status == "" {
			base.Status = JobStatusDraft
		}

		// Apply only explicitly provided, whitelisted fields.
		statusExplicit := false
		for key, rawVal := range metaPatch {
			switch key {
			case "id":
				if rawVal != nil {
					s, ok := rawVal.(string)
					if !ok {
						return JobMeta{}, nil, errors.New("meta.id must be a string")
					}
					if strings.TrimSpace(s) != "" && strings.TrimSpace(s) != jobID {
						return JobMeta{}, nil, fmt.Errorf("meta.id %q does not match job_id %q", s, jobID)
					}
				}
			case "state", "created_at", "updated_at":
				// Runtime-managed fields are protected from direct draft edits.
				continue
			case "name":
				var v string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				base.Name = v
				changedFields = append(changedFields, key)
			case "description":
				var v string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				base.Description = v
				changedFields = append(changedFields, key)
			case "status":
				var v string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				st := JobStatus(strings.TrimSpace(v))
				if st == JobStatusBroken {
					return JobMeta{}, nil, errors.New("meta.status cannot be manually set to 'broken'")
				}
				if err := ValidateJobStatus(st); err != nil {
					return JobMeta{}, nil, err
				}
				base.Status = st
				statusExplicit = true
				changedFields = append(changedFields, key)
			case "triggers":
				var v []Trigger
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				base.Triggers = v
				changedFields = append(changedFields, key)
			case "args":
				if rawVal == nil {
					base.Args = nil
				} else {
					var v map[string]any
					if err := decodePatchField(key, rawVal, &v); err != nil {
						return JobMeta{}, nil, err
					}
					base.Args = v
				}
				changedFields = append(changedFields, key)
			case "use_db":
				var v bool
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				base.UseDB = v
				changedFields = append(changedFields, key)
			case "env_keys":
				var v []string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				base.EnvKeys = v
				changedFields = append(changedFields, key)
			case "attachment_ids":
				var v []string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				base.AttachmentIDs = v
				changedFields = append(changedFields, key)
			case "allowed_channels":
				var v []string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				base.AllowedChannels = v
				changedFields = append(changedFields, key)
			case "model_profile":
				if rawVal == nil {
					base.ModelProfile = ""
				} else {
					var v string
					if err := decodePatchField(key, rawVal, &v); err != nil {
						return JobMeta{}, nil, err
					}
					base.ModelProfile = v
				}
				changedFields = append(changedFields, key)
			case "timeout_seconds":
				var v int
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				if v < 0 {
					return JobMeta{}, nil, fmt.Errorf("timeout_seconds must be non-negative: %d", v)
				}
				base.TimeoutSeconds = v
				changedFields = append(changedFields, key)
			case "max_consecutive_failures":
				var v int
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return JobMeta{}, nil, err
				}
				if v < 0 {
					return JobMeta{}, nil, fmt.Errorf("max_consecutive_failures must be non-negative: %d", v)
				}
				base.MaxConsecutiveFailures = v
				changedFields = append(changedFields, key)
			default:
				return JobMeta{}, nil, fmt.Errorf("unsupported meta field %q", key)
			}
		}

		// When editing a broken or archived job without explicitly setting status,
		// prepare it to reactivate on approval; paused jobs stay paused unless resumed.
		if fromExistingProd && !statusExplicit && (base.Status == JobStatusBroken || base.Status == JobStatusArchived) {
			base.Status = JobStatusDraft
		}

		envKeys, err := ValidateEnvKeys(base.EnvKeys)
		if err != nil {
			return JobMeta{}, nil, err
		}
		base.EnvKeys = envKeys
		attIDs, err := ValidateAttachmentIDs(base.AttachmentIDs)
		if err != nil {
			return JobMeta{}, nil, err
		}
		base.AttachmentIDs = attIDs
		allowedChs, err := ValidateAllowedChannels(base.AllowedChannels, jm.cfg)
		if err != nil {
			return JobMeta{}, nil, err
		}
		base.AllowedChannels = allowedChs
		modelProfile, err := ValidateModelProfile(base.ModelProfile, jm.cfg)
		if err != nil {
			return JobMeta{}, nil, err
		}
		base.ModelProfile = modelProfile

		normalized, err := NormalizeTriggers(base.Triggers, now, jm.loc)
		if err != nil {
			return JobMeta{}, nil, err
		}
		base.Triggers = normalized

		if base.Status == "" {
			base.Status = JobStatusDraft
		}
		if base.MaxConsecutiveFailures <= 0 {
			base.MaxConsecutiveFailures = defaultMaxConsecutiveFailures
		}
		if base.CreatedAt.IsZero() {
			base.CreatedAt = now
		}
		base.UpdatedAt = now

		if err := SaveJobMeta(metaDraftPath, base); err != nil {
			return JobMeta{}, nil, err
		}
		resultingMeta = base
	} else {
		// Script-only draft edit: load current draft or production metadata for reporting if available.
		if m, err := LoadJobMeta(filepath.Join(dir, "meta.draft.json")); err == nil {
			resultingMeta = m
		} else if m, err := jm.getJobLocked(jobID); err == nil {
			resultingMeta = m
		} else {
			resultingMeta = JobMeta{ID: jobID, Status: JobStatusDraft}
		}
	}

	if script != nil {
		if err := writeFileAtomic(filepath.Join(dir, "script.draft.py"), []byte(*script), 0o600); err != nil {
			return JobMeta{}, nil, fmt.Errorf("write script.draft.py: %w", err)
		}
		changedFields = append(changedFields, "script")
	}

	sort.Strings(changedFields)
	return resultingMeta, changedFields, nil
}

// DiscardDraft removes any saved draft files (meta.draft.json, script.draft.py) for jobID
// and marks any pending approval requests for that job as "revised".
func (jm *JobManager) DiscardDraft(ctx context.Context, jobID, resolvedBy string) (bool, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return false, err
	}

	removed := false
	for _, name := range []string{"meta.draft.json", "script.draft.py"} {
		p := filepath.Join(dir, name)
		if fileExists(p) {
			if err := os.Remove(p); err != nil {
				return removed, fmt.Errorf("remove %s: %w", name, err)
			}
			removed = true
		}
	}

	if jm.db != nil {
		if strings.TrimSpace(resolvedBy) == "" {
			resolvedBy = "discard_draft"
		}
		if _, err := jm.db.MarkPendingApprovalsRevised(ctx, jobID, "", resolvedBy); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// CreateApprovalRequest registers a pending approval in core.db, embedding SHA-256
// hashes and a non-sensitive change summary of the current draft files into payload_json,
// and marking any earlier pending requests for the same job as "revised".
func (jm *JobManager) CreateApprovalRequest(ctx context.Context, jobID, summary, payloadJSON string) (db.Approval, error) {
	if jm.db == nil {
		return db.Approval{}, errors.New("core db is not configured")
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return db.Approval{}, err
	}
	hashes, err := computeDraftHashes(dir)
	if err != nil {
		return db.Approval{}, err
	}
	changeSummary := jm.buildDraftChangeSummary(ctx, dir, hashes.MetaSHA256 != "", hashes.ScriptSHA256 != "")

	enrichedPayload, err := embedApprovalMetadata(payloadJSON, hashes, changeSummary)
	if err != nil {
		return db.Approval{}, err
	}

	reqID, err := newRequestID()
	if err != nil {
		return db.Approval{}, err
	}
	a := db.Approval{
		RequestID:   reqID,
		JobID:       jobID,
		Status:      db.ApprovalStatusPending,
		Summary:     summary,
		PayloadJSON: enrichedPayload,
		CreatedAt:   jm.now().UTC(),
	}
	if err := jm.db.CreateApproval(ctx, a); err != nil {
		return db.Approval{}, err
	}
	if _, err := jm.db.MarkPendingApprovalsRevised(ctx, jobID, reqID, "superseded:"+reqID); err != nil {
		return db.Approval{}, err
	}
	return a, nil
}

// RejectApproval atomically marks a pending approval as rejected.
func (jm *JobManager) RejectApproval(ctx context.Context, requestID, resolvedBy string) (db.Approval, error) {
	if jm.db == nil {
		return db.Approval{}, errors.New("core db is not configured")
	}
	return jm.db.ResolveApproval(ctx, requestID, db.ApprovalStatusRejected, resolvedBy)
}

// PromoteDraft verifies draft hashes, atomically resolves the pending approval in core.db
// (preventing double-approval across frontends), backs up existing production files to *.prev,
// and promotes script.draft.py / meta.draft.json into production. If a file operation fails
// midway, it rolls back moved files and reverts the approval back to pending.
func (jm *JobManager) PromoteDraft(ctx context.Context, requestID, resolvedBy string) (JobMeta, error) {
	if jm.db == nil {
		return JobMeta{}, errors.New("core db is not configured")
	}

	jm.mu.Lock()
	defer jm.mu.Unlock()

	// Step 1: Validate approval, draft presence, draft hashes, and metadata BEFORE committing DB.
	approval, err := jm.db.GetApproval(ctx, requestID)
	if err != nil {
		return JobMeta{}, err
	}
	if approval.Status != db.ApprovalStatusPending {
		return JobMeta{}, fmt.Errorf("%w: current status is %q", db.ErrApprovalNotPending, approval.Status)
	}

	dir, err := jm.JobDir(approval.JobID)
	if err != nil {
		return JobMeta{}, err
	}
	expectedHashes, err := extractDraftHashes(approval.PayloadJSON)
	if err != nil {
		return JobMeta{}, fmt.Errorf("%w: %v", ErrDraftChanged, err)
	}
	currentHashes, err := computeDraftHashes(dir)
	if err != nil {
		return JobMeta{}, err
	}
	if currentHashes != expectedHashes {
		return JobMeta{}, fmt.Errorf("%w: job %q draft differs from approved request %q", ErrDraftChanged, approval.JobID, requestID)
	}

	metaDraftPath := filepath.Join(dir, "meta.draft.json")
	scriptDraftPath := filepath.Join(dir, "script.draft.py")
	metaProdPath := filepath.Join(dir, "meta.json")
	scriptProdPath := filepath.Join(dir, "script.py")
	hasMetaDraft := currentHashes.MetaSHA256 != ""
	hasScriptDraft := currentHashes.ScriptSHA256 != ""

	// Prepare normalized target meta in memory before touching DB or production files.
	now := jm.now().In(jm.loc)
	var targetMeta JobMeta
	if hasMetaDraft {
		draftMeta, err := LoadJobMeta(metaDraftPath)
		if err != nil {
			return JobMeta{}, fmt.Errorf("load meta.draft.json: %w", err)
		}
		if err := ValidateJobStatus(draftMeta.Status); err != nil {
			return JobMeta{}, fmt.Errorf("validate draft status: %w", err)
		}
		envKeys, err := ValidateEnvKeys(draftMeta.EnvKeys)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate draft env_keys: %w", err)
		}
		draftMeta.EnvKeys = envKeys
		attIDs, err := ValidateAttachmentIDs(draftMeta.AttachmentIDs)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate draft attachment_ids: %w", err)
		}
		draftMeta.AttachmentIDs = attIDs
		allowedChs, err := ValidateAllowedChannels(draftMeta.AllowedChannels, jm.cfg)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate draft allowed_channels: %w", err)
		}
		draftMeta.AllowedChannels = allowedChs
		modelProfile, err := ValidateModelProfile(draftMeta.ModelProfile, jm.cfg)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate draft model_profile: %w", err)
		}
		draftMeta.ModelProfile = modelProfile
		normalized, err := NormalizeTriggers(draftMeta.Triggers, now, jm.loc)
		if err != nil {
			return JobMeta{}, fmt.Errorf("normalize draft triggers: %w", err)
		}
		draftMeta.ID = approval.JobID
		draftMeta.Triggers = ResolveOnApproveTriggers(normalized, now, jm.loc)
		if draftMeta.Status == "" || draftMeta.Status == JobStatusDraft {
			draftMeta.Status = JobStatusActive
		}
		if draftMeta.MaxConsecutiveFailures <= 0 {
			draftMeta.MaxConsecutiveFailures = defaultMaxConsecutiveFailures
		}
		if fileExists(metaProdPath) {
			if prevMeta, err := LoadJobMeta(metaProdPath); err == nil {
				if !prevMeta.CreatedAt.IsZero() {
					draftMeta.CreatedAt = prevMeta.CreatedAt
				}
				// Preserve execution history across metadata edits while resetting failure streak
				// when promoting an active job, and clearing next_run_at if no longer active.
				draftMeta.State.LastRunAt = prevMeta.State.LastRunAt
				if draftMeta.Status == JobStatusActive {
					draftMeta.State.ConsecutiveFailures = 0
					draftMeta.State.NextRunAt = prevMeta.State.NextRunAt
				} else {
					draftMeta.State.ConsecutiveFailures = prevMeta.State.ConsecutiveFailures
					draftMeta.State.NextRunAt = nil
				}
			}
		}
		if draftMeta.CreatedAt.IsZero() {
			draftMeta.CreatedAt = now
		}
		draftMeta.UpdatedAt = now
		targetMeta = draftMeta
	} else {
		existingMeta, err := jm.getJobLocked(approval.JobID)
		if err != nil {
			return JobMeta{}, err
		}
		if existingMeta.Status == JobStatusDraft || existingMeta.Status == JobStatusBroken {
			existingMeta.Status = JobStatusActive
			existingMeta.State.ConsecutiveFailures = 0
		}
		existingMeta.UpdatedAt = now
		targetMeta = existingMeta
	}

	targetMetaBytes, err := json.MarshalIndent(targetMeta, "", "  ")
	if err != nil {
		return JobMeta{}, fmt.Errorf("marshal target meta: %w", err)
	}
	targetMetaBytes = append(targetMetaBytes, '\n')

	// Step 2: Atomically claim the pending approval in DB so concurrent frontends cannot double-promote.
	if _, err := jm.db.ResolveApproval(ctx, requestID, db.ApprovalStatusApproved, resolvedBy); err != nil {
		return JobMeta{}, err
	}

	// Step 3: Perform file backups and promotion with rollback on any I/O failure.
	var (
		movedScriptPrev bool
		movedScriptProd bool
		movedMetaPrev   bool
		movedMetaProd   bool
		tmpMetaPath     string
	)
	rollback := func(cause error) (JobMeta, error) {
		if tmpMetaPath != "" {
			_ = os.Remove(tmpMetaPath)
		}
		if movedMetaProd {
			_ = os.Remove(metaProdPath)
		}
		if movedMetaPrev {
			_ = os.Rename(metaProdPath+".prev", metaProdPath)
		}
		if movedScriptProd {
			_ = os.Rename(scriptProdPath, scriptDraftPath)
		}
		if movedScriptPrev {
			_ = os.Rename(scriptProdPath+".prev", scriptProdPath)
		}
		_ = jm.db.ResetApprovalToPending(ctx, requestID)
		return JobMeta{}, cause
	}

	if hasScriptDraft {
		if fileExists(scriptProdPath) {
			if err := os.Rename(scriptProdPath, scriptProdPath+".prev"); err != nil {
				return rollback(fmt.Errorf("backup script.py: %w", err))
			}
			movedScriptPrev = true
		}
		if err := os.Rename(scriptDraftPath, scriptProdPath); err != nil {
			return rollback(fmt.Errorf("promote script.draft.py: %w", err))
		}
		movedScriptProd = true
	}

	if hasMetaDraft {
		tmp, err := os.CreateTemp(dir, ".meta-promote-*.tmp")
		if err != nil {
			return rollback(fmt.Errorf("create temp meta file: %w", err))
		}
		tmpMetaPath = tmp.Name()
		if _, err := tmp.Write(targetMetaBytes); err != nil {
			_ = tmp.Close()
			return rollback(fmt.Errorf("write temp meta file: %w", err))
		}
		_ = tmp.Chmod(0o600)
		if err := tmp.Close(); err != nil {
			return rollback(fmt.Errorf("close temp meta file: %w", err))
		}

		if fileExists(metaProdPath) {
			if err := os.Rename(metaProdPath, metaProdPath+".prev"); err != nil {
				return rollback(fmt.Errorf("backup meta.json: %w", err))
			}
			movedMetaPrev = true
		}
		if err := os.Rename(tmpMetaPath, metaProdPath); err != nil {
			return rollback(fmt.Errorf("promote meta.json: %w", err))
		}
		tmpMetaPath = ""
		movedMetaProd = true
		_ = os.Remove(metaDraftPath)
		return targetMeta, nil
	}

	// Only script.draft.py was updated; persist bumped meta.json.
	if err := writeFileAtomic(metaProdPath, targetMetaBytes, 0o600); err != nil {
		return rollback(fmt.Errorf("update meta.json: %w", err))
	}
	return targetMeta, nil
}

// PauseJob transitions a job to paused status.
func (jm *JobManager) PauseJob(jobID string) (JobMeta, error) {
	return jm.mutateJob(jobID, func(m *JobMeta, now time.Time) {
		m.Status = JobStatusPaused
	})
}

// ResumeJob transitions a paused or broken job back to active and resets failure count.
func (jm *JobManager) ResumeJob(jobID string) (JobMeta, error) {
	return jm.mutateJob(jobID, func(m *JobMeta, now time.Time) {
		m.Status = JobStatusActive
		m.State.ConsecutiveFailures = 0
	})
}

// ArchiveJob transitions a job to archived status and clears any pending next_run_at.
func (jm *JobManager) ArchiveJob(jobID string) (JobMeta, error) {
	return jm.mutateJob(jobID, func(m *JobMeta, now time.Time) {
		m.Status = JobStatusArchived
		m.State.NextRunAt = nil
	})
}

// CleanupArchivedOnce deletes jobID's directory if (and only if) it is currently archived,
// has only `once` triggers, and has no pending draft files.
// Execution history remains preserved in core.db (job_runs and messages).
func (jm *JobManager) CleanupArchivedOnce(jobID string) (bool, error) {
	if err := ValidateJobID(jobID); err != nil {
		return false, err
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return false, err
	}
	meta, err := jm.getJobLocked(jobID)
	if err != nil {
		if errors.Is(err, ErrJobNotFound) {
			return false, nil
		}
		return false, err
	}
	if meta.Status != JobStatusArchived || !IsOnceOnlyTriggers(meta.Triggers) {
		return false, nil
	}
	if fileExists(filepath.Join(dir, "meta.draft.json")) || fileExists(filepath.Join(dir, "script.draft.py")) {
		return false, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return false, fmt.Errorf("remove archived once job %q: %w", jobID, err)
	}
	return true, nil
}

// CleanupAllArchivedOnce sweeps the jobs directory and removes any archived once-only jobs
// that have no pending draft files (e.g., leftovers from prior versions or mid-cleanup crashes).
func (jm *JobManager) CleanupAllArchivedOnce() ([]string, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	entries, err := os.ReadDir(jm.cfg.Paths.JobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read jobs dir %q: %w", jm.cfg.Paths.JobsDir, err)
	}

	var removed []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		jobID := entry.Name()
		if err := ValidateJobID(jobID); err != nil {
			continue
		}
		dir := filepath.Join(jm.cfg.Paths.JobsDir, jobID)
		if fileExists(filepath.Join(dir, "meta.draft.json")) || fileExists(filepath.Join(dir, "script.draft.py")) {
			continue
		}
		meta, err := jm.getJobLocked(jobID)
		if err != nil {
			continue
		}
		if meta.Status != JobStatusArchived || !IsOnceOnlyTriggers(meta.Triggers) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return removed, fmt.Errorf("remove archived once job %q: %w", jobID, err)
		}
		removed = append(removed, jobID)
	}
	sort.Strings(removed)
	return removed, nil
}

// DeleteJob removes a job directory completely (production files, drafts, and backups)
// and marks any pending approvals for jobID as revised.
func (jm *JobManager) DeleteJob(ctx context.Context, jobID, resolvedBy string) error {
	if err := ValidateJobID(jobID); err != nil {
		return err
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrJobNotFound, jobID)
		}
		return err
	}
	if jm.db != nil {
		if strings.TrimSpace(resolvedBy) == "" {
			resolvedBy = "delete_job"
		}
		if _, err := jm.db.MarkPendingApprovalsRevised(ctx, jobID, "", resolvedBy); err != nil {
			return fmt.Errorf("mark pending approvals revised for %q: %w", jobID, err)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("delete job dir %q: %w", jobID, err)
	}
	return nil
}

// ArchiveExpiredOnce atomically re-verifies that jobID is still active and still owns the
// matching expired `once` scheduledAt timestamp before transitioning it to archived.
// If the job was replaced or modified in the meantime, archived is false and nothing is changed.
func (jm *JobManager) ArchiveExpiredOnce(jobID string, scheduledAt time.Time) (JobMeta, bool, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	meta, err := jm.getJobLocked(jobID)
	if err != nil {
		return JobMeta{}, false, err
	}
	if meta.Status != JobStatusActive {
		return meta, false, nil
	}
	if !hasMatchingOnceTrigger(meta.Triggers, scheduledAt) {
		return meta, false, nil
	}

	meta.Status = JobStatusArchived
	meta.State.NextRunAt = nil
	meta.UpdatedAt = jm.now().In(jm.loc)

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return JobMeta{}, false, err
	}
	if err := SaveJobMeta(filepath.Join(dir, "meta.json"), meta); err != nil {
		return JobMeta{}, false, err
	}
	return meta, true, nil
}

// RecordSuccess resets consecutive_failures, updates last_run_at / next_run_at,
// and archives the job if archiveOnce is true.
// When nextRunAt is nil, existing state.next_run_at is cleared only if consumeNextRun is true
// (i.e. this execution was triggered by "next_run"), preserving pending reservations across
// manual/schedule/event runs.
func (jm *JobManager) RecordSuccess(jobID string, ranAt time.Time, nextRunAt *time.Time, consumeNextRun, archiveOnce bool) (JobMeta, error) {
	return jm.mutateJob(jobID, func(m *JobMeta, now time.Time) {
		t := ranAt.In(jm.loc)
		m.State.ConsecutiveFailures = 0
		m.State.LastRunAt = &t
		if nextRunAt != nil {
			nr := nextRunAt.In(jm.loc)
			m.State.NextRunAt = &nr
		} else if consumeNextRun {
			m.State.NextRunAt = nil
		}
		if archiveOnce {
			m.Status = JobStatusArchived
			m.State.NextRunAt = nil
		}
	})
}

// RecordFailure increments consecutive_failures, updates last_run_at, and transitions to
// broken when max_consecutive_failures is reached. For self-scheduled jobs below the limit,
// it schedules state.next_run_at after fallbackRetry.
func (jm *JobManager) RecordFailure(jobID string, ranAt time.Time, fallbackRetry time.Duration, isSelfScheduled bool) (JobMeta, bool, error) {
	var becameBroken bool
	meta, err := jm.mutateJob(jobID, func(m *JobMeta, now time.Time) {
		t := ranAt.In(jm.loc)
		m.State.LastRunAt = &t
		m.State.ConsecutiveFailures++
		limit := m.MaxConsecutiveFailures
		if limit <= 0 {
			limit = defaultMaxConsecutiveFailures
		}
		if m.State.ConsecutiveFailures >= limit {
			m.Status = JobStatusBroken
			m.State.NextRunAt = nil
			becameBroken = true
		} else if isSelfScheduled && fallbackRetry > 0 {
			nr := t.Add(fallbackRetry)
			m.State.NextRunAt = &nr
		}
	})
	return meta, becameBroken, err
}

// RollbackJob restores a job's production files from meta.json.prev and/or script.py.prev,
// swapping the current production files into *.prev so the rollback itself can be undone.
func (jm *JobManager) RollbackJob(jobID string) (JobMeta, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return JobMeta{}, err
	}

	metaProdPath := filepath.Join(dir, "meta.json")
	metaPrevPath := metaProdPath + ".prev"
	scriptProdPath := filepath.Join(dir, "script.py")
	scriptPrevPath := scriptProdPath + ".prev"

	hasMetaPrev := fileExists(metaPrevPath)
	hasScriptPrev := fileExists(scriptPrevPath)
	if !hasMetaPrev && !hasScriptPrev {
		return JobMeta{}, fmt.Errorf("%w: %s", ErrNoBackup, jobID)
	}

	now := jm.now().In(jm.loc)
	var targetMeta JobMeta
	if hasMetaPrev {
		prevMeta, err := LoadJobMeta(metaPrevPath)
		if err != nil {
			return JobMeta{}, fmt.Errorf("load meta.json.prev: %w", err)
		}
		if err := ValidateJobStatus(prevMeta.Status); err != nil {
			return JobMeta{}, fmt.Errorf("validate meta.json.prev status: %w", err)
		}
		envKeys, err := ValidateEnvKeys(prevMeta.EnvKeys)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate meta.json.prev env_keys: %w", err)
		}
		prevMeta.EnvKeys = envKeys
		normalized, err := NormalizeTriggers(prevMeta.Triggers, now, jm.loc)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate meta.json.prev triggers: %w", err)
		}
		prevMeta.ID = jobID
		prevMeta.Triggers = normalized
		prevMeta.UpdatedAt = now
		targetMeta = prevMeta
	} else {
		existingMeta, err := jm.getJobLocked(jobID)
		if err != nil {
			return JobMeta{}, err
		}
		existingMeta.UpdatedAt = now
		targetMeta = existingMeta
	}

	var (
		scriptTmpPath string
		swappedScript bool
		metaTmpPath   string
	)
	revertScript := func() {
		if swappedScript {
			_ = os.Rename(scriptProdPath, scriptPrevPath)
			if scriptTmpPath != "" {
				_ = os.Rename(scriptTmpPath, scriptProdPath)
			}
		} else if scriptTmpPath != "" {
			_ = os.Rename(scriptTmpPath, scriptProdPath)
		}
		if metaTmpPath != "" {
			_ = os.Remove(metaTmpPath)
		}
	}

	if hasScriptPrev {
		if fileExists(scriptProdPath) {
			tmp, err := os.CreateTemp(dir, ".script-rollback-*.tmp")
			if err != nil {
				return JobMeta{}, fmt.Errorf("create temp script rollback path: %w", err)
			}
			scriptTmpPath = tmp.Name()
			_ = tmp.Close()
			_ = os.Remove(scriptTmpPath)
			if err := os.Rename(scriptProdPath, scriptTmpPath); err != nil {
				scriptTmpPath = ""
				return JobMeta{}, fmt.Errorf("stage current script.py: %w", err)
			}
		}
		if err := os.Rename(scriptPrevPath, scriptProdPath); err != nil {
			revertScript()
			return JobMeta{}, fmt.Errorf("restore script.py.prev: %w", err)
		}
		swappedScript = true
	}

	if hasMetaPrev {
		targetBytes, err := json.MarshalIndent(targetMeta, "", "  ")
		if err != nil {
			revertScript()
			return JobMeta{}, fmt.Errorf("marshal restored meta: %w", err)
		}
		targetBytes = append(targetBytes, '\n')

		tmp, err := os.CreateTemp(dir, ".meta-rollback-*.tmp")
		if err != nil {
			revertScript()
			return JobMeta{}, fmt.Errorf("create temp meta rollback file: %w", err)
		}
		metaTmpPath = tmp.Name()
		if _, err := tmp.Write(targetBytes); err != nil {
			_ = tmp.Close()
			revertScript()
			return JobMeta{}, fmt.Errorf("write temp meta rollback file: %w", err)
		}
		_ = tmp.Chmod(0o600)
		if err := tmp.Close(); err != nil {
			revertScript()
			return JobMeta{}, fmt.Errorf("close temp meta rollback file: %w", err)
		}

		if fileExists(metaProdPath) {
			if err := os.Rename(metaProdPath, metaPrevPath); err != nil {
				revertScript()
				return JobMeta{}, fmt.Errorf("swap current meta.json to .prev: %w", err)
			}
		}
		if err := os.Rename(metaTmpPath, metaProdPath); err != nil {
			// Restore previous meta.json on failure.
			if fileExists(metaPrevPath) {
				_ = os.Rename(metaPrevPath, metaProdPath)
			}
			revertScript()
			return JobMeta{}, fmt.Errorf("promote restored meta.json: %w", err)
		}
		metaTmpPath = ""
	} else {
		if err := SaveJobMeta(metaProdPath, targetMeta); err != nil {
			revertScript()
			return JobMeta{}, err
		}
	}

	if scriptTmpPath != "" {
		if err := os.Rename(scriptTmpPath, scriptPrevPath); err != nil {
			_ = os.Remove(scriptTmpPath)
		}
	}

	return targetMeta, nil
}

func (jm *JobManager) mutateJob(jobID string, fn func(m *JobMeta, now time.Time)) (JobMeta, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	meta, err := jm.getJobLocked(jobID)
	if err != nil {
		return JobMeta{}, err
	}
	now := jm.now().In(jm.loc)
	fn(&meta, now)
	meta.UpdatedAt = now

	dir, err := jm.JobDir(jobID)
	if err != nil {
		return JobMeta{}, err
	}
	if err := SaveJobMeta(filepath.Join(dir, "meta.json"), meta); err != nil {
		return JobMeta{}, err
	}
	return meta, nil
}

func computeDraftHashes(dir string) (draftHashes, error) {
	var h draftHashes
	scriptPath := filepath.Join(dir, "script.draft.py")
	if fileExists(scriptPath) {
		sum, err := sha256File(scriptPath)
		if err != nil {
			return draftHashes{}, fmt.Errorf("hash script.draft.py: %w", err)
		}
		h.ScriptSHA256 = sum
	}
	metaPath := filepath.Join(dir, "meta.draft.json")
	if fileExists(metaPath) {
		sum, err := sha256File(metaPath)
		if err != nil {
			return draftHashes{}, fmt.Errorf("hash meta.draft.json: %w", err)
		}
		h.MetaSHA256 = sum
	}
	if h.ScriptSHA256 == "" && h.MetaSHA256 == "" {
		return draftHashes{}, fmt.Errorf("%w: %s", ErrNoDraft, filepath.Base(dir))
	}
	return h, nil
}

func sha256File(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func embedApprovalMetadata(payloadJSON string, hashes draftHashes, changeSummary DraftChangeSummary) (string, error) {
	obj := make(map[string]any)
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return "", fmt.Errorf("approval payload_json must be a JSON object: %w", err)
		}
	}
	obj["draft_hashes"] = hashes
	obj["change_summary"] = changeSummary
	encoded, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("marshal approval payload_json: %w", err)
	}
	return string(encoded), nil
}

// ExtractDraftChangeSummary extracts the optional change_summary stored in an approval payload.
func ExtractDraftChangeSummary(payloadJSON string) *DraftChangeSummary {
	if strings.TrimSpace(payloadJSON) == "" {
		return nil
	}
	var wrapper struct {
		ChangeSummary *DraftChangeSummary `json:"change_summary"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &wrapper); err != nil {
		return nil
	}
	return wrapper.ChangeSummary
}

func (jm *JobManager) buildDraftChangeSummary(ctx context.Context, dir string, hasMetaDraft, hasScriptDraft bool) DraftChangeSummary {
	metaProdPath := filepath.Join(dir, "meta.json")
	metaDraftPath := filepath.Join(dir, "meta.draft.json")
	scriptProdPath := filepath.Join(dir, "script.py")
	scriptDraftPath := filepath.Join(dir, "script.draft.py")

	prodMeta, prodErr := LoadJobMeta(metaProdPath)
	isUpdate := prodErr == nil

	summary := DraftChangeSummary{
		Action: "create",
	}
	if isUpdate {
		summary.Action = "update"
	}
	if hasMetaDraft {
		summary.ChangedFiles = append(summary.ChangedFiles, "meta.json")
	}
	if hasScriptDraft {
		summary.ChangedFiles = append(summary.ChangedFiles, "script.py")
	}

	var effectiveAttachmentIDs []string
	if isUpdate {
		effectiveAttachmentIDs = prodMeta.AttachmentIDs
	}

	if hasMetaDraft {
		if draftMeta, err := LoadJobMeta(metaDraftPath); err == nil {
			effectiveAttachmentIDs = draftMeta.AttachmentIDs
			if !isUpdate {
				if tr := FormatTriggersSummary(draftMeta.Triggers); tr != "" {
					summary.Changes = append(summary.Changes, "triggers: "+tr)
				}
				if len(draftMeta.EnvKeys) > 0 {
					summary.Changes = append(summary.Changes, "env_keys: "+strings.Join(draftMeta.EnvKeys, ", "))
				}
				if len(draftMeta.AttachmentIDs) > 0 {
					summary.Changes = append(summary.Changes, "attachments: "+jm.formatAttachmentLabels(ctx, draftMeta.AttachmentIDs))
				}
				if len(draftMeta.AllowedChannels) > 0 {
					summary.Changes = append(summary.Changes, "allowed_channels: "+strings.Join(draftMeta.AllowedChannels, ", "))
				}
				if draftMeta.ModelProfile != "" {
					summary.Changes = append(summary.Changes, "model_profile: "+draftMeta.ModelProfile)
				}
				if draftMeta.UseDB {
					summary.Changes = append(summary.Changes, "use_db: true")
				}
			} else {
				if prodMeta.Name != draftMeta.Name {
					summary.Changes = append(summary.Changes, fmt.Sprintf("name: %q -> %q", prodMeta.Name, draftMeta.Name))
				}
				if prodMeta.Description != draftMeta.Description {
					summary.Changes = append(summary.Changes, "description を更新")
				}
				oldTr := FormatTriggersSummary(prodMeta.Triggers)
				newTr := FormatTriggersSummary(draftMeta.Triggers)
				if oldTr != newTr {
					summary.Changes = append(summary.Changes, fmt.Sprintf("triggers: %s -> %s", emptyFallback(oldTr, "なし"), emptyFallback(newTr, "なし")))
				}
				if draftMeta.Status != "" && draftMeta.Status != JobStatusDraft && prodMeta.Status != draftMeta.Status {
					summary.Changes = append(summary.Changes, fmt.Sprintf("status: %s -> %s", prodMeta.Status, draftMeta.Status))
				}
				if !equalStringSlices(prodMeta.EnvKeys, draftMeta.EnvKeys) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("env_keys: [%s] -> [%s]", strings.Join(prodMeta.EnvKeys, ", "), strings.Join(draftMeta.EnvKeys, ", ")))
				}
				if !equalStringSlices(prodMeta.AttachmentIDs, draftMeta.AttachmentIDs) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("attachments: [%s] -> [%s]",
						jm.formatAttachmentLabels(ctx, prodMeta.AttachmentIDs),
						jm.formatAttachmentLabels(ctx, draftMeta.AttachmentIDs)))
				}
				if !equalStringSlices(prodMeta.AllowedChannels, draftMeta.AllowedChannels) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("allowed_channels: [%s] -> [%s]",
						strings.Join(prodMeta.AllowedChannels, ", "),
						strings.Join(draftMeta.AllowedChannels, ", ")))
				}
				if prodMeta.ModelProfile != draftMeta.ModelProfile {
					summary.Changes = append(summary.Changes, fmt.Sprintf("model_profile: %s -> %s",
						emptyFallback(prodMeta.ModelProfile, "既定"),
						emptyFallback(draftMeta.ModelProfile, "既定")))
				}
				if prodMeta.UseDB != draftMeta.UseDB {
					summary.Changes = append(summary.Changes, fmt.Sprintf("use_db: %t -> %t", prodMeta.UseDB, draftMeta.UseDB))
				}
				if prodMeta.TimeoutSeconds != draftMeta.TimeoutSeconds {
					summary.Changes = append(summary.Changes, fmt.Sprintf("timeout_seconds: %d -> %d", prodMeta.TimeoutSeconds, draftMeta.TimeoutSeconds))
				}
				if prodMeta.MaxConsecutiveFailures != draftMeta.MaxConsecutiveFailures {
					summary.Changes = append(summary.Changes, fmt.Sprintf("max_consecutive_failures: %d -> %d", prodMeta.MaxConsecutiveFailures, draftMeta.MaxConsecutiveFailures))
				}
				if !equalJSON(prodMeta.Args, draftMeta.Args) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("args を更新 (keys: [%s])", strings.Join(sortedMapKeys(draftMeta.Args), ", ")))
				}
			}
		}
	}

	if len(effectiveAttachmentIDs) > 0 {
		summary.AttachmentIDs = append([]string(nil), effectiveAttachmentIDs...)
	}

	var previewSourcePath string
	if hasScriptDraft {
		newLines := countFileLines(scriptDraftPath)
		if fileExists(scriptProdPath) {
			oldLines := countFileLines(scriptProdPath)
			summary.Changes = append(summary.Changes, fmt.Sprintf("script.py を更新 (%d行 -> %d行)", oldLines, newLines))
		} else {
			summary.Changes = append(summary.Changes, fmt.Sprintf("script.py を新規作成 (%d行)", newLines))
		}
		previewSourcePath = scriptDraftPath
	} else if len(effectiveAttachmentIDs) > 0 && fileExists(scriptProdPath) {
		previewSourcePath = scriptProdPath
	}

	if previewSourcePath != "" {
		if preview, truncated := jm.readRedactedScriptPreview(previewSourcePath, 1500); preview != "" {
			summary.ScriptPreview = preview
			summary.ScriptTruncated = truncated
		}
	}

	return summary
}

func (jm *JobManager) formatAttachmentLabels(ctx context.Context, ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		label := id
		if jm.db != nil {
			if rec, err := jm.db.GetAttachment(ctx, id); err == nil && strings.TrimSpace(rec.Filename) != "" {
				label = fmt.Sprintf("%s (%s)", id, rec.Filename)
			}
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func (jm *JobManager) readRedactedScriptPreview(path string, maxRunes int) (string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "", false
	}
	if jm.cfg != nil {
		secretVals := loadSecretValuesForRedaction(jm.cfg.Paths.JobSecretsFile)
		for _, sec := range secretVals {
			if strings.Contains(text, sec) {
				text = strings.ReplaceAll(text, sec, redactedPlaceholder)
			}
		}
	}
	runes := []rune(text)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes]), true
	}
	return text, false
}

// FormatTriggersSummary renders a concise human-readable description of a job's triggers.
func FormatTriggersSummary(triggers []Trigger) string {
	if len(triggers) == 0 {
		return ""
	}
	parts := make([]string, 0, len(triggers))
	for _, tr := range triggers {
		switch tr.Type {
		case "schedule":
			parts = append(parts, fmt.Sprintf("schedule(%s)", tr.Expr))
		case "once":
			if tr.OnApprove {
				parts = append(parts, "once(on_approve)")
			} else if tr.At != "" {
				parts = append(parts, fmt.Sprintf("once(%s)", tr.At))
			} else {
				parts = append(parts, fmt.Sprintf("once(after %s)", tr.After))
			}
		case "event":
			parts = append(parts, fmt.Sprintf("event(%s)", tr.Name))
		default:
			parts = append(parts, tr.Type)
		}
	}
	return strings.Join(parts, ", ")
}

func decodePatchField(key string, raw any, dst any) error {
	b, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("encode meta.%s: %w", key, err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("invalid meta.%s: %w", key, err)
	}
	return nil
}

func emptyFallback(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalJSON(a, b any) bool {
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(ba) == string(bb)
}

func sortedMapKeys(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func countFileLines(path string) int {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return 0
	}
	n := strings.Count(string(data), "\n")
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func extractDraftHashes(payloadJSON string) (draftHashes, error) {
	var wrapper struct {
		DraftHashes *draftHashes `json:"draft_hashes"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &wrapper); err != nil {
		return draftHashes{}, fmt.Errorf("parse approval payload_json: %w", err)
	}
	if wrapper.DraftHashes == nil || (wrapper.DraftHashes.ScriptSHA256 == "" && wrapper.DraftHashes.MetaSHA256 == "") {
		return draftHashes{}, errors.New("approval payload_json missing draft_hashes")
	}
	return *wrapper.DraftHashes, nil
}

func hasMatchingOnceTrigger(triggers []Trigger, scheduledAt time.Time) bool {
	for _, tr := range triggers {
		if tr.Type != "once" {
			continue
		}
		at, err := parseTimestamp(tr.At)
		if err == nil && at.Equal(scheduledAt) {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func newRequestID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate request id: %w", err)
	}
	return "apr_" + hex.EncodeToString(b[:]), nil
}
