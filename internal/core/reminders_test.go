package core

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"roboluked/internal/db"
	"roboluked/internal/llm"
)

type spySearchClient struct {
	mu      sync.Mutex
	reqs    []llm.GenerateRequest
	handler func(req llm.GenerateRequest) (llm.GenerateResponse, error)
}

func (s *spySearchClient) Generate(_ context.Context, req llm.GenerateRequest) (llm.GenerateResponse, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	h := s.handler
	s.mu.Unlock()
	if h != nil {
		return h(req)
	}
	return llm.GenerateResponse{Text: "ok"}, nil
}

func TestWebSearchToolIndependentOfEscalation(t *testing.T) {
	jst, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	clk := newFakeClock(time.Date(2026, 12, 5, 14, 0, 0, 0, jst))
	eng, _ := newTestEngine(t, nil, WithClock(clk.Now))

	fastCalls := 0
	fastClient := &spySearchClient{
		handler: func(req llm.GenerateRequest) (llm.GenerateResponse, error) {
			fastCalls++
			if fastCalls == 1 {
				// First call: web_search directly from fast without escalating.
				return llm.GenerateResponse{
					ToolCalls: []llm.ToolCall{{Name: "web_search", Args: map[string]any{"query": "東京 天気"}}},
				}, nil
			}
			// Second call: escalate to strong after using web_search.
			return llm.GenerateResponse{
				ToolCalls: []llm.ToolCall{{Name: ToolNameEscalateModel, Args: map[string]any{"reason": "さらに深く調べる"}}},
			}, nil
		},
	}

	strongNormalCalls := 0
	strongSearchCalls := 0
	strongClient := &spySearchClient{
		handler: func(req llm.GenerateRequest) (llm.GenerateResponse, error) {
			if req.GoogleSearch {
				strongSearchCalls++
				if len(req.Tools) != 0 {
					t.Errorf("search call should not pass custom Tools, got %d", len(req.Tools))
				}
				return llm.GenerateResponse{
					Text: "検索結果 #" + strings.Repeat("A", strongSearchCalls),
					Sources: []llm.GroundingSource{
						{Title: "Example", URL: "https://example.com"},
					},
				}, nil
			}
			strongNormalCalls++
			if strongNormalCalls == 1 {
				// Strong can call web_search again even after escalation!
				return llm.GenerateResponse{
					ToolCalls: []llm.ToolCall{{Name: "web_search", Args: map[string]any{"query": "下北沢 カフェ"}}},
				}, nil
			}
			return llm.GenerateResponse{Text: "2回検索して調べたよ！"}, nil
		},
	}

	router, err := llm.NewRouter(
		map[string]llm.ModelTarget{
			"fast":   {Provider: "gemini", Model: "fast-model", Client: fastClient},
			"strong": {Provider: "gemini", Model: "strong-model", Client: strongClient},
		},
		map[string]string{
			"chat":         "fast",
			"ambient_chat": "fast",
			"auto_job":     "fast",
			"llm_wrap":     "fast",
			"search":       "strong",
		},
		"strong",
	)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	agent, err := NewAgentWithRouter(eng, router)
	if err != nil {
		t.Fatalf("NewAgentWithRouter: %v", err)
	}
	eng.SetAgent(agent)

	reply, err := agent.RunChat(context.Background(), "天気とカフェ調べて", 0)
	if err != nil {
		t.Fatalf("RunChat: %v", err)
	}
	if reply.Action != ReplyActionReply || reply.Text != "2回検索して調べたよ！" {
		t.Fatalf("reply = %+v", reply)
	}
	if strongSearchCalls != 2 {
		t.Fatalf("strongSearchCalls = %d, want 2", strongSearchCalls)
	}
}

func TestRemindersToolsLifecycleAndCommands(t *testing.T) {
	ctx := context.Background()
	eng, sink := newTestEngine(t, nil)

	if err := eng.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	defer eng.Stop()

	reg := NewStandardToolRegistry(eng, nil, 0)

	// 1. Create a short reminder via tool (no approval required) and confirm delivery.
	out, err := reg.Execute(ctx, "create_reminder", map[string]any{
		"message": "そろそろ出発の時間だよ",
		"after":   "80ms",
	})
	if err != nil {
		t.Fatalf("create_reminder: %v", err)
	}
	if out["status"] != db.ReminderStatusPending {
		t.Fatalf("create_reminder status = %v", out["status"])
	}

	// 2. Create a future reminder and verify /reminders and /reminder cancel.
	out2, err := reg.Execute(ctx, "create_reminder", map[string]any{
		"message": "明日のゴミ出し",
		"after":   "24h",
	})
	if err != nil {
		t.Fatalf("create_reminder 2: %v", err)
	}
	id2, ok := out2["id"].(int64)
	if !ok {
		t.Fatalf("unexpected id type: %T", out2["id"])
	}

	listOut, err := reg.Execute(ctx, "list_reminders", nil)
	if err != nil {
		t.Fatalf("list_reminders: %v", err)
	}
	rems, _ := listOut["reminders"].([]map[string]any)
	if len(rems) < 1 {
		t.Fatalf("expected pending reminders, got %+v", listOut)
	}

	handled, cmdText, err := eng.HandleCommand(ctx, "/reminders")
	if err != nil || !handled || !strings.Contains(cmdText, "明日のゴミ出し") {
		t.Fatalf("/reminders = (%v, %q, %v)", handled, cmdText, err)
	}

	handled, cancelText, err := eng.HandleCommand(ctx, "/reminder cancel "+strconv.FormatInt(id2, 10))
	if err != nil || !handled || !strings.Contains(cancelText, "キャンセルしました") {
		t.Fatalf("/reminder cancel = (%v, %q, %v)", handled, cancelText, err)
	}

	// 3. Wait for the first reminder to fire and be recorded in messages.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(sink.Notifications()) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := eng.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	notifs := sink.Notifications()
	if len(notifs) != 1 || notifs[0].Message != "そろそろ出発の時間だよ" {
		t.Fatalf("notifications = %+v", notifs)
	}
	msgs, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	foundMsg := false
	for _, m := range msgs {
		if m.Source == "reminder" && m.Content == "そろそろ出発の時間だよ" {
			foundMsg = true
		}
	}
	if !foundMsg {
		t.Fatalf("expected reminder delivery recorded in messages, got %+v", msgs)
	}
}

func TestRemindersRestoreAndExpirationOnStartup(t *testing.T) {
	ctx := context.Background()
	jst, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, jst)
	clk := newFakeClock(now)
	eng, sink := newTestEngine(t, nil, WithClock(clk.Now))

	// Overdue by 10m (within 1h grace window) -> should fire immediately on Start.
	idGrace, err := eng.DB().InsertReminder(ctx, db.Reminder{
		Message:   "10分遅れのリマインド",
		Priority:  PriorityUrgent,
		Channel:   "default",
		RemindAt:  now.Add(-10 * time.Minute).UTC(),
		CreatedAt: now.Add(-1 * time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("InsertReminder grace: %v", err)
	}

	// Overdue by 2h (beyond 1h grace window) -> should expire with delay notice.
	idExpired, err := eng.DB().InsertReminder(ctx, db.Reminder{
		Message:   "2時間前のリマインド",
		Priority:  PriorityUrgent,
		Channel:   "default",
		RemindAt:  now.Add(-2 * time.Hour).UTC(),
		CreatedAt: now.Add(-3 * time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("InsertReminder expired: %v", err)
	}

	if err := eng.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	defer eng.Stop()
	if err := eng.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	rGrace, err := eng.DB().GetReminder(ctx, idGrace)
	if err != nil || rGrace.Status != db.ReminderStatusSent {
		t.Fatalf("grace reminder = (%+v, %v), want sent", rGrace, err)
	}
	rExp, err := eng.DB().GetReminder(ctx, idExpired)
	if err != nil || rExp.Status != db.ReminderStatusExpired {
		t.Fatalf("expired reminder = (%+v, %v), want expired", rExp, err)
	}

	notifs := sink.Notifications()
	if len(notifs) != 2 {
		t.Fatalf("expected 2 notifications (1 fired + 1 expired notice), got %+v", notifs)
	}
}
