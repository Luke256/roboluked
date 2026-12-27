package dashboard

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/core"
	"roboluked/internal/db"
)

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.engine.Now()
	loc := s.loc()

	window := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("window")))
	var (
		since      time.Time
		bucketStep time.Duration
		bucketFmt  string
		numBuckets int
	)
	localNow := now.In(loc)
	switch window {
	case "7d":
		window = "7d"
		numBuckets = 7
		bucketStep = 24 * time.Hour
		bucketFmt = "01/02"
		dayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
		since = dayStart.AddDate(0, 0, -(numBuckets - 1)).UTC()
	case "30d":
		window = "30d"
		numBuckets = 30
		bucketStep = 24 * time.Hour
		bucketFmt = "01/02"
		dayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
		since = dayStart.AddDate(0, 0, -(numBuckets - 1)).UTC()
	default:
		window = "24h"
		numBuckets = 24
		bucketStep = time.Hour
		bucketFmt = "15:00"
		hourStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), localNow.Hour(), 0, 0, 0, loc)
		since = hourStart.Add(-time.Duration(numBuckets-1) * time.Hour).UTC()
	}

	// Build time-series buckets.
	type timeBucket struct {
		Label         string `json:"label"`
		Start         string `json:"start"`
		Traces        int    `json:"traces"`
		TraceErrors   int    `json:"trace_errors"`
		LLMCalls      int    `json:"llm_calls"`
		TotalTokens   int    `json:"total_tokens"`
		CachedTokens  int    `json:"cached_tokens"`
		JobRuns       int    `json:"job_runs"`
		JobRunErrors  int    `json:"job_run_errors"`
	}
	buckets := make([]timeBucket, numBuckets)
	sinceLocal := since.In(loc)
	for i := 0; i < numBuckets; i++ {
		bt := sinceLocal.Add(time.Duration(i) * bucketStep)
		buckets[i] = timeBucket{
			Label: bt.Format(bucketFmt),
			Start: bt.Format(time.RFC3339),
		}
	}
	bucketIndex := func(t time.Time) int {
		diff := t.In(loc).Sub(sinceLocal)
		if diff < 0 {
			return -1
		}
		idx := int(diff / bucketStep)
		if idx >= numBuckets {
			return numBuckets - 1
		}
		return idx
	}

	// Aggregate agent_traces metrics.
	type modeBreakdown struct {
		Mode        string `json:"mode"`
		Traces      int    `json:"traces"`
		Errors      int    `json:"errors"`
		LLMCalls    int    `json:"llm_calls"`
		ToolCalls   int    `json:"tool_calls"`
		TotalTokens int    `json:"total_tokens"`
	}
	type modelBreakdown struct {
		Model       string `json:"model"`
		Traces      int    `json:"traces"`
		LLMCalls    int    `json:"llm_calls"`
		TotalTokens int    `json:"total_tokens"`
	}

	var (
		totalTraces      int
		traceErrors      int
		toolErrorTraces  int
		totalLLMCalls    int
		totalToolCalls   int
		promptTokens     int
		outputTokens     int
		thoughtTokens    int
		cachedTokens     int
		totalTokens      int
		totalDurationMS  int64
		todayTraceCalls  int
		todayTraceTokens int
	)
	modeMap := make(map[string]*modeBreakdown)
	modelMap := make(map[string]*modelBreakdown)
	todayStartUTC := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc).UTC()

	if s.engine.DB() != nil {
		metrics, err := s.engine.DB().ListAgentTraceMetricsSince(ctx, since)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, m := range metrics {
			totalTraces++
			if m.HasError {
				traceErrors++
			}
			if m.HasToolError {
				toolErrorTraces++
			}
			totalLLMCalls += m.LLMCalls
			totalToolCalls += m.ToolCalls
			promptTokens += m.PromptTokens
			outputTokens += m.OutputTokens
			thoughtTokens += m.ThoughtTokens
			cachedTokens += m.CachedTokens
			totalTokens += m.TotalTokens
			totalDurationMS += m.DurationMS
			if !m.CreatedAt.Before(todayStartUTC) {
				todayTraceCalls += m.LLMCalls
				todayTraceTokens += m.TotalTokens
			}

			mb, ok := modeMap[m.Mode]
			if !ok {
				mb = &modeBreakdown{Mode: m.Mode}
				modeMap[m.Mode] = mb
			}
			mb.Traces++
			if m.HasError {
				mb.Errors++
			}
			mb.LLMCalls += m.LLMCalls
			mb.ToolCalls += m.ToolCalls
			mb.TotalTokens += m.TotalTokens

			modelKey := strings.TrimSpace(m.Model)
			if modelKey == "" {
				modelKey = "(unknown)"
			}
			modB, ok := modelMap[modelKey]
			if !ok {
				modB = &modelBreakdown{Model: modelKey}
				modelMap[modelKey] = modB
			}
			modB.Traces++
			modB.LLMCalls += m.LLMCalls
			modB.TotalTokens += m.TotalTokens

			if idx := bucketIndex(m.CreatedAt); idx >= 0 {
				buckets[idx].Traces++
				if m.HasError {
					buckets[idx].TraceErrors++
				}
				buckets[idx].LLMCalls += m.LLMCalls
				buckets[idx].TotalTokens += m.TotalTokens
				buckets[idx].CachedTokens += m.CachedTokens
			}
		}
	}

	var (
		totalJobRuns    int
		failedJobRuns   int
		notifiedJobRuns int
	)
	if s.engine.DB() != nil {
		runs, err := s.engine.DB().ListJobRunsSince(ctx, since)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, jr := range runs {
			totalJobRuns++
			if jr.ExitCode != 0 {
				failedJobRuns++
			}
			if jr.Notified {
				notifiedJobRuns++
			}
			if idx := bucketIndex(jr.RanAt); idx >= 0 {
				buckets[idx].JobRuns++
				if jr.ExitCode != 0 {
					buckets[idx].JobRunErrors++
				}
			}
		}
	}

	// Sort breakdowns.
	modes := make([]modeBreakdown, 0, len(modeMap))
	for _, v := range modeMap {
		modes = append(modes, *v)
	}
	sort.Slice(modes, func(i, j int) bool {
		if modes[i].Traces != modes[j].Traces {
			return modes[i].Traces > modes[j].Traces
		}
		return modes[i].Mode < modes[j].Mode
	})

	models := make([]modelBreakdown, 0, len(modelMap))
	for _, v := range modelMap {
		models = append(models, *v)
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Traces != models[j].Traces {
			return models[i].Traces > models[j].Traces
		}
		return models[i].Model < models[j].Model
	})

	// Jobs & Tools counts.
	jobCounts := map[string]int{
		"total":    0,
		"active":   0,
		"paused":   0,
		"broken":   0,
		"draft":    0,
		"archived": 0,
	}
	if s.engine.Jobs() != nil {
		if jobs, err := s.engine.Jobs().ListJobs(); err == nil {
			jobCounts["total"] += len(jobs)
			for _, j := range jobs {
				jobCounts[string(j.Status)]++
			}
		}
		if draftJobs, err := s.engine.DraftOnlyJobs(); err == nil {
			jobCounts["total"] += len(draftJobs)
			for _, j := range draftJobs {
				jobCounts[string(j.Status)]++
			}
		}
	}

	toolCounts := map[string]int{
		"total":    0,
		"active":   0,
		"disabled": 0,
		"draft":    0,
	}
	if s.engine.CustomTools() != nil {
		if tools, err := s.engine.CustomTools().ListTools(); err == nil {
			toolCounts["total"] += len(tools)
			for _, t := range tools {
				toolCounts[string(t.Status)]++
			}
		}
		if draftTools, err := s.engine.DraftOnlyTools(); err == nil {
			toolCounts["total"] += len(draftTools)
			for _, t := range draftTools {
				toolCounts[string(t.Status)]++
			}
		}
	}

	storeCount := 0
	if s.engine.Stores() != nil {
		if stores, err := s.engine.Stores().ListStores(ctx); err == nil {
			storeCount = len(stores)
		}
	}

	pendingApprovals := 0
	pendingReminders := 0
	activeMemories := 0
	var recentTraces []map[string]any
	var recentErrors []map[string]any
	if s.engine.DB() != nil {
		if list, err := s.engine.DB().ListPendingApprovals(ctx); err == nil {
			pendingApprovals = len(list)
		}
		if list, err := s.engine.DB().ListPendingReminders(ctx); err == nil {
			pendingReminders = len(list)
		}
		if list, err := s.engine.DB().ListActiveMemories(ctx, now.UTC()); err == nil {
			activeMemories = len(list)
		}
		if res, err := s.engine.DB().SearchAgentTraces(ctx, db.AgentTraceSearchFilter{Limit: 8}); err == nil {
			recentTraces = make([]map[string]any, 0, len(res.Traces))
			for _, tr := range res.Traces {
				recentTraces = append(recentTraces, s.formatTraceSummary(tr))
			}
		}
		if errRes, err := s.engine.DB().SearchAgentTraces(ctx, db.AgentTraceSearchFilter{ErrorsOnly: true, Limit: 5}); err == nil {
			for _, tr := range errRes.Traces {
				errMsg := ""
				if tr.ErrorText != nil {
					errMsg = *tr.ErrorText
				}
				recentErrors = append(recentErrors, map[string]any{
					"kind":       "agent_trace",
					"id":         tr.ID,
					"label":      tr.Mode,
					"model":      tr.Model,
					"job_id":     tr.JobID,
					"summary":    s.engine.RedactString(truncateRunes(strings.TrimSpace(errMsg+" "+tr.UserInput), 160)),
					"created_at": s.formatTime(tr.CreatedAt),
				})
			}
		}
		if jrRes, err := s.engine.DB().SearchJobRuns(ctx, db.JobRunSearchFilter{FailedOnly: true, Limit: 5}); err == nil {
			for _, jr := range jrRes.Runs {
				summary := ""
				if jr.ErrorSummary != nil {
					summary = *jr.ErrorSummary
				}
				recentErrors = append(recentErrors, map[string]any{
					"kind":       "job_run",
					"id":         jr.ID,
					"label":      jr.JobID,
					"exit_code":  jr.ExitCode,
					"summary":    s.engine.RedactString(truncateRunes(strings.TrimSpace(summary), 160)),
					"created_at": s.formatTime(jr.RanAt),
				})
			}
		}
		sort.Slice(recentErrors, func(i, j int) bool {
			return recentErrors[i]["created_at"].(string) > recentErrors[j]["created_at"].(string)
		})
		if len(recentErrors) > 8 {
			recentErrors = recentErrors[:8]
		}
	}

	var dispStatus *core.DispatcherStatus
	if s.engine.Dispatcher() != nil {
		if st, err := s.engine.Dispatcher().Status(ctx); err == nil {
			dispStatus = &st
		}
	}

	var avgDurationMS int64
	if totalTraces > 0 {
		avgDurationMS = totalDurationMS / int64(totalTraces)
	}
	cacheHitRate := 0.0
	if promptTokens > 0 {
		cacheHitRate = float64(cachedTokens) / float64(promptTokens)
	}

	cfg := s.engine.Config()
	agentEnabled := s.engine.Agent() != nil

	uptimeSec := int64(now.Sub(s.engine.StartedAt()).Seconds())
	if uptimeSec < 0 {
		uptimeSec = 0
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"window":      window,
		"now":         s.formatTime(now),
		"timezone":    loc.String(),
		"started_at":  s.formatTime(s.engine.StartedAt()),
		"uptime_sec":  uptimeSec,
		"running_jobs": s.engine.RunningJobIDs(),
		"llm": map[string]any{
			"agent_enabled":      agentEnabled,
			"today_trace_calls":  todayTraceCalls,
			"today_trace_tokens": todayTraceTokens,
			"trace_recording":    cfg != nil && cfg.AgentTrace.Enabled,
		},
		"traces_summary": map[string]any{
			"total":             totalTraces,
			"errors":            traceErrors,
			"tool_error_traces": toolErrorTraces,
			"llm_calls":         totalLLMCalls,
			"tool_calls":        totalToolCalls,
			"prompt_tokens":     promptTokens,
			"output_tokens":     outputTokens,
			"thought_tokens":    thoughtTokens,
			"cached_tokens":     cachedTokens,
			"total_tokens":      totalTokens,
			"cache_hit_rate":    cacheHitRate,
			"avg_duration_ms":   avgDurationMS,
			"by_mode":           modes,
			"by_model":          models,
		},
		"job_runs_summary": map[string]any{
			"total":    totalJobRuns,
			"failed":   failedJobRuns,
			"notified": notifiedJobRuns,
		},
		"counts": map[string]any{
			"jobs":              jobCounts,
			"tools":             toolCounts,
			"stores":            storeCount,
			"pending_approvals": pendingApprovals,
			"pending_reminders": pendingReminders,
			"active_memories":   activeMemories,
		},
		"dispatcher":    dispStatus,
		"buckets":       buckets,
		"recent_traces": recentTraces,
		"recent_errors": recentErrors,
	})
}

func (s *Server) handleConfig(w http.ResponseWriter, _ *http.Request) {
	cfg := s.engine.Config()
	if cfg == nil {
		writeError(w, http.StatusInternalServerError, "config is not available")
		return
	}
	secretKeys, _ := config.ListJobSecretKeys(cfg.Paths.JobSecretsFile)

	channels := make([]map[string]any, 0, len(cfg.Channels))
	chNames := make([]string, 0, len(cfg.Channels))
	for name := range cfg.Channels {
		chNames = append(chNames, name)
	}
	sort.Strings(chNames)
	for _, name := range chNames {
		ch := cfg.Channels[name]
		targets := ch.ResolvedTargets()
		tOut := make([]map[string]any, 0, len(targets))
		for _, t := range targets {
			tOut = append(tOut, map[string]any{
				"frontend":   t.Frontend,
				"channel_id": t.ChannelID,
			})
		}
		channels = append(channels, map[string]any{
			"name":           name,
			"description":    ch.Description,
			"targets":        tOut,
			"listen":         ch.Listen,
			"always_respond": ch.AlwaysRespond,
		})
	}

	models := make([]map[string]any, 0, len(cfg.LLM.Models))
	modelNames := make([]string, 0, len(cfg.LLM.Models))
	for k := range cfg.LLM.Models {
		modelNames = append(modelNames, k)
	}
	sort.Strings(modelNames)
	for _, k := range modelNames {
		mc := cfg.LLM.Models[k]
		entry := map[string]any{
			"profile":  k,
			"provider": mc.Provider,
			"model":    mc.Model,
		}
		if tier := strings.TrimSpace(mc.ServiceTier); tier != "" {
			entry["service_tier"] = tier
		}
		if fb := strings.TrimSpace(mc.Fallback); fb != "" {
			entry["fallback"] = fb
		}
		models = append(models, entry)
	}

	routes := map[string]string{
		"chat":         cfg.LLM.RouteProfile("chat"),
		"ambient_chat": cfg.LLM.RouteProfile("ambient_chat"),
		"auto_job":     cfg.LLM.RouteProfile("auto_job"),
		"llm_wrap":     cfg.LLM.RouteProfile("llm_wrap"),
		"search":       cfg.LLM.RouteProfile("search"),
		"escalate":     cfg.LLM.RouteProfile("escalate"),
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"timezone": cfg.Timezone,
		"paths": map[string]any{
			"data_dir":     cfg.Paths.DataDir,
			"jobs_dir":     cfg.Paths.JobsDir,
			"tools_dir":    cfg.ToolsDir(),
			"stores_dir":   cfg.StoresDir(),
			"uv_cache_dir": cfg.Paths.UVCacheDir,
		},
		"llm": map[string]any{
			"agent_max_steps_chat":  cfg.LLM.AgentMaxStepsChat,
			"agent_max_steps_auto":  cfg.LLM.AgentMaxStepsAuto,
			"auto_job_retry_delays": cfg.LLM.AutoJobRetryDelays,
			"models":                models,
			"routes":                routes,
		},
		"bot": map[string]any{
			"names":                        cfg.Bot.Names,
			"history_limit":                cfg.Bot.HistoryLimit,
			"cross_frontend_history_limit": cfg.Bot.CrossFrontendHistoryLimit,
			"history_max_age_hours":        cfg.Bot.HistoryMaxAgeHours,
		},
		"channels":        channels,
		"event_endpoints": s.engine.EventEndpoints(),
		"dispatcher": map[string]any{
			"quiet_hours": map[string]any{
				"enabled": cfg.Dispatcher.QuietHours.Enabled,
				"start":   cfg.Dispatcher.QuietHours.Start,
				"end":     cfg.Dispatcher.QuietHours.End,
			},
			"casual_cooldown_minutes": cfg.Dispatcher.CasualCooldownMinutes,
			"casual_daily_limit":      cfg.Dispatcher.CasualDailyLimit,
			"default_channel":         cfg.Dispatcher.DefaultChannel,
			"approval_channel":        cfg.Dispatcher.ApprovalChannel,
			"system_log_channel":      cfg.Dispatcher.SystemLogChannel,
			"urgent_channel":          cfg.Dispatcher.UrgentChannel,
		},
		"frontends": map[string]any{
			"discord": map[string]any{
				"enabled":            cfg.Discord.Enabled,
				"allowed_user_count": len(cfg.Discord.AllowedUserIDs),
			},
			"traq": map[string]any{
				"enabled":           cfg.TraQ.Enabled,
				"origin":            cfg.TraQ.Origin,
				"llm_trigger_words": cfg.TraQ.LLMTriggerWords,
				"markov_enabled":    cfg.TraQ.Markov.Enabled,
			},
			"webhook": map[string]any{
				"enabled":                cfg.Webhook.Enabled,
				"listen_addr":            cfg.Webhook.ListenAddr,
				"event_debounce_seconds": cfg.Webhook.EventDebounceSeconds,
			},
			"dashboard": map[string]any{
				"enabled":     cfg.Dashboard.Enabled,
				"listen_addr": cfg.Dashboard.ListenAddr,
				"static_dir":  cfg.Dashboard.StaticDir,
			},
		},
		"runner": map[string]any{
			"default_timeout_seconds": cfg.Runner.DefaultTimeoutSeconds,
			"max_output_bytes":        cfg.Runner.MaxOutputBytes,
			"min_next_run_seconds":    cfg.Runner.MinNextRunSeconds,
			"fallback_retry_minutes":  cfg.Runner.FallbackRetryMinutes,
			"max_event_depth":         cfg.Runner.MaxEventDepth,
		},
		"agent_trace": map[string]any{
			"enabled":         cfg.AgentTrace.Enabled,
			"max_records":     cfg.AgentTrace.MaxRecords,
			"retention_days":  cfg.AgentTrace.RetentionDays,
			"max_field_chars": cfg.AgentTrace.MaxFieldChars,
		},
		"job_secret_keys": secretKeys,
	})
}

func (s *Server) handleListTraces(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	q := r.URL.Query()
	errorsOnly, err := parseBoolQuery(r, "errors_only")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	minToolCalls, err := parseIntQuery(r, "min_tool_calls", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	minDurationMS, err := parseInt64Query(r, "min_duration_ms", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	beforeID, err := parseInt64Query(r, "before_id", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, err := parseIntQuery(r, "limit", 30)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := s.engine.Now()
	since, err := parseTimeBound(q.Get("since"), now, s.loc(), false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	until, err := parseTimeBound(q.Get("until"), now, s.loc(), true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	res, err := s.engine.DB().SearchAgentTraces(r.Context(), db.AgentTraceSearchFilter{
		Mode:          strings.TrimSpace(q.Get("mode")),
		JobID:         strings.TrimSpace(q.Get("job_id")),
		Model:         strings.TrimSpace(q.Get("model")),
		Query:         strings.TrimSpace(q.Get("q")),
		FinalAction:   strings.TrimSpace(q.Get("final_action")),
		ErrorsOnly:    errorsOnly != nil && *errorsOnly,
		MinToolCalls:  minToolCalls,
		MinDurationMS: minDurationMS,
		Since:         since,
		Until:         until,
		BeforeID:      beforeID,
		Limit:         limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	items := make([]map[string]any, 0, len(res.Traces))
	for _, tr := range res.Traces {
		items = append(items, s.formatTraceSummary(tr))
	}

	resp := map[string]any{
		"traces":   items,
		"count":    len(items),
		"has_more": res.HasMore,
	}
	if len(res.Traces) > 0 {
		resp["oldest_id"] = res.Traces[len(res.Traces)-1].ID
		resp["newest_id"] = res.Traces[0].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetTrace(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid trace id")
		return
	}
	tr, err := s.engine.DB().GetAgentTrace(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "trace not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var parsedSteps []core.TraceStep
	var parseErr string
	if raw := strings.TrimSpace(tr.StepsJSON); raw != "" && raw != "[]" {
		if err := json.Unmarshal([]byte(raw), &parsedSteps); err != nil {
			parseErr = err.Error()
		}
	}
	redactedSteps := s.engine.RedactAny(parsedSteps)

	var triggerMsg map[string]any
	if tr.TriggerMessageID != nil && *tr.TriggerMessageID > 0 {
		if msg, err := s.engine.DB().GetMessage(r.Context(), *tr.TriggerMessageID); err == nil {
			triggerMsg = s.formatMessage(msg, nil)
		}
	}

	var errText *string
	if tr.ErrorText != nil {
		v := s.engine.RedactString(*tr.ErrorText)
		errText = &v
	}

	toolsUsed, toolErrCount := inspectTraceStepsSummary(tr.StepsJSON)

	out := map[string]any{
		"id":                 tr.ID,
		"created_at":         s.formatTime(tr.CreatedAt),
		"mode":               tr.Mode,
		"model":              tr.Model,
		"job_id":             tr.JobID,
		"trigger_message_id": tr.TriggerMessageID,
		"trigger_message":    triggerMsg,
		"llm_calls":          tr.LLMCalls,
		"tool_calls":         tr.ToolCalls,
		"tools_used":         toolsUsed,
		"tool_error_count":   toolErrCount,
		"final_action":       tr.FinalAction,
		"final_text":         s.engine.RedactString(tr.FinalText),
		"error_text":         errText,
		"user_input":         s.engine.RedactString(tr.UserInput),
		"turn_input":         s.engine.RedactString(tr.TurnInput),
		"system_prompt":      s.engine.RedactString(tr.SystemPrompt),
		"prompt_tokens":      tr.PromptTokens,
		"output_tokens":      tr.OutputTokens,
		"thought_tokens":     tr.ThoughtTokens,
		"cached_tokens":      tr.CachedTokens,
		"total_tokens":       tr.TotalTokens,
		"duration_ms":        tr.DurationMS,
		"steps":              redactedSteps,
	}
	if parseErr != "" {
		out["steps_parse_error"] = parseErr
		out["steps_raw"] = s.engine.RedactString(tr.StepsJSON)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) formatTraceSummary(tr db.AgentTrace) map[string]any {
	toolsUsed, toolErrCount := inspectTraceStepsSummary(tr.StepsJSON)
	escalated := strings.Contains(tr.Model, "->")

	entry := map[string]any{
		"id":                 tr.ID,
		"created_at":         s.formatTime(tr.CreatedAt),
		"mode":               tr.Mode,
		"model":              tr.Model,
		"escalated":          escalated,
		"job_id":             tr.JobID,
		"trigger_message_id": tr.TriggerMessageID,
		"llm_calls":          tr.LLMCalls,
		"tool_calls":         tr.ToolCalls,
		"tools_used":         toolsUsed,
		"tool_error_count":   toolErrCount,
		"final_action":       tr.FinalAction,
		"duration_ms":        tr.DurationMS,
		"prompt_tokens":      tr.PromptTokens,
		"output_tokens":      tr.OutputTokens,
		"thought_tokens":     tr.ThoughtTokens,
		"cached_tokens":      tr.CachedTokens,
		"total_tokens":       tr.TotalTokens,
		"user_input_preview": s.engine.RedactString(truncateRunes(strings.TrimSpace(tr.UserInput), 180)),
		"final_text_preview": s.engine.RedactString(truncateRunes(strings.TrimSpace(tr.FinalText), 180)),
	}
	if tr.ErrorText != nil && strings.TrimSpace(*tr.ErrorText) != "" {
		entry["error_text"] = s.engine.RedactString(truncateRunes(*tr.ErrorText, 240))
	}
	return entry
}

func inspectTraceStepsSummary(stepsJSON string) ([]string, int) {
	if strings.TrimSpace(stepsJSON) == "" || strings.TrimSpace(stepsJSON) == "[]" {
		return []string{}, 0
	}
	var steps []core.TraceStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return []string{}, 0
	}
	seen := make(map[string]struct{})
	toolsUsed := make([]string, 0)
	errCount := 0
	for _, st := range steps {
		if strings.TrimSpace(st.Error) != "" {
			errCount++
		}
		for _, tc := range st.ToolCalls {
			if tc.Name == "" {
				continue
			}
			if _, ok := seen[tc.Name]; !ok {
				seen[tc.Name] = struct{}{}
				toolsUsed = append(toolsUsed, tc.Name)
			}
		}
		for _, tr := range st.ToolResults {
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

func (s *Server) handleTimeline(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	q := r.URL.Query()
	aroundID, err := parseInt64Query(r, "around_id", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	beforeID, err := parseInt64Query(r, "before_id", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	afterID, err := parseInt64Query(r, "after_id", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, err := parseIntQuery(r, "limit", 50)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	source := strings.TrimSpace(q.Get("source"))
	channel := strings.TrimSpace(q.Get("channel"))
	role := strings.TrimSpace(q.Get("role"))
	queryStr := strings.TrimSpace(q.Get("q"))
	now := s.engine.Now()
	since, err := parseTimeBound(q.Get("since"), now, s.loc(), false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	until, err := parseTimeBound(q.Get("until"), now, s.loc(), true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var res db.MessageSearchResult
	if aroundID > 0 {
		res, err = s.engine.DB().ListMessagesAround(r.Context(), db.DefaultSessionID, aroundID, source, channel, limit)
	} else {
		res, err = s.engine.DB().SearchMessages(r.Context(), db.MessageSearchFilter{
			SessionID: db.DefaultSessionID,
			Query:     queryStr,
			Source:    source,
			Channel:   channel,
			Role:      role,
			Since:     since,
			Until:     until,
			BeforeID:  beforeID,
			AfterID:   afterID,
			Limit:     limit,
		})
	}
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Cross-link agent_traces by trigger_message_id so users can jump straight from chat to trace.
	msgIDs := make([]int64, 0, len(res.Messages))
	for _, m := range res.Messages {
		msgIDs = append(msgIDs, m.ID)
	}
	traceMap, _ := s.engine.DB().FindTraceIDsByTriggerMessageIDs(r.Context(), msgIDs)

	// Return newest first unless around_id is requested (chronological around anchor is easier to read).
	items := make([]map[string]any, 0, len(res.Messages))
	if aroundID > 0 {
		for _, m := range res.Messages {
			items = append(items, s.formatMessage(m, traceMap[m.ID]))
		}
	} else {
		for i := len(res.Messages) - 1; i >= 0; i-- {
			m := res.Messages[i]
			items = append(items, s.formatMessage(m, traceMap[m.ID]))
		}
	}

	sources, channels, _ := s.engine.DB().ListMessageFacets(r.Context(), db.DefaultSessionID)

	resp := map[string]any{
		"messages": items,
		"count":    len(items),
		"has_more": res.HasMore,
		"facets": map[string]any{
			"sources":  sources,
			"channels": channels,
		},
	}
	if len(res.Messages) > 0 {
		resp["oldest_id"] = res.Messages[0].ID
		resp["newest_id"] = res.Messages[len(res.Messages)-1].ID
	}
	if aroundID > 0 {
		resp["around_id"] = aroundID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) formatMessage(m db.Message, traceIDs []int64) map[string]any {
	if traceIDs == nil {
		traceIDs = []int64{}
	}
	return map[string]any{
		"id":         m.ID,
		"session_id": m.SessionID,
		"role":       m.Role,
		"source":     m.Source,
		"channel":    m.Channel,
		"job_id":     m.JobID,
		"content":    s.engine.RedactString(m.Content),
		"created_at": s.formatTime(m.CreatedAt),
		"trace_ids":  traceIDs,
	}
}

func (s *Server) handleListJobRuns(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	q := r.URL.Query()
	failedOnly, err := parseBoolQuery(r, "failed_only")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	notified, err := parseBoolQuery(r, "notified")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	beforeID, err := parseInt64Query(r, "before_id", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, err := parseIntQuery(r, "limit", 50)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := s.engine.Now()
	since, err := parseTimeBound(q.Get("since"), now, s.loc(), false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	until, err := parseTimeBound(q.Get("until"), now, s.loc(), true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	res, err := s.engine.DB().SearchJobRuns(r.Context(), db.JobRunSearchFilter{
		JobID:       strings.TrimSpace(q.Get("job_id")),
		TriggerType: strings.TrimSpace(q.Get("trigger_type")),
		FailedOnly:  failedOnly != nil && *failedOnly,
		Notified:    notified,
		Since:       since,
		Until:       until,
		BeforeID:    beforeID,
		Limit:       limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	items := make([]map[string]any, 0, len(res.Runs))
	for _, jr := range res.Runs {
		items = append(items, s.formatJobRun(jr))
	}
	resp := map[string]any{
		"runs":     items,
		"count":    len(items),
		"has_more": res.HasMore,
	}
	if len(res.Runs) > 0 {
		resp["oldest_id"] = res.Runs[len(res.Runs)-1].ID
		resp["newest_id"] = res.Runs[0].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) formatJobRun(jr db.JobRun) map[string]any {
	var errSummary *string
	if jr.ErrorSummary != nil {
		v := s.engine.RedactString(*jr.ErrorSummary)
		errSummary = &v
	}
	return map[string]any{
		"id":            jr.ID,
		"job_id":        jr.JobID,
		"trigger_type":  jr.TriggerType,
		"exit_code":     jr.ExitCode,
		"notified":      jr.Notified,
		"priority":      jr.Priority,
		"duration_ms":   jr.DurationMS,
		"error_summary": errSummary,
		"ran_at":        s.formatTime(jr.RanAt),
	}
}

func (s *Server) handleListAttachments(w http.ResponseWriter, r *http.Request) {
	if s.engine.DB() == nil {
		writeError(w, http.StatusServiceUnavailable, "core db is not configured")
		return
	}
	limit, err := parseIntQuery(r, "limit", 50)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	list, err := s.engine.DB().ListAttachments(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.engine.Now().UTC()
	items := make([]map[string]any, 0, len(list))
	for _, att := range list {
		items = append(items, map[string]any{
			"id":           att.ID,
			"source":       att.Source,
			"filename":     att.Filename,
			"content_type": att.ContentType,
			"size_bytes":   att.SizeBytes,
			"sha256":       att.SHA256,
			"created_at":   s.formatTime(att.CreatedAt),
			"expires_at":   s.formatTime(att.ExpiresAt),
			"expired":      !att.ExpiresAt.After(now),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"attachments": items,
		"count":       len(items),
	})
}
