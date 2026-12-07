package core

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"roboluked/internal/db"
	"roboluked/internal/llm"
)

func TestDiagnosticsTools(t *testing.T) {
	ctx := context.Background()
	jst, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, jst)
	clk := newFakeClock(now)
	eng, _ := newTestEngine(t, nil, WithClock(clk.Now))

	if err := os.WriteFile(eng.Config().Paths.JobSecretsFile, []byte("DIAG_KEY=top-secret-diag-999\n"), 0o600); err != nil {
		t.Fatalf("write secrets: %v", err)
	}

	stepsWithToolErr, err := json.Marshal([]TraceStep{
		{
			Step:         1,
			Profile:      "fast",
			Model:        "gemini-fast",
			DurationMS:   420,
			Usage:        &llm.Usage{PromptTokens: 200, OutputTokens: 50, TotalTokens: 250},
			Tools:        []string{"dry_run", "read_job", "web_search"},
			SystemPrompt: "step1 system prompt blob",
			UserMessage:  "step1 user message blob",
			Thoughts:     "internal reasoning top-secret-diag-999",
			ToolCalls:    []TraceToolCall{{Name: "dry_run", Args: map[string]any{"job_id": "weather"}}},
			ToolResults: []TraceToolResult{
				{
					Name:       "dry_run",
					DurationMS: 300,
					Error:      "script failed with top-secret-diag-999",
					SubLLMCalls: []TraceSubLLMCall{
						{
							Profile:      "fast",
							Model:        "gemini-fast",
							DurationMS:   120,
							Usage:        &llm.Usage{PromptTokens: 10, OutputTokens: 5, TotalTokens: 15},
							SystemPrompt: "sub-llm system prompt blob",
							UserPrompt:   "sub-llm user prompt blob",
							ResponseText: "sub-llm response text blob",
						},
					},
				},
			},
		},
		{
			Step:       2,
			Profile:    "strong",
			Model:      "gemini-strong",
			DurationMS: 680,
			ToolCalls:  []TraceToolCall{{Name: "read_job", Args: map[string]any{"job_id": "weather"}}},
			ToolResults: []TraceToolResult{
				{Name: "read_job", DurationMS: 10, Result: map[string]any{"ok": true}},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal steps: %v", err)
	}

	jobWeather := "weather"
	jobPatrol := "patrol"
	turnErr := "rate limited"

	trace1, err := eng.DB().InsertAgentTrace(ctx, db.AgentTrace{
		Mode:          "chat",
		Model:         "gemini-fast",
		SystemPrompt:  "SYSTEM PROMPT SECRET top-secret-diag-999",
		UserInput:     "おはよう",
		StepsJSON:     `[{"step":1,"profile":"fast","model":"gemini-fast","duration_ms":100,"model_text":"おはよう！"}]`,
		LLMCalls:      1,
		ToolCalls:     0,
		FinalAction:   "reply",
		FinalText:     "おはよう！",
		PromptTokens:  100,
		OutputTokens:  20,
		CachedTokens:  80,
		TotalTokens:   120,
		DurationMS:    150,
		CreatedAt:     now.Add(-48 * time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace 1: %v", err)
	}

	trace2, err := eng.DB().InsertAgentTrace(ctx, db.AgentTrace{
		Mode:          "chat",
		Model:         "gemini-fast -> gemini-strong",
		SystemPrompt:  "SYSTEM PROMPT 2 top-secret-diag-999",
		UserInput:     "天気ジョブ直して",
		StepsJSON:     string(stepsWithToolErr),
		LLMCalls:      2,
		ToolCalls:     2,
		FinalAction:   "reply",
		FinalText:     "修正案を作ったよ top-secret-diag-999",
		PromptTokens:  400,
		OutputTokens:  100,
		ThoughtTokens: 50,
		CachedTokens:  200,
		TotalTokens:   550,
		DurationMS:    1100,
		CreatedAt:     now.Add(-3 * time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace 2: %v", err)
	}

	trace3, err := eng.DB().InsertAgentTrace(ctx, db.AgentTrace{
		Mode:        "auto_job",
		JobID:       &jobPatrol,
		Model:       "gemini-fast",
		SystemPrompt: "SYSTEM PROMPT 3",
		UserInput:   "巡回ジョブ実行",
		StepsJSON:   `[]`,
		LLMCalls:    1,
		ToolCalls:   0,
		FinalAction: "error",
		ErrorText:   &turnErr,
		TotalTokens: 90,
		DurationMS:  400,
		CreatedAt:   now.Add(-1 * time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace 3: %v", err)
	}

	// Seed job_runs.
	prioCasual := "casual"
	errSum := "HTTP 500 with top-secret-diag-999"
	_, err = eng.DB().InsertJobRun(ctx, db.JobRun{
		JobID:       jobWeather,
		TriggerType: "schedule",
		ExitCode:    0,
		Notified:    true,
		Priority:    &prioCasual,
		DurationMS:  250,
		RanAt:       now.Add(-12 * time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("InsertJobRun 1: %v", err)
	}
	runFailID, err := eng.DB().InsertJobRun(ctx, db.JobRun{
		JobID:        jobWeather,
		TriggerType:  "schedule",
		ExitCode:     1,
		Notified:     false,
		DurationMS:   900,
		ErrorSummary: &errSum,
		RanAt:        now.Add(-2 * time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("InsertJobRun 2: %v", err)
	}
	_, err = eng.DB().InsertJobRun(ctx, db.JobRun{
		JobID:       jobPatrol,
		TriggerType: "manual",
		ExitCode:    0,
		Notified:    false,
		DurationMS:  120,
		RanAt:       now.Add(-30 * time.Minute).UTC(),
	})
	if err != nil {
		t.Fatalf("InsertJobRun 3: %v", err)
	}

	reg := NewStandardToolRegistry(eng, nil, 0)

	// 1. list_agent_traces with since=24h and errors_only=true returns trace3 and trace2 (newest first).
	out, err := reg.Execute(ctx, "list_agent_traces", map[string]any{
		"since":       "24h",
		"errors_only": true,
	})
	if err != nil {
		t.Fatalf("list_agent_traces: %v", err)
	}
	if got := intFromAny(t, out["count"]); got != 2 {
		t.Fatalf("count = %d, want 2 (out=%+v)", got, out)
	}
	traces := messageMapsFromAny(t, out["traces"])
	if int64(intFromAny(t, traces[0]["id"])) != trace3 || int64(intFromAny(t, traces[1]["id"])) != trace2 {
		t.Fatalf("unexpected trace IDs: %+v", traces)
	}
	if got := intFromAny(t, traces[1]["tool_error_count"]); got != 1 {
		t.Fatalf("trace2 tool_error_count = %d, want 1", got)
	}
	// Secret in final_text_preview must be redacted.
	if preview, _ := traces[1]["final_text_preview"].(string); strings.Contains(preview, "top-secret-diag-999") || !strings.Contains(preview, redactedPlaceholder) {
		t.Fatalf("expected secret redaction in final_text_preview, got %q", preview)
	}
	summary, ok := out["summary"].(map[string]any)
	if !ok {
		t.Fatalf("missing summary map: %+v", out)
	}
	if intFromAny(t, summary["error_count"]) != 1 || intFromAny(t, summary["tool_error_trace_count"]) != 1 {
		t.Fatalf("unexpected summary counts: %+v", summary)
	}

	// 2. read_agent_trace default omits thoughts and system_prompt, parses steps, and redacts secrets.
	detail, err := reg.Execute(ctx, "read_agent_trace", map[string]any{
		"trace_id": trace2,
	})
	if err != nil {
		t.Fatalf("read_agent_trace: %v", err)
	}
	if _, hasSys := detail["system_prompt"]; hasSys {
		t.Fatalf("system_prompt should be omitted by default")
	}
	if _, hasTurnInput := detail["turn_input"]; hasTurnInput {
		t.Fatalf("turn_input must not be included in read_agent_trace to avoid LLM token bloat")
	}
	steps := messageMapsFromAny(t, detail["steps"])
	if len(steps) != 2 {
		t.Fatalf("steps len = %d, want 2", len(steps))
	}
	if _, hasThoughts := steps[0]["thoughts"]; hasThoughts {
		t.Fatalf("thoughts should be omitted by default")
	}
	for _, omittedKey := range []string{"tools", "system_prompt", "user_message"} {
		if _, exists := steps[0][omittedKey]; exists {
			t.Fatalf("step field %q must not be returned by read_agent_trace", omittedKey)
		}
	}
	step0Results := messageMapsFromAny(t, steps[0]["tool_results"])
	if errStr, _ := step0Results[0]["error"].(string); strings.Contains(errStr, "top-secret-diag-999") || !strings.Contains(errStr, redactedPlaceholder) {
		t.Fatalf("expected redacted tool result error, got %q", errStr)
	}
	subCalls := messageMapsFromAny(t, step0Results[0]["sub_llm_calls"])
	if len(subCalls) != 1 {
		t.Fatalf("expected 1 sub_llm_call, got %d", len(subCalls))
	}
	for _, omittedSubKey := range []string{"system_prompt", "user_prompt", "response_text", "sources"} {
		if _, exists := subCalls[0][omittedSubKey]; exists {
			t.Fatalf("sub_llm_call field %q must not be returned by read_agent_trace", omittedSubKey)
		}
	}

	// 3. read_agent_trace with include_thoughts=true and include_system_prompt=true.
	detailFull, err := reg.Execute(ctx, "read_agent_trace", map[string]any{
		"trace_id":              trace2,
		"include_thoughts":      true,
		"include_system_prompt": true,
	})
	if err != nil {
		t.Fatalf("read_agent_trace(full): %v", err)
	}
	if sp, _ := detailFull["system_prompt"].(string); sp == "" || strings.Contains(sp, "top-secret-diag-999") {
		t.Fatalf("unexpected system_prompt: %q", sp)
	}
	fullSteps := messageMapsFromAny(t, detailFull["steps"])
	if th, _ := fullSteps[0]["thoughts"].(string); th == "" || strings.Contains(th, "top-secret-diag-999") {
		t.Fatalf("unexpected thoughts: %q", th)
	}

	// 4. list_job_runs across all jobs with summary.by_job.
	jrOut, err := reg.Execute(ctx, "list_job_runs", map[string]any{
		"since": "24h",
	})
	if err != nil {
		t.Fatalf("list_job_runs: %v", err)
	}
	if got := intFromAny(t, jrOut["count"]); got != 3 {
		t.Fatalf("list_job_runs count = %d, want 3", got)
	}
	jrSummary := jrOut["summary"].(map[string]any)
	if intFromAny(t, jrSummary["failed_count"]) != 1 || intFromAny(t, jrSummary["notified_count"]) != 1 {
		t.Fatalf("unexpected job runs summary: %+v", jrSummary)
	}
	byJob := jrSummary["by_job"].(map[string]any)
	weatherStats := byJob[jobWeather].(map[string]any)
	if intFromAny(t, weatherStats["runs"]) != 2 || intFromAny(t, weatherStats["failures"]) != 1 || intFromAny(t, weatherStats["notified"]) != 1 {
		t.Fatalf("unexpected weather stats: %+v", weatherStats)
	}

	// 5. list_job_runs failed_only + redaction check.
	jrFailOut, err := reg.Execute(ctx, "list_job_runs", map[string]any{
		"failed_only": true,
	})
	if err != nil {
		t.Fatalf("list_job_runs(failed_only): %v", err)
	}
	runs := messageMapsFromAny(t, jrFailOut["runs"])
	if len(runs) != 1 || int64(intFromAny(t, runs[0]["id"])) != runFailID {
		t.Fatalf("unexpected failed runs: %+v", runs)
	}
	if es, _ := runs[0]["error_summary"].(string); strings.Contains(es, "top-secret-diag-999") || !strings.Contains(es, redactedPlaceholder) {
		t.Fatalf("expected secret redaction in error_summary, got %q", es)
	}

	// 6. Pagination check on list_agent_traces with before_id.
	olderOut, err := reg.Execute(ctx, "list_agent_traces", map[string]any{
		"before_id": trace2,
	})
	if err != nil {
		t.Fatalf("list_agent_traces(before_id): %v", err)
	}
	olderTraces := messageMapsFromAny(t, olderOut["traces"])
	if len(olderTraces) != 1 || int64(intFromAny(t, olderTraces[0]["id"])) != trace1 {
		t.Fatalf("unexpected older traces: %+v", olderTraces)
	}

	// 7. Validation errors.
	if _, err := reg.Execute(ctx, "list_agent_traces", map[string]any{"mode": "invalid"}); err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if _, err := reg.Execute(ctx, "list_agent_traces", map[string]any{"final_action": "boom"}); err == nil {
		t.Fatal("expected error for invalid final_action")
	}
	if _, err := reg.Execute(ctx, "list_agent_traces", map[string]any{"since": "2026-12-06", "until": "2026-12-05"}); err == nil {
		t.Fatal("expected error when since > until")
	}
	if _, err := reg.Execute(ctx, "read_agent_trace", map[string]any{"trace_id": 0}); err == nil {
		t.Fatal("expected error for non-positive trace_id")
	}
	if _, err := reg.Execute(ctx, "read_agent_trace", map[string]any{"trace_id": 999999}); err == nil {
		t.Fatal("expected error for missing trace_id")
	}
	if _, err := reg.Execute(ctx, "list_job_runs", map[string]any{"trigger_type": "cron"}); err == nil {
		t.Fatal("expected error for invalid trigger_type")
	}
	if _, err := reg.Execute(ctx, "list_job_runs", map[string]any{"notified": "yes"}); err == nil {
		t.Fatal("expected error for non-boolean notified")
	}
}
