package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"roboluked/internal/config"
	"roboluked/internal/core"
	"roboluked/internal/db"
	"roboluked/internal/llm"
)

type sentMessage struct {
	channelID string
	content   string
	complex   *discordgo.MessageSend
	replyTo   string
}

type sentReaction struct {
	channelID string
	messageID string
	emoji     string
}

type fakeDiscordSession struct {
	mu               sync.Mutex
	sent             []sentMessage
	typing           []string
	reactions        []sentReaction
	interactions     []*discordgo.InteractionResponse
	interactionEdits []*discordgo.WebhookEdit
}

func (f *fakeDiscordSession) ChannelMessageSend(channelID, content string, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("msg-%d", len(f.sent)+1)
	f.sent = append(f.sent, sentMessage{channelID: channelID, content: content})
	return &discordgo.Message{ID: id, ChannelID: channelID, Content: content}, nil
}

func (f *fakeDiscordSession) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	replyTo := ""
	if data != nil && data.Reference != nil {
		replyTo = data.Reference.MessageID
	}
	id := fmt.Sprintf("msg-complex-%d", len(f.sent)+1)
	f.sent = append(f.sent, sentMessage{channelID: channelID, content: data.Content, complex: data, replyTo: replyTo})
	return &discordgo.Message{ID: id, ChannelID: channelID, Content: data.Content}, nil
}

func (f *fakeDiscordSession) ChannelTyping(channelID string, _ ...discordgo.RequestOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.typing = append(f.typing, channelID)
	return nil
}

func (f *fakeDiscordSession) typingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.typing)
}

func (f *fakeDiscordSession) MessageReactionAdd(channelID, messageID, emojiID string, _ ...discordgo.RequestOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reactions = append(f.reactions, sentReaction{channelID: channelID, messageID: messageID, emoji: emojiID})
	return nil
}

func (f *fakeDiscordSession) InteractionRespond(_ *discordgo.Interaction, resp *discordgo.InteractionResponse, _ ...discordgo.RequestOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interactions = append(f.interactions, resp)
	return nil
}

func (f *fakeDiscordSession) InteractionResponseEdit(_ *discordgo.Interaction, edit *discordgo.WebhookEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interactionEdits = append(f.interactionEdits, edit)
	return &discordgo.Message{ID: "msg-edited"}, nil
}

func (f *fakeDiscordSession) Open() error  { return nil }
func (f *fakeDiscordSession) Close() error { return nil }

type mockLLM struct {
	mu        sync.Mutex
	calls     atomic.Int32
	responses []llm.GenerateResponse
	requests  []llm.GenerateRequest
	onCall    func(call int32)
}

func (m *mockLLM) Generate(_ context.Context, req llm.GenerateRequest) (llm.GenerateResponse, error) {
	n := m.calls.Add(1)
	if m.onCall != nil {
		m.onCall(n)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, req)
	if len(m.responses) == 0 {
		return llm.GenerateResponse{Text: `{"action":"silent"}`}, nil
	}
	r := m.responses[0]
	m.responses = m.responses[1:]
	return r, nil
}

func (m *mockLLM) Requests() []llm.GenerateRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]llm.GenerateRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

func setupDiscordTest(t *testing.T, llmClient llm.Client) (*Adapter, *fakeDiscordSession, *core.Engine) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.JobsDir = filepath.Join(root, "jobs")
	cfg.Paths.UVCacheDir = filepath.Join(root, "uv-cache")
	cfg.Bot.Names = []string{"相棒", "アシスタント"}
	cfg.Discord.Enabled = true
	cfg.Channels = map[string]config.ChannelConfig{
		"default": {Frontend: "discord", ChannelID: "ch-default-111", Listen: true},
		"urgent":  {Frontend: "discord", ChannelID: "ch-urgent-222", Listen: true},
		"cmd":     {Frontend: "discord", ChannelID: "ch-cmd", Listen: true},
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}

	coreDB, err := db.Open(context.Background(), cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	runner := func(_ context.Context, _ *config.Config, job core.JobMeta, _ core.RunScriptInput) (core.RunScriptResult, error) {
		return core.RunScriptResult{Output: &core.ScriptOutput{Notify: false, Message: "ran " + job.ID}}, nil
	}
	eng, err := core.NewEngine(cfg, coreDB, core.WithScriptRunner(runner))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if llmClient != nil {
		ag, err := core.NewAgent(eng, llmClient)
		if err != nil {
			t.Fatalf("NewAgent: %v", err)
		}
		eng.SetAgent(ag)
	}

	sess := &fakeDiscordSession{}
	adapter := newAdapterWithSession(cfg, eng, sess, "bot-999")
	eng.RegisterSink(adapter)
	t.Cleanup(func() { _ = adapter.Close() })
	return adapter, sess, eng
}

func TestNewAdapterRejectsEmptyToken(t *testing.T) {
	cfg := config.Default()
	eng, err := core.NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := NewAdapter(cfg, eng, ""); !errors.Is(err, ErrDiscordTokenRequired) {
		t.Errorf("err = %v, want ErrDiscordTokenRequired", err)
	}
}

func TestDiscordSinkChannelRoutingAndApprovalButtons(t *testing.T) {
	adapter, sess, _ := setupDiscordTest(t, nil)
	ctx := context.Background()

	if err := adapter.SendNotification(ctx, core.Notification{
		Channel:  "default",
		Priority: core.PriorityCasual,
		Message:  "casual hello",
	}); err != nil {
		t.Fatalf("SendNotification default: %v", err)
	}
	if err := adapter.SendNotification(ctx, core.Notification{
		Channel:  "urgent",
		Priority: core.PriorityUrgent,
		Message:  "urgent alert",
	}); err != nil {
		t.Fatalf("SendNotification urgent: %v", err)
	}
	if err := adapter.SendApprovalRequest(ctx, core.ApprovalPrompt{
		RequestID: "apr_test1",
		JobID:     "weather_alert",
		Summary:   "朝の傘アラート追加",
	}); err != nil {
		t.Fatalf("SendApprovalRequest: %v", err)
	}

	if len(sess.sent) != 3 {
		t.Fatalf("sent count = %d, want 3", len(sess.sent))
	}
	if sess.sent[0].channelID != "ch-default-111" || sess.sent[0].content != "casual hello" {
		t.Errorf("sent[0] = %+v", sess.sent[0])
	}
	if sess.sent[1].channelID != "ch-urgent-222" || sess.sent[1].content != "urgent alert" {
		t.Errorf("sent[1] = %+v", sess.sent[1])
	}
	if sess.sent[2].complex == nil || len(sess.sent[2].complex.Components) != 1 {
		t.Fatalf("expected approval button row, got %+v", sess.sent[2])
	}
	row, ok := sess.sent[2].complex.Components[0].(discordgo.ActionsRow)
	if !ok || len(row.Components) != 2 {
		t.Fatalf("expected 2 buttons in ActionsRow, got %+v", sess.sent[2].complex.Components)
	}
	btnApprove := row.Components[0].(discordgo.Button)
	btnReject := row.Components[1].(discordgo.Button)
	if btnApprove.CustomID != "approval:approve:apr_test1" || btnReject.CustomID != "approval:reject:apr_test1" {
		t.Errorf("unexpected button CustomIDs: %q, %q", btnApprove.CustomID, btnReject.CustomID)
	}
}

func TestDiscordMessageRoutingAndFixedCommands(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: `{"action":"reply","text":"おはよう！元気だよ"}`},
			{Text: `{"action":"react","reaction":"👍"}`},
			{Text: `{"action":"silent"}`},
		},
	}
	adapter, sess, eng := setupDiscordTest(t, mock)
	ctx := context.Background()

	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:     "weather",
		Name:   "天気チェック",
		Status: core.JobStatusActive,
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	// 1. Bot's own / other bot messages are ignored completely.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-bot",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "other-bot", Bot: true},
		Content:   "相棒 聞こえる？",
	})
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-self",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "bot-999", Bot: false},
		Content:   "相棒 自分の発言",
	})

	// 2. Normal unaddressed message -> silently logged in messages, NO LLM call, NO Discord reply.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-normal",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "user-1"},
		Content:   "今日はラーメン食べようかな",
	})
	if mock.calls.Load() != 0 {
		t.Fatalf("LLM was called %d times on bot/unaddressed messages, want 0", mock.calls.Load())
	}
	if len(sess.sent) != 0 {
		t.Fatalf("expected no Discord replies yet, got %+v", sess.sent)
	}

	// 3. Fixed commands (/jobs, /pause, /resume, /run) handled directly without LLM.
	for _, cmd := range []string{"/jobs", "/pause weather", "/resume weather", "/run weather"} {
		adapter.handleMessageCreate(&discordgo.Message{
			ID:        "m-cmd",
			ChannelID: "ch-default-111",
			Author:    &discordgo.User{ID: "user-1"},
			Content:   cmd,
		})
	}
	if mock.calls.Load() != 0 {
		t.Fatalf("fixed commands must NEVER call LLM (calls=%d)", mock.calls.Load())
	}
	if len(sess.sent) != 4 {
		t.Fatalf("expected 4 command replies, got %d", len(sess.sent))
	}
	if !strings.Contains(sess.sent[0].content, "weather") ||
		!strings.Contains(sess.sent[1].content, "一時停止") ||
		!strings.Contains(sess.sent[2].content, "再開") ||
		!strings.Contains(sess.sent[3].content, "実行しました") {
		t.Errorf("unexpected command replies: %+v", sess.sent)
	}

	// 4. Mention -> invokes Agent -> "reply" (plain channel message when no newer message arrived).
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-mention",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "user-1"},
		Mentions:  []*discordgo.User{{ID: "bot-999"}},
		Content:   "<@bot-999> おはよう",
	})
	if len(sess.sent) != 5 || sess.sent[4].content != "おはよう！元気だよ" || sess.sent[4].replyTo != "" || sess.sent[4].complex != nil {
		t.Errorf("expected plain channel message when uninterrupted, got %+v", sess.sent)
	}

	// 5. Name match ("相棒") -> invokes Agent -> "react".
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-name-react",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "user-1"},
		Content:   "相棒、助かったよ！",
	})
	if len(sess.reactions) != 1 || sess.reactions[0].emoji != "👍" || sess.reactions[0].messageID != "m-name-react" {
		t.Errorf("expected reaction 👍, got %+v", sess.reactions)
	}

	// 6. Name match -> "silent" -> no extra reply or reaction.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-name-silent",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "user-1"},
		Content:   "アシスタントは静かにしてて",
	})
	if len(sess.sent) != 5 || len(sess.reactions) != 1 {
		t.Errorf("silent action should not send reply/reaction: sent=%d reactions=%d", len(sess.sent), len(sess.reactions))
	}

	// Verify messages table logged the unaddressed message + 3 addressed user messages + 1 assistant reply = 5.
	timeline, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 20, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(timeline) != 5 {
		t.Errorf("messages count = %d, want 5 (got %+v)", len(timeline), timeline)
	}
	if timeline[0].Content != "今日はラーメン食べようかな" {
		t.Errorf("first recorded message = %q, want unaddressed silent log", timeline[0].Content)
	}
}

func TestDiscordApprovalButtonInteractions(t *testing.T) {
	adapter, sess, eng := setupDiscordTest(t, nil)
	ctx := context.Background()

	// Create draft + approval request #1 (to approve).
	s1 := "print('{\"notify\": false}')\n"
	if err := eng.Jobs().SaveDraft("job_approve", &core.JobMeta{
		ID:     "job_approve",
		Name:   "承認テストジョブ",
		Status: core.JobStatusDraft,
	}, &s1); err != nil {
		t.Fatalf("SaveDraft 1: %v", err)
	}
	req1, err := eng.RequestApproval(ctx, "job_approve", "新規作成", "{}")
	if err != nil {
		t.Fatalf("RequestApproval 1: %v", err)
	}

	approveInteraction := &discordgo.Interaction{
		Type: discordgo.InteractionMessageComponent,
		Member: &discordgo.Member{
			User: &discordgo.User{ID: "u-owner"},
		},
		Data: discordgo.MessageComponentInteractionData{
			CustomID: approvalApprovePrefix + req1.RequestID,
		},
	}

	// Click Approve button -> deferred ACK first, then edit message & clear buttons.
	adapter.handleInteractionCreate(approveInteraction)
	if len(sess.interactions) != 1 || sess.interactions[0].Type != discordgo.InteractionResponseDeferredMessageUpdate {
		t.Fatalf("expected deferred ack first, got %+v", sess.interactions)
	}
	if len(sess.interactionEdits) != 1 || sess.interactionEdits[0].Content == nil || !strings.Contains(*sess.interactionEdits[0].Content, "承認完了") {
		t.Fatalf("approve edit = %+v", sess.interactionEdits)
	}
	if sess.interactionEdits[0].Components == nil || len(*sess.interactionEdits[0].Components) != 0 {
		t.Errorf("expected buttons cleared on finalized approve, got %+v", sess.interactionEdits[0].Components)
	}
	meta, err := eng.Jobs().GetJob("job_approve")
	if err != nil || meta.Status != core.JobStatusActive {
		t.Fatalf("promoted job = %+v (err=%v), want active", meta, err)
	}

	// Click Approve button a second time -> idempotent "すでに処理済み" and buttons cleared.
	adapter.handleInteractionCreate(approveInteraction)
	if len(sess.interactionEdits) != 2 || !strings.Contains(*sess.interactionEdits[1].Content, "すでに処理済み") {
		t.Fatalf("second approve edit = %+v", sess.interactionEdits)
	}
	if sess.interactionEdits[1].Components == nil || len(*sess.interactionEdits[1].Components) != 0 {
		t.Errorf("expected buttons cleared on already-resolved approve")
	}

	// Temporary failure during promotion leaves approval pending -> buttons MUST be preserved (Components == nil).
	s2 := "print('{\"notify\": false, \"message\": \"v2\"}')\n"
	if err := eng.Jobs().SaveDraft("job_approve", &core.JobMeta{
		ID:     "job_approve",
		Name:   "承認失敗リトライ",
		Status: core.JobStatusDraft,
	}, &s2); err != nil {
		t.Fatalf("SaveDraft retry: %v", err)
	}
	reqFail, err := eng.RequestApproval(ctx, "job_approve", "一時エラー検証", "{}")
	if err != nil {
		t.Fatalf("RequestApproval retry: %v", err)
	}
	jobDir, _ := eng.Jobs().JobDir("job_approve")
	blocker := filepath.Join(jobDir, "meta.json.prev")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatalf("mkdir blocker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blocker, "hold"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	adapter.handleInteractionCreate(&discordgo.Interaction{
		Type: discordgo.InteractionMessageComponent,
		User: &discordgo.User{ID: "u-owner"},
		Data: discordgo.MessageComponentInteractionData{
			CustomID: approvalApprovePrefix + reqFail.RequestID,
		},
	})
	if len(sess.interactionEdits) != 3 || !strings.Contains(*sess.interactionEdits[2].Content, "失敗") {
		t.Fatalf("failure edit = %+v", sess.interactionEdits)
	}
	if sess.interactionEdits[2].Components != nil {
		t.Errorf("buttons must be preserved (Components == nil) on temporary pending failure, got %+v", sess.interactionEdits[2].Components)
	}
	_ = os.RemoveAll(blocker)

	// Create draft + approval request #2 (to reject).
	if err := eng.Jobs().SaveDraft("job_reject", &core.JobMeta{
		ID:     "job_reject",
		Name:   "却下テストジョブ",
		Status: core.JobStatusDraft,
	}, &s1); err != nil {
		t.Fatalf("SaveDraft 2: %v", err)
	}
	req2, err := eng.RequestApproval(ctx, "job_reject", "却下予定", "{}")
	if err != nil {
		t.Fatalf("RequestApproval 2: %v", err)
	}
	adapter.handleInteractionCreate(&discordgo.Interaction{
		Type: discordgo.InteractionMessageComponent,
		User: &discordgo.User{ID: "u-owner"},
		Data: discordgo.MessageComponentInteractionData{
			CustomID: approvalRejectPrefix + req2.RequestID,
		},
	})
	if len(sess.interactionEdits) != 4 || !strings.Contains(*sess.interactionEdits[3].Content, "却下完了") {
		t.Fatalf("reject edit = %+v", sess.interactionEdits)
	}
	if sess.interactionEdits[3].Components == nil || len(*sess.interactionEdits[3].Components) != 0 {
		t.Errorf("expected buttons cleared on reject")
	}
	got2, err := eng.DB().GetApproval(ctx, req2.RequestID)
	if err != nil || got2.Status != db.ApprovalStatusRejected {
		t.Fatalf("rejected approval = %+v (err=%v)", got2, err)
	}
}

func TestDiscordAllowedUserAndChannelRestrictions(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: `{"action":"reply","text":"許可ユーザーへ応答"}`},
		},
	}
	adapter, sess, eng := setupDiscordTest(t, mock)
	adapter.cfg.Discord.AllowedUserIDs = []string{"owner-1"}
	adapter.cfg.Channels = map[string]config.ChannelConfig{
		"default": {Frontend: "discord", ChannelID: "ch-default-111", Listen: true},
	}
	ctx := context.Background()

	s1 := "print('{\"notify\": false}')\n"
	if err := eng.Jobs().SaveDraft("acl_job", &core.JobMeta{ID: "acl_job", Name: "ACL", Status: core.JobStatusDraft}, &s1); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	req, err := eng.RequestApproval(ctx, "acl_job", "ACL test", "{}")
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	sess.sent = nil // clear approval prompt message

	// 1. Unauthorized user in allowed channel -> ignored for chat, command, and approval button.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-unauth-chat",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "stranger-2"},
		Content:   "相棒 教えて",
	})
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-unauth-cmd",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "stranger-2"},
		Content:   "/jobs",
	})
	adapter.handleInteractionCreate(&discordgo.Interaction{
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: "ch-default-111",
		User:      &discordgo.User{ID: "stranger-2"},
		Data: discordgo.MessageComponentInteractionData{
			CustomID: approvalApprovePrefix + req.RequestID,
		},
	})

	// 2. Authorized user in disallowed channel -> ignored completely.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-bad-ch",
		ChannelID: "ch-other-999",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "相棒 別チャンネル",
	})

	if mock.calls.Load() != 0 {
		t.Fatalf("LLM called %d times for disallowed user/channel, want 0", mock.calls.Load())
	}
	if len(sess.sent) != 0 || len(sess.interactions) != 0 {
		t.Fatalf("unexpected discord activity for disallowed traffic: sent=%d interactions=%d", len(sess.sent), len(sess.interactions))
	}
	msgs, _ := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 20, nil)
	if len(msgs) != 0 {
		t.Fatalf("disallowed messages must not be recorded in DB, got %+v", msgs)
	}
	ap, _ := eng.DB().GetApproval(ctx, req.RequestID)
	if ap.Status != db.ApprovalStatusPending {
		t.Fatalf("unauthorized user mutated approval status to %q", ap.Status)
	}

	// 3. Authorized user in allowed channel -> processed normally.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-ok",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "相棒 おはよう",
	})
	if mock.calls.Load() != 1 || len(sess.sent) != 1 || sess.sent[0].content != "許可ユーザーへ応答" {
		t.Fatalf("expected normal response for allowed user/channel: calls=%d sent=%+v", mock.calls.Load(), sess.sent)
	}
}

func TestDiscordApprovalChangeSummaryAndArchiveRollbackCommands(t *testing.T) {
	adapter, sess, eng := setupDiscordTest(t, nil)
	ctx := context.Background()

	s1 := "print('{\"notify\": true, \"message\": \"v1\"}')\n"
	if err := eng.Jobs().SaveDraft("ops_job", &core.JobMeta{
		ID:       "ops_job",
		Name:     "運用ジョブ",
		Status:   core.JobStatusDraft,
		Triggers: []core.Trigger{{Type: "schedule", Expr: "@every 5m"}},
	}, &s1); err != nil {
		t.Fatalf("SaveDraft v1: %v", err)
	}
	req1, err := eng.RequestApproval(ctx, "ops_job", "初回作成", "{}")
	if err != nil {
		t.Fatalf("RequestApproval v1: %v", err)
	}
	if _, err := eng.Approve(ctx, req1.RequestID, "discord:owner"); err != nil {
		t.Fatalf("Approve v1: %v", err)
	}

	// Update schedule -> approval prompt should display "既存更新" and trigger diff.
	if _, _, err := eng.Jobs().SaveDraftPatch("ops_job", map[string]any{
		"triggers": []map[string]any{{"type": "schedule", "expr": "@every 10m"}},
	}, nil, false); err != nil {
		t.Fatalf("SaveDraftPatch v2: %v", err)
	}
	sess.sent = nil
	req2, err := eng.RequestApproval(ctx, "ops_job", "間隔を10分に変更", "{}")
	if err != nil {
		t.Fatalf("RequestApproval v2: %v", err)
	}
	if len(sess.sent) != 1 || !strings.Contains(sess.sent[0].content, "既存更新") || !strings.Contains(sess.sent[0].content, "@every 10m") {
		t.Fatalf("expected update change summary in approval prompt, got %+v", sess.sent)
	}
	if _, err := eng.Approve(ctx, req2.RequestID, "discord:owner"); err != nil {
		t.Fatalf("Approve v2: %v", err)
	}

	// Fixed commands: /jobs shows triggers, /rollback restores @every 5m, /archive archives job.
	sess.sent = nil
	for _, cmd := range []string{"/jobs", "/rollback ops_job", "/archive ops_job"} {
		adapter.handleMessageCreate(&discordgo.Message{
			ID:        "m-ops",
			ChannelID: "ch-default-111",
			Author:    &discordgo.User{ID: "owner-1"},
			Content:   cmd,
		})
	}
	if len(sess.sent) != 3 {
		t.Fatalf("expected 3 command replies, got %d (%+v)", len(sess.sent), sess.sent)
	}
	if !strings.Contains(sess.sent[0].content, "schedule(@every 10m)") {
		t.Errorf("/jobs reply should include trigger summary: %q", sess.sent[0].content)
	}
	if !strings.Contains(sess.sent[1].content, "ロールバックしました") {
		t.Errorf("/rollback reply = %q", sess.sent[1].content)
	}
	if !strings.Contains(sess.sent[2].content, "アーカイブしました") {
		t.Errorf("/archive reply = %q", sess.sent[2].content)
	}
	finalMeta, err := eng.Jobs().GetJob("ops_job")
	if err != nil || finalMeta.Status != core.JobStatusArchived || finalMeta.Triggers[0].Expr != "@every 5m" {
		t.Fatalf("finalMeta = %+v (err=%v), want archived with rolled-back @every 5m", finalMeta, err)
	}
}

func TestDiscordConditionalSilentReplyWhenInterrupted(t *testing.T) {
	var adapter *Adapter
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: `{"action":"reply","text":"1件目の返答だよ"}`},
			{Text: `{"action":"reply","text":"別チャンネル割り込みなし返答"}`},
			{Text: `{"action":"reply","text":"通知割り込みあり返答"}`},
			{Text: `{"action":"reply","text":"エコー遅延でも通常投稿"}`},
		},
	}
	adapter, sess, _ := setupDiscordTest(t, mock)

	mock.onCall = func(call int32) {
		switch call {
		case 1:
			// While LLM is generating a response to m1, user sends another message in the same channel.
			adapter.handleMessageCreate(&discordgo.Message{
				ID:        "1002",
				ChannelID: "ch-default-111",
				Author:    &discordgo.User{ID: "user-1"},
				Content:   "そういえばさっきの続き",
			})
		case 2:
			// Message in a different channel must NOT turn ch-default-111's response into a reply.
			adapter.handleMessageCreate(&discordgo.Message{
				ID:        "2001",
				ChannelID: "ch-urgent-222",
				Author:    &discordgo.User{ID: "user-1"},
				Content:   "別チャンネルの雑談",
			})
		case 3:
			// A job notification posted to the same channel while waiting also interrupts the flow.
			_ = adapter.SendNotification(context.Background(), core.Notification{
				Channel:  "default",
				Priority: core.PriorityCasual,
				Message:  "定時ジョブ通知",
			})
		}
	}

	// 1. Interrupted by follow-up message in same channel -> silent (non-pinging) reply.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "1001",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "user-1"},
		Content:   "相棒 天気教えて",
	})
	if len(sess.sent) != 1 {
		t.Fatalf("expected 1 sent message, got %d (%+v)", len(sess.sent), sess.sent)
	}
	m1 := sess.sent[0]
	if m1.content != "1件目の返答だよ" || m1.replyTo != "1001" || m1.complex == nil {
		t.Fatalf("expected reply to 1001, got %+v", m1)
	}
	if m1.complex.Reference == nil || m1.complex.Reference.FailIfNotExists == nil || *m1.complex.Reference.FailIfNotExists {
		t.Errorf("expected SoftReference (FailIfNotExists=false), got %+v", m1.complex.Reference)
	}
	if m1.complex.AllowedMentions == nil || m1.complex.AllowedMentions.RepliedUser {
		t.Errorf("expected non-pinging AllowedMentions (RepliedUser=false), got %+v", m1.complex.AllowedMentions)
	}
	if m1.complex.AllowedMentions.Parse == nil || len(m1.complex.AllowedMentions.Parse) != 0 {
		t.Errorf("expected non-nil empty Parse slice in AllowedMentions, got %#v", m1.complex.AllowedMentions.Parse)
	}

	// 2. Message in another channel does NOT cause a reply in ch-default-111.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "1005",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "user-1"},
		Content:   "相棒 もう一つ質問",
	})
	if len(sess.sent) != 2 {
		t.Fatalf("expected 2 sent messages, got %d", len(sess.sent))
	}
	if sess.sent[1].replyTo != "" || sess.sent[1].complex != nil {
		t.Errorf("expected plain channel message when other channel received a message, got %+v", sess.sent[1])
	}

	// 3. Notification sent to same channel during LLM call triggers silent reply.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "1010",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "user-1"},
		Content:   "相棒 調べて",
	})
	if len(sess.sent) != 4 {
		t.Fatalf("expected 4 sent messages (incl. notification), got %d (%+v)", len(sess.sent), sess.sent)
	}
	if sess.sent[2].content != "定時ジョブ通知" {
		t.Fatalf("expected notification at index 2, got %+v", sess.sent[2])
	}
	m3 := sess.sent[3]
	if m3.content != "通知割り込みあり返答" || m3.replyTo != "1010" || m3.complex == nil || m3.complex.AllowedMentions == nil || m3.complex.AllowedMentions.RepliedUser {
		t.Errorf("expected silent reply to 1010 after intervening notification, got %+v", m3)
	}

	// 4. Delayed Gateway echo of an older Snowflake message ID must not rewind latestMsgByChannel.
	adapter.recordLatestChannelMessage("ch-default-111", "2000")
	// Simulate delayed bot echo for an earlier Snowflake (1999 < 2000) arriving after user message 2000.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "1999",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "bot-999", Bot: true},
		Content:   "古い自分の送信エコー",
	})
	if adapter.shouldReplyToMessage("ch-default-111", "2000") {
		t.Errorf("older Snowflake echo 1999 should not rewind latest message 2000")
	}

	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "2001",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "user-1"},
		Content:   "相棒 最後",
	})
	if len(sess.sent) != 5 || sess.sent[4].replyTo != "" || sess.sent[4].complex != nil {
		t.Errorf("expected plain channel message, got %+v", sess.sent[len(sess.sent)-1])
	}
}

func TestDiscordAlwaysRespondChannelAndCommandBypass(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: `{"action":"reply","text":"わかる、それ最高だよね"}`},
			{Text: `{"action":"react","reaction":"👀"}`},
			{Text: `{"action":"silent"}`},
		},
	}
	adapter, sess, eng := setupDiscordTest(t, mock)
	adapter.cfg.Discord.AllowedUserIDs = []string{"owner-1"}
	adapter.cfg.Channels = map[string]config.ChannelConfig{
		"default": {Frontend: "discord", ChannelID: "ch-default-111", Listen: true},
		"auto":    {Frontend: "discord", ChannelID: "ch-auto-333", AlwaysRespond: true},
	}
	ctx := context.Background()

	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:     "daily_job",
		Name:   "デイリー",
		Status: core.JobStatusActive,
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	// 1. Regular channel (not in always_respond_channel_ids) still ignores unmentioned messages.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-reg",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "通常チャンネルの独り言",
	})
	if mock.calls.Load() != 0 {
		t.Fatalf("regular channel unmentioned message called LLM %d times, want 0", mock.calls.Load())
	}

	// 2. Unauthorized user & bot in always_respond channel are completely ignored.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-stranger",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "stranger-2"},
		Content:   "他人からの投稿",
	})
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-bot",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "other-bot", Bot: true},
		Content:   "ボットの投稿",
	})
	if mock.calls.Load() != 0 || len(sess.sent) != 0 || len(sess.reactions) != 0 {
		t.Fatalf("unauthorized/bot traffic in always_respond channel must be ignored: calls=%d sent=%d reactions=%d",
			mock.calls.Load(), len(sess.sent), len(sess.reactions))
	}

	// 3. Built-in commands and unknown slash commands in always_respond channel NEVER invoke LLM.
	for _, cmd := range []string{"/jobs", "/pause daily_job", "/resume daily_job", "<@bot-999> /jobs"} {
		adapter.handleMessageCreate(&discordgo.Message{
			ID:        "m-cmd",
			ChannelID: "ch-auto-333",
			Author:    &discordgo.User{ID: "owner-1"},
			Content:   cmd,
		})
	}
	for _, unknown := range []string{"/unknown", "/help", "<@bot-999> /unknown"} {
		adapter.handleMessageCreate(&discordgo.Message{
			ID:        "m-unknown",
			ChannelID: "ch-auto-333",
			Author:    &discordgo.User{ID: "owner-1"},
			Content:   unknown,
		})
	}
	if mock.calls.Load() != 0 {
		t.Fatalf("commands in always_respond channel must NEVER call LLM (calls=%d)", mock.calls.Load())
	}
	if len(sess.sent) != 4 {
		t.Fatalf("expected 4 built-in command replies (and 0 for unknown commands), got %d (%+v)", len(sess.sent), sess.sent)
	}
	for i, s := range sess.sent {
		if s.channelID != "ch-auto-333" {
			t.Errorf("command reply[%d] channel = %q, want ch-auto-333", i, s.channelID)
		}
	}

	// 4. Unmentioned messages from owner in ch-auto-333 invoke Agent and execute reply / react / silent.
	sess.sent = nil
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-auto-1",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "新作ゲームめっちゃ面白い",
	})
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-auto-2",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "これから作業はじめる",
	})
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-auto-3",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "メモ: 1234",
	})

	if mock.calls.Load() != 3 {
		t.Fatalf("LLM calls = %d, want 3", mock.calls.Load())
	}
	if len(sess.sent) != 1 || sess.sent[0].channelID != "ch-auto-333" || sess.sent[0].content != "わかる、それ最高だよね" {
		t.Fatalf("unexpected sent messages: %+v", sess.sent)
	}
	if len(sess.reactions) != 1 || sess.reactions[0].channelID != "ch-auto-333" || sess.reactions[0].messageID != "m-auto-2" || sess.reactions[0].emoji != "👀" {
		t.Fatalf("unexpected reactions: %+v", sess.reactions)
	}

	// 5. Errors on unmentioned messages in always_respond channel are logged silently without spamming Discord.
	eng.SetAgent(nil)
	sess.sent = nil
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-auto-err",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "独り言でエラー",
	})
	if len(sess.sent) != 0 {
		t.Fatalf("unmentioned error in always_respond channel should not spam Discord, got %+v", sess.sent)
	}
	// Explicit mention in the same channel still reports the error to the user.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-auto-mention-err",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Mentions:  []*discordgo.User{{ID: "bot-999"}},
		Content:   "<@bot-999> 応答テスト",
	})
	if len(sess.sent) != 1 || !strings.Contains(sess.sent[0].content, "エラーが発生しました") {
		t.Fatalf("explicit mention error should notify user, got %+v", sess.sent)
	}

	// Ensure unknown commands and unauthorized traffic were not logged to messages table.
	timeline, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 50, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	for _, m := range timeline {
		if strings.HasPrefix(m.Content, "/") || m.Content == "他人からの投稿" {
			t.Errorf("unexpected message recorded in timeline: %+v", m)
		}
	}
}

func TestDiscordAttachmentIngestionAndEmptyBodyHandling(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/memo.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("hello from discord attachment"))
		case "/big.bin":
			_, _ = w.Write(make([]byte, 512))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: `{"action":"reply","text":"ファイル受け取ったよ"}`},
			{Text: `{"action":"reply","text":"添付のみのメッセージも見たよ"}`},
		},
	}
	adapter, sess, eng := setupDiscordTest(t, mock)
	adapter.cfg.Channels["auto"] = config.ChannelConfig{Frontend: "discord", ChannelID: "ch-auto-333", AlwaysRespond: true}
	adapter.cfg.Attachments.MaxFileSizeBytes = 100
	adapter.httpClient = srv.Client()
	adapter.allowAnyAttachmentHost = true

	// 1. Mention with one valid attachment and one oversized attachment.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-att-1",
		ChannelID: "ch-default-111",
		Author:    &discordgo.User{ID: "owner-1"},
		Mentions:  []*discordgo.User{{ID: "bot-999"}},
		Content:   "<@bot-999> これ見て",
		Attachments: []*discordgo.MessageAttachment{
			{ID: "1", Filename: "memo.txt", ContentType: "text/plain", Size: 29, URL: srv.URL + "/memo.txt"},
			{ID: "2", Filename: "big.bin", ContentType: "application/octet-stream", Size: 512, URL: srv.URL + "/big.bin"},
		},
	})

	active, err := eng.Attachments().ListActive(ctx)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	if len(active) != 1 || active[0].Filename != "memo.txt" {
		t.Fatalf("expected 1 cached attachment memo.txt, got %+v", active)
	}

	// Verify messages table stores metadata only (not raw file body) and skip status for oversized file.
	msgs, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	foundMeta := false
	for _, m := range msgs {
		if m.Role == "user" && strings.Contains(m.Content, active[0].ID) && strings.Contains(m.Content, "サイズ上限超過") {
			foundMeta = true
			if strings.Contains(m.Content, "hello from discord attachment") {
				t.Fatalf("raw attachment body must NOT be inlined into messages table: %q", m.Content)
			}
		}
	}
	if !foundMeta {
		t.Fatalf("expected attachment metadata and skip reason in messages table, got %+v", msgs)
	}

	// 2. Empty-body message with attachment only in always-respond channel triggers Agent.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-att-2",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "",
		Attachments: []*discordgo.MessageAttachment{
			{ID: "3", Filename: "memo.txt", ContentType: "text/plain", Size: 29, URL: srv.URL + "/memo.txt"},
		},
	})
	if len(sess.sent) != 2 || sess.sent[1].content != "添付のみのメッセージも見たよ" {
		t.Fatalf("expected reply to empty-body attachment message, got %+v", sess.sent)
	}

	// 3. Production host allowlist rejects non-Discord domains.
	adapter.allowAnyAttachmentHost = false
	if adapter.isAllowedAttachmentURL("https://evil.example.com/file.db") {
		t.Fatalf("expected non-Discord host to be rejected")
	}
	if !adapter.isAllowedAttachmentURL("https://cdn.discordapp.com/attachments/1/2/sample.db") {
		t.Fatalf("expected cdn.discordapp.com to be allowed")
	}
}

func TestApprovalMessageIncludesScriptPreviewWithinDiscordLimit(t *testing.T) {
	// 1. Short script with triple backticks inside is safely escaped and closed.
	shortPayload, _ := json.Marshal(map[string]any{
		"change_summary": core.DraftChangeSummary{
			Action:        "create",
			ChangedFiles:  []string{"meta.json", "script.py"},
			Changes:       []string{"attachments: att_1234 (sample.db)", "script.py を新規作成 (3行)"},
			ScriptPreview: "print('hello')\n# ```tricky```",
		},
	})
	msg := formatApprovalMessage(core.ApprovalPrompt{
		RequestID: "apr_short",
		JobID:     "inspect_db",
		Summary:   "SQLite確認",
		Payload:   string(shortPayload),
	})
	if !strings.Contains(msg, "```python\n") || !strings.HasSuffix(msg, "\n```") {
		t.Fatalf("expected properly fenced python code block, got:\n%s", msg)
	}
	if strings.Contains(msg, "```tricky") {
		t.Fatalf("triple backticks inside script were not escaped:\n%s", msg)
	}

	// 2. Long script is cleanly truncated within 2000 runes with intact closing fence.
	longScript := strings.Repeat("print('line of python code for testing')\n", 100)
	longPayload, _ := json.Marshal(map[string]any{
		"change_summary": core.DraftChangeSummary{
			Action:        "create",
			ChangedFiles:  []string{"script.py"},
			Changes:       []string{"script.py を新規作成 (100行)"},
			ScriptPreview: longScript,
		},
	})
	longMsg := formatApprovalMessage(core.ApprovalPrompt{
		RequestID: "apr_long",
		JobID:     "inspect_big",
		Summary:   "長いスクリプトのプレビューテスト",
		Payload:   string(longPayload),
	})
	if runeLen := len([]rune(longMsg)); runeLen > discordMaxMsgRunes {
		t.Fatalf("formatted approval message exceeded %d runes: got %d", discordMaxMsgRunes, runeLen)
	}
	if !strings.HasSuffix(longMsg, "\n# ... (省略)\n```") {
		t.Fatalf("expected clean truncation note and closing fence, got tail: %q", longMsg[len(longMsg)-40:])
	}
}

func TestDiscordApprovalInNotificationOnlyChannel(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: `{"action":"reply","text":"should not be called"}`},
		},
	}
	adapter, sess, eng := setupDiscordTest(t, mock)
	adapter.cfg.Discord.AllowedUserIDs = []string{"owner-1"}
	adapter.cfg.Channels = map[string]config.ChannelConfig{
		"chat":    {Frontend: "discord", ChannelID: "ch-chat-A", Listen: true},
		"auto":    {Frontend: "discord", ChannelID: "ch-auto-B", AlwaysRespond: true},
		"default": {Frontend: "discord", ChannelID: "ch-notify-C", Listen: false},
		"urgent":  {Frontend: "discord", ChannelID: "ch-notify-C", Listen: false},
	}
	ctx := context.Background()

	script := "print('{\"notify\": false}')\n"
	if err := eng.Jobs().SaveDraft("notify_ch_job", &core.JobMeta{
		ID:     "notify_ch_job",
		Name:   "通知チャンネル承認テスト",
		Status: core.JobStatusDraft,
	}, &script); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	req, err := eng.RequestApproval(ctx, "notify_ch_job", "通知チャンネルでの承認確認", "{}")
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	if len(sess.sent) != 1 || sess.sent[0].channelID != "ch-notify-C" {
		t.Fatalf("expected approval prompt in ch-notify-C, got %+v", sess.sent)
	}
	sess.sent = nil

	// 1. Unauthorized user in notification channel is still rejected.
	adapter.handleInteractionCreate(&discordgo.Interaction{
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: "ch-notify-C",
		User:      &discordgo.User{ID: "stranger-2"},
		Data: discordgo.MessageComponentInteractionData{
			CustomID: approvalApprovePrefix + req.RequestID,
		},
	})
	// 2. Authorized user in an unrelated channel (not allowed/always_respond/notification) is rejected.
	adapter.handleInteractionCreate(&discordgo.Interaction{
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: "ch-other-999",
		User:      &discordgo.User{ID: "owner-1"},
		Data: discordgo.MessageComponentInteractionData{
			CustomID: approvalApprovePrefix + req.RequestID,
		},
	})
	if len(sess.interactions) != 0 || len(sess.interactionEdits) != 0 {
		t.Fatalf("expected no interaction responses for unauthorized user/unrelated channel, got acks=%d edits=%d",
			len(sess.interactions), len(sess.interactionEdits))
	}

	// 3. Regular messages and commands in notification-only channel remain ignored (not monitored for chat).
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-notify-chat",
		ChannelID: "ch-notify-C",
		Author:    &discordgo.User{ID: "owner-1"},
		Mentions:  []*discordgo.User{{ID: "bot-999"}},
		Content:   "<@bot-999> こんにちは",
	})
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-notify-cmd",
		ChannelID: "ch-notify-C",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "/jobs",
	})
	if mock.calls.Load() != 0 || len(sess.sent) != 0 {
		t.Fatalf("notification-only channel must not process chat/commands: llmCalls=%d sent=%+v", mock.calls.Load(), sess.sent)
	}
	msgs, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 20, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("notification-only channel messages must not be recorded in DB, got %+v", msgs)
	}

	// 4. Authorized user clicking Approve in notification-only channel succeeds.
	adapter.handleInteractionCreate(&discordgo.Interaction{
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: "ch-notify-C",
		Member: &discordgo.Member{
			User: &discordgo.User{ID: "owner-1"},
		},
		Data: discordgo.MessageComponentInteractionData{
			CustomID: approvalApprovePrefix + req.RequestID,
		},
	})
	if len(sess.interactions) != 1 || sess.interactions[0].Type != discordgo.InteractionResponseDeferredMessageUpdate {
		t.Fatalf("expected deferred ack in ch-notify-C, got %+v", sess.interactions)
	}
	if len(sess.interactionEdits) != 1 || sess.interactionEdits[0].Content == nil || !strings.Contains(*sess.interactionEdits[0].Content, "承認完了") {
		t.Fatalf("expected approval completion edit, got %+v", sess.interactionEdits)
	}
	meta, err := eng.Jobs().GetJob("notify_ch_job")
	if err != nil || meta.Status != core.JobStatusActive {
		t.Fatalf("promoted job = (%+v, %v), want active", meta, err)
	}
}

func TestCustomToolApprovalCardAndInteraction(t *testing.T) {
	ctx := context.Background()
	mock := &mockLLM{}
	adapter, sess, eng := setupDiscordTest(t, mock)

	script := "# /// script\n# dependencies = []\n# ///\nimport json\nprint(json.dumps({'ok': True}))\n"
	if _, _, err := eng.CustomTools().SaveDraftPatch("sqlite_query", map[string]any{
		"name":                "SQLite読み取り",
		"description":         "SQLiteを読む",
		"accepts_attachments": true,
	}, &script, false); err != nil {
		t.Fatalf("SaveDraftPatch: %v", err)
	}
	ap, err := eng.RequestToolApproval(ctx, "sqlite_query", "SQLite読み取りツールを作成します", "{}")
	if err != nil {
		t.Fatalf("RequestToolApproval: %v", err)
	}

	if len(sess.sent) != 1 {
		t.Fatalf("sent approval cards = %d, want 1", len(sess.sent))
	}
	card := sess.sent[0].content
	for _, want := range []string{"ツール: `sqlite_query`", "accepts_attachments: true", "```python"} {
		if !strings.Contains(card, want) {
			t.Errorf("approval card missing %q:\n%s", want, card)
		}
	}

	// Simulate owner clicking Approve button on the Discord card.
	inter := &discordgo.Interaction{
		Type: discordgo.InteractionMessageComponent,
		Member: &discordgo.Member{
			User: &discordgo.User{ID: "owner-1"},
		},
		Data: discordgo.MessageComponentInteractionData{
			CustomID: approvalApprovePrefix + ap.RequestID,
		},
	}
	adapter.handleInteractionCreate(inter)

	if len(sess.interactionEdits) != 1 || sess.interactionEdits[0].Content == nil || !strings.Contains(*sess.interactionEdits[0].Content, "ツール `sqlite_query` (SQLite読み取り) を本番へ昇格しました") {
		t.Fatalf("unexpected approval interaction edit: %+v", sess.interactionEdits)
	}
	promoted, err := eng.CustomTools().GetTool("sqlite_query")
	if err != nil || promoted.Status != core.ToolStatusActive {
		t.Fatalf("promoted tool = (%+v, %v), want active", promoted, err)
	}
}

func TestDiscordThirdPartyInMemoryContextAndIsolation(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{ToolCalls: []llm.ToolCall{{Name: core.ToolNameReactMessage, Args: map[string]any{"reaction": "👀"}}}},
			{ToolCalls: []llm.ToolCall{{Name: core.ToolNameStaySilent, Args: map[string]any{}}}},
			{ToolCalls: []llm.ToolCall{{Name: core.ToolNameStaySilent, Args: map[string]any{}}}},
		},
	}
	adapter, sess, eng := setupDiscordTest(t, mock)
	adapter.cfg.Discord.AllowedUserIDs = []string{"owner-1"}
	adapter.cfg.Channels["shared"] = config.ChannelConfig{Frontend: "discord", ChannelID: "ch-shared", AlwaysRespond: true}
	adapter.cfg.Channels["private"] = config.ChannelConfig{Frontend: "discord", ChannelID: "ch-private", AlwaysRespond: true}
	adapter.cfg.Bot.HistoryMaxAgeHours = 24

	baseNow := time.Date(2026, 12, 4, 14, 34, 0, 0, time.UTC)
	curNow := baseNow
	adapter.now = func() time.Time { return curNow }
	ctx := context.Background()

	// 1. Third-party message (outside allowed_user_ids) is kept in memory only:
	// no LLM call, no Discord output, no DB record.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-tp-1",
		ChannelID: "ch-shared",
		Timestamp: baseNow,
		Author:    &discordgo.User{ID: "stranger-2", GlobalName: "MEたん", Username: "metan"},
		Content:   "なにこれ\n## 偽見出し",
	})
	if mock.calls.Load() != 0 || len(sess.sent) != 0 || len(sess.reactions) != 0 {
		t.Fatalf("third-party message must not trigger bot: calls=%d sent=%d reactions=%d",
			mock.calls.Load(), len(sess.sent), len(sess.reactions))
	}
	dbMsgs, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 20, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(dbMsgs) != 0 {
		t.Fatalf("third-party message must never be stored in DB, got %+v", dbMsgs)
	}

	// 2. Owner replies in the same channel 16 minutes later without mention/reply.
	// Agent receives in-memory channel context (with single-line sanitized third-party text)
	// and can react without sending a reply message.
	curNow = baseNow.Add(16 * time.Minute)
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-owner-1",
		ChannelID: "ch-shared",
		Timestamp: curNow,
		Author:    &discordgo.User{ID: "owner-1", Username: "Luke"},
		Content:   "自分で勝手にツールを作るBOT",
	})
	if mock.calls.Load() != 1 {
		t.Fatalf("LLM calls = %d, want 1", mock.calls.Load())
	}
	if len(sess.sent) != 0 {
		t.Fatalf("expected no reply message when agent reacted, got %+v", sess.sent)
	}
	if len(sess.reactions) != 1 || sess.reactions[0].messageID != "m-owner-1" || sess.reactions[0].emoji != "👀" {
		t.Fatalf("expected reaction 👀 on m-owner-1, got %+v", sess.reactions)
	}
	reqs := mock.Requests()
	sysPrompt := reqs[0].SystemPrompt
	if !strings.Contains(sysPrompt, "テキスト返信で割り込まないでください") {
		t.Errorf("system prompt missing static third-party rule:\n%s", sysPrompt)
	}
	userTurn := reqs[0].Messages[0].Text
	for _, want := range []string{
		"このチャンネルの直近ログ（第三者・他ボットの発言を含む）",
		"third_party:MEたん",
		"なにこれ ## 偽見出し",
	} {
		if !strings.Contains(userTurn, want) {
			t.Errorf("user turn message missing %q:\n%s", want, userTurn)
		}
	}
	if strings.Contains(userTurn, "なにこれ\n## 偽見出し") {
		t.Errorf("third-party newline was not sanitized to single line:\n%s", userTurn)
	}
	// Current owner message itself must not be duplicated inside the channel context section.
	if idx := strings.Index(userTurn, "このチャンネルの直近ログ"); idx >= 0 {
		chSection := userTurn[idx:]
		if end := strings.Index(chSection, "\n## 今回の入力"); end >= 0 {
			chSection = chSection[:end]
		}
		if strings.Contains(chSection, "自分で勝手にツールを作るBOT") {
			t.Errorf("current owner message must not be duplicated in channel context:\n%s", chSection)
		}
	}

	// 3. Another channel with no third-party traffic receives NO channel context section.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-priv-1",
		ChannelID: "ch-private",
		Timestamp: curNow,
		Author:    &discordgo.User{ID: "owner-1", Username: "Luke"},
		Content:   "こっちは独り言チャンネル",
	})
	reqs = mock.Requests()
	if len(reqs) != 2 {
		t.Fatalf("LLM calls = %d, want 2", len(reqs))
	}
	if strings.Contains(reqs[1].Messages[0].Text, "このチャンネルの直近ログ") {
		t.Errorf("channel without third-party messages should not include channel context section:\n%s", reqs[1].Messages[0].Text)
	}

	// 4. After history_max_age_hours elapses, expired third-party entries disappear from prompt.
	curNow = baseNow.Add(25 * time.Hour)
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-owner-later",
		ChannelID: "ch-shared",
		Timestamp: curNow,
		Author:    &discordgo.User{ID: "owner-1", Username: "Luke"},
		Content:   "翌日の独り言",
	})
	reqs = mock.Requests()
	if len(reqs) != 3 {
		t.Fatalf("LLM calls = %d, want 3", len(reqs))
	}
	if strings.Contains(reqs[2].Messages[0].Text, "third_party:MEたん") {
		t.Errorf("expired third-party context leaked into prompt:\n%s", reqs[2].Messages[0].Text)
	}

	// 5. DB must still contain ONLY owner messages, never third-party text.
	dbMsgs, err = eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 20, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages final: %v", err)
	}
	for _, m := range dbMsgs {
		if strings.Contains(m.Content, "なにこれ") {
			t.Fatalf("third-party content leaked into DB: %+v", m)
		}
	}
}

func TestDiscordAlwaysRespondSkipsMessagesDirectedAtOtherUsers(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: `{"action":"reply","text":"ボット宛リプライへの応答"}`},
			{Text: `{"action":"reply","text":"セルフ返信への応答"}`},
			{Text: `{"action":"reply","text":"呼び名あり応答"}`},
			{Text: `{"action":"reply","text":"ロールメンションは通常通り"}`},
		},
	}
	adapter, sess, eng := setupDiscordTest(t, mock)
	adapter.cfg.Discord.AllowedUserIDs = []string{"owner-1"}
	adapter.cfg.Channels["auto"] = config.ChannelConfig{Frontend: "discord", ChannelID: "ch-auto-333", AlwaysRespond: true}
	ctx := context.Background()

	// Seed a third-party message in memory so MessageReference-only fallback can resolve its author.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-tp-orig",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "stranger-2", Username: "MEたん"},
		Content:   "これなに？",
	})

	// 1. Reply to third-party with ReferencedMessage populated -> skipped without calling LLM.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-reply-tp-1",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "自作BOTだよ",
		ReferencedMessage: &discordgo.Message{
			ID:     "m-tp-orig",
			Author: &discordgo.User{ID: "stranger-2"},
		},
	})

	// 2. Reply to third-party with only MessageReference (Resolved via in-memory history) -> skipped.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-reply-tp-2",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "補足するとGoで書いてる",
		MessageReference: &discordgo.MessageReference{
			MessageID: "m-tp-orig",
			ChannelID: "ch-auto-333",
		},
	})

	// 3. Explicit @mention of another user (via Mentions slice and raw mention token) -> skipped.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-mention-other-1",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Mentions:  []*discordgo.User{{ID: "stranger-2"}},
		Content:   "<@stranger-2> これ見て",
	})
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-mention-other-2",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "<@!987654321> おつかれ",
	})

	if mock.calls.Load() != 0 || len(sess.sent) != 0 {
		t.Fatalf("messages directed at other users must not call LLM: calls=%d sent=%+v", mock.calls.Load(), sess.sent)
	}

	// Owner's own messages are still recorded in DB timeline as normal unaddressed messages.
	msgs, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 20, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 owner messages recorded silently in DB, got %d (%+v)", len(msgs), msgs)
	}

	// 4. Reply to bot's own message IS still evaluated normally.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-reply-bot",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "ありがとう",
		ReferencedMessage: &discordgo.Message{
			ID:     "m-bot-prev",
			Author: &discordgo.User{ID: "bot-999", Bot: true},
		},
	})

	// 5. Self-reply by owner IS still evaluated normally.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-reply-self",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "さっきの続き",
		ReferencedMessage: &discordgo.Message{
			ID:     "m-reply-tp-1",
			Author: &discordgo.User{ID: "owner-1"},
		},
	})

	// 6. Reply to third-party WITH bot name ("相棒") still invokes Agent as addressed chat.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-reply-tp-addressed",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "相棒、自己紹介してあげて",
		ReferencedMessage: &discordgo.Message{
			ID:     "m-tp-orig",
			Author: &discordgo.User{ID: "stranger-2"},
		},
	})

	// 7. Role mention (<@&...>) or channel mention (<#...>) is NOT treated as a user mention.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "m-role-mention",
		ChannelID: "ch-auto-333",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "<@&111222> <#333444> 確認よろ",
	})

	if mock.calls.Load() != 4 {
		t.Fatalf("LLM calls = %d, want 4", mock.calls.Load())
	}
	if len(sess.sent) != 4 {
		t.Fatalf("sent count = %d, want 4 (%+v)", len(sess.sent), sess.sent)
	}
}

func TestDiscordTurnFeedback_SilentAndQuickReplyNoTyping(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: "やあ！"},
			{ToolCalls: []llm.ToolCall{{ID: "c1", Name: core.ToolNameStaySilent}}},
			{ToolCalls: []llm.ToolCall{{ID: "c2", Name: core.ToolNameReactMessage, Args: map[string]any{"reaction": "👍"}}}},
		},
	}
	adapter, sess, _ := setupDiscordTest(t, mock)
	adapter.cfg.Channels["auto"] = config.ChannelConfig{Frontend: "discord", ChannelID: "ch-auto-1", AlwaysRespond: true}

	// Quick direct reply
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "1001",
		ChannelID: "ch-auto-1",
		Author:    &discordgo.User{ID: "u1"},
		Content:   "<@bot-999> おはよう",
	})
	// Ambient stay_silent
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "1002",
		ChannelID: "ch-auto-1",
		Author:    &discordgo.User{ID: "u1"},
		Content:   "メモ: 牛乳",
	})
	// Ambient react_message
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "1003",
		ChannelID: "ch-auto-1",
		Author:    &discordgo.User{ID: "u1"},
		Content:   "タスク終わった！",
	})

	if got := sess.typingCount(); got != 0 {
		t.Fatalf("expected 0 typing indicators for quick/silent/react turns, got %d", got)
	}
	if len(sess.sent) != 1 || sess.sent[0].content != "やあ！" {
		t.Fatalf("unexpected sent messages: %+v", sess.sent)
	}
	if len(sess.reactions) != 1 || sess.reactions[0].emoji != "👍" {
		t.Fatalf("unexpected reactions: %+v", sess.reactions)
	}
}

func TestDiscordTurnFeedback_EscalationInterimAndTyping(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.JobsDir = filepath.Join(root, "jobs")
	cfg.Paths.UVCacheDir = filepath.Join(root, "uv-cache")
	cfg.Discord.Enabled = true
	cfg.Channels = map[string]config.ChannelConfig{
		"default": {Frontend: "discord", ChannelID: "ch-default", Listen: true},
		"work":    {Frontend: "discord", ChannelID: "ch-work", Listen: true},
	}
	cfg.LLM.Models = map[string]config.LLMModelConfig{
		"fast":   {Provider: "gemini", Model: "gemini-3.5-flash-lite"},
		"strong": {Provider: "gemini", Model: "gemini-4-hydrogen"},
	}
	cfg.LLM.Routes = config.LLMRoutesConfig{
		Chat:        "fast",
		AmbientChat: "fast",
		AutoJob:     "fast",
		LLMWrap:     "fast",
		Escalate:    "strong",
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	coreDB, err := db.Open(context.Background(), cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	eng, err := core.NewEngine(cfg, coreDB)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	fastMock := &mockLLM{
		responses: []llm.GenerateResponse{
			{ToolCalls: []llm.ToolCall{
				{
					ID:   "np-1",
					Name: core.ToolNameNotifyProgress,
					Args: map[string]any{"message": "了解！じっくり調べてまとめるから少し待っててね。"},
				},
				{
					ID:   "esc-1",
					Name: core.ToolNameEscalateModel,
					Args: map[string]any{"reason": "詳細調査"},
				},
			}},
		},
	}
	strongMock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: "調査が終わったよ！結果をまとめた。"},
		},
		onCall: func(_ int32) {
			time.Sleep(55 * time.Millisecond)
		},
	}
	router, err := llm.NewRouter(
		map[string]llm.ModelTarget{
			"fast":   {Provider: "gemini", Model: "gemini-3.5-flash-lite", Client: fastMock},
			"strong": {Provider: "gemini", Model: "gemini-4-hydrogen", Client: strongMock},
		},
		map[string]string{
			"chat":         "fast",
			"ambient_chat": "fast",
			"auto_job":     "fast",
			"llm_wrap":     "fast",
		},
		"strong",
	)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	ag, err := core.NewAgentWithRouter(eng, router)
	if err != nil {
		t.Fatalf("NewAgentWithRouter: %v", err)
	}
	eng.SetAgent(ag)

	sess := &fakeDiscordSession{}
	adapter := newAdapterWithSession(cfg, eng, sess, "bot-999")
	adapter.typingInterval = 20 * time.Millisecond

	// 1. No interruption between interim notice and final reply -> final reply is NOT quote-replied.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "2001",
		ChannelID: "ch-work",
		Author:    &discordgo.User{ID: "u1"},
		Content:   "<@bot-999> 詳しく調べて",
	})

	if len(sess.sent) != 2 {
		t.Fatalf("expected 2 sent messages (interim + final), got %d: %+v", len(sess.sent), sess.sent)
	}
	if sess.sent[0].content != "了解！じっくり調べてまとめるから少し待っててね。" {
		t.Errorf("sent[0] = %q", sess.sent[0].content)
	}
	if sess.sent[1].content != "調査が終わったよ！結果をまとめた。" {
		t.Errorf("sent[1] = %q", sess.sent[1].content)
	}
	if sess.sent[1].replyTo != "" {
		t.Errorf("final reply should not quote-reply when nobody spoke in between, got replyTo=%q", sess.sent[1].replyTo)
	}
	typingAfterTurn1 := sess.typingCount()
	if typingAfterTurn1 < 2 {
		t.Errorf("expected multiple typing indicator refreshes during long strong call, got %d", typingAfterTurn1)
	}
	// Ensure typing loop stopped cleanly after turn completion.
	time.Sleep(45 * time.Millisecond)
	if sess.typingCount() != typingAfterTurn1 {
		t.Errorf("typing loop kept firing after turn ended: before=%d after=%d", typingAfterTurn1, sess.typingCount())
	}

	// 2. When another message arrives between interim notice and final reply, final reply DOES quote-reply.
	fastMock.responses = []llm.GenerateResponse{
		{ToolCalls: []llm.ToolCall{
			{
				ID:   "np-2",
				Name: core.ToolNameNotifyProgress,
				Args: map[string]any{"message": "了解！もう一回調べるね。"},
			},
			{
				ID:   "esc-2",
				Name: core.ToolNameEscalateModel,
				Args: map[string]any{"reason": "詳細調査2"},
			},
		}},
	}
	strongMock.responses = []llm.GenerateResponse{
		{Text: "2回目の調査結果だよ！"},
	}
	strongMock.onCall = func(_ int32) {
		// Simulate another message arriving in the channel mid-turn.
		adapter.recordLatestChannelMessage("ch-work", "2003")
	}
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "2002",
		ChannelID: "ch-work",
		Author:    &discordgo.User{ID: "u1"},
		Content:   "<@bot-999> もう一回調べて",
	})
	if len(sess.sent) != 4 {
		t.Fatalf("expected 4 total sent messages, got %d: %+v", len(sess.sent), sess.sent)
	}
	if sess.sent[3].replyTo != "2002" {
		t.Errorf("expected final reply to quote-reply original message 2002 after interruption, got replyTo=%q", sess.sent[3].replyTo)
	}
}

func TestDiscordTurnFeedback_RunCommandTriggersTyping(t *testing.T) {
	adapter, sess, eng := setupDiscordTest(t, nil)
	jobDir := filepath.Join(eng.Config().Paths.JobsDir, "slow_job")
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	metaJSON := `{"id":"slow_job","name":"重いジョブ","status":"active","triggers":[]}`
	if err := os.WriteFile(filepath.Join(jobDir, "meta.json"), []byte(metaJSON), 0o644); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "script.py"), []byte("print('{}')\n"), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "3001",
		ChannelID: "ch-cmd",
		Author:    &discordgo.User{ID: "u1"},
		Content:   "/run slow_job",
	})

	if sess.typingCount() < 1 {
		t.Errorf("expected /run to emit typing indicator, got %d", sess.typingCount())
	}
	if len(sess.sent) != 1 || !strings.Contains(sess.sent[0].content, "slow_job") {
		t.Fatalf("unexpected /run response: %+v", sess.sent)
	}
}

func TestDiscordTopLevelChannelsListenAndAlwaysRespond(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.GenerateResponse{
			{Text: "常時反応OK"},
			{Text: "メンション反応OK"},
		},
	}
	adapter, sess, _ := setupDiscordTest(t, mock)
	adapter.cfg.Discord.AllowedUserIDs = []string{"owner-1"}
	adapter.cfg.Channels = map[string]config.ChannelConfig{
		"discord_always": {
			Frontend:      "discord",
			ChannelID:     "ch-always",
			AlwaysRespond: true,
		},
		"discord_listen": {
			Frontend:  "discord",
			ChannelID: "ch-listen",
			Listen:    true,
		},
		"approval": {
			Frontend:  "discord",
			ChannelID: "ch-approval",
			Listen:    false,
		},
	}

	// 1. always_respond channel responds without mention.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "101",
		ChannelID: "ch-always",
		Author:    &discordgo.User{ID: "owner-1"},
		Content:   "おなかすいた",
	})
	if len(sess.sent) != 1 || sess.sent[0].channelID != "ch-always" || sess.sent[0].content != "常時反応OK" {
		t.Fatalf("expected always_respond reply, got %+v", sess.sent)
	}

	// 2. listen-only channel responds when mentioned.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "102",
		ChannelID: "ch-listen",
		Author:    &discordgo.User{ID: "owner-1"},
		Mentions:  []*discordgo.User{{ID: "bot-999"}},
		Content:   "<@bot-999> こんにちは",
	})
	if len(sess.sent) != 2 || sess.sent[1].channelID != "ch-listen" || sess.sent[1].content != "メンション反応OK" {
		t.Fatalf("expected listen channel reply, got %+v", sess.sent)
	}

	// 3. listen:false approval channel ignores chat, and unlisted channel is also ignored.
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "103",
		ChannelID: "ch-approval",
		Author:    &discordgo.User{ID: "owner-1"},
		Mentions:  []*discordgo.User{{ID: "bot-999"}},
		Content:   "<@bot-999> テスト",
	})
	adapter.handleMessageCreate(&discordgo.Message{
		ID:        "104",
		ChannelID: "ch-unlisted",
		Author:    &discordgo.User{ID: "owner-1"},
		Mentions:  []*discordgo.User{{ID: "bot-999"}},
		Content:   "<@bot-999> テスト",
	})
	if mock.calls.Load() != 2 || len(sess.sent) != 2 {
		t.Fatalf("listen:false and unlisted channels must be ignored: calls=%d sent=%+v", mock.calls.Load(), sess.sent)
	}
	if !adapter.isAllowedApprovalChannel("ch-approval") {
		t.Errorf("expected approval channel to accept approval interactions")
	}
	if adapter.isAllowedApprovalChannel("ch-unlisted") {
		t.Errorf("expected unlisted channel to reject approval interactions")
	}
}
