package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAgentTracesRepositoryAndPruning(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	msgID := int64(42)
	jobID := "check_weather"
	errStr := "boom"

	id1, err := d.InsertAgentTrace(ctx, AgentTrace{
		Mode:             "chat",
		TriggerMessageID: &msgID,
		Model:            "gemini-2.5-flash",
		SystemPrompt:     "sys-1",
		UserInput:        "おはよう",
		StepsJSON:        `[{"step":1}]`,
		LLMCalls:         2,
		ToolCalls:        1,
		FinalAction:      "reply",
		FinalText:        "おはよう！",
		PromptTokens:     100,
		OutputTokens:     20,
		ThoughtTokens:    10,
		CachedTokens:     50,
		TotalTokens:      130,
		DurationMS:       350,
		CreatedAt:        base,
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace 1: %v", err)
	}

	got, err := d.GetAgentTrace(ctx, id1)
	if err != nil {
		t.Fatalf("GetAgentTrace: %v", err)
	}
	if got.Mode != "chat" || got.TriggerMessageID == nil || *got.TriggerMessageID != 42 {
		t.Fatalf("unexpected trace metadata: %+v", got)
	}
	if got.LLMCalls != 2 || got.ToolCalls != 1 || got.TotalTokens != 130 || got.CachedTokens != 50 {
		t.Fatalf("unexpected trace counters: %+v", got)
	}
	if got.StepsJSON != `[{"step":1}]` || got.FinalAction != "reply" || got.FinalText != "おはよう！" {
		t.Fatalf("unexpected trace payload: %+v", got)
	}

	id2, err := d.InsertAgentTrace(ctx, AgentTrace{
		Mode:        "auto_job",
		JobID:       &jobID,
		Model:       "gemini-2.5-flash",
		SystemPrompt: "sys-2",
		UserInput:   "job input",
		FinalAction: "error",
		ErrorText:   &errStr,
		CreatedAt:   base.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace 2: %v", err)
	}

	id3, err := d.InsertAgentTrace(ctx, AgentTrace{
		Mode:        "ambient_chat",
		Model:       "gemini-2.5-flash",
		SystemPrompt: "sys-3",
		UserInput:   "つぶやき",
		FinalAction: "react",
		FinalText:   "👍",
		CreatedAt:   base.Add(48 * time.Hour),
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace 3: %v", err)
	}

	list, err := d.ListAgentTraces(ctx, 10)
	if err != nil {
		t.Fatalf("ListAgentTraces: %v", err)
	}
	if len(list) != 3 || list[0].ID != id3 || list[1].ID != id2 || list[2].ID != id1 {
		t.Fatalf("unexpected order/length: %+v", list)
	}
	if list[1].JobID == nil || *list[1].JobID != jobID || list[1].ErrorText == nil || *list[1].ErrorText != errStr {
		t.Fatalf("unexpected job/error fields on id2: %+v", list[1])
	}

	// Prune by age (removes id1).
	cutoff := base.Add(12 * time.Hour)
	deleted, err := d.PruneAgentTraces(ctx, 0, &cutoff)
	if err != nil {
		t.Fatalf("PruneAgentTraces(age): %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	if _, err := d.GetAgentTrace(ctx, id1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected id1 ErrNotFound, got %v", err)
	}

	// Prune by maxRecords (keeps only id3).
	deleted, err = d.PruneAgentTraces(ctx, 1, nil)
	if err != nil {
		t.Fatalf("PruneAgentTraces(maxRecords): %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	remaining, err := d.ListAgentTraces(ctx, 10)
	if err != nil {
		t.Fatalf("ListAgentTraces after prune: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != id3 {
		t.Fatalf("unexpected remaining traces: %+v", remaining)
	}
}

func TestSearchAgentTracesAndJobRuns(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	base := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	jobA := "patrol"
	jobB := "weather"
	errMsg := "timeout"

	t1, err := d.InsertAgentTrace(ctx, AgentTrace{
		Mode:        "chat",
		Model:       "fast",
		UserInput:   "hello",
		StepsJSON:   `[{"step":1,"duration_ms":100}]`,
		LLMCalls:    1,
		ToolCalls:   0,
		FinalAction: "reply",
		FinalText:   "hi",
		TotalTokens: 100,
		DurationMS:  120,
		CreatedAt:   base,
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace t1: %v", err)
	}
	t2, err := d.InsertAgentTrace(ctx, AgentTrace{
		Mode:        "chat",
		Model:       "strong",
		UserInput:   "fix job",
		StepsJSON:   `[{"step":1,"duration_ms":500,"tool_calls":[{"name":"dry_run"}],"tool_results":[{"name":"dry_run","duration_ms":400,"error":"exit code 1"}]}]`,
		LLMCalls:    2,
		ToolCalls:   3,
		FinalAction: "reply",
		FinalText:   "fixed",
		TotalTokens: 500,
		DurationMS:  2500,
		CreatedAt:   base.Add(1 * time.Hour),
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace t2: %v", err)
	}
	t3, err := d.InsertAgentTrace(ctx, AgentTrace{
		Mode:        "auto_job",
		JobID:       &jobA,
		Model:       "fast",
		UserInput:   "patrol check",
		StepsJSON:   `[]`,
		LLMCalls:    1,
		ToolCalls:   1,
		FinalAction: "error",
		ErrorText:   &errMsg,
		TotalTokens: 200,
		DurationMS:  800,
		CreatedAt:   base.Add(2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("InsertAgentTrace t3: %v", err)
	}

	// ErrorsOnly should match both turn-level error (t3) and step tool error (t2).
	res, err := d.SearchAgentTraces(ctx, AgentTraceSearchFilter{ErrorsOnly: true})
	if err != nil {
		t.Fatalf("SearchAgentTraces(ErrorsOnly): %v", err)
	}
	if len(res.Traces) != 2 || res.Traces[0].ID != t3 || res.Traces[1].ID != t2 || res.HasMore {
		t.Fatalf("unexpected ErrorsOnly result: %+v", res)
	}

	// Filter by MinToolCalls + MinDurationMS.
	res, err = d.SearchAgentTraces(ctx, AgentTraceSearchFilter{MinToolCalls: 2, MinDurationMS: 1000})
	if err != nil {
		t.Fatalf("SearchAgentTraces(MinToolCalls): %v", err)
	}
	if len(res.Traces) != 1 || res.Traces[0].ID != t2 {
		t.Fatalf("unexpected MinToolCalls result: %+v", res)
	}

	// Pagination with Limit=1 and BeforeID.
	page1, err := d.SearchAgentTraces(ctx, AgentTraceSearchFilter{Limit: 1})
	if err != nil {
		t.Fatalf("SearchAgentTraces(page1): %v", err)
	}
	if len(page1.Traces) != 1 || page1.Traces[0].ID != t3 || !page1.HasMore {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	page2, err := d.SearchAgentTraces(ctx, AgentTraceSearchFilter{BeforeID: page1.Traces[0].ID, Limit: 2})
	if err != nil {
		t.Fatalf("SearchAgentTraces(page2): %v", err)
	}
	if len(page2.Traces) != 2 || page2.Traces[0].ID != t2 || page2.Traces[1].ID != t1 || page2.HasMore {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// SearchJobRuns across multiple jobs.
	prioCasual := "casual"
	prioUrgent := "urgent"
	errSummary := "network unreachable"
	r1, err := d.InsertJobRun(ctx, JobRun{
		JobID:       jobA,
		TriggerType: "schedule",
		ExitCode:    0,
		Notified:    true,
		Priority:    &prioCasual,
		DurationMS:  300,
		RanAt:       base,
	})
	if err != nil {
		t.Fatalf("InsertJobRun r1: %v", err)
	}
	r2, err := d.InsertJobRun(ctx, JobRun{
		JobID:        jobB,
		TriggerType:  "schedule",
		ExitCode:     1,
		Notified:     false,
		DurationMS:   1200,
		ErrorSummary: &errSummary,
		RanAt:        base.Add(30 * time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertJobRun r2: %v", err)
	}
	r3, err := d.InsertJobRun(ctx, JobRun{
		JobID:       jobA,
		TriggerType: "manual",
		ExitCode:    0,
		Notified:    false,
		Priority:    &prioUrgent,
		DurationMS:  150,
		RanAt:       base.Add(60 * time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertJobRun r3: %v", err)
	}

	jrFailed, err := d.SearchJobRuns(ctx, JobRunSearchFilter{FailedOnly: true})
	if err != nil {
		t.Fatalf("SearchJobRuns(FailedOnly): %v", err)
	}
	if len(jrFailed.Runs) != 1 || jrFailed.Runs[0].ID != r2 {
		t.Fatalf("unexpected FailedOnly job runs: %+v", jrFailed)
	}

	notifiedTrue := true
	jrNotified, err := d.SearchJobRuns(ctx, JobRunSearchFilter{Notified: &notifiedTrue})
	if err != nil {
		t.Fatalf("SearchJobRuns(Notified=true): %v", err)
	}
	if len(jrNotified.Runs) != 1 || jrNotified.Runs[0].ID != r1 {
		t.Fatalf("unexpected Notified=true job runs: %+v", jrNotified)
	}

	jrPage, err := d.SearchJobRuns(ctx, JobRunSearchFilter{Limit: 2})
	if err != nil {
		t.Fatalf("SearchJobRuns(Limit=2): %v", err)
	}
	if len(jrPage.Runs) != 2 || jrPage.Runs[0].ID != r3 || jrPage.Runs[1].ID != r2 || !jrPage.HasMore {
		t.Fatalf("unexpected paginated job runs: %+v", jrPage)
	}
}
