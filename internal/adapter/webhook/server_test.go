package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/core"
	"roboluked/internal/db"
)

type sinkRecorder struct {
	mu     sync.Mutex
	notifs []core.Notification
}

func (s *sinkRecorder) Name() string { return "test-sink" }
func (s *sinkRecorder) SendNotification(_ context.Context, n core.Notification) error {
	s.mu.Lock()
	s.notifs = append(s.notifs, n)
	s.mu.Unlock()
	return nil
}
func (s *sinkRecorder) SendApprovalRequest(_ context.Context, _ core.ApprovalPrompt) error {
	return nil
}
func (s *sinkRecorder) Notifications() []core.Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.Notification, len(s.notifs))
	copy(out, s.notifs)
	return out
}

func TestWebhookServerAuthEventAndDebounce(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.JobsDir = filepath.Join(root, "jobs")
	cfg.Paths.UVCacheDir = filepath.Join(root, "uv-cache")
	cfg.Dispatcher.QuietHours.Enabled = false
	cfg.Webhook.EventDebounceSeconds = 60
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}

	ctx := context.Background()
	coreDB, err := db.Open(ctx, cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer coreDB.Close()

	var gotPayload any
	var mu sync.Mutex
	eng, err := core.NewEngine(cfg, coreDB, core.WithScriptRunner(
		func(_ context.Context, _ *config.Config, job core.JobMeta, input core.RunScriptInput) (core.RunScriptResult, error) {
			mu.Lock()
			gotPayload = input.EventPayload
			mu.Unlock()
			return core.RunScriptResult{
				Output: &core.ScriptOutput{
					Notify:   true,
					Mode:     "direct",
					Priority: core.PriorityUrgent,
					Message:  "welcome home",
				},
			}, nil
		},
	))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	sink := &sinkRecorder{}
	eng.RegisterSink(sink)

	if _, err := eng.Jobs().SaveJob(core.JobMeta{
		ID:       "welcome_home",
		Name:     "帰宅通知",
		Status:   core.JobStatusActive,
		Triggers: []core.Trigger{{Type: "event", Name: "home.arrived"}},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	srv, err := NewServer(":0", "super-secret-token", eng)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	handler := srv.Handler()

	doReq := func(method, target, bodyStr string, headers map[string]string) *httptest.ResponseRecorder {
		var body *bytes.Buffer
		if bodyStr != "" {
			body = bytes.NewBufferString(bodyStr)
		} else {
			body = &bytes.Buffer{}
		}
		req := httptest.NewRequest(method, target, body)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Health check requires no auth.
	rec := doReq(http.MethodGet, "/healthz", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}

	// 2. Missing auth -> 401.
	rec = doReq(http.MethodPost, "/events/home.arrived", `{"who":"yutaka"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", rec.Code)
	}

	// 3. Invalid JSON -> 400.
	rec = doReq(http.MethodPost, "/events/home.arrived", `{not-json`, map[string]string{
		"Authorization": "Bearer super-secret-token",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d, want 400", rec.Code)
	}

	// 4. Valid event -> 202 Accepted and triggers job with payload.
	rec = doReq(http.MethodPost, "/events/home.arrived", `{"who":"yutaka"}`, map[string]string{
		"Authorization": "Bearer super-secret-token",
	})
	var body map[string]any
	_ = json.NewDecoder(rec.Body).Decode(&body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("valid event status = %d, want 202 (body=%v)", rec.Code, body)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	mu.Lock()
	payloadMap, _ := gotPayload.(map[string]any)
	mu.Unlock()
	if payloadMap["who"] != "yutaka" {
		t.Errorf("event payload = %v, want who=yutaka", payloadMap)
	}
	if len(sink.Notifications()) != 1 || sink.Notifications()[0].Message != "welcome home" {
		t.Errorf("notifications = %+v", sink.Notifications())
	}

	// 5. Immediate duplicate event -> 429 Too Many Requests (debounced).
	rec = doReq(http.MethodPost, "/events/home.arrived", "", map[string]string{
		"X-Webhook-Token": "super-secret-token",
	})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("duplicate event status = %d, want 429", rec.Code)
	}

	// 6. Reserved system.* event names -> 403 Forbidden (spoofing prevention).
	for _, target := range []string{"/events/system.approval.approved", "/events/SYSTEM.engine.started"} {
		rec = doReq(http.MethodPost, target, `{"request_id":"fake"}`, map[string]string{
			"Authorization": "Bearer super-secret-token",
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("reserved event %s status = %d, want 403", target, rec.Code)
		}
		var errBody map[string]any
		_ = json.NewDecoder(rec.Body).Decode(&errBody)
		if errBody["status"] != "reserved_event_name" {
			t.Fatalf("reserved event %s body = %v, want status=reserved_event_name", target, errBody)
		}
	}

	// 7. Internal core.* and adapter.* event names -> 403 Forbidden from external webhooks.
	for _, target := range []string{"/events/core.send_message", "/events/CORE.send_message", "/events/adapter.discord.action", "/events/ADAPTER.traq.action"} {
		rec = doReq(http.MethodPost, target, `{"message":"hello"}`, map[string]string{
			"Authorization": "Bearer super-secret-token",
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("internal endpoint event %s status = %d, want 403", target, rec.Code)
		}
		var errBody map[string]any
		_ = json.NewDecoder(rec.Body).Decode(&errBody)
		if errBody["status"] != "forbidden_event_name" {
			t.Fatalf("internal endpoint event %s body = %v, want status=forbidden_event_name", target, errBody)
		}
	}
}

func TestNewServerRejectsEmptyToken(t *testing.T) {
	for _, tok := range []string{"", "   "} {
		if _, err := NewServer(":8080", tok, nil); !errors.Is(err, ErrWebhookTokenRequired) {
			t.Errorf("NewServer(token=%q) err = %v, want ErrWebhookTokenRequired", tok, err)
		}
	}
}

func TestServerListenReturnsErrorOnInvalidAddr(t *testing.T) {
	srv, err := NewServer("127.0.0.1:999999", "tok", nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if ln, err := srv.Listen(); err == nil {
		_ = ln.Close()
		t.Fatal("expected Listen error for invalid port, got nil")
	}
}
