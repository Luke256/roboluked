package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"roboluked/internal/config"
)

type capturedSystemEvent struct {
	JobID   string
	Trigger string
	Name    string
	Payload map[string]any
}

func TestSystemEventsLifecycleAndDebounceBypass(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Timezone = "Asia/Tokyo"
	cfg.Webhook.EventDebounceSeconds = 60

	jst, _ := time.LoadLocation("Asia/Tokyo")
	clock := newFakeClock(time.Date(2026, 12, 14, 10, 0, 0, 0, jst))

	var mu sync.Mutex
	var events []capturedSystemEvent
	runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		if input.Trigger == "event" && IsReservedSystemEvent(input.EventName) {
			pm, _ := input.EventPayload.(map[string]any)
			cp := make(map[string]any, len(pm))
			for k, v := range pm {
				cp[k] = v
			}
			mu.Lock()
			events = append(events, capturedSystemEvent{
				JobID:   job.ID,
				Trigger: input.Trigger,
				Name:    input.EventName,
				Payload: cp,
			})
			mu.Unlock()
		}
		return RunScriptResult{Output: &ScriptOutput{Notify: false}}, nil
	}

	secrets := config.CoreSecrets{WebhookToken: "secret-wh-token-999"}
	eng, _ := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner), WithCoreSecrets(secrets))

	// Register a single active observer job subscribed to all 4 system events.
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:     "sys_observer",
		Name:   "System Event Observer",
		Status: JobStatusActive,
		Triggers: []Trigger{
			{Type: "event", Name: SystemEventEngineStarted},
			{Type: "event", Name: SystemEventApprovalRequested},
			{Type: "event", Name: SystemEventApprovalApproved},
			{Type: "event", Name: SystemEventApprovalRejected},
		},
	}); err != nil {
		t.Fatalf("SaveJob observer: %v", err)
	}

	takeEvents := func(t *testing.T) []capturedSystemEvent {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := eng.WaitIdle(waitCtx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		out := append([]capturedSystemEvent(nil), events...)
		events = nil
		return out
	}

	ctx := context.Background()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	// 1. Engine.Start emits system.engine.started.
	got := takeEvents(t)
	if len(got) != 1 || got[0].Name != SystemEventEngineStarted {
		t.Fatalf("after Start events = %+v, want 1 %s", got, SystemEventEngineStarted)
	}
	if got[0].Payload["timezone"] != "Asia/Tokyo" || got[0].Payload["started_at"] == "" {
		t.Fatalf("unexpected started payload: %+v", got[0].Payload)
	}

	// 2. RequestApproval for job 1 (with secret in summary -> must be redacted).
	script := "print('{}')\n"
	if err := eng.Jobs().SaveDraft("idea_job_1", &JobMeta{
		ID:       "idea_job_1",
		Name:     "アイデアジョブ1",
		Triggers: []Trigger{{Type: "schedule", Expr: "0 9 * * *"}},
	}, &script); err != nil {
		t.Fatalf("SaveDraft job 1: %v", err)
	}
	req1, err := eng.RequestApproval(ctx, "idea_job_1", "作成します token=secret-wh-token-999", "{}")
	if err != nil {
		t.Fatalf("RequestApproval 1: %v", err)
	}
	got = takeEvents(t)
	if len(got) != 1 || got[0].Name != SystemEventApprovalRequested {
		t.Fatalf("after RequestApproval 1 events = %+v", got)
	}
	if got[0].Payload["kind"] != "job" || got[0].Payload["target_id"] != "idea_job_1" || got[0].Payload["request_id"] != req1.RequestID {
		t.Fatalf("unexpected requested payload 1: %+v", got[0].Payload)
	}
	if sum, _ := got[0].Payload["summary"].(string); strings.Contains(sum, "secret-wh-token-999") {
		t.Fatalf("summary leaked core secret: %q", sum)
	}

	// 3. RequestApproval for job 2 immediately (within 60s debounce window) -> must NOT be debounced.
	if err := eng.Jobs().SaveDraft("idea_job_2", &JobMeta{
		ID:       "idea_job_2",
		Name:     "アイデアジョブ2",
		Triggers: []Trigger{{Type: "schedule", Expr: "0 10 * * *"}},
	}, &script); err != nil {
		t.Fatalf("SaveDraft job 2: %v", err)
	}
	req2, err := eng.RequestApproval(ctx, "idea_job_2", "2件目の作成", "{}")
	if err != nil {
		t.Fatalf("RequestApproval 2: %v", err)
	}
	got = takeEvents(t)
	if len(got) != 1 || got[0].Name != SystemEventApprovalRequested || got[0].Payload["request_id"] != req2.RequestID {
		t.Fatalf("second RequestApproval within debounce window was dropped or mismatched: %+v", got)
	}

	// 4. ApproveRequest on job 1 -> emits system.approval.approved once (no duplicate from ApproveRequest -> Approve).
	if _, err := eng.ApproveRequest(ctx, req1.RequestID, "dashboard"); err != nil {
		t.Fatalf("ApproveRequest job 1: %v", err)
	}
	got = takeEvents(t)
	if len(got) != 1 || got[0].Name != SystemEventApprovalApproved {
		t.Fatalf("after ApproveRequest job 1 events = %+v", got)
	}
	if got[0].Payload["kind"] != "job" || got[0].Payload["target_id"] != "idea_job_1" ||
		got[0].Payload["name"] != "アイデアジョブ1" || got[0].Payload["request_id"] != req1.RequestID ||
		got[0].Payload["resolved_by"] != "dashboard" {
		t.Fatalf("unexpected approved job payload: %+v", got[0].Payload)
	}

	// 5. Reject job 2 -> emits system.approval.rejected.
	if _, err := eng.Reject(ctx, req2.RequestID, "dashboard"); err != nil {
		t.Fatalf("Reject job 2: %v", err)
	}
	got = takeEvents(t)
	if len(got) != 1 || got[0].Name != SystemEventApprovalRejected {
		t.Fatalf("after Reject job 2 events = %+v", got)
	}
	if got[0].Payload["kind"] != "job" || got[0].Payload["target_id"] != "idea_job_2" ||
		got[0].Payload["request_id"] != req2.RequestID || got[0].Payload["resolved_by"] != "dashboard" {
		t.Fatalf("unexpected rejected job payload: %+v", got[0].Payload)
	}

	// 6. Custom tool approval requested + approved (immediately after job approval -> debounce bypassed).
	if _, _, err := eng.CustomTools().SaveDraftPatch("idea_tool_1", map[string]any{
		"name":        "アイデアツール1",
		"description": "テストツール",
		"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
	}, &script, true); err != nil {
		t.Fatalf("SaveDraftPatch tool 1: %v", err)
	}
	tReq1, err := eng.RequestToolApproval(ctx, "idea_tool_1", "ツールを作成", "{}")
	if err != nil {
		t.Fatalf("RequestToolApproval 1: %v", err)
	}
	got = takeEvents(t)
	if len(got) != 1 || got[0].Name != SystemEventApprovalRequested ||
		got[0].Payload["kind"] != "tool" || got[0].Payload["target_id"] != "idea_tool_1" || got[0].Payload["request_id"] != tReq1.RequestID {
		t.Fatalf("after RequestToolApproval 1 events = %+v", got)
	}

	if _, err := eng.ApproveRequest(ctx, tReq1.RequestID, "dashboard"); err != nil {
		t.Fatalf("ApproveRequest tool 1: %v", err)
	}
	got = takeEvents(t)
	if len(got) != 1 || got[0].Name != SystemEventApprovalApproved ||
		got[0].Payload["kind"] != "tool" || got[0].Payload["target_id"] != "idea_tool_1" ||
		got[0].Payload["name"] != "アイデアツール1" || got[0].Payload["request_id"] != tReq1.RequestID {
		t.Fatalf("after ApproveRequest tool 1 events = %+v", got)
	}

	// 7. Custom tool approval rejected.
	if _, _, err := eng.CustomTools().SaveDraftPatch("idea_tool_2", map[string]any{
		"name":        "アイデアツール2",
		"description": "却下されるツール",
		"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
	}, &script, true); err != nil {
		t.Fatalf("SaveDraftPatch tool 2: %v", err)
	}
	tReq2, err := eng.RequestToolApproval(ctx, "idea_tool_2", "ツール2を作成", "{}")
	if err != nil {
		t.Fatalf("RequestToolApproval 2: %v", err)
	}
	_ = takeEvents(t)

	if _, err := eng.Reject(ctx, tReq2.RequestID, "dashboard"); err != nil {
		t.Fatalf("Reject tool 2: %v", err)
	}
	got = takeEvents(t)
	if len(got) != 1 || got[0].Name != SystemEventApprovalRejected ||
		got[0].Payload["kind"] != "tool" || got[0].Payload["target_id"] != "idea_tool_2" || got[0].Payload["request_id"] != tReq2.RequestID {
		t.Fatalf("after Reject tool 2 events = %+v", got)
	}
}

func TestSystemEventSpoofingPrevented(t *testing.T) {
	cfg := setupTestEnv(t)

	var mu sync.Mutex
	var observerRuns int
	runner := func(_ context.Context, _ *config.Config, job JobMeta, _ RunScriptInput) (RunScriptResult, error) {
		switch job.ID {
		case "spoofer":
			return RunScriptResult{Output: &ScriptOutput{
				EmitEvents: []EmittedEvent{
					{Name: SystemEventApprovalApproved, Payload: map[string]any{"request_id": "fake"}},
					{Name: "SYSTEM.engine.started", Payload: map[string]any{}},
				},
			}}, nil
		case "observer":
			mu.Lock()
			observerRuns++
			mu.Unlock()
			return RunScriptResult{Output: &ScriptOutput{}}, nil
		}
		return RunScriptResult{Output: &ScriptOutput{}}, nil
	}

	eng, _ := newTestEngine(t, cfg, WithScriptRunner(runner))
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:       "spoofer",
		Status:   JobStatusActive,
		Triggers: []Trigger{{Type: "event", Name: "user.trigger"}},
	}); err != nil {
		t.Fatalf("SaveJob spoofer: %v", err)
	}
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:     "observer",
		Status: JobStatusActive,
		Triggers: []Trigger{
			{Type: "event", Name: SystemEventApprovalApproved},
			{Type: "event", Name: "SYSTEM.engine.started"},
		},
	}); err != nil {
		t.Fatalf("SaveJob observer: %v", err)
	}

	ctx := context.Background()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	// 1. Direct EmitEvent with system.* prefix (case-insensitive) must fail with ErrReservedEventName.
	for _, bad := range []string{"system.approval.approved", "SYSTEM.engine.started", "  System.custom  "} {
		if _, err := eng.EmitEvent(ctx, bad, map[string]any{"spoof": true}); !errors.Is(err, ErrReservedEventName) {
			t.Fatalf("EmitEvent(%q) err = %v, want ErrReservedEventName", bad, err)
		}
	}

	// 2. Job emit_events attempting to emit system.* must be blocked without triggering observer.
	if _, err := eng.EmitEvent(ctx, "user.trigger", nil); err != nil {
		t.Fatalf("EmitEvent user.trigger: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	mu.Lock()
	runs := observerRuns
	mu.Unlock()
	if runs != 0 {
		t.Fatalf("observer ran %d times from spoofed events, want 0", runs)
	}
}

func TestSystemEventConcurrentSubscriberSkipped(t *testing.T) {
	cfg := setupTestEnv(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var runCount int

	runner := func(_ context.Context, _ *config.Config, job JobMeta, _ RunScriptInput) (RunScriptResult, error) {
		if job.ID == "slow_observer" {
			mu.Lock()
			runCount++
			n := runCount
			mu.Unlock()
			if n == 1 {
				close(started)
				<-release
			}
		}
		return RunScriptResult{Output: &ScriptOutput{}}, nil
	}

	eng, _ := newTestEngine(t, cfg, WithScriptRunner(runner))
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:       "slow_observer",
		Status:   JobStatusActive,
		Triggers: []Trigger{{Type: "event", Name: SystemEventApprovalRequested}},
	}); err != nil {
		t.Fatalf("SaveJob slow_observer: %v", err)
	}

	ctx := context.Background()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	script := "print('{}')\n"
	for _, id := range []string{"draft_a", "draft_b"} {
		if err := eng.Jobs().SaveDraft(id, &JobMeta{
			ID:       id,
			Name:     id,
			Triggers: []Trigger{{Type: "schedule", Expr: "0 9 * * *"}},
		}, &script); err != nil {
			t.Fatalf("SaveDraft %s: %v", id, err)
		}
	}

	// First request starts slow_observer.
	if _, err := eng.RequestApproval(ctx, "draft_a", "req A", "{}"); err != nil {
		t.Fatalf("RequestApproval A: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow_observer to start")
	}

	// Second request while slow_observer is still running -> skipped cleanly.
	if _, err := eng.RequestApproval(ctx, "draft_b", "req B", "{}"); err != nil {
		t.Fatalf("RequestApproval B: %v", err)
	}
	// Give the second goroutine a brief moment to hit ErrJobAlreadyRunning before releasing the first.
	time.Sleep(50 * time.Millisecond)
	close(release)

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	mu.Lock()
	got := runCount
	mu.Unlock()
	if got != 1 {
		t.Fatalf("slow_observer runCount = %d, want 1 (concurrent second run skipped)", got)
	}
}

func TestDryRunWithEventNameUsesEventTrigger(t *testing.T) {
	cfg := setupTestEnv(t)

	var gotInput RunScriptInput
	runner := func(_ context.Context, _ *config.Config, _ JobMeta, input RunScriptInput) (RunScriptResult, error) {
		gotInput = input
		return RunScriptResult{Output: &ScriptOutput{Notify: false}}, nil
	}
	eng, _ := newTestEngine(t, cfg, WithScriptRunner(runner))
	script := "print('{}')\n"
	if err := eng.Jobs().SaveDraft("evt_job", &JobMeta{
		ID:       "evt_job",
		Name:     "Event Job",
		Triggers: []Trigger{{Type: "event", Name: SystemEventApprovalApproved}},
	}, &script); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}

	out, err := toolDryRun(context.Background(), eng, map[string]any{
		"job_id":        "evt_job",
		"event_name":    SystemEventApprovalApproved,
		"event_payload": map[string]any{"request_id": "req_123"},
	})
	if err != nil {
		t.Fatalf("toolDryRun: %v", err)
	}
	if gotInput.Trigger != "event" || gotInput.EventName != SystemEventApprovalApproved {
		t.Fatalf("runner got Trigger=%q EventName=%q, want event / %s", gotInput.Trigger, gotInput.EventName, SystemEventApprovalApproved)
	}
	stdinIn, ok := out["stdin_input"].(ScriptInput)
	if !ok {
		t.Fatalf("stdin_input missing or wrong type: %T", out["stdin_input"])
	}
	if stdinIn.Context.Trigger != "event" || stdinIn.Context.EventName != SystemEventApprovalApproved {
		t.Fatalf("stdin_input context = %+v", stdinIn.Context)
	}
}
