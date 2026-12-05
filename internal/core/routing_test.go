package core

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

type namedMockSink struct {
	name      string
	mu        sync.Mutex
	notifs    []Notification
	approvals []ApprovalPrompt
}

func (s *namedMockSink) Name() string { return s.name }

func (s *namedMockSink) SendNotification(_ context.Context, n Notification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifs = append(s.notifs, n)
	return nil
}

func (s *namedMockSink) SendApprovalRequest(_ context.Context, req ApprovalPrompt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.approvals = append(s.approvals, req)
	return nil
}

func (s *namedMockSink) snapshotNotifs() []Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Notification, len(s.notifs))
	copy(out, s.notifs)
	return out
}

func (s *namedMockSink) snapshotApprovals() []ApprovalPrompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ApprovalPrompt, len(s.approvals))
	copy(out, s.approvals)
	return out
}

func newMultiFrontendTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Paths.DataDir = dir + "/data"
	cfg.Paths.JobsDir = dir + "/jobs"
	cfg.Paths.ToolsDir = dir + "/tools"
	cfg.Paths.UVCacheDir = dir + "/uv-cache"
	cfg.Paths.JobSecretsFile = dir + "/data/job_secrets.env"
	cfg.Dispatcher.QuietHours.Enabled = false
	cfg.Dispatcher.CasualCooldownMinutes = 0
	cfg.Dispatcher.CasualDailyLimit = 20
	cfg.Channels = map[string]config.ChannelConfig{
		"discord_main": {
			Description: "Discord メイン",
			Frontend:    "discord",
			ChannelID:   "disc-111",
		},
		"traq_times": {
			Description: "traQ 分報",
			Frontend:    "traq",
			ChannelID:   "traq-uuid-1",
		},
		"approval": {
			Description: "承認専用",
			Frontend:    "discord",
			ChannelID:   "disc-approve",
		},
		"ops_log": {
			Description: "運用ログ",
			Frontend:    "discord",
			ChannelID:   "disc-ops",
		},
		"urgent": {
			Description: "緊急マルチ配信",
			Targets: []config.ChannelTarget{
				{Frontend: "discord", ChannelID: "disc-ops"},
				{Frontend: "traq", ChannelID: "traq-uuid-1"},
			},
		},
	}
	cfg.Dispatcher.DefaultChannel = "discord_main"
	cfg.Dispatcher.ApprovalChannel = "approval"
	cfg.Dispatcher.SystemLogChannel = "ops_log"
	cfg.Dispatcher.UrgentChannel = "urgent"
	return cfg
}

func TestDispatcherLogicalChannelRouting(t *testing.T) {
	ctx := context.Background()
	cfg := newMultiFrontendTestConfig(t)
	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer coreDB.Close()

	eng, err := NewEngine(cfg, coreDB)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	disc := &namedMockSink{name: "discord"}
	traq := &namedMockSink{name: "traq"}
	eng.RegisterSink(disc)
	eng.RegisterSink(traq)

	// 1. Notification to traq_times goes ONLY to traq with resolved TargetChannelID.
	res, err := eng.Dispatcher().DispatchNotification(ctx, Notification{
		JobID:    "j1",
		Channel:  "traq_times",
		Priority: PriorityCasual,
		Message:  "traQ宛て",
	})
	if err != nil || !res.Delivered {
		t.Fatalf("DispatchNotification(traq_times) = %+v, err=%v", res, err)
	}
	if len(disc.snapshotNotifs()) != 0 {
		t.Fatalf("discord should not receive traq_times notification, got %+v", disc.snapshotNotifs())
	}
	traqNotifs := traq.snapshotNotifs()
	if len(traqNotifs) != 1 || traqNotifs[0].TargetChannelID != "traq-uuid-1" || traqNotifs[0].Channel != "traq_times" {
		t.Fatalf("unexpected traq notifications: %+v", traqNotifs)
	}

	// 2. Approval request goes ONLY to discord's approval channel.
	if err := eng.Dispatcher().DispatchApprovalRequest(ctx, ApprovalPrompt{
		RequestID: "req-1",
		JobID:     "j1",
		Summary:   "test",
		Payload:   "{}",
	}); err != nil {
		t.Fatalf("DispatchApprovalRequest: %v", err)
	}
	if len(traq.snapshotApprovals()) != 0 {
		t.Fatalf("traq should not receive approval request, got %+v", traq.snapshotApprovals())
	}
	discApprovals := disc.snapshotApprovals()
	if len(discApprovals) != 1 || discApprovals[0].TargetChannelID != "disc-approve" || discApprovals[0].Channel != "approval" {
		t.Fatalf("unexpected discord approvals: %+v", discApprovals)
	}

	// 3. Multi-target channel (urgent) delivers to both frontends.
	res, err = eng.Dispatcher().DispatchNotification(ctx, Notification{
		JobID:    "j2",
		Priority: PriorityUrgent,
		Message:  "緊急通知",
	})
	if err != nil || !res.Delivered {
		t.Fatalf("DispatchNotification(urgent) = %+v, err=%v", res, err)
	}
	if len(disc.snapshotNotifs()) != 1 || disc.snapshotNotifs()[0].TargetChannelID != "disc-ops" {
		t.Fatalf("unexpected discord urgent notifs: %+v", disc.snapshotNotifs())
	}
	if len(traq.snapshotNotifs()) != 2 || traq.snapshotNotifs()[1].TargetChannelID != "traq-uuid-1" {
		t.Fatalf("unexpected traq urgent notifs: %+v", traq.snapshotNotifs())
	}
}

func TestJobAllowedChannelsEnforcementAndMultiChannelDispatch(t *testing.T) {
	ctx := context.Background()
	cfg := newMultiFrontendTestConfig(t)
	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer coreDB.Close()

	var nextOut ScriptOutput
	mockRunner := func(_ context.Context, _ *config.Config, _ JobMeta, _ RunScriptInput) (RunScriptResult, error) {
		out := nextOut
		return RunScriptResult{
			Output:   &out,
			ExitCode: 0,
		}, nil
	}

	eng, err := NewEngine(cfg, coreDB, WithScriptRunner(mockRunner))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	disc := &namedMockSink{name: "discord"}
	traq := &namedMockSink{name: "traq"}
	eng.RegisterSink(disc)
	eng.RegisterSink(traq)

	// Reject unknown channel name when saving job.
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:              "bad_ch_job",
		Status:          JobStatusActive,
		AllowedChannels: []string{"nonexistent"},
	}); err == nil {
		t.Fatalf("expected SaveJob to reject unknown channel in allowed_channels")
	}

	// Valid job allowed to send to ops_log (default) and traq_times.
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:              "multi_ch_job",
		Name:            "マルチ通知ジョブ",
		Status:          JobStatusActive,
		AllowedChannels: []string{"ops_log", "traq_times"},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	// Case A: Script omits channel -> defaults to allowed_channels[0] ("ops_log").
	nextOut = ScriptOutput{Notify: true, Mode: "direct", Priority: PriorityCasual, Message: "既定先へ"}
	if _, err := eng.RunJobNow(ctx, "multi_ch_job"); err != nil {
		t.Fatalf("RunJobNow default: %v", err)
	}
	if len(disc.snapshotNotifs()) != 1 || disc.snapshotNotifs()[0].TargetChannelID != "disc-ops" {
		t.Fatalf("expected default ops_log on discord, got %+v", disc.snapshotNotifs())
	}
	if len(traq.snapshotNotifs()) != 0 {
		t.Fatalf("expected no traq notif for default, got %+v", traq.snapshotNotifs())
	}

	// Case B: Script specifies channels: ["ops_log", "traq_times"] -> delivers to both!
	nextOut = ScriptOutput{Notify: true, Mode: "direct", Priority: PriorityCasual, Channels: []string{"ops_log", "traq_times"}, Message: "両方へ"}
	if _, err := eng.RunJobNow(ctx, "multi_ch_job"); err != nil {
		t.Fatalf("RunJobNow multi: %v", err)
	}
	if len(disc.snapshotNotifs()) != 2 || len(traq.snapshotNotifs()) != 1 {
		t.Fatalf("expected both sinks to receive multi-channel post, disc=%d traq=%d", len(disc.snapshotNotifs()), len(traq.snapshotNotifs()))
	}

	// Case C: Script tries to post to disallowed channel "discord_main" -> blocked + system log alert!
	nextOut = ScriptOutput{Notify: true, Mode: "direct", Priority: PriorityCasual, Channel: "discord_main", Message: "許可外"}
	if _, err := eng.RunJobNow(ctx, "multi_ch_job"); err != nil {
		t.Fatalf("RunJobNow disallowed: %v", err)
	}
	discNotifs := disc.snapshotNotifs()
	lastDisc := discNotifs[len(discNotifs)-1]
	if lastDisc.TargetChannelID != "disc-ops" || !strings.Contains(lastDisc.Message, "ブロックしました") {
		t.Fatalf("expected rejection alert on ops_log, got %+v", lastDisc)
	}
}

func TestAgentPromptSeparatesPrimaryAndCrossFrontendTimeline(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	cfg := newMultiFrontendTestConfig(t)
	cfg.Bot.HistoryLimit = 2
	cfg.Bot.CrossFrontendHistoryLimit = 2

	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer coreDB.Close()

	eng, err := NewEngine(cfg, coreDB, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Record 1 discord message, then 5 high-volume traQ messages.
	if _, err := eng.RecordUserMessage(ctx, "discord", "discord_main", "Discordで作業中の大事な相談"); err != nil {
		t.Fatalf("RecordUserMessage discord: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := eng.RecordUserMessage(ctx, "traq", "traq_times", "traQの大量つぶやき "+string(rune('A'+i))); err != nil {
			t.Fatalf("RecordUserMessage traq %d: %v", i, err)
		}
	}

	mock := &scriptedLLM{
		responses: []llm.GenerateResponse{{Text: "了解！"}},
	}
	agent, err := NewAgent(eng, mock)
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	eng.SetAgent(agent)

	// Now user chats on Discord: Discord's earlier message must NOT be evicted by the 5 traQ messages!
	reply, err := eng.HandleIncomingMessage(ctx, IncomingMessage{
		Source:    "discord",
		Channel:   "discord_main",
		Content:   "さっきの続きお願い",
		Addressed: true,
	})
	if err != nil || reply.Action != ReplyActionReply {
		t.Fatalf("HandleIncomingMessage = %+v, err=%v", reply, err)
	}

	reqs := mock.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 LLM request, got %d", len(reqs))
	}
	req := reqs[0]
	if !strings.Contains(req.SystemPrompt, "## 利用可能な論理チャンネル (channels)") || !strings.Contains(req.SystemPrompt, "traq_times [traq]") {
		t.Errorf("system prompt missing logical channels list:\n%s", req.SystemPrompt)
	}
	userMsg := req.Messages[0].Text
	if !strings.Contains(userMsg, "入力元: discord (論理チャンネル: discord_main)") {
		t.Errorf("user prompt missing turn origin:\n%s", userMsg)
	}
	if !strings.Contains(userMsg, "Discordで作業中の大事な相談") {
		t.Errorf("Discord message was evicted from primary timeline:\n%s", userMsg)
	}
	if !strings.Contains(userMsg, "## 他フロントエンドの直近ログ（参考）") || !strings.Contains(userMsg, "traq/traq_times user] traQの大量つぶやき E") {
		t.Errorf("missing cross-frontend reference timeline:\n%s", userMsg)
	}
	// Because CrossFrontendHistoryLimit=2, oldest traQ messages A, B, C should not appear.
	if strings.Contains(userMsg, "traQの大量つぶやき A") {
		t.Errorf("cross-frontend reference exceeded limit:\n%s", userMsg)
	}
}

func TestReminderDefaultsToOriginLogicalChannel(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	cfg := newMultiFrontendTestConfig(t)
	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer coreDB.Close()

	eng, err := NewEngine(cfg, coreDB, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	reg := NewStandardToolRegistry(eng, nil, 0)
	originCtx := WithTurnOrigin(ctx, TurnOrigin{Source: "traq", Channel: "traq_times"})
	out, err := reg.Execute(originCtx, "create_reminder", map[string]any{
		"message": "traQでリマインド",
		"after":   "10m",
	})
	if err != nil {
		t.Fatalf("create_reminder: %v", err)
	}
	if out["channel"] != "traq_times" {
		t.Fatalf("expected reminder channel to default to traq_times, got %v", out["channel"])
	}
}
