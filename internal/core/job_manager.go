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
	ErrDraftChanged = errors.New("draft files changed since approval was requested")
)

type draftHashes struct {
	ScriptSHA256 string `json:"script_sha256"`
	MetaSHA256   string `json:"meta_sha256"`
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
	now := jm.now().In(jm.loc)
	normalized, err := NormalizeTriggers(meta.Triggers, now, jm.loc)
	if err != nil {
		return JobMeta{}, err
	}
	meta.Triggers = normalized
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

// CreateApprovalRequest registers a pending approval in core.db, embedding SHA-256
// hashes of the current draft files into payload_json so edits after the request are rejected.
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

	enrichedPayload, err := embedDraftHashes(payloadJSON, hashes)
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
		normalized, err := NormalizeTriggers(draftMeta.Triggers, now, jm.loc)
		if err != nil {
			return JobMeta{}, fmt.Errorf("normalize draft triggers: %w", err)
		}
		draftMeta.ID = approval.JobID
		draftMeta.Triggers = normalized
		if draftMeta.Status == "" || draftMeta.Status == JobStatusDraft {
			draftMeta.Status = JobStatusActive
		}
		if draftMeta.MaxConsecutiveFailures <= 0 {
			draftMeta.MaxConsecutiveFailures = defaultMaxConsecutiveFailures
		}
		if fileExists(metaProdPath) {
			if prevMeta, err := LoadJobMeta(metaProdPath); err == nil && !prevMeta.CreatedAt.IsZero() {
				draftMeta.CreatedAt = prevMeta.CreatedAt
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
		if existingMeta.Status == JobStatusDraft {
			existingMeta.Status = JobStatusActive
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

func embedDraftHashes(payloadJSON string, hashes draftHashes) (string, error) {
	obj := make(map[string]any)
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return "", fmt.Errorf("approval payload_json must be a JSON object: %w", err)
		}
	}
	obj["draft_hashes"] = hashes
	encoded, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("marshal approval payload_json: %w", err)
	}
	return string(encoded), nil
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
