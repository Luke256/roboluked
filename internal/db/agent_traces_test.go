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
