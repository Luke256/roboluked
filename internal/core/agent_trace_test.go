package core

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

type failingLLM struct {
	err error
}

func (f *failingLLM) Generate(_ context.Context, _ llm.GenerateRequest) (llm.GenerateResponse, error) {
	return llm.GenerateResponse{}, f.err
}

func newTestAgentEnv(t *testing.T, client llm.Client, mutateCfg func(*config.Config)) (*Engine, *Agent, *db.DB) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.JobsDir = filepath.Join(root, "jobs")
	cfg.Paths.UVCacheDir = filepath.Join(root, "uv-cache")
	cfg.Paths.JobSecretsFile = filepath.Join(root, "data", "job_secrets.env")
	cfg.LLM.Models[config.DefaultLLMModelProfile] = config.LLMModelConfig{
		Provider: "gemini",
		Model:    "gemini-3.5-flash-lite",
	}
	if mutateCfg != nil {
		mutateCfg(cfg)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	coreDB, err := db.Open(context.Background(), cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	now := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
	eng, err := NewEngine(cfg, coreDB, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	agent, err := NewAgent(eng, client)
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	eng.SetAgent(agent)
	return eng, agent, coreDB
}

func TestAgentRecordsMultiStepChatTrace(t *testing.T) {
	ctx := context.Background()
	mock := &scriptedLLM{
		responses: []llm.GenerateResponse{
			{
				Thoughts: "まずは登録済みジョブを確認しよう",
				ToolCalls: []llm.ToolCall{
					{ID: "call_0", Name: "list_jobs", Args: map[string]any{}},
				},
				Usage: &llm.Usage{
					PromptTokens:  200,
					OutputTokens:  25,
					ThoughtTokens: 15,
					CachedTokens:  80,
					TotalTokens:   240,
				},
			},
			{
				Thoughts: "ジョブは0件だったのでユーザーに伝える",
				Text:     "今のところ登録ジョブはないよ！",
				Usage: &llm.Usage{
					PromptTokens:  260,
					OutputTokens:  30,
					ThoughtTokens: 10,
					CachedTokens:  80,
					TotalTokens:   300,
				},
			},
		},
	}

	_, agent, coreDB := newTestAgentEnv(t, mock, nil)

	reply, err := agent.RunChat(ctx, "ジョブある？", 77)
	if err != nil {
		t.Fatalf("RunChat: %v", err)
	}
	if reply.Action != ReplyActionReply || reply.Text != "今のところ登録ジョブはないよ！" {
		t.Fatalf("unexpected reply: %+v", reply)
	}

	traces, err := coreDB.ListAgentTraces(ctx, 10)
	if err != nil {
		t.Fatalf("ListAgentTraces: %v", err)
	}
	if len(traces) != 1 {
		t.Fatalf("len(traces) = %d, want 1", len(traces))
	}
	tr := traces[0]
	if tr.Mode != "chat" || tr.Model != "gemini-3.5-flash-lite" {
		t.Errorf("unexpected mode/model: %+v", tr)
	}
	if tr.TriggerMessageID == nil || *tr.TriggerMessageID != 77 {
		t.Errorf("TriggerMessageID = %v, want 77", tr.TriggerMessageID)
	}
	if tr.LLMCalls != 2 || tr.ToolCalls != 1 {
		t.Errorf("LLMCalls=%d ToolCalls=%d, want 2 and 1", tr.LLMCalls, tr.ToolCalls)
	}
	if tr.PromptTokens != 460 || tr.OutputTokens != 55 || tr.ThoughtTokens != 25 || tr.CachedTokens != 160 || tr.TotalTokens != 540 {
		t.Errorf("unexpected aggregated tokens: %+v", tr)
	}
	if tr.FinalAction != "reply" || tr.FinalText != "今のところ登録ジョブはないよ！" || tr.ErrorText != nil {
		t.Errorf("unexpected final state: %+v", tr)
	}
	if !strings.Contains(tr.SystemPrompt, "自律型常駐アシスタント") {
		t.Errorf("expected system prompt to be captured, got %q", tr.SystemPrompt)
	}

	var steps []TraceStep
	if err := json.Unmarshal([]byte(tr.StepsJSON), &steps); err != nil {
		t.Fatalf("unmarshal steps_json: %v", err)
	}
	if len(steps) != 2 {
		t.Fatalf("len(steps) = %d, want 2", len(steps))
	}
	if steps[0].Step != 1 || steps[0].Thoughts != "まずは登録済みジョブを確認しよう" || len(steps[0].ToolCalls) != 1 || steps[0].ToolCalls[0].Name != "list_jobs" {
		t.Errorf("unexpected step 1: %+v", steps[0])
	}
	if len(steps[0].ToolResults) != 1 || steps[0].ToolResults[0].Name != "list_jobs" || steps[0].ToolResults[0].Error != "" {
		t.Errorf("unexpected step 1 tool results: %+v", steps[0].ToolResults)
	}
	if steps[1].Step != 2 || len(steps[1].ToolCalls) != 0 || !strings.Contains(steps[1].ModelText, "登録ジョブはないよ") {
		t.Errorf("unexpected step 2: %+v", steps[1])
	}
}

func TestAgentTraceModesErrorsDisabledAndPruning(t *testing.T) {
	ctx := context.Background()

	// 1. Ambient react, AutoJob, WrapJobData + MaxRecords pruning.
	mock := &scriptedLLM{
		responses: []llm.GenerateResponse{
			{ToolCalls: []llm.ToolCall{{ID: "call_0", Name: ToolNameReactMessage, Args: map[string]any{"reaction": "👍"}}}},
			{Text: "通知するよ"},
			{Text: "整形したメッセージだよ"},
		},
	}
	_, agent, coreDB := newTestAgentEnv(t, mock, func(c *config.Config) {
		c.AgentTrace.MaxRecords = 2
		c.AgentTrace.MaxFieldChars = 12
	})

	if _, err := agent.RunAmbientChat(ctx, "これは長いメッセージだから切り詰められるはず", 10); err != nil {
		t.Fatalf("RunAmbientChat: %v", err)
	}
	job := JobMeta{ID: "daily_check", Name: "日次チェック"}
	out := &ScriptOutput{Notify: true, Message: "ok"}
	if _, err := agent.RunAutoJob(ctx, job, out); err != nil {
		t.Fatalf("RunAutoJob: %v", err)
	}
	if _, err := agent.WrapJobData(ctx, job, out); err != nil {
		t.Fatalf("WrapJobData: %v", err)
	}

	traces, err := coreDB.ListAgentTraces(ctx, 10)
	if err != nil {
		t.Fatalf("ListAgentTraces: %v", err)
	}
	if len(traces) != 2 {
		t.Fatalf("len(traces) = %d, want 2 (pruned by max_records)", len(traces))
	}
	if traces[0].Mode != "llm_wrap" || traces[0].JobID == nil || *traces[0].JobID != "daily_check" {
		t.Errorf("unexpected newest trace: %+v", traces[0])
	}
	if !strings.HasSuffix(traces[0].UserInput, "...(truncated)") {
		t.Errorf("expected UserInput truncation, got %q", traces[0].UserInput)
	}
	if traces[1].Mode != "auto_job" {
		t.Errorf("unexpected second trace: %+v", traces[1])
	}

	// 2. LLM error is also captured.
	_, errAgent, errDB := newTestAgentEnv(t, &failingLLM{err: errors.New("api timeout")}, nil)
	if _, err := errAgent.RunChat(ctx, "hello", 5); err == nil {
		t.Fatalf("expected error from failingLLM")
	}
	errTraces, err := errDB.ListAgentTraces(ctx, 10)
	if err != nil {
		t.Fatalf("ListAgentTraces(err): %v", err)
	}
	if len(errTraces) != 1 || errTraces[0].FinalAction != "error" || errTraces[0].ErrorText == nil || *errTraces[0].ErrorText != "api timeout" {
		t.Fatalf("unexpected error trace: %+v", errTraces)
	}

	// 3. Disabled tracing writes nothing.
	_, offAgent, offDB := newTestAgentEnv(t, &scriptedLLM{
		responses: []llm.GenerateResponse{{Text: `{"action":"silent"}`}},
	}, func(c *config.Config) {
		c.AgentTrace.Enabled = false
	})
	if _, err := offAgent.RunChat(ctx, "hello", 1); err != nil {
		t.Fatalf("RunChat(disabled): %v", err)
	}
	offTraces, err := offDB.ListAgentTraces(ctx, 10)
	if err != nil {
		t.Fatalf("ListAgentTraces(disabled): %v", err)
	}
	if len(offTraces) != 0 {
		t.Fatalf("expected 0 traces when disabled, got %d", len(offTraces))
	}
}
