package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"roboluked/internal/db"
	"roboluked/internal/llm"
)

const (
	maxTracePreviewRunes       = 200
	defaultReadTraceFieldChars = 1500
	maxReadTraceFieldChars     = 6000
	maxReadTraceSysPromptChars = 4000
	maxJobRunErrorSummaryRunes = 400
)

func registerDiagnosticsTools(reg *ToolRegistry, eng *Engine) {
	// list_agent_traces
	reg.Register(llm.ToolDef{
		Name:        "list_agent_traces",
		Description: "List recent Agent execution trace summaries (errors, tool counts, tokens, latency) newest first; inspect details with read_agent_trace.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"mode":            map[string]any{"type": "string", "description": "'chat'|'ambient_chat'|'auto_job'|'llm_wrap'"},
				"job_id":          map[string]any{"type": "string", "description": "Filter by job_id"},
				"final_action":    map[string]any{"type": "string", "description": "'reply'|'react'|'silent'|'error'"},
				"errors_only":     map[string]any{"type": "boolean", "description": "Only traces with turn or tool errors"},
				"min_tool_calls":  map[string]any{"type": "integer", "description": "Minimum tool_calls count"},
				"min_duration_ms": map[string]any{"type": "integer", "description": "Minimum duration in ms"},
				"since":           map[string]any{"type": "string", "description": "Lower bound (RFC3339, YYYY-MM-DD[ HH:MM], or relative like '24h','7d')"},
				"until":           map[string]any{"type": "string", "description": "Upper bound (same format as since)"},
				"before_id":       map[string]any{"type": "integer", "description": "Pagination cursor: id < before_id"},
				"limit":           map[string]any{"type": "integer", "description": "Max results (default 20, max 50)"},
			},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		return toolListAgentTraces(ctx, eng, args)
	})

	// read_agent_trace
	reg.Register(llm.ToolDef{
		Name:        "read_agent_trace",
		Description: "Read step-by-step details of an Agent trace by ID.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"trace_id":              map[string]any{"type": "integer", "description": "Trace ID"},
				"include_thoughts":      map[string]any{"type": "boolean", "description": "Include model thoughts (default false)"},
				"include_system_prompt": map[string]any{"type": "boolean", "description": "Include truncated system_prompt (default false)"},
				"max_field_chars":       map[string]any{"type": "integer", "description": "Max chars per field (default 1500, max 6000)"},
			},
			"required": []string{"trace_id"},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		return toolReadAgentTrace(ctx, eng, args)
	})

	// list_job_runs
	reg.Register(llm.ToolDef{
		Name:        "list_job_runs",
		Description: "List job execution history and per-job summary counts from core.db.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id":       map[string]any{"type": "string", "description": "Filter by job_id"},
				"trigger_type": map[string]any{"type": "string", "description": "'schedule'|'once'|'event'|'manual'|'next_run'"},
				"failed_only":  map[string]any{"type": "boolean", "description": "Only failed runs (exit_code != 0)"},
				"notified":     map[string]any{"type": "boolean", "description": "Filter by notification sent"},
				"since":        map[string]any{"type": "string", "description": "Lower bound (RFC3339, YYYY-MM-DD[ HH:MM], or relative like '24h','7d')"},
				"until":        map[string]any{"type": "string", "description": "Upper bound (same format as since)"},
				"before_id":    map[string]any{"type": "integer", "description": "Pagination cursor: id < before_id"},
				"limit":        map[string]any{"type": "integer", "description": "Max results (default 30, max 100)"},
			},
		},
	}, func(ctx context.Context, args map[string]any) (map[string]any, error) {
		return toolListJobRuns(ctx, eng, args)
	})
}

func toolListAgentTraces(ctx context.Context, eng *Engine, args map[string]any) (map[string]any, error) {
	if eng == nil || eng.DB() == nil {
		return nil, errors.New("core db is not configured")
	}

	mode := strings.ToLower(strings.TrimSpace(stringArg(args, "mode")))
	if mode != "" {
		switch mode {
		case "chat", "ambient_chat", "auto_job", "llm_wrap":
		default:
			return nil, fmt.Errorf("invalid mode %q (must be chat, ambient_chat, auto_job, or llm_wrap)", mode)
		}
	}

	finalAction := strings.ToLower(strings.TrimSpace(stringArg(args, "final_action")))
	if finalAction != "" {
		switch finalAction {
		case "reply", "react", "silent", "error":
		default:
			return nil, fmt.Errorf("invalid final_action %q (must be reply, react, silent, or error)", finalAction)
		}
	}

	errorsOnly, err := optionalBoolArg(args, "errors_only")
	if err != nil {
		return nil, err
	}
	minToolCalls := intArg(args, "min_tool_calls")
	minDurationMS := int64(intArg(args, "min_duration_ms"))
	beforeID := int64(intArg(args, "before_id"))
	limit := intArg(args, "limit")
	if minToolCalls < 0 || minDurationMS < 0 || beforeID < 0 || limit < 0 {
		return nil, errors.New("numeric filter arguments must be non-negative")
	}

	now := eng.now()
	sinceRaw := strings.TrimSpace(stringArg(args, "since"))
	untilRaw := strings.TrimSpace(stringArg(args, "until"))
	sincePtr, err := ParseTimeBound(sinceRaw, now, eng.loc, false)
	if err != nil {
		return nil, fmt.Errorf("invalid since %q: %w", sinceRaw, err)
	}
	untilPtr, err := ParseTimeBound(untilRaw, now, eng.loc, true)
	if err != nil {
		return nil, fmt.Errorf("invalid until %q: %w", untilRaw, err)
	}
	if sincePtr != nil && untilPtr != nil && sincePtr.After(*untilPtr) {
		return nil, errors.New("since must not be after until")
	}

	res, err := eng.DB().SearchAgentTraces(ctx, db.AgentTraceSearchFilter{
		Mode:          mode,
		JobID:         strings.TrimSpace(stringArg(args, "job_id")),
		FinalAction:   finalAction,
		ErrorsOnly:    errorsOnly != nil && *errorsOnly,
		MinToolCalls:  minToolCalls,
		MinDurationMS: minDurationMS,
		Since:         sincePtr,
		Until:         untilPtr,
		BeforeID:      beforeID,
		Limit:         limit,
	})
	if err != nil {
		return nil, err
	}

	items := make([]map[string]any, 0, len(res.Traces))
	var (
		errorCount          int
		toolErrorTraceCount int
		totalTokens         int
		cachedTokens        int
		totalDurationMS     int64
	)

	for _, tr := range res.Traces {
		toolsUsed, stepErrCount := summarizeTraceSteps(tr.StepsJSON)
		if tr.FinalAction == "error" || (tr.ErrorText != nil && strings.TrimSpace(*tr.ErrorText) != "") {
			errorCount++
		}
		if stepErrCount > 0 {
			toolErrorTraceCount++
		}
		totalTokens += tr.TotalTokens
		cachedTokens += tr.CachedTokens
		totalDurationMS += tr.DurationMS

		entry := map[string]any{
			"id":                 tr.ID,
			"created_at":         tr.CreatedAt.In(eng.loc).Format(time.RFC3339),
			"mode":               tr.Mode,
			"model":              tr.Model,
			"llm_calls":          tr.LLMCalls,
			"tool_calls":         tr.ToolCalls,
			"tool_error_count":   stepErrCount,
			"final_action":       tr.FinalAction,
			"duration_ms":        tr.DurationMS,
			"prompt_tokens":      tr.PromptTokens,
			"output_tokens":      tr.OutputTokens,
			"thought_tokens":     tr.ThoughtTokens,
			"cached_tokens":      tr.CachedTokens,
			"total_tokens":       tr.TotalTokens,
			"user_input_preview": truncateRunes(strings.TrimSpace(tr.UserInput), maxTracePreviewRunes),
		}
		if tr.JobID != nil && *tr.JobID != "" {
			entry["job_id"] = *tr.JobID
		}
		if tr.TriggerMessageID != nil {
			entry["trigger_message_id"] = *tr.TriggerMessageID
		}
		if len(toolsUsed) > 0 {
			entry["tools_used"] = toolsUsed
		}
		if ft := strings.TrimSpace(tr.FinalText); ft != "" {
			entry["final_text_preview"] = truncateRunes(ft, maxTracePreviewRunes)
		}
		if tr.ErrorText != nil && strings.TrimSpace(*tr.ErrorText) != "" {
			entry["error_text"] = truncateRunes(*tr.ErrorText, maxJobRunErrorSummaryRunes)
		}
		items = append(items, entry)
	}

	var avgDurationMS int64
	if len(res.Traces) > 0 {
		avgDurationMS = totalDurationMS / int64(len(res.Traces))
	}

	out := map[string]any{
		"traces":   items,
		"count":    len(items),
		"has_more": res.HasMore,
		"summary": map[string]any{
			"returned_count":         len(items),
			"error_count":            errorCount,
			"tool_error_trace_count": toolErrorTraceCount,
			"total_tokens":           totalTokens,
			"cached_tokens":          cachedTokens,
			"avg_duration_ms":        avgDurationMS,
		},
	}
	if len(res.Traces) > 0 {
		out["newest_id"] = res.Traces[0].ID
		out["oldest_id"] = res.Traces[len(res.Traces)-1].ID
	}
	if eng.Config() != nil && !eng.Config().AgentTrace.Enabled {
		out["trace_recording_enabled"] = false
	}
	return redactToolOutput(eng, out), nil
}

func toolReadAgentTrace(ctx context.Context, eng *Engine, args map[string]any) (map[string]any, error) {
	if eng == nil || eng.DB() == nil {
		return nil, errors.New("core db is not configured")
	}

	traceID := int64(intArg(args, "trace_id"))
	if traceID <= 0 {
		return nil, errors.New("trace_id must be a positive integer")
	}
	includeThoughts, err := optionalBoolArg(args, "include_thoughts")
	if err != nil {
		return nil, err
	}
	includeSysPrompt, err := optionalBoolArg(args, "include_system_prompt")
	if err != nil {
		return nil, err
	}
	maxChars := intArg(args, "max_field_chars")
	if maxChars < 0 {
		return nil, errors.New("max_field_chars must be non-negative")
	}
	if maxChars == 0 {
		maxChars = defaultReadTraceFieldChars
	}
	if maxChars > maxReadTraceFieldChars {
		maxChars = maxReadTraceFieldChars
	}

	tr, err := eng.DB().GetAgentTrace(ctx, traceID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("agent trace %d not found", traceID)
		}
		return nil, err
	}

	showThoughts := includeThoughts != nil && *includeThoughts
	stepsOut := formatTraceStepsForTool(tr.StepsJSON, showThoughts, maxChars)

	out := map[string]any{
		"id":             tr.ID,
		"created_at":     tr.CreatedAt.In(eng.loc).Format(time.RFC3339),
		"mode":           tr.Mode,
		"model":          tr.Model,
		"llm_calls":      tr.LLMCalls,
		"tool_calls":     tr.ToolCalls,
		"final_action":   tr.FinalAction,
		"final_text":     truncateRunes(tr.FinalText, maxChars),
		"user_input":     truncateRunes(tr.UserInput, maxChars),
		"duration_ms":    tr.DurationMS,
		"prompt_tokens":  tr.PromptTokens,
		"output_tokens":  tr.OutputTokens,
		"thought_tokens": tr.ThoughtTokens,
		"cached_tokens":  tr.CachedTokens,
		"total_tokens":   tr.TotalTokens,
		"steps":          stepsOut,
	}
	if tr.JobID != nil && *tr.JobID != "" {
		out["job_id"] = *tr.JobID
	}
	if tr.TriggerMessageID != nil {
		out["trigger_message_id"] = *tr.TriggerMessageID
	}
	if tr.ErrorText != nil && strings.TrimSpace(*tr.ErrorText) != "" {
		out["error_text"] = truncateRunes(*tr.ErrorText, maxChars)
	}
	if includeSysPrompt != nil && *includeSysPrompt {
		out["system_prompt"] = truncateRunes(tr.SystemPrompt, maxReadTraceSysPromptChars)
	}
	return redactToolOutput(eng, out), nil
}

func toolListJobRuns(ctx context.Context, eng *Engine, args map[string]any) (map[string]any, error) {
	if eng == nil || eng.DB() == nil {
		return nil, errors.New("core db is not configured")
	}

	triggerType := strings.ToLower(strings.TrimSpace(stringArg(args, "trigger_type")))
	if triggerType != "" {
		switch triggerType {
		case "schedule", "once", "event", "manual", "next_run":
		default:
			return nil, fmt.Errorf("invalid trigger_type %q (must be schedule, once, event, manual, or next_run)", triggerType)
		}
	}

	failedOnly, err := optionalBoolArg(args, "failed_only")
	if err != nil {
		return nil, err
	}
	notifiedFilter, err := optionalBoolArg(args, "notified")
	if err != nil {
		return nil, err
	}
	beforeID := int64(intArg(args, "before_id"))
	limit := intArg(args, "limit")
	if beforeID < 0 || limit < 0 {
		return nil, errors.New("before_id and limit must be non-negative")
	}

	now := eng.now()
	sinceRaw := strings.TrimSpace(stringArg(args, "since"))
	untilRaw := strings.TrimSpace(stringArg(args, "until"))
	sincePtr, err := ParseTimeBound(sinceRaw, now, eng.loc, false)
	if err != nil {
		return nil, fmt.Errorf("invalid since %q: %w", sinceRaw, err)
	}
	untilPtr, err := ParseTimeBound(untilRaw, now, eng.loc, true)
	if err != nil {
		return nil, fmt.Errorf("invalid until %q: %w", untilRaw, err)
	}
	if sincePtr != nil && untilPtr != nil && sincePtr.After(*untilPtr) {
		return nil, errors.New("since must not be after until")
	}

	res, err := eng.DB().SearchJobRuns(ctx, db.JobRunSearchFilter{
		JobID:       strings.TrimSpace(stringArg(args, "job_id")),
		TriggerType: triggerType,
		FailedOnly:  failedOnly != nil && *failedOnly,
		Notified:    notifiedFilter,
		Since:       sincePtr,
		Until:       untilPtr,
		BeforeID:    beforeID,
		Limit:       limit,
	})
	if err != nil {
		return nil, err
	}

	items := make([]map[string]any, 0, len(res.Runs))
	type jobStats struct {
		runs     int
		failures int
		notified int
	}
	statsByJob := make(map[string]*jobStats)
	failedCount := 0
	notifiedCount := 0

	for _, r := range res.Runs {
		st, ok := statsByJob[r.JobID]
		if !ok {
			st = &jobStats{}
			statsByJob[r.JobID] = st
		}
		st.runs++
		if r.ExitCode != 0 {
			failedCount++
			st.failures++
		}
		if r.Notified {
			notifiedCount++
			st.notified++
		}

		entry := map[string]any{
			"id":           r.ID,
			"job_id":       r.JobID,
			"trigger_type": r.TriggerType,
			"exit_code":    r.ExitCode,
			"notified":     r.Notified,
			"duration_ms":  r.DurationMS,
			"ran_at":       r.RanAt.In(eng.loc).Format(time.RFC3339),
		}
		if r.Priority != nil && *r.Priority != "" {
			entry["priority"] = *r.Priority
		}
		if r.ErrorSummary != nil && strings.TrimSpace(*r.ErrorSummary) != "" {
			entry["error_summary"] = truncateRunes(*r.ErrorSummary, maxJobRunErrorSummaryRunes)
		}
		items = append(items, entry)
	}

	byJob := make(map[string]any, len(statsByJob))
	for jobID, st := range statsByJob {
		byJob[jobID] = map[string]any{
			"runs":     st.runs,
			"failures": st.failures,
			"notified": st.notified,
		}
	}

	out := map[string]any{
		"runs":     items,
		"count":    len(items),
		"has_more": res.HasMore,
		"summary": map[string]any{
			"returned_count": len(items),
			"failed_count":   failedCount,
			"notified_count": notifiedCount,
			"by_job":         byJob,
		},
	}
	if len(res.Runs) > 0 {
		out["newest_id"] = res.Runs[0].ID
		out["oldest_id"] = res.Runs[len(res.Runs)-1].ID
	}
	return redactToolOutput(eng, out), nil
}

func summarizeTraceSteps(stepsJSON string) ([]string, int) {
	if strings.TrimSpace(stepsJSON) == "" || strings.TrimSpace(stepsJSON) == "[]" {
		return nil, 0
	}
	var steps []TraceStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return nil, 0
	}
	seen := make(map[string]struct{})
	var toolsUsed []string
	errCount := 0
	for _, s := range steps {
		if strings.TrimSpace(s.Error) != "" {
			errCount++
		}
		for _, tc := range s.ToolCalls {
			if tc.Name == "" {
				continue
			}
			if _, ok := seen[tc.Name]; !ok {
				seen[tc.Name] = struct{}{}
				toolsUsed = append(toolsUsed, tc.Name)
			}
		}
		for _, tr := range s.ToolResults {
			if tr.Rejected || strings.TrimSpace(tr.Error) != "" {
				errCount++
			}
			for _, sc := range tr.SubLLMCalls {
				if strings.TrimSpace(sc.Error) != "" {
					errCount++
				}
			}
		}
	}
	return toolsUsed, errCount
}

func formatTraceStepsForTool(stepsJSON string, includeThoughts bool, maxChars int) []map[string]any {
	if strings.TrimSpace(stepsJSON) == "" || strings.TrimSpace(stepsJSON) == "[]" {
		return []map[string]any{}
	}
	var steps []TraceStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return []map[string]any{
			{"parse_error": err.Error(), "raw_preview": truncateRunes(stepsJSON, maxChars)},
		}
	}
	out := make([]map[string]any, 0, len(steps))
	for _, s := range steps {
		entry := map[string]any{
			"step":        s.Step,
			"duration_ms": s.DurationMS,
		}
		if s.Profile != "" {
			entry["profile"] = s.Profile
		}
		if s.Model != "" {
			entry["model"] = s.Model
		}
		if s.FinalSynth {
			entry["final_synth"] = true
		}
		if s.Usage != nil {
			entry["usage"] = s.Usage
		}
		if includeThoughts && strings.TrimSpace(s.Thoughts) != "" {
			entry["thoughts"] = truncateRunes(s.Thoughts, maxChars)
		}
		if strings.TrimSpace(s.ModelText) != "" {
			entry["model_text"] = truncateRunes(s.ModelText, maxChars)
		}
		if strings.TrimSpace(s.Error) != "" {
			entry["error"] = truncateRunes(s.Error, maxChars)
		}
		if len(s.ToolCalls) > 0 {
			calls := make([]map[string]any, 0, len(s.ToolCalls))
			for _, tc := range s.ToolCalls {
				c := map[string]any{"name": tc.Name}
				if tc.Args != nil {
					c["args"] = truncateTraceValue(tc.Args, maxChars)
				}
				calls = append(calls, c)
			}
			entry["tool_calls"] = calls
		}
		if len(s.ToolResults) > 0 {
			results := make([]map[string]any, 0, len(s.ToolResults))
			for _, tr := range s.ToolResults {
				r := map[string]any{
					"name":        tr.Name,
					"duration_ms": tr.DurationMS,
				}
				if tr.Rejected {
					r["rejected"] = true
				}
				if strings.TrimSpace(tr.Error) != "" {
					r["error"] = truncateRunes(tr.Error, maxChars)
				}
				if tr.Result != nil {
					r["result"] = truncateTraceValue(tr.Result, maxChars)
				}
				if len(tr.SubLLMCalls) > 0 {
					subCalls := make([]map[string]any, 0, len(tr.SubLLMCalls))
					for _, sc := range tr.SubLLMCalls {
						entry := map[string]any{}
						if sc.Profile != "" {
							entry["profile"] = sc.Profile
						}
						if sc.Model != "" {
							entry["model"] = sc.Model
						}
						if sc.DurationMS > 0 {
							entry["duration_ms"] = sc.DurationMS
						}
						if sc.Usage != nil {
							entry["usage"] = sc.Usage
						}
						if strings.TrimSpace(sc.Error) != "" {
							entry["error"] = truncateRunes(sc.Error, maxChars)
						}
						subCalls = append(subCalls, entry)
					}
					r["sub_llm_calls"] = subCalls
				}
				results = append(results, r)
			}
			entry["tool_results"] = results
		}
		out = append(out, entry)
	}
	return out
}

func optionalBoolArg(args map[string]any, key string) (*bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, nil
	}
	b, ok := raw.(bool)
	if !ok {
		return nil, fmt.Errorf("%s must be a boolean", key)
	}
	return &b, nil
}
