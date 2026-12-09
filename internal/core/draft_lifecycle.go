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
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
)

type draftHashes struct {
	ScriptSHA256 string `json:"script_sha256"`
	MetaSHA256   string `json:"meta_sha256"`
}

// ApprovalFileDiff captures redacted before/after content of a single file changed
// by a draft approval request (for git-diff style review in the dashboard).
type ApprovalFileDiff struct {
	Path      string `json:"path"`               // e.g. "meta.json" or "script.py"
	Language  string `json:"language"`           // "json" or "python"
	Status    string `json:"status"`             // "added" or "modified"
	OldText   string `json:"old_text,omitempty"` // empty when Status == "added"
	NewText   string `json:"new_text,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

const maxApprovalDiffFileBytes = 64 << 10 // 64 KiB cap per file side in approval payload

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

// discardDraftFiles removes meta.draft.json / script.draft.py in dir and marks
// pending approval requests for approvalTarget as revised.
func discardDraftFiles(ctx context.Context, coreDB *db.DB, dir, approvalTarget, resolvedBy, defaultActor string) (bool, error) {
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
	if coreDB != nil {
		if strings.TrimSpace(resolvedBy) == "" {
			resolvedBy = defaultActor
		}
		if _, err := coreDB.MarkPendingApprovalsRevised(ctx, approvalTarget, "", resolvedBy); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// createDraftApproval persists a new pending approval request with embedded draft hashes,
// change summary, and redacted file diffs, superseding any earlier pending requests for the same target.
func createDraftApproval(
	ctx context.Context,
	coreDB *db.DB,
	approvalTarget, summary, payloadJSON string,
	hashes draftHashes,
	changeSummary DraftChangeSummary,
	fileDiffs []ApprovalFileDiff,
	createdAt time.Time,
) (db.Approval, error) {
	enrichedPayload, err := embedApprovalMetadata(payloadJSON, hashes, changeSummary, fileDiffs)
	if err != nil {
		return db.Approval{}, err
	}
	reqID, err := newRequestID()
	if err != nil {
		return db.Approval{}, err
	}
	ap := db.Approval{
		RequestID:   reqID,
		JobID:       approvalTarget,
		Status:      db.ApprovalStatusPending,
		Summary:     summary,
		PayloadJSON: enrichedPayload,
		CreatedAt:   createdAt,
	}
	if err := coreDB.CreateApproval(ctx, ap); err != nil {
		return db.Approval{}, err
	}
	if _, err := coreDB.MarkPendingApprovalsRevised(ctx, approvalTarget, reqID, "superseded:"+reqID); err != nil {
		return db.Approval{}, err
	}
	return ap, nil
}

// verifyPendingDraftApproval loads approval requestID, checks it is pending, resolves its
// target ID and directory via resolveTarget, and verifies current draft hashes match.
func verifyPendingDraftApproval(
	ctx context.Context,
	coreDB *db.DB,
	requestID string,
	kind string,
	resolveTarget func(approvalJobID string) (id string, dir string, err error),
) (id string, dir string, hashes draftHashes, err error) {
	approval, err := coreDB.GetApproval(ctx, requestID)
	if err != nil {
		return "", "", draftHashes{}, err
	}
	if approval.Status != db.ApprovalStatusPending {
		return "", "", draftHashes{}, fmt.Errorf("%w: current status is %q", db.ErrApprovalNotPending, approval.Status)
	}
	id, dir, err = resolveTarget(approval.JobID)
	if err != nil {
		return "", "", draftHashes{}, err
	}
	expectedHashes, err := extractDraftHashes(approval.PayloadJSON)
	if err != nil {
		return "", "", draftHashes{}, fmt.Errorf("%w: %v", ErrDraftChanged, err)
	}
	currentHashes, err := computeDraftHashes(dir)
	if err != nil {
		return "", "", draftHashes{}, err
	}
	if currentHashes != expectedHashes {
		return "", "", draftHashes{}, fmt.Errorf("%w: %s %q draft differs from approved request %q", ErrDraftChanged, kind, id, requestID)
	}
	return id, dir, currentHashes, nil
}

// promoteDraftFiles atomically marks requestID approved in coreDB, backs up existing
// production files to *.prev, and promotes draft files with full rollback on I/O error.
func promoteDraftFiles(
	ctx context.Context,
	coreDB *db.DB,
	requestID, resolvedBy, dir string,
	hasScriptDraft, hasMetaDraft bool,
	targetMetaBytes []byte,
) error {
	if _, err := coreDB.ResolveApproval(ctx, requestID, db.ApprovalStatusApproved, resolvedBy); err != nil {
		return err
	}

	metaDraftPath := filepath.Join(dir, "meta.draft.json")
	scriptDraftPath := filepath.Join(dir, "script.draft.py")
	metaProdPath := filepath.Join(dir, "meta.json")
	scriptProdPath := filepath.Join(dir, "script.py")

	var (
		movedScriptPrev bool
		movedScriptProd bool
		movedMetaPrev   bool
		movedMetaProd   bool
		tmpMetaPath     string
	)
	rollback := func(cause error) error {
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
		if revertErr := coreDB.ResetApprovalToPending(ctx, requestID); revertErr != nil {
			return fmt.Errorf("%w (also failed to revert approval: %v)", cause, revertErr)
		}
		return cause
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
		inheritFileOwner(tmpMetaPath, metaProdPath)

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
		return nil
	}

	// Only script.draft.py was updated; persist updated meta.json atomically.
	if err := writeFileAtomic(metaProdPath, targetMetaBytes, 0o600); err != nil {
		return rollback(fmt.Errorf("update meta.json: %w", err))
	}
	return nil
}

// rollbackBackupFiles swaps production files with their *.prev backups and writes
// targetMetaBytes to meta.json atomically, reverting staged file moves on error.
func rollbackBackupFiles(dir string, hasScriptPrev, hasMetaPrev bool, targetMetaBytes []byte) error {
	metaProdPath := filepath.Join(dir, "meta.json")
	metaPrevPath := metaProdPath + ".prev"
	scriptProdPath := filepath.Join(dir, "script.py")
	scriptPrevPath := scriptProdPath + ".prev"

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
				return fmt.Errorf("create temp script rollback path: %w", err)
			}
			scriptTmpPath = tmp.Name()
			_ = tmp.Close()
			_ = os.Remove(scriptTmpPath)
			if err := os.Rename(scriptProdPath, scriptTmpPath); err != nil {
				scriptTmpPath = ""
				return fmt.Errorf("stage current script.py: %w", err)
			}
		}
		if err := os.Rename(scriptPrevPath, scriptProdPath); err != nil {
			revertScript()
			return fmt.Errorf("restore script.py.prev: %w", err)
		}
		swappedScript = true
	}

	if hasMetaPrev {
		tmp, err := os.CreateTemp(dir, ".meta-rollback-*.tmp")
		if err != nil {
			revertScript()
			return fmt.Errorf("create temp meta rollback file: %w", err)
		}
		metaTmpPath = tmp.Name()
		if _, err := tmp.Write(targetMetaBytes); err != nil {
			_ = tmp.Close()
			revertScript()
			return fmt.Errorf("write temp meta rollback file: %w", err)
		}
		_ = tmp.Chmod(0o600)
		if err := tmp.Close(); err != nil {
			revertScript()
			return fmt.Errorf("close temp meta rollback file: %w", err)
		}
		inheritFileOwner(metaTmpPath, metaProdPath)

		if fileExists(metaProdPath) {
			if err := os.Rename(metaProdPath, metaPrevPath); err != nil {
				revertScript()
				return fmt.Errorf("swap current meta.json to .prev: %w", err)
			}
		}
		if err := os.Rename(metaTmpPath, metaProdPath); err != nil {
			if fileExists(metaPrevPath) {
				_ = os.Rename(metaPrevPath, metaProdPath)
			}
			revertScript()
			return fmt.Errorf("promote restored meta.json: %w", err)
		}
		metaTmpPath = ""
	} else {
		if err := writeFileAtomic(metaProdPath, targetMetaBytes, 0o600); err != nil {
			revertScript()
			return err
		}
	}

	if scriptTmpPath != "" {
		if err := os.Rename(scriptTmpPath, scriptPrevPath); err != nil {
			_ = os.Remove(scriptTmpPath)
		}
	}
	return nil
}

// deleteManagedDir marks pending approvals for approvalTarget as revised and removes dir.
func deleteManagedDir(
	ctx context.Context,
	coreDB *db.DB,
	dir, approvalTarget, resolvedBy, defaultActor, kind, id string,
	notFoundErr error,
) error {
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", notFoundErr, id)
		}
		return err
	}
	if coreDB != nil {
		if strings.TrimSpace(resolvedBy) == "" {
			resolvedBy = defaultActor
		}
		if _, err := coreDB.MarkPendingApprovalsRevised(ctx, approvalTarget, "", resolvedBy); err != nil {
			return fmt.Errorf("mark pending %s approvals revised for %q: %w", kind, id, err)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("delete %s dir %q: %w", kind, id, err)
	}
	return nil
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

func embedApprovalMetadata(payloadJSON string, hashes draftHashes, changeSummary DraftChangeSummary, fileDiffs []ApprovalFileDiff) (string, error) {
	obj := make(map[string]any)
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return "", fmt.Errorf("approval payload_json must be a JSON object: %w", err)
		}
	}
	obj["draft_hashes"] = hashes
	obj["change_summary"] = changeSummary
	if len(fileDiffs) > 0 {
		obj["file_diffs"] = fileDiffs
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("marshal approval payload_json: %w", err)
	}
	return string(encoded), nil
}

// ExtractApprovalFileDiffs extracts the optional file_diffs snapshot stored in an approval payload.
func ExtractApprovalFileDiffs(payloadJSON string) []ApprovalFileDiff {
	if strings.TrimSpace(payloadJSON) == "" {
		return nil
	}
	var wrapper struct {
		FileDiffs []ApprovalFileDiff `json:"file_diffs"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &wrapper); err != nil {
		return nil
	}
	if len(wrapper.FileDiffs) == 0 {
		return nil
	}
	return wrapper.FileDiffs
}

func buildDraftFileDiffs(cfg *config.Config, extraSecrets []string, dir string, hasMetaDraft, hasScriptDraft bool) []ApprovalFileDiff {
	var jobSecretsPath string
	if cfg != nil {
		jobSecretsPath = cfg.Paths.JobSecretsFile
	}
	secrets := collectSecretValuesForRedaction(jobSecretsPath, extraSecrets)

	readCapped := func(path string) (string, bool, bool) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", false, false
		}
		truncated := false
		if len(raw) > maxApprovalDiffFileBytes {
			raw = raw[:maxApprovalDiffFileBytes]
			truncated = true
		}
		text := redactStringWithSecrets(string(raw), secrets)
		if truncated {
			text += "\n... (truncated)"
		}
		return text, true, truncated
	}

	var diffs []ApprovalFileDiff
	if hasMetaDraft {
		newText, okNew, truncNew := readCapped(filepath.Join(dir, "meta.draft.json"))
		if okNew {
			oldText, okOld, truncOld := readCapped(filepath.Join(dir, "meta.json"))
			status := "added"
			if okOld {
				status = "modified"
			}
			diffs = append(diffs, ApprovalFileDiff{
				Path:      "meta.json",
				Language:  "json",
				Status:    status,
				OldText:   oldText,
				NewText:   newText,
				Truncated: truncOld || truncNew,
			})
		}
	}
	if hasScriptDraft {
		newText, okNew, truncNew := readCapped(filepath.Join(dir, "script.draft.py"))
		if okNew {
			oldText, okOld, truncOld := readCapped(filepath.Join(dir, "script.py"))
			status := "added"
			if okOld {
				status = "modified"
			}
			diffs = append(diffs, ApprovalFileDiff{
				Path:      "script.py",
				Language:  "python",
				Status:    status,
				OldText:   oldText,
				NewText:   newText,
				Truncated: truncOld || truncNew,
			})
		}
	}
	return diffs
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

func readRedactedScriptPreview(cfg *config.Config, extraSecrets []string, path string, maxRunes int) (string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "", false
	}
	var jobSecretsPath string
	if cfg != nil {
		jobSecretsPath = cfg.Paths.JobSecretsFile
	}
	text = redactStringWithSecrets(text, collectSecretValuesForRedaction(jobSecretsPath, extraSecrets))
	runes := []rune(text)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes]), true
	}
	return text, false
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
