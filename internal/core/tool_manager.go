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

// CustomToolManager manages custom tool metadata, drafts, approvals, promotion, and rollback
// under <tools_dir>/<tool_id>/.
type CustomToolManager struct {
	cfg                  *config.Config
	db                   *db.DB
	loc                  *time.Location
	now                  func() time.Time
	extraRedactionSecret []string
	mu                   sync.Mutex
}

// SetExtraRedactionSecrets configures additional secret values (such as Core tokens)
// to redact in approval script previews alongside job_secrets.env.
func (tm *CustomToolManager) SetExtraRedactionSecrets(vals []string) {
	tm.mu.Lock()
	tm.extraRedactionSecret = append([]string(nil), vals...)
	tm.mu.Unlock()
}

// NewCustomToolManager creates a CustomToolManager rooted at cfg.ToolsDir().
func NewCustomToolManager(cfg *config.Config, coreDB *db.DB, now func() time.Time) (*CustomToolManager, error) {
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
	return &CustomToolManager{
		cfg: cfg,
		db:  coreDB,
		loc: loc,
		now: now,
	}, nil
}

// ToolDir returns the directory path for a given custom tool ID.
func (tm *CustomToolManager) ToolDir(toolID string) (string, error) {
	if err := ValidateToolID(toolID); err != nil {
		return "", err
	}
	return filepath.Join(tm.cfg.ToolsDir(), toolID), nil
}

// ListTools returns all custom tools that have a production meta.json, sorted by ID.
func (tm *CustomToolManager) ListTools() ([]ToolMeta, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	entries, err := os.ReadDir(tm.cfg.ToolsDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ToolMeta{}, nil
		}
		return nil, fmt.Errorf("read tools dir: %w", err)
	}

	var tools []ToolMeta
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		metaPath := filepath.Join(tm.cfg.ToolsDir(), e.Name(), "meta.json")
		if _, err := os.Stat(metaPath); errors.Is(err, os.ErrNotExist) {
			continue
		}
		meta, err := LoadToolMeta(metaPath)
		if err != nil {
			return nil, err
		}
		tools = append(tools, meta)
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].ID < tools[j].ID })
	return tools, nil
}

// GetTool loads the production meta.json for toolID.
func (tm *CustomToolManager) GetTool(toolID string) (ToolMeta, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.getToolLocked(toolID)
}

func (tm *CustomToolManager) getToolLocked(toolID string) (ToolMeta, error) {
	dir, err := tm.ToolDir(toolID)
	if err != nil {
		return ToolMeta{}, err
	}
	metaPath := filepath.Join(dir, "meta.json")
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ToolMeta{}, fmt.Errorf("%w: %s", ErrToolNotFound, toolID)
		}
		return ToolMeta{}, err
	}
	return LoadToolMeta(metaPath)
}

// SaveTool validates and atomically writes production meta.json (used in tests and internal setup).
func (tm *CustomToolManager) SaveTool(meta ToolMeta) (ToolMeta, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if err := ValidateToolID(meta.ID); err != nil {
		return ToolMeta{}, err
	}
	if err := ValidateToolStatus(meta.Status); err != nil {
		return ToolMeta{}, err
	}
	if meta.TimeoutSeconds < 0 {
		return ToolMeta{}, fmt.Errorf("timeout_seconds must be non-negative: %d", meta.TimeoutSeconds)
	}
	envKeys, err := ValidateEnvKeys(meta.EnvKeys)
	if err != nil {
		return ToolMeta{}, err
	}
	meta.EnvKeys = envKeys
	allowedEvents, err := ValidateAllowedEvents(meta.AllowedEvents)
	if err != nil {
		return ToolMeta{}, err
	}
	meta.AllowedEvents = allowedEvents
	stores, err := ValidateStoreAccesses(meta.Stores)
	if err != nil {
		return ToolMeta{}, err
	}
	meta.Stores = stores
	params, err := NormalizeToolParameters(meta.Parameters)
	if err != nil {
		return ToolMeta{}, err
	}
	meta.Parameters = params
	now := tm.now().In(tm.loc)
	if meta.Status == "" {
		meta.Status = ToolStatusDraft
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = now
	}
	meta.UpdatedAt = now

	dir, err := tm.ToolDir(meta.ID)
	if err != nil {
		return ToolMeta{}, err
	}
	if err := SaveToolMeta(filepath.Join(dir, "meta.json"), meta); err != nil {
		return ToolMeta{}, err
	}
	return meta, nil
}

// SaveDraftPatch merges metaPatch into existing draft or production metadata (unless replaceMeta=true)
// and/or writes script.draft.py.
func (tm *CustomToolManager) SaveDraftPatch(toolID string, metaPatch map[string]any, script *string, replaceMeta bool) (ToolMeta, []string, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	dir, err := tm.ToolDir(toolID)
	if err != nil {
		return ToolMeta{}, nil, err
	}
	if metaPatch == nil && script == nil {
		return ToolMeta{}, nil, errors.New("save_tool_draft requires at least meta or script")
	}

	var base ToolMeta
	hasBase := false
	draftMetaPath := filepath.Join(dir, "meta.draft.json")
	prodMetaPath := filepath.Join(dir, "meta.json")
	if !replaceMeta {
		if fileExists(draftMetaPath) {
			loaded, err := LoadToolMeta(draftMetaPath)
			if err != nil {
				return ToolMeta{}, nil, fmt.Errorf("load existing meta.draft.json: %w", err)
			}
			base = loaded
			hasBase = true
		} else if fileExists(prodMetaPath) {
			loaded, err := LoadToolMeta(prodMetaPath)
			if err != nil {
				return ToolMeta{}, nil, fmt.Errorf("load existing meta.json: %w", err)
			}
			base = loaded
			hasBase = true
		}
	}

	var changedFields []string
	now := tm.now().In(tm.loc)

	if metaPatch != nil {
		merged := base
		merged.ID = toolID
		if !hasBase {
			merged.Status = ToolStatusDraft
		}

		for key, rawVal := range metaPatch {
			switch key {
			case "id":
				if s, ok := rawVal.(string); ok && strings.TrimSpace(s) != "" && strings.TrimSpace(s) != toolID {
					return ToolMeta{}, nil, fmt.Errorf("meta.id %q does not match tool_id %q", s, toolID)
				}
			case "name":
				var v string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return ToolMeta{}, nil, err
				}
				merged.Name = v
				changedFields = append(changedFields, "name")
			case "description":
				var v string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return ToolMeta{}, nil, err
				}
				merged.Description = v
				changedFields = append(changedFields, "description")
			case "status":
				var v ToolStatus
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return ToolMeta{}, nil, err
				}
				if err := ValidateToolStatus(v); err != nil {
					return ToolMeta{}, nil, err
				}
				merged.Status = v
				changedFields = append(changedFields, "status")
			case "parameters":
				var v map[string]any
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return ToolMeta{}, nil, err
				}
				merged.Parameters = v
				changedFields = append(changedFields, "parameters")
			case "accepts_attachments":
				var v bool
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return ToolMeta{}, nil, err
				}
				merged.AcceptsAttachments = v
				changedFields = append(changedFields, "accepts_attachments")
			case "stores":
				if rawVal == nil {
					merged.Stores = nil
				} else {
					var v []StoreAccess
					if err := decodePatchField(key, rawVal, &v); err != nil {
						return ToolMeta{}, nil, err
					}
					merged.Stores = v
				}
				changedFields = append(changedFields, "stores")
			case "env_keys":
				var v []string
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return ToolMeta{}, nil, err
				}
				merged.EnvKeys = v
				changedFields = append(changedFields, "env_keys")
			case "allowed_events":
				if rawVal == nil {
					merged.AllowedEvents = nil
				} else {
					var v []string
					if err := decodePatchField(key, rawVal, &v); err != nil {
						return ToolMeta{}, nil, err
					}
					merged.AllowedEvents = v
				}
				changedFields = append(changedFields, "allowed_events")
			case "timeout_seconds":
				var v int
				if err := decodePatchField(key, rawVal, &v); err != nil {
					return ToolMeta{}, nil, err
				}
				merged.TimeoutSeconds = v
				changedFields = append(changedFields, "timeout_seconds")
			case "created_at", "updated_at":
				// Managed by CustomToolManager; ignore silently.
			default:
				return ToolMeta{}, nil, fmt.Errorf("unknown tool meta field %q", key)
			}
		}

		if err := ValidateToolStatus(merged.Status); err != nil {
			return ToolMeta{}, nil, err
		}
		if merged.TimeoutSeconds < 0 {
			return ToolMeta{}, nil, fmt.Errorf("timeout_seconds must be non-negative: %d", merged.TimeoutSeconds)
		}
		envKeys, err := ValidateEnvKeys(merged.EnvKeys)
		if err != nil {
			return ToolMeta{}, nil, err
		}
		merged.EnvKeys = envKeys
		allowedEvents, err := ValidateAllowedEvents(merged.AllowedEvents)
		if err != nil {
			return ToolMeta{}, nil, err
		}
		merged.AllowedEvents = allowedEvents
		stores, err := ValidateStoreAccesses(merged.Stores)
		if err != nil {
			return ToolMeta{}, nil, err
		}
		merged.Stores = stores
		params, err := NormalizeToolParameters(merged.Parameters)
		if err != nil {
			return ToolMeta{}, nil, err
		}
		merged.Parameters = params
		if merged.Status == "" {
			merged.Status = ToolStatusDraft
		}
		if merged.CreatedAt.IsZero() {
			merged.CreatedAt = now
		}
		merged.UpdatedAt = now
		base = merged
		hasBase = true
	}

	if err := mkdirAllInheritOwner(dir, 0o755); err != nil {
		return ToolMeta{}, nil, fmt.Errorf("create tool dir %q: %w", dir, err)
	}
	if metaPatch != nil {
		if err := SaveToolMeta(draftMetaPath, base); err != nil {
			return ToolMeta{}, nil, err
		}
	}
	if script != nil {
		if err := writeFileAtomic(filepath.Join(dir, "script.draft.py"), []byte(*script), 0o600); err != nil {
			return ToolMeta{}, nil, err
		}
		changedFields = append(changedFields, "script")
	}

	sort.Strings(changedFields)
	if !hasBase {
		base = ToolMeta{ID: toolID, Status: ToolStatusDraft}
	}
	return base, changedFields, nil
}

// DiscardDraft deletes unsaved draft files for toolID and marks pending tool approvals as revised.
func (tm *CustomToolManager) DiscardDraft(ctx context.Context, toolID, resolvedBy string) (bool, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	dir, err := tm.ToolDir(toolID)
	if err != nil {
		return false, err
	}
	return discardDraftFiles(ctx, tm.db, dir, ToolApprovalTarget(toolID), resolvedBy, "discard_tool_draft")
}

// CreateApprovalRequest registers a pending approval in core.db for a tool draft.
func (tm *CustomToolManager) CreateApprovalRequest(ctx context.Context, toolID, summary, payloadJSON string) (db.Approval, error) {
	if tm.db == nil {
		return db.Approval{}, errors.New("core db is not configured")
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	dir, err := tm.ToolDir(toolID)
	if err != nil {
		return db.Approval{}, err
	}
	hasMetaDraft := fileExists(filepath.Join(dir, "meta.draft.json"))
	hasScriptDraft := fileExists(filepath.Join(dir, "script.draft.py"))
	if !hasMetaDraft && !hasScriptDraft {
		return db.Approval{}, fmt.Errorf("tool %q has no draft files to approve", toolID)
	}
	if !fileExists(filepath.Join(dir, "meta.json")) && !hasMetaDraft {
		return db.Approval{}, fmt.Errorf("new tool %q requires meta.draft.json before approval", toolID)
	}
	if !fileExists(filepath.Join(dir, "script.py")) && !hasScriptDraft {
		return db.Approval{}, fmt.Errorf("new tool %q requires script.draft.py before approval", toolID)
	}

	hashes, err := computeDraftHashes(dir)
	if err != nil {
		return db.Approval{}, fmt.Errorf("hash tool draft files: %w", err)
	}
	changeSummary := tm.buildDraftChangeSummary(dir, hasMetaDraft, hasScriptDraft)
	fileDiffs := buildDraftFileDiffs(tm.cfg, tm.extraRedactionSecret, dir, hasMetaDraft, hasScriptDraft)
	return createDraftApproval(ctx, tm.db, ToolApprovalTarget(toolID), summary, payloadJSON, hashes, changeSummary, fileDiffs, tm.now().UTC())
}

// PromoteDraft atomically approves a pending tool approval request, backs up existing files to *.prev,
// and promotes draft files to production.
func (tm *CustomToolManager) PromoteDraft(ctx context.Context, requestID, resolvedBy string) (ToolMeta, error) {
	if tm.db == nil {
		return ToolMeta{}, errors.New("core db is not configured")
	}

	tm.mu.Lock()
	defer tm.mu.Unlock()

	toolID, dir, currentHashes, err := verifyPendingDraftApproval(ctx, tm.db, requestID, "tool", func(target string) (string, string, error) {
		id, ok := ParseToolApprovalTarget(target)
		if !ok {
			return "", "", fmt.Errorf("approval %q is not a custom tool request (%q)", requestID, target)
		}
		d, err := tm.ToolDir(id)
		return id, d, err
	})
	if err != nil {
		return ToolMeta{}, err
	}

	metaDraftPath := filepath.Join(dir, "meta.draft.json")
	metaProdPath := filepath.Join(dir, "meta.json")
	hasMetaDraft := currentHashes.MetaSHA256 != ""
	hasScriptDraft := currentHashes.ScriptSHA256 != ""

	now := tm.now().In(tm.loc)
	var targetMeta ToolMeta
	if hasMetaDraft {
		draftMeta, err := LoadToolMeta(metaDraftPath)
		if err != nil {
			return ToolMeta{}, fmt.Errorf("load meta.draft.json: %w", err)
		}
		if err := ValidateToolStatus(draftMeta.Status); err != nil {
			return ToolMeta{}, fmt.Errorf("validate draft status: %w", err)
		}
		envKeys, err := ValidateEnvKeys(draftMeta.EnvKeys)
		if err != nil {
			return ToolMeta{}, fmt.Errorf("validate draft env_keys: %w", err)
		}
		draftMeta.EnvKeys = envKeys
		allowedEvents, err := ValidateAllowedEvents(draftMeta.AllowedEvents)
		if err != nil {
			return ToolMeta{}, fmt.Errorf("validate draft allowed_events: %w", err)
		}
		draftMeta.AllowedEvents = allowedEvents
		stores, err := ValidateStoreAccesses(draftMeta.Stores)
		if err != nil {
			return ToolMeta{}, fmt.Errorf("validate draft stores: %w", err)
		}
		draftMeta.Stores = stores
		params, err := NormalizeToolParameters(draftMeta.Parameters)
		if err != nil {
			return ToolMeta{}, fmt.Errorf("validate draft parameters: %w", err)
		}
		draftMeta.Parameters = params
		draftMeta.ID = toolID
		if draftMeta.Status == "" || draftMeta.Status == ToolStatusDraft {
			draftMeta.Status = ToolStatusActive
		}
		if fileExists(metaProdPath) {
			if prevMeta, err := LoadToolMeta(metaProdPath); err == nil && !prevMeta.CreatedAt.IsZero() {
				draftMeta.CreatedAt = prevMeta.CreatedAt
			}
		}
		if draftMeta.CreatedAt.IsZero() {
			draftMeta.CreatedAt = now
		}
		draftMeta.UpdatedAt = now
		targetMeta = draftMeta
	} else {
		existingMeta, err := tm.getToolLocked(toolID)
		if err != nil {
			return ToolMeta{}, err
		}
		if existingMeta.Status == ToolStatusDraft {
			existingMeta.Status = ToolStatusActive
		}
		existingMeta.UpdatedAt = now
		targetMeta = existingMeta
	}

	targetMetaBytes, err := json.MarshalIndent(targetMeta, "", "  ")
	if err != nil {
		return ToolMeta{}, fmt.Errorf("marshal target tool meta: %w", err)
	}
	targetMetaBytes = append(targetMetaBytes, '\n')

	if err := promoteDraftFiles(ctx, tm.db, requestID, resolvedBy, dir, hasScriptDraft, hasMetaDraft, targetMetaBytes); err != nil {
		return ToolMeta{}, err
	}
	return targetMeta, nil
}

// DisableTool transitions a tool to disabled status so Agent cannot invoke it.
func (tm *CustomToolManager) DisableTool(toolID string) (ToolMeta, error) {
	return tm.mutateTool(toolID, func(m *ToolMeta) {
		m.Status = ToolStatusDisabled
	})
}

// EnableTool transitions a disabled tool back to active status.
func (tm *CustomToolManager) EnableTool(toolID string) (ToolMeta, error) {
	return tm.mutateTool(toolID, func(m *ToolMeta) {
		m.Status = ToolStatusActive
	})
}

// RollbackTool swaps production files with *.prev backups.
func (tm *CustomToolManager) RollbackTool(toolID string) (ToolMeta, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	dir, err := tm.ToolDir(toolID)
	if err != nil {
		return ToolMeta{}, err
	}
	metaPrev := filepath.Join(dir, "meta.json.prev")
	scriptPrev := filepath.Join(dir, "script.py.prev")

	hasMetaPrev := fileExists(metaPrev)
	hasScriptPrev := fileExists(scriptPrev)
	if !hasMetaPrev && !hasScriptPrev {
		return ToolMeta{}, fmt.Errorf("%w: tool %q has no .prev backup files", ErrNoBackup, toolID)
	}

	now := tm.now().In(tm.loc)
	var targetMeta ToolMeta
	if hasMetaPrev {
		prevMeta, err := LoadToolMeta(metaPrev)
		if err != nil {
			return ToolMeta{}, fmt.Errorf("validate meta.json.prev: %w", err)
		}
		prevMeta.UpdatedAt = now
		targetMeta = prevMeta
	} else {
		existingMeta, err := tm.getToolLocked(toolID)
		if err != nil {
			return ToolMeta{}, err
		}
		existingMeta.UpdatedAt = now
		targetMeta = existingMeta
	}

	targetBytes, err := json.MarshalIndent(targetMeta, "", "  ")
	if err != nil {
		return ToolMeta{}, fmt.Errorf("marshal restored tool meta: %w", err)
	}
	targetBytes = append(targetBytes, '\n')

	if err := rollbackBackupFiles(dir, hasScriptPrev, hasMetaPrev, targetBytes); err != nil {
		return ToolMeta{}, err
	}
	return targetMeta, nil
}

// DeleteTool removes a custom tool directory completely and marks pending approvals as revised.
func (tm *CustomToolManager) DeleteTool(ctx context.Context, toolID, resolvedBy string) error {
	if err := ValidateToolID(toolID); err != nil {
		return err
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	dir, err := tm.ToolDir(toolID)
	if err != nil {
		return err
	}
	return deleteManagedDir(ctx, tm.db, dir, ToolApprovalTarget(toolID), resolvedBy, "delete_tool", "tool", toolID, ErrToolNotFound)
}

func (tm *CustomToolManager) mutateTool(toolID string, fn func(m *ToolMeta)) (ToolMeta, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	meta, err := tm.getToolLocked(toolID)
	if err != nil {
		return ToolMeta{}, err
	}
	fn(&meta)
	meta.UpdatedAt = tm.now().In(tm.loc)
	dir, err := tm.ToolDir(toolID)
	if err != nil {
		return ToolMeta{}, err
	}
	if err := SaveToolMeta(filepath.Join(dir, "meta.json"), meta); err != nil {
		return ToolMeta{}, err
	}
	return meta, nil
}

func (tm *CustomToolManager) buildDraftChangeSummary(dir string, hasMetaDraft, hasScriptDraft bool) DraftChangeSummary {
	metaProdPath := filepath.Join(dir, "meta.json")
	metaDraftPath := filepath.Join(dir, "meta.draft.json")
	scriptProdPath := filepath.Join(dir, "script.py")
	scriptDraftPath := filepath.Join(dir, "script.draft.py")

	prodMeta, prodErr := LoadToolMeta(metaProdPath)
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

	if hasMetaDraft {
		if draftMeta, err := LoadToolMeta(metaDraftPath); err == nil {
			if !isUpdate {
				if draftMeta.AcceptsAttachments {
					summary.Changes = append(summary.Changes, "accepts_attachments: true (添付ファイル受け渡し可)")
				}
				if len(draftMeta.Stores) > 0 {
					summary.Changes = append(summary.Changes, "stores: "+formatStoreAccessesWithNewFlag(draftMeta.Stores, tm.cfg.StoresDir()))
				}
				if len(draftMeta.EnvKeys) > 0 {
					summary.Changes = append(summary.Changes, "env_keys: "+strings.Join(draftMeta.EnvKeys, ", "))
				}
				if len(draftMeta.AllowedEvents) > 0 {
					summary.Changes = append(summary.Changes, "allowed_events: "+strings.Join(draftMeta.AllowedEvents, ", "))
				}
				if props := parameterPropertyKeys(draftMeta.Parameters); len(props) > 0 {
					summary.Changes = append(summary.Changes, "parameters: ["+strings.Join(props, ", ")+"]")
				}
			} else {
				if prodMeta.Name != draftMeta.Name {
					summary.Changes = append(summary.Changes, fmt.Sprintf("name: %q -> %q", prodMeta.Name, draftMeta.Name))
				}
				if prodMeta.Description != draftMeta.Description {
					summary.Changes = append(summary.Changes, "description を更新")
				}
				if draftMeta.Status != "" && draftMeta.Status != ToolStatusDraft && prodMeta.Status != draftMeta.Status {
					summary.Changes = append(summary.Changes, fmt.Sprintf("status: %s -> %s", prodMeta.Status, draftMeta.Status))
				}
				if prodMeta.AcceptsAttachments != draftMeta.AcceptsAttachments {
					summary.Changes = append(summary.Changes, fmt.Sprintf("accepts_attachments: %t -> %t", prodMeta.AcceptsAttachments, draftMeta.AcceptsAttachments))
				}
				if !equalStoreAccesses(prodMeta.Stores, draftMeta.Stores) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("stores: [%s] -> [%s]",
						FormatStoreAccessesSummary(prodMeta.Stores),
						formatStoreAccessesWithNewFlag(draftMeta.Stores, tm.cfg.StoresDir())))
				}
				if !equalStringSlices(prodMeta.EnvKeys, draftMeta.EnvKeys) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("env_keys: [%s] -> [%s]", strings.Join(prodMeta.EnvKeys, ", "), strings.Join(draftMeta.EnvKeys, ", ")))
				}
				if !equalStringSlices(prodMeta.AllowedEvents, draftMeta.AllowedEvents) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("allowed_events: [%s] -> [%s]",
						strings.Join(prodMeta.AllowedEvents, ", "),
						strings.Join(draftMeta.AllowedEvents, ", ")))
				}
				if prodMeta.TimeoutSeconds != draftMeta.TimeoutSeconds {
					summary.Changes = append(summary.Changes, fmt.Sprintf("timeout_seconds: %d -> %d", prodMeta.TimeoutSeconds, draftMeta.TimeoutSeconds))
				}
				if !equalJSON(prodMeta.Parameters, draftMeta.Parameters) {
					summary.Changes = append(summary.Changes, fmt.Sprintf("parameters を更新 (keys: [%s])", strings.Join(parameterPropertyKeys(draftMeta.Parameters), ", ")))
				}
			}
		}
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
	} else if fileExists(scriptProdPath) {
		previewSourcePath = scriptProdPath
	}

	if previewSourcePath != "" {
		if preview, truncated := readRedactedScriptPreview(tm.cfg, tm.extraRedactionSecret, previewSourcePath, 1500); preview != "" {
			summary.ScriptPreview = preview
			summary.ScriptTruncated = truncated
		}
	}

	return summary
}

func parameterPropertyKeys(params map[string]any) []string {
	if params == nil {
		return nil
	}
	rawProps, ok := params["properties"]
	if !ok {
		return nil
	}
	props, ok := rawProps.(map[string]any)
	if !ok {
		return nil
	}
	return sortedMapKeys(props)
}
