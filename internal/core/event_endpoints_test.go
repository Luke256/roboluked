package core

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
)

type endpointTestSink struct {
	name      string
	endpoints []EventEndpoint
}

func (s *endpointTestSink) Name() string                                             { return s.name }
func (s *endpointTestSink) SendNotification(_ context.Context, _ Notification) error { return nil }
func (s *endpointTestSink) SendApprovalRequest(_ context.Context, _ ApprovalPrompt) error {
	return nil
}
func (s *endpointTestSink) EventEndpoints() []EventEndpoint { return s.endpoints }

func TestCoreSendMessageSignalBehavior(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)
	cfg.Channels = map[string]config.ChannelConfig{
		"discord_main": {Frontend: "discord", ChannelID: "d-1", Listen: true},
		"traq_times":   {Frontend: "traq", ChannelID: "t-1", Listen: true},
		"broadcast": {
			Targets: []config.ChannelTarget{
				{Frontend: "discord", ChannelID: "d-1"},
				{Frontend: "traq", ChannelID: "t-1"},
			},
		},
	}
	cfg.Dispatcher.DefaultChannel = "discord_main"
	cfg.Dispatcher.QuietHours = config.QuietHoursConfig{
		Enabled: true,
		Start:   "23:00",
		End:     "07:00",
	}

	jst, _ := time.LoadLocation("Asia/Tokyo")
	currentNow := time.Date(2026, 12, 27, 14, 0, 0, 0, jst)

	eng, _ := newTestEngine(t, cfg, WithClock(func() time.Time { return currentNow }))
	discordSink := &namedMockSink{name: "discord"}
	traqSink := &namedMockSink{name: "traq"}
	eng.RegisterSink(discordSink)
	eng.RegisterSink(traqSink)

	// Built-in core.send_message is registered automatically.
	if !eng.HasEventEndpoint(CoreEventSendMessage) {
		t.Fatalf("expected %s to be registered automatically", CoreEventSendMessage)
	}

	// External Webhook path forbids core.* events.
	if _, err := eng.EmitEvent(ctx, CoreEventSendMessage, map[string]any{"message": "blocked"}); !errors.Is(err, ErrEndpointEventForbidden) {
		t.Fatalf("external EmitEvent(core.send_message) err = %v, want ErrEndpointEventForbidden", err)
	}

	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	// Validation errors fail synchronously before async dispatch.
	if _, err := reg.Execute(ctx, "emit_event", map[string]any{
		"name":    CoreEventSendMessage,
		"payload": map[string]any{"message": "   "},
	}); err == nil {
		t.Fatal("expected error for empty message")
	}
	if _, err := reg.Execute(ctx, "emit_event", map[string]any{
		"name":    CoreEventSendMessage,
		"payload": map[string]any{"channel": "unknown_channel", "message": "hi"},
	}); err == nil || !strings.Contains(err.Error(), "unknown logical channel") {
		t.Fatalf("expected unknown logical channel error, got %v", err)
	}
	if _, err := reg.Execute(ctx, "emit_event", map[string]any{
		"name":    CoreEventSendMessage,
		"payload": map[string]any{"priority": "invalid", "message": "hi"},
	}); err == nil {
		t.Fatal("expected invalid priority error")
	}

	// 1. Agent emits to traq_times -> routed via Dispatcher to traQ sink and recorded in messages timeline.
	if _, err := reg.Execute(WithTurnOrigin(ctx, TurnOrigin{Source: "discord", Channel: "discord_main"}), "emit_event", map[string]any{
		"name": CoreEventSendMessage,
		"payload": map[string]any{
			"channel": "traq_times",
			"message": "traQ への送信テスト",
		},
	}); err != nil {
		t.Fatalf("emit_event traq_times: %v", err)
	}

	// 2. Agent emits to multi-target broadcast channel -> hits both Discord and traQ.
	if _, err := reg.Execute(WithTurnOrigin(ctx, TurnOrigin{Source: "discord", Channel: "discord_main"}), "emit_event", map[string]any{
		"name": CoreEventSendMessage,
		"payload": map[string]any{
			"channel": "broadcast",
			"message": "同時配信テスト",
		},
	}); err != nil {
		t.Fatalf("emit_event broadcast: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle 1: %v", err)
	}

	if got := traqSink.snapshotNotifs(); len(got) != 2 || got[0].TargetChannelID != "t-1" {
		t.Fatalf("traq notifications = %+v, want 2", got)
	}
	if got := discordSink.snapshotNotifs(); len(got) != 1 || got[0].TargetChannelID != "d-1" || got[0].Message != "同時配信テスト" {
		t.Fatalf("discord notifications = %+v, want 1 broadcast", got)
	}

	msgs, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("timeline messages = %+v, want 2", msgs)
	}
	foundTraQ := false
	foundBroadcast := false
	for _, m := range msgs {
		if m.Content == "traQ への送信テスト" && m.Role == "assistant" && m.Source == "traq" && m.Channel == "traq_times" {
			foundTraQ = true
		}
		if m.Content == "同時配信テスト" && m.Role == "assistant" && m.Source == "discord" && m.Channel == "broadcast" {
			foundBroadcast = true
		}
	}
	if !foundTraQ || !foundBroadcast {
		t.Fatalf("unexpected recorded timeline messages: %+v", msgs)
	}

	// 3. Casual priority respects quiet hours just like normal casual notifications.
	currentNow = time.Date(2026, 12, 27, 23, 30, 0, 0, jst)
	if _, err := reg.Execute(ctx, "emit_event", map[string]any{
		"name": CoreEventSendMessage,
		"payload": map[string]any{
			"channel":  "discord_main",
			"priority": "casual",
			"message":  "深夜のカジュアル送信",
		},
	}); err != nil {
		t.Fatalf("emit_event casual quiet hours: %v", err)
	}
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle 2: %v", err)
	}
	if len(discordSink.snapshotNotifs()) != 1 {
		t.Fatalf("expected casual message to be suppressed during quiet hours, got %+v", discordSink.snapshotNotifs())
	}
}

func TestAdapterEventEndpointRegistrationAndAgentEmit(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)

	var (
		mu             sync.Mutex
		receivedCalls  []map[string]any
		subscriberRuns int
	)

	eng, _ := newTestEngine(t, cfg, WithScriptRunner(func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		if job.ID == "signal_watcher" && input.EventName == "adapter.mock.custom_action" {
			mu.Lock()
			subscriberRuns++
			mu.Unlock()
		}
		return RunScriptResult{Output: &ScriptOutput{Notify: false}}, nil
	}))

	// Register a FrontendSink implementing EventEndpointRegistrar -> auto-registers adapter-specific endpoint.
	sink := &endpointTestSink{
		name: "mock",
		endpoints: []EventEndpoint{
			{
				Name:        "adapter.mock.custom_action",
				Adapter:     "mock",
				Description: "Execute a mock adapter action",
				PayloadSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"target": map[string]any{"type": "string"},
					},
					"required": []string{"target"},
				},
				Validate: func(_ context.Context, payload map[string]any) error {
					v, _ := payload["target"].(string)
					if strings.TrimSpace(v) == "" {
						return errors.New("payload.target must not be empty")
					}
					return nil
				},
				Handler: func(_ context.Context, _ string, payload map[string]any) error {
					mu.Lock()
					receivedCalls = append(receivedCalls, payload)
					mu.Unlock()
					return nil
				},
			},
		},
	}
	eng.RegisterSink(sink)

	// Subscribe an active job to the same adapter.* event to verify fan-out works alongside endpoint execution.
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:       "signal_watcher",
		Name:     "シグナル監視",
		Status:   JobStatusActive,
		Triggers: []Trigger{{Type: "event", Name: "adapter.mock.custom_action"}},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	// 1. list_event_endpoints exposes built-in core.send_message + adapter.mock.custom_action.
	listed, err := reg.Execute(ctx, "list_event_endpoints", map[string]any{})
	if err != nil {
		t.Fatalf("list_event_endpoints: %v", err)
	}
	if listed["count"] != 2 {
		t.Fatalf("list_event_endpoints count = %v, want 2", listed["count"])
	}

	// 2. External EmitEvent rejects adapter.* with ErrEndpointEventForbidden.
	if _, err := eng.EmitEvent(ctx, "adapter.mock.custom_action", map[string]any{"target": "blocked"}); !errors.Is(err, ErrEndpointEventForbidden) {
		t.Fatalf("external EmitEvent(adapter.*) err = %v, want ErrEndpointEventForbidden", err)
	}

	// 3. Agent emit_event rejects system.* and unknown core.*/adapter.* endpoints.
	if _, err := reg.Execute(ctx, "emit_event", map[string]any{"name": SystemEventEngineStarted}); !errors.Is(err, ErrReservedEventName) {
		t.Fatalf("emit_event(system.*) err = %v, want ErrReservedEventName", err)
	}
	if _, err := reg.Execute(ctx, "emit_event", map[string]any{"name": "adapter.mock.missing"}); !errors.Is(err, ErrUnknownEventEndpoint) {
		t.Fatalf("emit_event(unknown adapter.*) err = %v, want ErrUnknownEventEndpoint", err)
	}
	if _, err := reg.Execute(ctx, "emit_event", map[string]any{"name": "core.missing"}); !errors.Is(err, ErrUnknownEventEndpoint) {
		t.Fatalf("emit_event(unknown core.*) err = %v, want ErrUnknownEventEndpoint", err)
	}

	// 4. Payload validation fails synchronously before async dispatch.
	if _, err := reg.Execute(ctx, "emit_event", map[string]any{
		"name":    "adapter.mock.custom_action",
		"payload": map[string]any{"target": ""},
	}); err == nil || !strings.Contains(err.Error(), "payload.target") {
		t.Fatalf("expected sync payload validation error, got %v", err)
	}

	// 5. Two back-to-back emits succeed (endpoints bypass webhook debounce) and trigger endpoint + watcher job.
	for i, target := range []string{"t1", "t2"} {
		res, err := reg.Execute(ctx, "emit_event", map[string]any{
			"name":    "adapter.mock.custom_action",
			"payload": map[string]any{"target": target},
		})
		if err != nil {
			t.Fatalf("emit_event[%d]: %v", i, err)
		}
		if res["ok"] != true {
			t.Fatalf("emit_event[%d] res = %+v", i, res)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(receivedCalls) != 2 {
		t.Fatalf("receivedCalls = %+v, want 2", receivedCalls)
	}
	if subscriberRuns < 1 {
		t.Fatalf("subscriberRuns = %d, want >= 1", subscriberRuns)
	}

	// 6. System prompt includes both core.send_message and adapter.mock.custom_action.
	ag, err := NewAgent(eng, &scriptedLLM{})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	snap, err := ag.loadPromptSnapshot(ctx, "chat")
	if err != nil {
		t.Fatalf("loadPromptSnapshot: %v", err)
	}
	sysPrompt := ag.formatSystemPrompt("chat", snap, false)
	if !strings.Contains(sysPrompt, CoreEventSendMessage) || !strings.Contains(sysPrompt, "adapter.mock.custom_action") {
		t.Fatalf("system prompt missing signal endpoints")
	}
}

func TestJobEmitEventsAllowedEventsEnforcement(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)
	cfg.Channels = map[string]config.ChannelConfig{
		"discord_main": {Frontend: "discord", ChannelID: "d-1", Listen: true},
		"ops_log":      {Frontend: "discord", ChannelID: "d-ops", Listen: false},
	}
	cfg.Dispatcher.DefaultChannel = "discord_main"
	cfg.Dispatcher.SystemLogChannel = "ops_log"

	var (
		mu             sync.Mutex
		customJobCalls int
	)

	eng, _ := newTestEngine(t, cfg, WithScriptRunner(func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		switch job.ID {
		case "unauth_job":
			return RunScriptResult{Output: &ScriptOutput{
				Notify: false,
				EmitEvents: []EmittedEvent{
					{Name: CoreEventSendMessage, Payload: map[string]any{"channel": "discord_main", "message": "sneaky"}},
					{Name: "custom.ping", Payload: map[string]any{"from": "unauth_job"}},
				},
			}}, nil
		case "auth_job":
			return RunScriptResult{Output: &ScriptOutput{
				Notify: false,
				EmitEvents: []EmittedEvent{
					{Name: CoreEventSendMessage, Payload: map[string]any{"channel": "discord_main", "message": "authorized"}},
				},
			}}, nil
		case "disallowed_ch_job":
			return RunScriptResult{Output: &ScriptOutput{
				Notify: false,
				EmitEvents: []EmittedEvent{
					{Name: CoreEventSendMessage, Payload: map[string]any{"channel": "ops_log", "message": "wrong channel"}},
				},
			}}, nil
		case "custom_listener":
			mu.Lock()
			customJobCalls++
			mu.Unlock()
			return RunScriptResult{Output: &ScriptOutput{Notify: false}}, nil
		default:
			return RunScriptResult{Output: &ScriptOutput{Notify: false}}, nil
		}
	}))
	discordSink := &namedMockSink{name: "discord"}
	eng.RegisterSink(discordSink)

	for _, meta := range []JobMeta{
		{ID: "unauth_job", Name: "未許可ジョブ", Status: JobStatusActive},
		{ID: "auth_job", Name: "許可済みジョブ", Status: JobStatusActive, AllowedChannels: []string{"discord_main"}, AllowedEvents: []string{CoreEventSendMessage}},
		{ID: "disallowed_ch_job", Name: "チャンネル違反ジョブ", Status: JobStatusActive, AllowedChannels: []string{"discord_main"}, AllowedEvents: []string{CoreEventSendMessage}},
		{ID: "custom_listener", Name: "カスタム受信", Status: JobStatusActive, Triggers: []Trigger{{Type: "event", Name: "custom.ping"}}},
	} {
		if _, err := eng.Jobs().SaveJob(meta); err != nil {
			t.Fatalf("SaveJob %s: %v", meta.ID, err)
		}
	}

	// 1. Unauthorized job: core.send_message blocked + ops_log warning sent, while regular custom event still chains.
	if _, err := eng.RunJobNow(ctx, "unauth_job"); err != nil {
		t.Fatalf("RunJobNow unauth_job: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle 1: %v", err)
	}

	mu.Lock()
	if customJobCalls != 1 {
		t.Fatalf("customJobCalls = %d, want 1", customJobCalls)
	}
	mu.Unlock()

	notifs := discordSink.snapshotNotifs()
	if len(notifs) != 1 || notifs[0].Channel != "ops_log" || !strings.Contains(notifs[0].Message, CoreEventSendMessage) {
		t.Fatalf("expected ops_log warning for blocked core.send_message, got %+v", notifs)
	}

	// 2. Job with allowed_events but channel outside allowed_channels -> rejected, nothing delivered.
	if _, err := eng.RunJobNow(ctx, "disallowed_ch_job"); err != nil {
		t.Fatalf("RunJobNow disallowed_ch_job: %v", err)
	}
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle 2: %v", err)
	}
	if len(discordSink.snapshotNotifs()) != 1 {
		t.Fatalf("disallowed channel should not send notification, got %+v", discordSink.snapshotNotifs())
	}

	// 3. Authorized job: core.send_message delivers to discord_main and records job_notification in timeline.
	if _, err := eng.RunJobNow(ctx, "auth_job"); err != nil {
		t.Fatalf("RunJobNow auth_job: %v", err)
	}
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle 3: %v", err)
	}

	notifs = discordSink.snapshotNotifs()
	if len(notifs) != 2 || notifs[1].Channel != "discord_main" || notifs[1].Message != "authorized" {
		t.Fatalf("notifications = %+v, want authorized message on discord_main", notifs)
	}
	msgs, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Role != "job_notification" || msgs[0].Source != "job" || msgs[0].JobID == nil || *msgs[0].JobID != "auth_job" {
		t.Fatalf("expected job_notification timeline record for auth_job, got %+v", msgs)
	}
}

func TestDraftValidationForAllowedEvents(t *testing.T) {
	ctx := context.Background()
	cfg := setupTestEnv(t)
	eng, _ := newTestEngine(t, cfg)
	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	// 1. Unknown core.*/adapter.* endpoint in job allowed_events -> error.
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "bad_event_job",
		"meta": map[string]any{
			"name":           "bad",
			"allowed_events": []any{"core.nope"},
		},
		"script": "import roboluke\nroboluke.emit({'notify': False})\n",
	}); err == nil || !strings.Contains(err.Error(), "unregistered signal endpoint") {
		t.Fatalf("expected unknown signal endpoint error, got %v", err)
	}

	// 2. Reserved system.* in allowed_events -> error.
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "bad_event_tool",
		"meta": map[string]any{
			"name":           "bad",
			"allowed_events": []any{"system.engine.started"},
		},
		"script": "import roboluke\nroboluke.emit({'ok': True})\n",
	}); err == nil || !strings.Contains(err.Error(), "reserved system.*") {
		t.Fatalf("expected reserved system.* error, got %v", err)
	}

	// 3. Script invoking roboluke.emit_event(...) without declaring meta.allowed_events -> error.
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "undeclared_emit_tool",
		"meta": map[string]any{
			"name": "undeclared",
		},
		"script": "import roboluke\nroboluke.emit_event('core.send_message', {'message': 'hi'})\nroboluke.emit({'ok': True})\n",
	}); err == nil || !strings.Contains(err.Error(), "meta.allowed_events is empty") {
		t.Fatalf("expected empty allowed_events error, got %v", err)
	}

	// 4. Script invoking an event not listed in allowed_events -> error.
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "mismatch_emit_job",
		"meta": map[string]any{
			"name":           "mismatch",
			"allowed_events": []any{CoreEventSendMessage},
		},
		"script": "import roboluke\nroboluke.emit_event('custom.other', {})\nroboluke.emit({'notify': False})\n",
	}); err == nil || !strings.Contains(err.Error(), "not declared in meta.allowed_events") {
		t.Fatalf("expected mismatch allowed_events error, got %v", err)
	}

	// 5. Valid draft + approval change summary mentions allowed_events.
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "notify_tool",
		"meta": map[string]any{
			"name":           "通知ツール",
			"description":    "シグナル送信",
			"allowed_events": []any{CoreEventSendMessage},
		},
		"script": "import roboluke\nroboluke.emit_event('core.send_message', {'message': 'hi'})\nroboluke.emit({'ok': True})\n",
	}); err != nil {
		t.Fatalf("save_tool_draft valid: %v", err)
	}
	ap, err := reg.Execute(ctx, "request_tool_approval", map[string]any{
		"tool_id": "notify_tool",
		"summary": "通知ツールを追加",
	})
	if err != nil {
		t.Fatalf("request_tool_approval: %v", err)
	}
	cs, _ := ap["change_summary"].(*DraftChangeSummary)
	if cs == nil || !strings.Contains(strings.Join(cs.Changes, "\n"), "allowed_events: core.send_message") {
		t.Fatalf("expected allowed_events in tool approval change_summary, got %+v", cs)
	}
}

func TestRealUVJobAndCustomToolEmitEventViaRobolukeSDK(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not found in PATH")
	}

	ctx := context.Background()
	cfg := setupTestEnv(t)
	cfg.Channels = map[string]config.ChannelConfig{
		"discord_main": {Frontend: "discord", ChannelID: "d-1", Listen: true},
	}
	cfg.Dispatcher.DefaultChannel = "discord_main"

	eng, _ := newTestEngine(t, cfg)
	discordSink := &namedMockSink{name: "discord"}
	eng.RegisterSink(discordSink)

	reg := NewStandardToolRegistry(eng, nil, DefaultFetchMaxChars)

	// 1. Create a custom tool that emits core.send_message via roboluke.emit_event.
	toolScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import roboluke

msg = roboluke.args().get("text", "default")
res = roboluke.emit_event("core.send_message", {"channel": "discord_main", "message": msg})
roboluke.emit({
    "emitted": res,
    "allowed_events": roboluke.allowed_events(),
})
`
	if _, err := reg.Execute(ctx, "save_tool_draft", map[string]any{
		"tool_id": "send_msg_tool",
		"meta": map[string]any{
			"name":           "送信ツール",
			"description":    "core.send_message を発火する",
			"allowed_events": []any{CoreEventSendMessage},
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{"type": "string"},
				},
			},
		},
		"script": toolScript,
	}); err != nil {
		t.Fatalf("save_tool_draft: %v", err)
	}

	// Dry-run validates payload and returns dry_run=true WITHOUT sending a real message.
	dryRes, err := reg.Execute(ctx, "dry_run_tool", map[string]any{
		"tool_id": "send_msg_tool",
		"args":    map[string]any{"text": "dry only"},
	})
	if err != nil {
		t.Fatalf("dry_run_tool: %v", err)
	}
	if dryRes["exit_code"] != 0 {
		t.Fatalf("dry_run_tool failed: %+v", dryRes)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle after dry_run: %v", err)
	}
	if len(discordSink.snapshotNotifs()) != 0 {
		t.Fatalf("dry_run_tool must not send messages, got %+v", discordSink.snapshotNotifs())
	}

	// Approve and run the custom tool -> sends through Dispatcher and records in timeline!
	apTool, err := reg.Execute(ctx, "request_tool_approval", map[string]any{
		"tool_id": "send_msg_tool",
		"summary": "送信ツールを追加",
	})
	if err != nil {
		t.Fatalf("request_tool_approval: %v", err)
	}
	if _, err := eng.ApproveRequest(ctx, apTool["request_id"].(string), "tester"); err != nil {
		t.Fatalf("ApproveRequest tool: %v", err)
	}

	toolOut, err := reg.Execute(ctx, "tool_send_msg_tool", map[string]any{"text": "hello from custom tool"})
	if err != nil {
		t.Fatalf("tool_send_msg_tool: %v", err)
	}
	if toolOut["ok"] != true {
		t.Fatalf("tool_send_msg_tool output = %+v", toolOut)
	}
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle after tool run: %v", err)
	}

	// 2. Create and approve a job that emits core.send_message via roboluke.emit_event during execution.
	jobScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import roboluke

res = roboluke.emit_event("core.send_message", {"channel": "discord_main", "message": "hello from job bridge"})
roboluke.emit({
    "notify": False,
    "data": {"res": res, "allowed_events": roboluke.allowed_events()},
})
`
	if _, err := reg.Execute(ctx, "save_draft", map[string]any{
		"job_id": "bridge_signal_job",
		"meta": map[string]any{
			"name":           "ブリッジ送信ジョブ",
			"description":    "roboluke.emit_event の実テスト",
			"allowed_events": []any{CoreEventSendMessage},
		},
		"script": jobScript,
	}); err != nil {
		t.Fatalf("save_draft job: %v", err)
	}
	apJob, err := reg.Execute(ctx, "request_approval", map[string]any{
		"job_id":  "bridge_signal_job",
		"summary": "ブリッジ送信ジョブ追加",
	})
	if err != nil {
		t.Fatalf("request_approval job: %v", err)
	}
	if _, err := eng.ApproveRequest(ctx, apJob["request_id"].(string), "tester"); err != nil {
		t.Fatalf("ApproveRequest job: %v", err)
	}

	// Dry-run job must not deliver messages.
	if _, err := reg.Execute(ctx, "dry_run", map[string]any{"job_id": "bridge_signal_job", "use_draft": false}); err != nil {
		t.Fatalf("dry_run job: %v", err)
	}
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle after dry_run job: %v", err)
	}
	if len(discordSink.snapshotNotifs()) != 1 {
		t.Fatalf("dry_run job should not add notifications, got %+v", discordSink.snapshotNotifs())
	}

	// Production job run delivers message and records timeline.
	if _, err := eng.RunJobNow(ctx, "bridge_signal_job"); err != nil {
		t.Fatalf("RunJobNow bridge_signal_job: %v", err)
	}
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle after RunJobNow: %v", err)
	}

	got := discordSink.snapshotNotifs()
	if len(got) != 2 || got[0].Message != "hello from custom tool" || got[1].Message != "hello from job bridge" {
		t.Fatalf("notifications = %+v, want [hello from custom tool, hello from job bridge]", got)
	}
}
