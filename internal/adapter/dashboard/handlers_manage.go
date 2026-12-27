package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"roboluked/internal/core"
	"roboluked/internal/db"
)

// --- Jobs ---

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	if s.engine.Jobs() == nil {
		writeError(w, http.StatusServiceUnavailable, "job manager is not configured")
		return
	}
	jobs, err := s.engine.Jobs().ListJobs()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	draftJobs, err := s.engine.DraftOnlyJobs()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var latestRuns map[string]db.JobRun
	if s.engine.DB() != nil {
		latestRuns, _ = s.engine.DB().LatestJobRunsByJob(r.Context())
	}

	buildEntry := func(j core.JobMeta, hasMeta bool) map[string]any {
		flags := s.engine.JobFileFlags(j.ID)
		entry := map[string]any{
			"id":                       j.ID,
			"name":                     j.Name,
			"description":              j.Description,
			"status":                   j.Status,
			"has_meta":                 hasMeta,
			"triggers":                 j.Triggers,
			"triggers_summary":         core.FormatTriggersSummary(j.Triggers),
			"stores":                   j.Stores,
			"env_keys":                 j.EnvKeys,
			"allowed_channels":         j.AllowedChannels,
			"allowed_tools":            j.AllowedTools,
			"allowed_events":           j.AllowedEvents,
			"model_profile":            j.ModelProfile,
			"timeout_seconds":          j.TimeoutSeconds,
			"max_consecutive_failures": j.MaxConsecutiveFailures,
			"consecutive_failures":     j.State.ConsecutiveFailures,
			"next_run_at":              s.formatTimePtr(j.State.NextRunAt),
			"last_run_at":              s.formatTimePtr(j.State.LastRunAt),
			"created_at":               s.formatTime(j.CreatedAt),
			"updated_at":               s.formatTime(j.UpdatedAt),
			"is_running":               s.engine.IsJobRunning(j.ID),
			"has_draft":                flags.HasDraftMeta || flags.HasDraftScript,
			"has_draft_meta":           flags.HasDraftMeta,
			"has_draft_script":         flags.HasDraftScript,
			"has_prev":                 flags.HasPrev,
			"has_last_run_log":         flags.HasLastRunLog,
		}
		if lr, ok := latestRuns[j.ID]; ok {
			entry["latest_run"] = s.formatJobRun(lr)
		}
		return entry
	}

	items := make([]map[string]any, 0, len(jobs)+len(draftJobs))
	for _, j := range jobs {
		items = append(items, buildEntry(j, true))
	}
	for _, j := range draftJobs {
		items = append(items, buildEntry(j, false))
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i]["id"].(string) < items[j]["id"].(string)
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"jobs":  items,
		"count": len(items),
	})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateJobID(jobID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	snap, err := s.engine.InspectJobFiles(jobID)
	if err != nil {
		if errors.Is(err, core.ErrJobNotFound) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "job not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var recentRuns []map[string]any
	var recentTraces []map[string]any
	if s.engine.DB() != nil {
		if runs, err := s.engine.DB().ListJobRuns(r.Context(), jobID, 30); err == nil {
			recentRuns = make([]map[string]any, 0, len(runs))
			for _, jr := range runs {
				recentRuns = append(recentRuns, s.formatJobRun(jr))
			}
		}
		if trRes, err := s.engine.DB().SearchAgentTraces(r.Context(), db.AgentTraceSearchFilter{JobID: jobID, Limit: 20}); err == nil {
			recentTraces = make([]map[string]any, 0, len(trRes.Traces))
			for _, tr := range trRes.Traces {
				recentTraces = append(recentTraces, s.formatTraceSummary(tr))
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot":      snap,
		"recent_runs":   recentRuns,
		"recent_traces": recentTraces,
	})
}

func (s *Server) handleRunJob(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateJobID(jobID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.engine.RunJobNow(r.Context(), jobID)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, os.ErrNotExist):
			status = http.StatusNotFound
		case errors.Is(err, core.ErrJobAlreadyRunning):
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]any{
			"error":       s.engine.RedactString(err.Error()),
			"exit_code":   res.ExitCode,
			"duration_ms": res.Duration.Milliseconds(),
			"stderr":      s.engine.RedactString(res.Stderr),
		})
		return
	}
	out := map[string]any{
		"status":      "ok",
		"job_id":      jobID,
		"exit_code":   res.ExitCode,
		"duration_ms": res.Duration.Milliseconds(),
	}
	if res.Output != nil {
		out["notify"] = res.Output.Notify
		out["priority"] = res.Output.Priority
		out["mode"] = res.Output.Mode
		out["message"] = s.engine.RedactString(res.Output.Message)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePauseJob(w http.ResponseWriter, r *http.Request) {
	s.handleJobMutation(w, r, s.engine.PauseJob)
}

func (s *Server) handleResumeJob(w http.ResponseWriter, r *http.Request) {
	s.handleJobMutation(w, r, s.engine.ResumeJob)
}

func (s *Server) handleArchiveJob(w http.ResponseWriter, r *http.Request) {
	s.handleJobMutation(w, r, s.engine.ArchiveJob)
}

func (s *Server) handleRollbackJob(w http.ResponseWriter, r *http.Request) {
	s.handleJobMutation(w, r, s.engine.RollbackJob)
}

func (s *Server) handleJobMutation(w http.ResponseWriter, r *http.Request, fn func(string) (core.JobMeta, error)) {
	jobID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateJobID(jobID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	meta, err := fn(jobID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"job":    meta,
	})
}

func (s *Server) handleDiscardJobDraft(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateJobID(jobID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	removedDir, err := s.engine.DiscardDraft(r.Context(), jobID, "dashboard")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"job_id":      jobID,
		"removed_dir": removedDir,
	})
}

func (s *Server) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateJobID(jobID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.engine.DeleteJob(r.Context(), jobID, "dashboard"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"job_id": jobID,
	})
}

// --- Custom Tools ---

func (s *Server) handleListTools(w http.ResponseWriter, _ *http.Request) {
	if s.engine.CustomTools() == nil {
		writeError(w, http.StatusServiceUnavailable, "custom tool manager is not configured")
		return
	}
	tools, err := s.engine.CustomTools().ListTools()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	draftTools, err := s.engine.DraftOnlyTools()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	refsByTool := s.engine.CollectToolJobReferences()
	buildEntry := func(t core.ToolMeta, hasMeta bool) map[string]any {
		flags := s.engine.ToolFileFlags(t.ID)
		entry := map[string]any{
			"id":                  t.ID,
			"function_name":       core.CustomToolFunctionName(t.ID),
			"name":                t.Name,
			"description":         t.Description,
			"status":              t.Status,
			"has_meta":            hasMeta,
			"accepts_attachments": t.AcceptsAttachments,
			"stores":              t.Stores,
			"env_keys":            t.EnvKeys,
			"allowed_events":      t.AllowedEvents,
			"timeout_seconds":     t.TimeoutSeconds,
			"parameters":          t.Parameters,
			"created_at":          s.formatTime(t.CreatedAt),
			"updated_at":          s.formatTime(t.UpdatedAt),
			"has_draft":           flags.HasDraftMeta || flags.HasDraftScript,
			"has_draft_meta":      flags.HasDraftMeta,
			"has_draft_script":    flags.HasDraftScript,
			"has_prev":            flags.HasPrev,
			"has_last_run_log":    flags.HasLastRunLog,
		}
		if refs := refsByTool[t.ID]; len(refs) > 0 {
			entry["referenced_by_jobs"] = refs
		}
		return entry
	}
	items := make([]map[string]any, 0, len(tools)+len(draftTools))
	for _, t := range tools {
		items = append(items, buildEntry(t, true))
	}
	for _, t := range draftTools {
		items = append(items, buildEntry(t, false))
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i]["id"].(string) < items[j]["id"].(string)
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"tools": items,
		"count": len(items),
	})
}

func (s *Server) handleGetTool(w http.ResponseWriter, r *http.Request) {
	toolID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateToolID(toolID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	snap, err := s.engine.InspectToolFiles(toolID)
	if err != nil {
		if errors.Is(err, core.ErrToolNotFound) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "custom tool not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot": snap,
	})
}

func (s *Server) handleEnableTool(w http.ResponseWriter, r *http.Request) {
	s.handleToolMutation(w, r, s.engine.EnableTool)
}

func (s *Server) handleDisableTool(w http.ResponseWriter, r *http.Request) {
	s.handleToolMutation(w, r, s.engine.DisableTool)
}

func (s *Server) handleRollbackTool(w http.ResponseWriter, r *http.Request) {
	s.handleToolMutation(w, r, s.engine.RollbackTool)
}

func (s *Server) handleToolMutation(w http.ResponseWriter, r *http.Request, fn func(string) (core.ToolMeta, error)) {
	toolID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateToolID(toolID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	meta, err := fn(toolID)
	if err != nil {
		if errors.Is(err, core.ErrToolNotFound) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"tool":   meta,
	})
}

func (s *Server) handleDiscardToolDraft(w http.ResponseWriter, r *http.Request) {
	toolID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateToolID(toolID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	removedDir, err := s.engine.DiscardToolDraft(r.Context(), toolID, "dashboard")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"tool_id":     toolID,
		"removed_dir": removedDir,
	})
}

func (s *Server) handleDeleteTool(w http.ResponseWriter, r *http.Request) {
	toolID := strings.TrimSpace(r.PathValue("id"))
	if err := core.ValidateToolID(toolID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.engine.DeleteTool(r.Context(), toolID, "dashboard"); err != nil {
		switch {
		case errors.Is(err, core.ErrToolNotFound), errors.Is(err, os.ErrNotExist):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, core.ErrToolInUse):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"tool_id": toolID,
	})
}

// --- Approvals ---

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit, err := parseIntQuery(r, "limit", 100)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	list, err := s.engine.DB().ListApprovals(r.Context(), status, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]map[string]any, 0, len(list))
	pendingCount := 0
	for _, a := range list {
		if a.Status == db.ApprovalStatusPending {
			pendingCount++
		}
		kind := "job"
		targetID := a.JobID
		if toolID, ok := core.ParseToolApprovalTarget(a.JobID); ok {
			kind = "tool"
			targetID = toolID
		}
		var payload any
		if raw := strings.TrimSpace(a.PayloadJSON); raw != "" {
			if err := json.Unmarshal([]byte(raw), &payload); err == nil {
				if m, ok := payload.(map[string]any); ok {
					delete(m, "file_diffs")
				}
				payload = s.engine.RedactAny(payload)
			} else {
				payload = s.engine.RedactString(raw)
			}
		}
		diffs := core.ExtractApprovalFileDiffs(a.PayloadJSON)
		if len(diffs) > 0 {
			for i := range diffs {
				diffs[i].OldText = s.engine.RedactString(diffs[i].OldText)
				diffs[i].NewText = s.engine.RedactString(diffs[i].NewText)
			}
		} else if a.Status == db.ApprovalStatusPending {
			diffs = s.engine.BuildLiveApprovalFileDiffs(kind, targetID)
		}
		entry := map[string]any{
			"request_id":  a.RequestID,
			"kind":        kind,
			"target_id":   targetID,
			"job_id":      a.JobID,
			"status":      a.Status,
			"summary":     s.engine.RedactString(a.Summary),
			"payload":     payload,
			"resolved_by": a.ResolvedBy,
			"created_at":  s.formatTime(a.CreatedAt),
			"resolved_at": s.formatTimePtr(a.ResolvedAt),
		}
		if len(diffs) > 0 {
			entry["diffs"] = diffs
		}
		items = append(items, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"approvals":     items,
		"count":         len(items),
		"pending_count": pendingCount,
	})
}

func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	reqID := strings.TrimSpace(r.PathValue("request_id"))
	if reqID == "" {
		writeError(w, http.StatusBadRequest, "request_id is required")
		return
	}
	res, err := s.engine.ApproveRequest(r.Context(), reqID, "dashboard")
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, db.ErrNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, db.ErrApprovalNotPending) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	kindLabel := "ジョブ"
	jobRef := res.ID
	if res.Kind == "tool" {
		kindLabel = "ツール"
		jobRef = core.ToolApprovalTarget(res.ID)
	}
	var msg string
	if strings.TrimSpace(res.Name) != "" {
		msg = fmt.Sprintf("**承認完了** (`%s`): %s `%s` (%s) を本番へ昇格しました。", reqID, kindLabel, res.ID, res.Name)
	} else {
		msg = fmt.Sprintf("**承認完了** (`%s`): %s `%s` を本番へ昇格しました。", reqID, kindLabel, res.ID)
	}
	s.notifyApprovalResolution(r.Context(), reqID, jobRef, msg)

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "approved",
		"result": res,
	})
}

func (s *Server) handleReject(w http.ResponseWriter, r *http.Request) {
	reqID := strings.TrimSpace(r.PathValue("request_id"))
	if reqID == "" {
		writeError(w, http.StatusBadRequest, "request_id is required")
		return
	}
	app, err := s.engine.Reject(r.Context(), reqID, "dashboard")
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, db.ErrNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, db.ErrApprovalNotPending) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	kindLabel := "ジョブ"
	targetID := app.JobID
	if toolID, isTool := core.ParseToolApprovalTarget(app.JobID); isTool {
		kindLabel = "ツール"
		targetID = toolID
	}
	msg := fmt.Sprintf("**却下完了** (`%s`): %s `%s` の変更案を却下しました。", app.RequestID, kindLabel, targetID)
	s.notifyApprovalResolution(r.Context(), app.RequestID, app.JobID, msg)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "rejected",
		"request_id": app.RequestID,
	})
}

func (s *Server) notifyApprovalResolution(ctx context.Context, requestID, jobID, message string) {
	if s.engine == nil || s.engine.Dispatcher() == nil || s.engine.Config() == nil {
		return
	}
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := s.engine.Dispatcher().DispatchNotification(notifyCtx, core.Notification{
		JobID:    jobID,
		Channel:  s.engine.Config().ApprovalNotificationChannel(),
		Priority: core.PriorityUrgent,
		Message:  s.engine.RedactString(message),
	}); err != nil {
		log.Printf("dashboard: failed to dispatch approval resolution log for %q: %v", requestID, err)
	}
}

// --- Memories ---

func (s *Server) handleListMemories(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	includeExpiredPtr, err := parseBoolQuery(r, "include_expired")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	includeExpired := includeExpiredPtr != nil && *includeExpiredPtr
	categoryFilter := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("category")))
	queryFilter := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("q")))

	now := s.engine.Now().UTC()
	list, err := s.engine.ListMemories(r.Context(), includeExpired)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]map[string]any, 0, len(list))
	for _, m := range list {
		if categoryFilter != "" && strings.ToLower(m.Category) != categoryFilter {
			continue
		}
		if queryFilter != "" && !strings.Contains(strings.ToLower(m.Content), queryFilter) {
			continue
		}
		expired := m.ExpiresAt != nil && !m.ExpiresAt.After(now)
		items = append(items, map[string]any{
			"id":            m.ID,
			"category":      m.Category,
			"content":       s.engine.RedactString(m.Content),
			"source_job_id": m.SourceJobID,
			"expires_at":    s.formatTimePtr(m.ExpiresAt),
			"expired":       expired,
			"created_at":    s.formatTime(m.CreatedAt),
			"updated_at":    s.formatTime(m.UpdatedAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"memories": items,
		"count":    len(items),
	})
}

func (s *Server) handleCreateMemory(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	var req struct {
		Category  string `json:"category"`
		Content   string `json:"content"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cat := strings.TrimSpace(req.Category)
	if cat == "" {
		cat = "fact"
	}
	switch cat {
	case "preference", "fact", "job_note":
	default:
		writeError(w, http.StatusBadRequest, "category must be preference, fact, or job_note")
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeError(w, http.StatusBadRequest, "content must not be empty")
		return
	}
	var expPtr *time.Time
	if strings.TrimSpace(req.ExpiresAt) != "" {
		t, err := parseTimeBound(req.ExpiresAt, s.engine.Now(), s.loc(), false)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid expires_at: "+err.Error())
			return
		}
		expPtr = t
	}
	id, err := s.engine.DB().InsertMemory(r.Context(), db.Memory{
		Category:  cat,
		Content:   content,
		ExpiresAt: expPtr,
		CreatedAt: s.engine.Now().UTC(),
		UpdatedAt: s.engine.Now().UTC(),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"status": "created",
		"id":     id,
	})
}

func (s *Server) handleUpdateMemory(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid memory id")
		return
	}
	var req struct {
		Content   string  `json:"content"`
		ExpiresAt *string `json:"expires_at"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeError(w, http.StatusBadRequest, "content must not be empty")
		return
	}
	existing, err := s.engine.DB().GetMemory(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "memory not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	expPtr := existing.ExpiresAt
	if req.ExpiresAt != nil {
		raw := strings.TrimSpace(*req.ExpiresAt)
		if raw == "" {
			expPtr = nil
		} else {
			t, err := parseTimeBound(raw, s.engine.Now(), s.loc(), false)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid expires_at: "+err.Error())
				return
			}
			expPtr = t
		}
	}
	if err := s.engine.DB().UpdateMemory(r.Context(), id, content, expPtr); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "memory not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "updated", "id": id})
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid memory id")
		return
	}
	if err := s.engine.DB().DeleteMemory(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "memory not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "id": id})
}

// --- Reminders ---

func (s *Server) handleListReminders(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit, err := parseIntQuery(r, "limit", 100)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	list, err := s.engine.DB().ListReminders(r.Context(), status, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]map[string]any, 0, len(list))
	for _, rem := range list {
		items = append(items, map[string]any{
			"id":         rem.ID,
			"message":    s.engine.RedactString(rem.Message),
			"priority":   rem.Priority,
			"channel":    rem.Channel,
			"remind_at":  s.formatTime(rem.RemindAt),
			"status":     rem.Status,
			"created_at": s.formatTime(rem.CreatedAt),
			"fired_at":   s.formatTimePtr(rem.FiredAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reminders": items,
		"count":     len(items),
	})
}

func (s *Server) handleCreateReminder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message  string `json:"message"`
		At       string `json:"at"`
		After    string `json:"after"`
		Priority string `json:"priority"`
		Channel  string `json:"channel"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	remindAt, err := core.ParseReminderTime(req.At, req.After, s.engine.Now(), s.loc())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rem, err := s.engine.CreateReminder(r.Context(), req.Message, remindAt, req.Priority, req.Channel)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"status": "created",
		"reminder": map[string]any{
			"id":         rem.ID,
			"message":    rem.Message,
			"priority":   rem.Priority,
			"channel":    rem.Channel,
			"remind_at":  s.formatTime(rem.RemindAt),
			"status":     rem.Status,
			"created_at": s.formatTime(rem.CreatedAt),
		},
	})
}

func (s *Server) handleCancelReminder(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid reminder id")
		return
	}
	if err := s.engine.CancelReminder(r.Context(), id); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, db.ErrNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, db.ErrReminderNotPending) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "cancelled",
		"id":     id,
	})
}
