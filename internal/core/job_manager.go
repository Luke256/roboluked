package core

import (
	"context"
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

// JobManager manages job metadata files (meta.json), drafts (*.draft.*),
// backups (*.prev), failure counters, and atomic approval promotion.
type JobManager struct {
	cfg                  *config.Config
	db                   *db.DB
	loc                  *time.Location
	now                  func() time.Time
	extraRedactionSecret []string
	mu                   sync.Mutex
}

// SetExtraRedactionSecrets configures additional secret values (such as Core tokens)
// to redact in approval script previews alongside job_secrets.env.
func (jm *JobManager) SetExtraRedactionSecrets(vals []string) {
	jm.mu.Lock()
	jm.extraRedactionSecret = append([]string(nil), vals...)
	jm.mu.Unlock()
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
	stores, err := ValidateStoreAccesses(meta.Stores)
	if err != nil {
		return JobMeta{}, err
	}
	meta.Stores = stores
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
	allowedTools, err := ValidateAllowedTools(meta.AllowedTools)
	if err != nil {
		return JobMeta{}, err
	}
	meta.AllowedTools = allowedTools
	allowedEvents, err := ValidateAllowedEvents(meta.AllowedEvents)
	if err != nil {
		return JobMeta{}, err
	}
	meta.AllowedEvents = allowedEvents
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
	if err := mkdirAllInheritOwner(dir, 0o755); err != nil {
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
		stores, err := ValidateStoreAccesses(m.Stores)
		if err != nil {
			return err
		}
		m.Stores = stores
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
		allowedTools, err := ValidateAllowedTools(m.AllowedTools)
		if err != nil {
			return err
		}
		m.AllowedTools = allowedTools
		allowedEvents, err := ValidateAllowedEvents(m.AllowedEvents)
		if err != nil {
			return err
		}
		m.AllowedEvents = allowedEvents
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
	if err := mkdirAllInheritOwner(dir, 0o755); err != nil {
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
			case "stores":
				if rawVal == nil {
					base.Stores = nil
				} else {
					var v []StoreAccess
					if err := decodePatchField(key, rawVal, &v); err != nil {
						return JobMeta{}, nil, err
					}
					base.Stores = v
				}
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
			case "allowed_tools":
				if rawVal == nil {
					base.AllowedTools = nil
				} else {
					var v []string
					if err := decodePatchField(key, rawVal, &v); err != nil {
						return JobMeta{}, nil, err
					}
					base.AllowedTools = v
				}
				changedFields = append(changedFields, key)
			case "allowed_events":
				if rawVal == nil {
					base.AllowedEvents = nil
				} else {
					var v []string
					if err := decodePatchField(key, rawVal, &v); err != nil {
						return JobMeta{}, nil, err
					}
					base.AllowedEvents = v
				}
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
		stores, err := ValidateStoreAccesses(base.Stores)
		if err != nil {
			return JobMeta{}, nil, err
		}
		base.Stores = stores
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
		allowedTools, err := ValidateAllowedTools(base.AllowedTools)
		if err != nil {
			return JobMeta{}, nil, err
		}
		base.AllowedTools = allowedTools
		allowedEvents, err := ValidateAllowedEvents(base.AllowedEvents)
		if err != nil {
			return JobMeta{}, nil, err
		}
		base.AllowedEvents = allowedEvents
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
	return discardDraftFiles(ctx, jm.db, dir, jobID, resolvedBy, "discard_draft")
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
	hasMetaDraft := hashes.MetaSHA256 != ""
	hasScriptDraft := hashes.ScriptSHA256 != ""
	changeSummary := jm.buildDraftChangeSummary(ctx, dir, hasMetaDraft, hasScriptDraft)
	fileDiffs := buildDraftFileDiffs(jm.cfg, jm.extraRedactionSecret, dir, hasMetaDraft, hasScriptDraft)
	return createDraftApproval(ctx, jm.db, jobID, summary, payloadJSON, hashes, changeSummary, fileDiffs, jm.now().UTC())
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

	jobID, dir, currentHashes, err := verifyPendingDraftApproval(ctx, jm.db, requestID, "job", func(target string) (string, string, error) {
		d, err := jm.JobDir(target)
		return target, d, err
	})
	if err != nil {
		return JobMeta{}, err
	}

	metaDraftPath := filepath.Join(dir, "meta.draft.json")
	metaProdPath := filepath.Join(dir, "meta.json")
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
		stores, err := ValidateStoreAccesses(draftMeta.Stores)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate draft stores: %w", err)
		}
		draftMeta.Stores = stores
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
		allowedTools, err := ValidateAllowedTools(draftMeta.AllowedTools)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate draft allowed_tools: %w", err)
		}
		draftMeta.AllowedTools = allowedTools
		allowedEvents, err := ValidateAllowedEvents(draftMeta.AllowedEvents)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate draft allowed_events: %w", err)
		}
		draftMeta.AllowedEvents = allowedEvents
		modelProfile, err := ValidateModelProfile(draftMeta.ModelProfile, jm.cfg)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate draft model_profile: %w", err)
		}
		draftMeta.ModelProfile = modelProfile
		normalized, err := NormalizeTriggers(draftMeta.Triggers, now, jm.loc)
		if err != nil {
			return JobMeta{}, fmt.Errorf("normalize draft triggers: %w", err)
		}
		draftMeta.ID = jobID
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
		existingMeta, err := jm.getJobLocked(jobID)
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

	if err := promoteDraftFiles(ctx, jm.db, requestID, resolvedBy, dir, hasScriptDraft, hasMetaDraft, targetMetaBytes); err != nil {
		return JobMeta{}, err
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
	return deleteManagedDir(ctx, jm.db, dir, jobID, resolvedBy, "delete_job", "job", jobID, ErrJobNotFound)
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
		stores, err := ValidateStoreAccesses(prevMeta.Stores)
		if err != nil {
			return JobMeta{}, fmt.Errorf("validate meta.json.prev stores: %w", err)
		}
		prevMeta.Stores = stores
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

	targetBytes, err := json.MarshalIndent(targetMeta, "", "  ")
	if err != nil {
		return JobMeta{}, fmt.Errorf("marshal restored meta: %w", err)
	}
	targetBytes = append(targetBytes, '\n')

	if err := rollbackBackupFiles(dir, hasScriptPrev, hasMetaPrev, targetBytes); err != nil {
		return JobMeta{}, err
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
				if len(draftMeta.AllowedTools) > 0 {
					summary.Changes = append(summary.Changes, "allowed_tools: "+strings.Join(draftMeta.AllowedTools, ", "))
				}
				if len(draftMeta.AllowedEvents) > 0 {
					summary.Changes = append(summary.Changes, "allowed_events: "+strings.Join(draftMeta.AllowedEvents, ", "))
				}
				if draftMeta.ModelProfile != "" {
					summary.Changes = append(summary.Changes, "model_profile: "+draftMeta.ModelProfile)
				}
				if len(draftMeta.Stores) > 0 {
					summary.Changes = append(summary.Changes, "stores: "+formatStoreAccessesWithNewFlag(draftMeta.Stores, jm.cfg.StoresDir()))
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
				if !equalStringSlices(prodMeta.AllowedTools, draftMeta.AllowedTools) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("allowed_tools: [%s] -> [%s]",
						strings.Join(prodMeta.AllowedTools, ", "),
						strings.Join(draftMeta.AllowedTools, ", ")))
				}
				if !equalStringSlices(prodMeta.AllowedEvents, draftMeta.AllowedEvents) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("allowed_events: [%s] -> [%s]",
						strings.Join(prodMeta.AllowedEvents, ", "),
						strings.Join(draftMeta.AllowedEvents, ", ")))
				}
				if prodMeta.ModelProfile != draftMeta.ModelProfile {
					summary.Changes = append(summary.Changes, fmt.Sprintf("model_profile: %s -> %s",
						emptyFallback(prodMeta.ModelProfile, "既定"),
						emptyFallback(draftMeta.ModelProfile, "既定")))
				}
				if !equalStoreAccesses(prodMeta.Stores, draftMeta.Stores) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("stores: [%s] -> [%s]",
						FormatStoreAccessesSummary(prodMeta.Stores),
						formatStoreAccessesWithNewFlag(draftMeta.Stores, jm.cfg.StoresDir())))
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
		if preview, truncated := readRedactedScriptPreview(jm.cfg, jm.extraRedactionSecret, previewSourcePath, 1500); preview != "" {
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
