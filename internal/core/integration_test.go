package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
)

type mockSink struct {
	name          string
	mu            sync.Mutex
	notifications []Notification
	approvals     []ApprovalPrompt
}

func newMockSink(name string) *mockSink {
	return &mockSink{name: name}
}

func (m *mockSink) Name() string { return m.name }

func (m *mockSink) SendNotification(_ context.Context, n Notification) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notifications = append(m.notifications, n)
	return nil
}

func (m *mockSink) SendApprovalRequest(_ context.Context, req ApprovalPrompt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.approvals = append(m.approvals, req)
	return nil
}

func (m *mockSink) Notifications() []Notification {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Notification, len(m.notifications))
	copy(out, m.notifications)
	return out
}

func (m *mockSink) Approvals() []ApprovalPrompt {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ApprovalPrompt, len(m.approvals))
	copy(out, m.approvals)
	return out
}

type fakeClock struct {
	mu  sync.RWMutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestEngine(t *testing.T, cfg *config.Config, opts ...EngineOption) (*Engine, *mockSink) {
	t.Helper()
	if cfg == nil {
		cfg = setupTestEnv(t)
	}
	coreDB, err := db.Open(context.Background(), cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = coreDB.Close() })

	eng, err := NewEngine(cfg, coreDB, opts...)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	sink := newMockSink("mock-discord")
	eng.RegisterSink(sink)
	return eng, sink
}

func TestJobManagerDraftPromotionAndDoubleApprovalPrevention(t *testing.T) {
	cfg := setupTestEnv(t)
	jst, _ := time.LoadLocation("Asia/Tokyo")
	clock := newFakeClock(time.Date(2026, 12, 4, 10, 0, 0, 0, jst))
	eng, sink := newTestEngine(t, cfg, WithClock(clock.Now))
	ctx := context.Background()

	// Seed v1 production job.
	jobDir := writeJobScript(t, cfg, "weather_alert", "script.py", "# v1 script\n")
	_, err := eng.Jobs().SaveJob(JobMeta{
		ID:       "weather_alert",
		Name:     "v1 name",
		Status:   JobStatusActive,
		Triggers: []Trigger{{Type: "schedule", Expr: "0 7 * * *"}},
	})
	if err != nil {
		t.Fatalf("SaveJob v1: %v", err)
	}

	// Save v2 draft with relative once.after that must normalize to absolute at.
	v2Script := "# v2 script\n"
	v2Meta := &JobMeta{
		ID:       "weather_alert",
		Name:     "v2 name",
		Status:   JobStatusDraft,
		Triggers: []Trigger{{Type: "once", After: "30m"}},
	}
	if err := eng.Jobs().SaveDraft("weather_alert", v2Meta, &v2Script); err != nil {
		t.Fatalf("SaveDraft v2: %v", err)
	}

	// Verify draft normalized once.after -> absolute once.at.
	draftLoaded, err := LoadJobMeta(filepath.Join(jobDir, "meta.draft.json"))
	if err != nil {
		t.Fatalf("LoadJobMeta draft: %v", err)
	}
	if draftLoaded.Triggers[0].After != "" || draftLoaded.Triggers[0].At != "2026-12-04T10:30:00+09:00" {
		t.Fatalf("draft trigger not normalized: %+v", draftLoaded.Triggers[0])
	}

	// Create approval request -> delivered to mock sink.
	req, err := eng.RequestApproval(ctx, "weather_alert", "v2へ更新", `{"version":2}`)
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	if len(sink.Approvals()) != 1 || sink.Approvals()[0].RequestID != req.RequestID {
		t.Fatalf("expected approval prompt on sink, got %+v", sink.Approvals())
	}

	// Simulate 8 concurrent approvals from Discord + Web UI: only 1 may succeed.
	var winners atomic.Int32
	var alreadyResolved atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			by := "discord"
			if idx%2 == 1 {
				by = "web"
			}
			_, err := eng.Approve(ctx, req.RequestID, by)
			if err == nil {
				winners.Add(1)
			} else if errors.Is(err, db.ErrApprovalNotPending) {
				alreadyResolved.Add(1)
			} else {
				t.Errorf("unexpected approve error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if winners.Load() != 1 || alreadyResolved.Load() != 7 {
		t.Fatalf("winners=%d alreadyResolved=%d, want 1 and 7", winners.Load(), alreadyResolved.Load())
	}

	// Verify production files promoted, *.prev backups contain v1, and drafts removed.
	prodScript, err := os.ReadFile(filepath.Join(jobDir, "script.py"))
	if err != nil || string(prodScript) != v2Script {
		t.Fatalf("script.py = %q (err=%v), want %q", prodScript, err, v2Script)
	}
	prevScript, err := os.ReadFile(filepath.Join(jobDir, "script.py.prev"))
	if err != nil || string(prevScript) != "# v1 script\n" {
		t.Fatalf("script.py.prev = %q (err=%v), want v1", prevScript, err)
	}
	if _, err := os.Stat(filepath.Join(jobDir, "script.draft.py")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("script.draft.py should be removed after promotion")
	}
	if _, err := os.Stat(filepath.Join(jobDir, "meta.draft.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("meta.draft.json should be removed after promotion")
	}

	prodMeta, err := eng.Jobs().GetJob("weather_alert")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if prodMeta.Name != "v2 name" || prodMeta.Status != JobStatusActive {
		t.Errorf("promoted meta = %+v", prodMeta)
	}
	prevMeta, err := LoadJobMeta(filepath.Join(jobDir, "meta.json.prev"))
	if err != nil || prevMeta.Name != "v1 name" {
		t.Errorf("meta.json.prev = %+v (err=%v), want v1 name", prevMeta, err)
	}

	// Second promotion cycle ensures overwriting existing *.prev works cleanly (important on Windows).
	v3Script := "# v3 script\n"
	if err := eng.Jobs().SaveDraft("weather_alert", nil, &v3Script); err != nil {
		t.Fatalf("SaveDraft v3: %v", err)
	}
	req3, err := eng.RequestApproval(ctx, "weather_alert", "v3へ更新", `{}`)
	if err != nil {
		t.Fatalf("RequestApproval v3: %v", err)
	}
	if _, err := eng.Approve(ctx, req3.RequestID, "discord"); err != nil {
		t.Fatalf("Approve v3: %v", err)
	}
	prevScript2, err := os.ReadFile(filepath.Join(jobDir, "script.py.prev"))
	if err != nil || string(prevScript2) != v2Script {
		t.Fatalf("second backup script.py.prev = %q (err=%v), want v2", prevScript2, err)
	}
}

func TestSchedulerPeriodicExecutionAndMultiLaunchPrevention(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Dispatcher.QuietHours.Enabled = false
	cfg.Dispatcher.CasualCooldownMinutes = 0
	cfg.Dispatcher.CasualDailyLimit = 100

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var totalRuns atomic.Int32
	entered := make(chan struct{}, 10)

	runner := func(ctx context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		// Hold execution longer than the 50ms schedule interval to provoke overlapping triggers.
		select {
		case <-time.After(110 * time.Millisecond):
		case <-ctx.Done():
			return RunScriptResult{}, ctx.Err()
		}
		totalRuns.Add(1)
		return RunScriptResult{
			Output: &ScriptOutput{
				Notify:   true,
				Mode:     "direct",
				Priority: PriorityCasual,
				Message:  "periodic tick",
			},
		}, nil
	}

	eng, sink := newTestEngine(t, cfg, WithScriptRunner(runner))
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:       "ticker",
		Name:     "Ticker",
		Status:   JobStatusActive,
		Triggers: []Trigger{{Type: "schedule", Expr: "@every 40ms"}},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait until the first run is actively in flight, then attempt a manual concurrent launch.
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first scheduled execution")
	}
	if _, err := eng.RunJobNow(ctx, "ticker"); !errors.Is(err, ErrJobAlreadyRunning) {
		t.Errorf("concurrent RunJobNow err = %v, want ErrJobAlreadyRunning", err)
	}

	// Wait for at least 2 completed periodic executions.
	deadline := time.Now().Add(3 * time.Second)
	for totalRuns.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	eng.Stop()

	if totalRuns.Load() < 2 {
		t.Fatalf("totalRuns = %d, want >= 2", totalRuns.Load())
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("maxInFlight = %d, want 1 (multi-launch prevention violated)", maxInFlight.Load())
	}
	if len(sink.Notifications()) < 2 {
		t.Errorf("expected >= 2 notifications on sink, got %d", len(sink.Notifications()))
	}
}

func TestSchedulerOnceAndRestartRestoration(t *testing.T) {
	t.Run("future once executes and auto-deletes", func(t *testing.T) {
		cfg := setupTestEnv(t)
		cfg.Dispatcher.QuietHours.Enabled = false

		var runs atomic.Int32
		runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
			runs.Add(1)
			return RunScriptResult{
				Output: &ScriptOutput{
					Notify:   true,
					Priority: PriorityUrgent,
					Message:  "once fired",
				},
			}, nil
		}

		eng, sink := newTestEngine(t, cfg, WithScriptRunner(runner))
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       "one_shot",
			Name:     "単発リマインド",
			Status:   JobStatusActive,
			Triggers: []Trigger{{Type: "once", After: "60ms"}},
		}); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}

		ctx := context.Background()
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer eng.Stop()

		deadline := time.Now().Add(2 * time.Second)
		for runs.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(15 * time.Millisecond)
		}
		if err := eng.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		if runs.Load() != 1 {
			t.Fatalf("runs = %d, want 1", runs.Load())
		}
		if _, err := eng.Jobs().GetJob("one_shot"); !errors.Is(err, ErrJobNotFound) {
			t.Errorf("GetJob(one_shot) err = %v, want ErrJobNotFound (auto-deleted)", err)
		}
		if dir, _ := eng.Jobs().JobDir("one_shot"); fileExists(dir) {
			t.Errorf("expected job dir %q to be auto-deleted", dir)
		}
		if len(sink.Notifications()) != 1 || sink.Notifications()[0].Message != "once fired" {
			t.Errorf("notifications = %+v", sink.Notifications())
		}
	})

	t.Run("expired once within 1 hour executes immediately on restart and auto-deletes", func(t *testing.T) {
		cfg := setupTestEnv(t)
		cfg.Dispatcher.QuietHours.Enabled = false
		jst, _ := time.LoadLocation("Asia/Tokyo")
		now := time.Date(2026, 12, 4, 12, 0, 0, 0, jst)
		clock := newFakeClock(now)

		var runs atomic.Int32
		runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
			runs.Add(1)
			return RunScriptResult{
				Output: &ScriptOutput{
					Notify:   true,
					Priority: PriorityUrgent,
					Message:  "late but within 1h",
				},
			}, nil
		}

		eng, sink := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
		// Scheduled 30 minutes ago (within 1h grace window).
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       "overdue_recent",
			Name:     "30分遅れの単発",
			Status:   JobStatusActive,
			Triggers: []Trigger{{Type: "once", At: now.Add(-30 * time.Minute).Format(time.RFC3339)}},
		}); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}

		ctx := context.Background()
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer eng.Stop()
		if err := eng.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		if runs.Load() != 1 {
			t.Fatalf("runs = %d, want 1", runs.Load())
		}
		if _, err := eng.Jobs().GetJob("overdue_recent"); !errors.Is(err, ErrJobNotFound) {
			t.Errorf("GetJob(overdue_recent) err = %v, want ErrJobNotFound (auto-deleted)", err)
		}
		if len(sink.Notifications()) != 1 || sink.Notifications()[0].Message != "late but within 1h" {
			t.Errorf("notifications = %+v", sink.Notifications())
		}
	})

	t.Run("expired once over 1 hour notifies and auto-deletes without running script", func(t *testing.T) {
		cfg := setupTestEnv(t)
		jst, _ := time.LoadLocation("Asia/Tokyo")
		now := time.Date(2026, 12, 4, 12, 0, 0, 0, jst)
		clock := newFakeClock(now)

		var runs atomic.Int32
		runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
			runs.Add(1)
			return RunScriptResult{Output: &ScriptOutput{}}, nil
		}

		eng, sink := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
		// Scheduled 2 hours ago (exceeds 1h grace window).
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       "overdue_stale",
			Name:     "2時間遅れの単発",
			Status:   JobStatusActive,
			Triggers: []Trigger{{Type: "once", At: now.Add(-2 * time.Hour).Format(time.RFC3339)}},
		}); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}

		ctx := context.Background()
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer eng.Stop()
		if err := eng.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		if runs.Load() != 0 {
			t.Fatalf("runs = %d, want 0 (stale once must not execute)", runs.Load())
		}
		if _, err := eng.Jobs().GetJob("overdue_stale"); !errors.Is(err, ErrJobNotFound) {
			t.Errorf("GetJob(overdue_stale) err = %v, want ErrJobNotFound (auto-deleted)", err)
		}
		notifs := sink.Notifications()
		if len(notifs) != 1 || !strings.Contains(notifs[0].Message, "自動削除") {
			t.Errorf("expected delayed-skip notification, got %+v", notifs)
		}
	})

	t.Run("failed once job is retained on disk for inspection and retry", func(t *testing.T) {
		cfg := setupTestEnv(t)
		jst, _ := time.LoadLocation("Asia/Tokyo")
		now := time.Date(2026, 12, 4, 12, 0, 0, 0, jst)
		clock := newFakeClock(now)

		runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
			return RunScriptResult{ExitCode: 1, Stderr: "boom"}, ErrScriptFailed
		}

		eng, _ := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       "failing_once",
			Name:     "失敗する単発",
			Status:   JobStatusActive,
			Triggers: []Trigger{{Type: "once", At: now.Add(-1 * time.Minute).Format(time.RFC3339)}},
		}); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}

		ctx := context.Background()
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer eng.Stop()
		if err := eng.WaitIdle(ctx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		meta, err := eng.Jobs().GetJob("failing_once")
		if err != nil {
			t.Fatalf("failed once job must remain on disk, got err=%v", err)
		}
		if meta.State.ConsecutiveFailures != 1 {
			t.Errorf("consecutive_failures = %d, want 1", meta.State.ConsecutiveFailures)
		}
	})

	t.Run("startup cleans up leftover archived once-only jobs while keeping schedules and drafts", func(t *testing.T) {
		cfg := setupTestEnv(t)
		jst, _ := time.LoadLocation("Asia/Tokyo")
		now := time.Date(2026, 12, 4, 12, 0, 0, 0, jst)
		clock := newFakeClock(now)

		eng, _ := newTestEngine(t, cfg, WithClock(clock.Now))
		// 1. Leftover archived once-only job -> should be deleted on Start.
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       "stale_archived_once",
			Name:     "古い単発",
			Status:   JobStatusArchived,
			Triggers: []Trigger{{Type: "once", At: now.Add(-24 * time.Hour).Format(time.RFC3339)}},
		}); err != nil {
			t.Fatalf("SaveJob stale_archived_once: %v", err)
		}
		// 2. Archived schedule job -> must NOT be deleted.
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       "archived_schedule",
			Name:     "停止した定期",
			Status:   JobStatusArchived,
			Triggers: []Trigger{{Type: "schedule", Expr: "0 7 * * *"}},
		}); err != nil {
			t.Fatalf("SaveJob archived_schedule: %v", err)
		}
		// 3. Archived once job with a pending draft -> must NOT be deleted.
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       "archived_once_with_draft",
			Name:     "修正中の単発",
			Status:   JobStatusArchived,
			Triggers: []Trigger{{Type: "once", At: now.Add(-1 * time.Hour).Format(time.RFC3339)}},
		}); err != nil {
			t.Fatalf("SaveJob archived_once_with_draft: %v", err)
		}
		if _, _, err := eng.Jobs().SaveDraftPatch("archived_once_with_draft", map[string]any{"name": "再挑戦"}, nil, false); err != nil {
			t.Fatalf("SaveDraftPatch: %v", err)
		}

		ctx := context.Background()
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer eng.Stop()

		if _, err := eng.Jobs().GetJob("stale_archived_once"); !errors.Is(err, ErrJobNotFound) {
			t.Errorf("stale_archived_once err = %v, want ErrJobNotFound", err)
		}
		if _, err := eng.Jobs().GetJob("archived_schedule"); err != nil {
			t.Errorf("archived_schedule should be preserved, got err=%v", err)
		}
		if _, err := eng.Jobs().GetJob("archived_once_with_draft"); err != nil {
			t.Errorf("archived_once_with_draft should be preserved, got err=%v", err)
		}
	})
}

func TestSchedulerNextRunPersistenceClampAndRestore(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Runner.MinNextRunSeconds = 60
	jst, _ := time.LoadLocation("Asia/Tokyo")
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, jst)
	clock := newFakeClock(t0)

	var triggers []string
	var mu sync.Mutex
	runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		mu.Lock()
		triggers = append(triggers, input.Trigger)
		count := len(triggers)
		mu.Unlock()
		if count == 1 {
			// Request 5s (< min_next_run_seconds=60) -> must clamp to +60s.
			return RunScriptResult{
				Output: &ScriptOutput{
					Notify:  false,
					NextRun: &NextRunSpec{After: "5s"},
				},
			}, nil
		}
		return RunScriptResult{Output: &ScriptOutput{Notify: false}}, nil
	}

	eng1, _ := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
	if _, err := eng1.Jobs().SaveJob(JobMeta{
		ID:     "self_sched",
		Name:   "自己スケジュール",
		Status: JobStatusActive,
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	ctx := context.Background()
	if _, err := eng1.RunJobNow(ctx, "self_sched"); err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}

	meta, err := eng1.Jobs().GetJob("self_sched")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	wantNext := t0.Add(60 * time.Second)
	if meta.State.NextRunAt == nil || !meta.State.NextRunAt.Equal(wantNext) {
		t.Fatalf("next_run_at = %v, want %v (clamped to min_next_run_seconds)", meta.State.NextRunAt, wantNext)
	}
	eng1.Stop()

	// Simulate restart at t0 + 60s with a fresh Engine reading persisted meta.json.
	clock.Set(wantNext)
	eng2, _ := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
	if err := eng2.Start(ctx); err != nil {
		t.Fatalf("eng2 Start: %v", err)
	}
	defer eng2.Stop()
	if err := eng2.WaitIdle(ctx); err != nil {
		t.Fatalf("eng2 WaitIdle: %v", err)
	}

	mu.Lock()
	gotTriggers := append([]string(nil), triggers...)
	mu.Unlock()
	if len(gotTriggers) != 2 || gotTriggers[0] != "manual" || gotTriggers[1] != "next_run" {
		t.Fatalf("triggers = %v, want [manual next_run]", gotTriggers)
	}

	meta2, err := eng2.Jobs().GetJob("self_sched")
	if err != nil {
		t.Fatalf("GetJob after next_run: %v", err)
	}
	if meta2.State.NextRunAt != nil {
		t.Errorf("next_run_at should be cleared after execution, got %v", meta2.State.NextRunAt)
	}
}

func TestDispatcherQuietHoursCooldownDailyLimitAndUrgentBypass(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Timezone = "Asia/Tokyo"
	cfg.Dispatcher.QuietHours = config.QuietHoursConfig{
		Enabled: true,
		Start:   "23:00",
		End:     "07:00",
	}
	cfg.Dispatcher.CasualCooldownMinutes = 120
	cfg.Dispatcher.CasualDailyLimit = 2

	jst, _ := time.LoadLocation("Asia/Tokyo")
	clock := newFakeClock(time.Date(2026, 12, 4, 23, 30, 0, 0, jst))

	var nextPriority string
	var nextMsg string
	runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		return RunScriptResult{
			Output: &ScriptOutput{
				Notify:   true,
				Mode:     "direct",
				Priority: nextPriority,
				Message:  nextMsg,
			},
		}, nil
	}

	eng, sink := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
	if _, err := eng.Jobs().SaveJob(JobMeta{ID: "notifier", Status: JobStatusActive}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	ctx := context.Background()

	run := func(priority, msg string) {
		t.Helper()
		nextPriority = priority
		nextMsg = msg
		if _, err := eng.RunJobNow(ctx, "notifier"); err != nil {
			t.Fatalf("RunJobNow(%s, %s): %v", priority, msg, err)
		}
	}

	// 23:30 JST (quiet hours): casual suppressed, urgent delivered.
	run(PriorityCasual, "quiet-casual-1")
	run(PriorityUrgent, "quiet-urgent-1")

	// 06:59 JST next day (still quiet hours): casual suppressed.
	clock.Set(time.Date(2026, 12, 5, 6, 59, 0, 0, jst))
	run(PriorityCasual, "quiet-casual-2")

	// 08:00 JST (active hours): casual #1 delivered.
	clock.Set(time.Date(2026, 12, 5, 8, 0, 0, 0, jst))
	run(PriorityCasual, "day-casual-1")

	// 09:00 JST (within 120m cooldown): casual suppressed, urgent delivered.
	clock.Set(time.Date(2026, 12, 5, 9, 0, 0, 0, jst))
	run(PriorityCasual, "cooldown-casual")
	run(PriorityUrgent, "cooldown-urgent")

	// 10:30 JST (150m after casual #1): casual #2 delivered (hits daily limit = 2).
	clock.Set(time.Date(2026, 12, 5, 10, 30, 0, 0, jst))
	run(PriorityCasual, "day-casual-2")

	// 13:00 JST (cooldown passed, but daily limit reached): casual suppressed, urgent delivered.
	clock.Set(time.Date(2026, 12, 5, 13, 0, 0, 0, jst))
	run(PriorityCasual, "limit-casual")
	run(PriorityUrgent, "limit-urgent")

	// 08:00 JST next day (Dec 6): daily limit resets -> casual delivered.
	clock.Set(time.Date(2026, 12, 6, 8, 0, 0, 0, jst))
	run(PriorityCasual, "nextday-casual")

	gotMsgs := make([]string, 0)
	for _, n := range sink.Notifications() {
		gotMsgs = append(gotMsgs, n.Message)
	}
	wantMsgs := []string{
		"quiet-urgent-1",
		"day-casual-1",
		"cooldown-urgent",
		"day-casual-2",
		"limit-urgent",
		"nextday-casual",
	}
	if strings.Join(gotMsgs, ",") != strings.Join(wantMsgs, ",") {
		t.Fatalf("delivered messages = %v, want %v", gotMsgs, wantMsgs)
	}

	// Verify delivered job notifications were also recorded in messages table.
	timeline, err := eng.DB().ListRecentMessages(ctx, db.DefaultSessionID, 20, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(timeline) != len(wantMsgs) {
		t.Errorf("messages table count = %d, want %d", len(timeline), len(wantMsgs))
	}
}

func TestEventChainDepthAndDebounce(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Runner.MaxEventDepth = 3
	cfg.Webhook.EventDebounceSeconds = 60

	jst, _ := time.LoadLocation("Asia/Tokyo")
	clock := newFakeClock(time.Date(2026, 12, 4, 15, 0, 0, 0, jst))

	var mu sync.Mutex
	var executed []string
	runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		mu.Lock()
		executed = append(executed, job.ID)
		mu.Unlock()

		var emit []EmittedEvent
		switch job.ID {
		case "job_a":
			emit = []EmittedEvent{{Name: "ev.step1", Payload: map[string]any{"from": "a"}}}
		case "job_b":
			emit = []EmittedEvent{{Name: "ev.step2", Payload: map[string]any{"from": "b"}}}
		case "job_c":
			emit = []EmittedEvent{{Name: "ev.step3", Payload: map[string]any{"from": "c"}}}
		}
		return RunScriptResult{Output: &ScriptOutput{EmitEvents: emit}}, nil
	}

	eng, _ := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
	for _, spec := range []struct{ id, ev string }{
		{"job_a", "ev.start"},
		{"job_b", "ev.step1"},
		{"job_c", "ev.step2"},
		{"job_d", "ev.step3"},
	} {
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       spec.id,
			Status:   JobStatusActive,
			Triggers: []Trigger{{Type: "event", Name: spec.ev}},
		}); err != nil {
			t.Fatalf("SaveJob %s: %v", spec.id, err)
		}
	}

	ctx := context.Background()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	triggered, err := eng.EmitEvent(ctx, "ev.start", map[string]any{"origin": "test"})
	if err != nil {
		t.Fatalf("EmitEvent: %v", err)
	}
	if len(triggered) != 1 || triggered[0] != "job_a" {
		t.Fatalf("triggered = %v, want [job_a]", triggered)
	}
	if err := eng.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	// Depth 0 (ev.start -> job_a), Depth 1 (ev.step1 -> job_b), Depth 2 (ev.step2 -> job_c).
	// Depth 3 (ev.step3 -> job_d) must be blocked by max_event_depth = 3.
	mu.Lock()
	got := append([]string(nil), executed...)
	mu.Unlock()
	if strings.Join(got, ",") != "job_a,job_b,job_c" {
		t.Fatalf("executed chain = %v, want [job_a job_b job_c]", got)
	}

	// Debounce: emitting ev.start again within 60s must return ErrEventDebounced.
	clock.Advance(30 * time.Second)
	if _, err := eng.EmitEvent(ctx, "ev.start", nil); !errors.Is(err, ErrEventDebounced) {
		t.Fatalf("debounced EmitEvent err = %v, want ErrEventDebounced", err)
	}

	// After 60s debounce expires, ev.start is accepted again.
	clock.Advance(31 * time.Second)
	if _, err := eng.EmitEvent(ctx, "ev.start", nil); err != nil {
		t.Fatalf("post-debounce EmitEvent err = %v", err)
	}
	if err := eng.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle 2: %v", err)
	}
}

func TestConsecutiveFailuresBrokenAndSelfScheduledFallbackRetry(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Runner.FallbackRetryMinutes = 45
	jst, _ := time.LoadLocation("Asia/Tokyo")
	t0 := time.Date(2026, 12, 4, 14, 0, 0, 0, jst)
	clock := newFakeClock(t0)

	runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		return RunScriptResult{ExitCode: 1, Stderr: "boom"}, ErrScriptFailed
	}

	eng, sink := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
	initialNext := t0
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:                     "flaky_self",
		Name:                   "不安定ジョブ",
		Status:                 JobStatusActive,
		MaxConsecutiveFailures: 2,
		State:                  JobState{NextRunAt: &initialNext},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	ctx := context.Background()

	// Failure #1: stays active, schedules fallback retry +45m, no urgent alert yet.
	if _, err := eng.ExecuteJob(ctx, "flaky_self", RunScriptInput{Trigger: "next_run"}); !errors.Is(err, ErrScriptFailed) {
		t.Fatalf("failure 1 err = %v, want ErrScriptFailed", err)
	}
	m1, err := eng.Jobs().GetJob("flaky_self")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if m1.Status != JobStatusActive || m1.State.ConsecutiveFailures != 1 {
		t.Fatalf("after 1st failure: status=%s failures=%d", m1.Status, m1.State.ConsecutiveFailures)
	}
	wantRetry := t0.Add(45 * time.Minute)
	if m1.State.NextRunAt == nil || !m1.State.NextRunAt.Equal(wantRetry) {
		t.Fatalf("fallback retry next_run_at = %v, want %v", m1.State.NextRunAt, wantRetry)
	}
	if len(sink.Notifications()) != 0 {
		t.Errorf("expected no urgent alert before reaching limit, got %+v", sink.Notifications())
	}

	// Failure #2: hits limit -> transitions to broken, clears next_run_at, sends urgent alert.
	clock.Advance(45 * time.Minute)
	if _, err := eng.ExecuteJob(ctx, "flaky_self", RunScriptInput{Trigger: "next_run"}); !errors.Is(err, ErrScriptFailed) {
		t.Fatalf("failure 2 err = %v, want ErrScriptFailed", err)
	}
	m2, err := eng.Jobs().GetJob("flaky_self")
	if err != nil {
		t.Fatalf("GetJob 2: %v", err)
	}
	if m2.Status != JobStatusBroken || m2.State.ConsecutiveFailures != 2 || m2.State.NextRunAt != nil {
		t.Fatalf("after 2nd failure: %+v", m2)
	}
	notifs := sink.Notifications()
	if len(notifs) != 1 || notifs[0].Priority != PriorityUrgent || !strings.Contains(notifs[0].Message, "broken") {
		t.Fatalf("expected broken urgent notification, got %+v", notifs)
	}
}

func TestEndToEndWithRealRunScriptApprovalAndEventChain(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Dispatcher.QuietHours.Enabled = false
	cfg.Dispatcher.CasualCooldownMinutes = 0
	cfg.Dispatcher.CasualDailyLimit = 10

	eng, sink := newTestEngine(t, cfg)
	ctx := context.Background()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	producerScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json, sys
inp = json.load(sys.stdin)
city = inp["context"]["event_payload"]["city"]
print(json.dumps({
    "notify": True,
    "mode": "direct",
    "priority": "casual",
    "channel": "default",
    "message": f"producer saw {city}",
    "memory_note": {"content": f"checked {city}", "ttl_hours": 12},
    "emit_events": [{"name": "chain.next", "payload": {"city": city, "prob": 80}}],
}))
`
	consumerScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json, sys
inp = json.load(sys.stdin)
p = inp["context"]["event_payload"]
print(json.dumps({
    "notify": True,
    "mode": "direct",
    "priority": "urgent",
    "channel": "urgent",
    "message": f"consumer alert {p['city']} {p['prob']}%",
}))
`

	// Save drafts and promote both jobs through the approval workflow.
	if err := eng.Jobs().SaveDraft("producer", &JobMeta{
		ID:       "producer",
		Name:     "Producer",
		Status:   JobStatusDraft,
		Triggers: []Trigger{{Type: "event", Name: "webhook.ping"}},
	}, &producerScript); err != nil {
		t.Fatalf("SaveDraft producer: %v", err)
	}
	req1, err := eng.RequestApproval(ctx, "producer", "approve producer", "{}")
	if err != nil {
		t.Fatalf("RequestApproval producer: %v", err)
	}
	if _, err := eng.Approve(ctx, req1.RequestID, "discord"); err != nil {
		t.Fatalf("Approve producer: %v", err)
	}

	if err := eng.Jobs().SaveDraft("consumer", &JobMeta{
		ID:       "consumer",
		Name:     "Consumer",
		Status:   JobStatusDraft,
		Triggers: []Trigger{{Type: "event", Name: "chain.next"}},
	}, &consumerScript); err != nil {
		t.Fatalf("SaveDraft consumer: %v", err)
	}
	req2, err := eng.RequestApproval(ctx, "consumer", "approve consumer", "{}")
	if err != nil {
		t.Fatalf("RequestApproval consumer: %v", err)
	}
	if _, err := eng.Approve(ctx, req2.RequestID, "web"); err != nil {
		t.Fatalf("Approve consumer: %v", err)
	}

	// Fire top-level event -> real Python scripts run via uv and chain together.
	if _, err := eng.EmitEvent(ctx, "webhook.ping", map[string]any{"city": "Tokyo"}); err != nil {
		t.Fatalf("EmitEvent: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := eng.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	notifs := sink.Notifications()
	if len(notifs) != 2 {
		t.Fatalf("notifications = %+v, want 2", notifs)
	}
	if notifs[0].Message != "producer saw Tokyo" || notifs[1].Message != "consumer alert Tokyo 80%" {
		t.Errorf("unexpected notification messages: %+v", notifs)
	}

	mems, err := eng.DB().ListActiveMemories(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("ListActiveMemories: %v", err)
	}
	if len(mems) != 1 || mems[0].Content != "checked Tokyo" {
		t.Errorf("memories = %+v, want [checked Tokyo]", mems)
	}
}

func TestPromoteDraftRejectsModifiedDraftHash(t *testing.T) {
	cfg := setupTestEnv(t)
	eng, _ := newTestEngine(t, cfg)
	ctx := context.Background()

	jobDir := writeJobScript(t, cfg, "hash_job", "script.py", "# v1\n")
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:     "hash_job",
		Name:   "v1",
		Status: JobStatusActive,
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	v2Script := "# v2 approved draft\n"
	if err := eng.Jobs().SaveDraft("hash_job", &JobMeta{ID: "hash_job", Name: "v2"}, &v2Script); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	req, err := eng.RequestApproval(ctx, "hash_job", "promote v2", "{}")
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}

	// Tamper with script.draft.py after approval was requested.
	tampered := "# v2 tampered after request\n"
	if err := eng.Jobs().SaveDraft("hash_job", nil, &tampered); err != nil {
		t.Fatalf("SaveDraft tamper: %v", err)
	}

	if _, err := eng.Approve(ctx, req.RequestID, "discord"); !errors.Is(err, ErrDraftChanged) {
		t.Fatalf("Approve after draft edit err = %v, want ErrDraftChanged", err)
	}

	// Production files must remain v1.
	gotScript, err := os.ReadFile(filepath.Join(jobDir, "script.py"))
	if err != nil || string(gotScript) != "# v1\n" {
		t.Fatalf("production script.py = %q (err=%v), want v1", gotScript, err)
	}
}

func TestPromoteDraftRollbackOnFileFailure(t *testing.T) {
	cfg := setupTestEnv(t)
	eng, _ := newTestEngine(t, cfg)
	ctx := context.Background()

	jobDir := writeJobScript(t, cfg, "rollback_job", "script.py", "# v1\n")
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:     "rollback_job",
		Name:   "v1",
		Status: JobStatusActive,
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	v2Script := "# v2\n"
	if err := eng.Jobs().SaveDraft("rollback_job", &JobMeta{ID: "rollback_job", Name: "v2"}, &v2Script); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	req, err := eng.RequestApproval(ctx, "rollback_job", "promote v2", "{}")
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}

	// Inject a mid-promotion I/O failure: place a non-empty directory at meta.json.prev
	// so script.py promotion succeeds first, then meta.json backup fails.
	blockerDir := filepath.Join(jobDir, "meta.json.prev")
	if err := os.MkdirAll(blockerDir, 0o755); err != nil {
		t.Fatalf("mkdir blocker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blockerDir, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}

	if _, err := eng.Approve(ctx, req.RequestID, "discord"); err == nil {
		t.Fatalf("expected promotion error when meta.json.prev is a non-empty dir")
	}

	// Verify script.py and script.draft.py were rolled back cleanly.
	prodScript, err := os.ReadFile(filepath.Join(jobDir, "script.py"))
	if err != nil || string(prodScript) != "# v1\n" {
		t.Fatalf("rolled back script.py = %q (err=%v), want # v1", prodScript, err)
	}
	draftScript, err := os.ReadFile(filepath.Join(jobDir, "script.draft.py"))
	if err != nil || string(draftScript) != v2Script {
		t.Fatalf("rolled back script.draft.py = %q (err=%v), want # v2", draftScript, err)
	}

	// Verify approval record was reverted to pending so retry works once obstacle is cleared.
	gotApproval, err := eng.DB().GetApproval(ctx, req.RequestID)
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	if gotApproval.Status != db.ApprovalStatusPending {
		t.Fatalf("approval status = %q, want pending", gotApproval.Status)
	}

	if err := os.RemoveAll(blockerDir); err != nil {
		t.Fatalf("remove blocker: %v", err)
	}
	promoted, err := eng.Approve(ctx, req.RequestID, "discord")
	if err != nil {
		t.Fatalf("retry Approve after removing blocker failed: %v", err)
	}
	if promoted.Name != "v2" {
		t.Errorf("promoted.Name = %q, want v2", promoted.Name)
	}
}

func TestNextRunRetainedAcrossOtherTriggersAndCollisionRetry(t *testing.T) {
	t.Run("non-next_run trigger preserves existing state.next_run_at", func(t *testing.T) {
		cfg := setupTestEnv(t)
		jst, _ := time.LoadLocation("Asia/Tokyo")
		t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, jst)
		clock := newFakeClock(t0)

		runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
			return RunScriptResult{Output: &ScriptOutput{Notify: false}}, nil
		}

		eng, _ := newTestEngine(t, cfg, WithClock(clock.Now), WithScriptRunner(runner))
		reserved := t0.Add(2 * time.Hour)
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:     "keep_next_run",
			Status: JobStatusActive,
			State:  JobState{NextRunAt: &reserved},
		}); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}

		ctx := context.Background()
		if _, err := eng.RunJobNow(ctx, "keep_next_run"); err != nil {
			t.Fatalf("RunJobNow: %v", err)
		}

		meta, err := eng.Jobs().GetJob("keep_next_run")
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if meta.State.NextRunAt == nil || !meta.State.NextRunAt.Equal(reserved) {
			t.Fatalf("next_run_at = %v, want preserved %v", meta.State.NextRunAt, reserved)
		}

		// When trigger IS "next_run" and script returns no new next_run, it IS consumed.
		if _, err := eng.ExecuteJob(ctx, "keep_next_run", RunScriptInput{Trigger: "next_run"}); err != nil {
			t.Fatalf("ExecuteJob(next_run): %v", err)
		}
		meta2, err := eng.Jobs().GetJob("keep_next_run")
		if err != nil {
			t.Fatalf("GetJob 2: %v", err)
		}
		if meta2.State.NextRunAt != nil {
			t.Errorf("next_run_at = %v, want nil after next_run execution", meta2.State.NextRunAt)
		}
	})

	t.Run("once and next_run retry after ErrJobAlreadyRunning instead of dropping", func(t *testing.T) {
		cfg := setupTestEnv(t)

		manualStarted := make(chan struct{})
		releaseManual := make(chan struct{})
		var mu sync.Mutex
		var seenTriggers []string

		runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
			if input.Trigger == "manual" {
				close(manualStarted)
				<-releaseManual
			}
			mu.Lock()
			seenTriggers = append(seenTriggers, input.Trigger)
			mu.Unlock()
			return RunScriptResult{Output: &ScriptOutput{Notify: false}}, nil
		}

		eng, _ := newTestEngine(t, cfg,
			WithScriptRunner(runner),
			WithBusyRetryDelay(20*time.Millisecond),
		)

		// Job scheduled with a once trigger firing in 40ms.
		if _, err := eng.Jobs().SaveJob(JobMeta{
			ID:       "collide_once",
			Status:   JobStatusActive,
			Triggers: []Trigger{{Type: "once", After: "40ms"}},
		}); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}

		ctx := context.Background()
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer eng.Stop()

		// Occupy the job with a manual run while the once timer fires at 40ms.
		manualDone := make(chan error, 1)
		go func() {
			_, err := eng.RunJobNow(ctx, "collide_once")
			manualDone <- err
		}()
		<-manualStarted
		time.Sleep(80 * time.Millisecond) // Let the 40ms once timer fire and collide.
		close(releaseManual)

		if err := <-manualDone; err != nil {
			t.Fatalf("manual run error: %v", err)
		}

		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := eng.WaitIdle(waitCtx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		mu.Lock()
		got := append([]string(nil), seenTriggers...)
		mu.Unlock()
		if strings.Join(got, ",") != "manual,once" {
			t.Fatalf("triggers = %v, want [manual once]", got)
		}

		if _, err := eng.Jobs().GetJob("collide_once"); !errors.Is(err, ErrJobNotFound) {
			t.Errorf("GetJob(collide_once) err = %v, want ErrJobNotFound after retried once completed", err)
		}
	})
}

func TestExpiredOnceDoesNotArchiveReplacedJob(t *testing.T) {
	cfg := setupTestEnv(t)
	jst, _ := time.LoadLocation("Asia/Tokyo")
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, jst)
	clock := newFakeClock(now)

	eng, sink := newTestEngine(t, cfg, WithClock(clock.Now))
	oldAt := now.Add(-2 * time.Hour)
	oldMeta, err := eng.Jobs().SaveJob(JobMeta{
		ID:       "replaceable_once",
		Name:     "old expired once",
		Status:   JobStatusActive,
		Triggers: []Trigger{{Type: "once", At: oldAt.Format(time.RFC3339)}},
	})
	if err != nil {
		t.Fatalf("SaveJob old: %v", err)
	}

	// Replace the job with a brand-new active schedule before the stale expired-once callback executes.
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:       "replaceable_once",
		Name:     "new active schedule",
		Status:   JobStatusActive,
		Triggers: []Trigger{{Type: "schedule", Expr: "0 9 * * *"}},
	}); err != nil {
		t.Fatalf("SaveJob new: %v", err)
	}

	// Trigger the stale expired-once handler carrying the old snapshot & oldAt.
	eng.onExpiredOnce(oldMeta, oldAt)
	if err := eng.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	current, err := eng.Jobs().GetJob("replaceable_once")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if current.Status != JobStatusActive || current.Name != "new active schedule" {
		t.Fatalf("replaced job was wrongly modified: %+v", current)
	}
	if len(sink.Notifications()) != 0 {
		t.Errorf("expected no expired-once notification for replaced job, got %+v", sink.Notifications())
	}
}

type blockingCasualSink struct {
	casualEntered chan struct{}
	releaseCasual chan struct{}
	mu            sync.Mutex
	notifs        []Notification
}

func (s *blockingCasualSink) Name() string { return "blocking-casual-sink" }
func (s *blockingCasualSink) SendNotification(_ context.Context, n Notification) error {
	if n.Priority != PriorityUrgent {
		select {
		case s.casualEntered <- struct{}{}:
		default:
		}
		<-s.releaseCasual
	}
	s.mu.Lock()
	s.notifs = append(s.notifs, n)
	s.mu.Unlock()
	return nil
}
func (s *blockingCasualSink) SendApprovalRequest(_ context.Context, _ ApprovalPrompt) error {
	return nil
}

func TestUrgentNotificationBypassesSlowCasualDelivery(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Dispatcher.QuietHours.Enabled = false
	cfg.Dispatcher.CasualCooldownMinutes = 0
	cfg.Dispatcher.CasualDailyLimit = 10

	runner := func(_ context.Context, _ *config.Config, job JobMeta, input RunScriptInput) (RunScriptResult, error) {
		priority := PriorityCasual
		if job.ID == "urgent_job" {
			priority = PriorityUrgent
		}
		return RunScriptResult{
			Output: &ScriptOutput{
				Notify:   true,
				Mode:     "direct",
				Priority: priority,
				Message:  job.ID + " msg",
			},
		}, nil
	}

	coreDB, err := db.Open(context.Background(), cfg.CoreDBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer coreDB.Close()

	eng, err := NewEngine(cfg, coreDB, WithScriptRunner(runner))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	sink := &blockingCasualSink{
		casualEntered: make(chan struct{}, 1),
		releaseCasual: make(chan struct{}),
	}
	eng.RegisterSink(sink)

	for _, id := range []string{"casual_job", "urgent_job"} {
		if _, err := eng.Jobs().SaveJob(JobMeta{ID: id, Status: JobStatusActive}); err != nil {
			t.Fatalf("SaveJob %s: %v", id, err)
		}
	}

	ctx := context.Background()
	casualDone := make(chan error, 1)
	go func() {
		_, err := eng.RunJobNow(ctx, "casual_job")
		casualDone <- err
	}()

	// Wait until casual_job holds casualDispatchMu inside SendNotification.
	select {
	case <-sink.casualEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for casual delivery to enter sink")
	}

	// Run urgent_job while casual delivery is blocked: urgent MUST complete immediately.
	urgentDone := make(chan error, 1)
	go func() {
		_, err := eng.RunJobNow(ctx, "urgent_job")
		urgentDone <- err
	}()

	select {
	case err := <-urgentDone:
		if err != nil {
			t.Fatalf("urgent_job failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(sink.releaseCasual)
		t.Fatal("urgent notification blocked behind slow casual delivery")
	}

	// Verify urgent arrived before casual finished.
	sink.mu.Lock()
	if len(sink.notifs) != 1 || sink.notifs[0].JobID != "urgent_job" {
		t.Errorf("expected urgent_job notification first, got %+v", sink.notifs)
	}
	sink.mu.Unlock()

	close(sink.releaseCasual)
	if err := <-casualDone; err != nil {
		t.Fatalf("casual_job failed: %v", err)
	}
}

func TestApproveDynamicallyArmsEveryScheduleAndDeliversNotification(t *testing.T) {
	cfg := setupTestEnv(t)
	cfg.Dispatcher.QuietHours.Enabled = false
	cfg.Dispatcher.CasualCooldownMinutes = 0
	cfg.Dispatcher.CasualDailyLimit = 20

	eng, sink := newTestEngine(t, cfg)
	ctx := context.Background()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	scriptV1 := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json
print(json.dumps({"notify": True, "mode": "direct", "priority": "casual", "message": "v1 tick"}))
`
	if err := eng.Jobs().SaveDraft("dyn_every", &JobMeta{
		ID:       "dyn_every",
		Name:     "動的スケジュール",
		Status:   JobStatusDraft,
		Triggers: []Trigger{{Type: "schedule", Expr: "@every 80ms"}},
	}, &scriptV1); err != nil {
		t.Fatalf("SaveDraft v1: %v", err)
	}
	req1, err := eng.RequestApproval(ctx, "dyn_every", "create periodic job", "{}")
	if err != nil {
		t.Fatalf("RequestApproval v1: %v", err)
	}
	promoted1, err := eng.Approve(ctx, req1.RequestID, "discord:owner")
	if err != nil {
		t.Fatalf("Approve v1: %v", err)
	}
	if promoted1.Status != JobStatusActive {
		t.Fatalf("promoted1 status = %q, want active", promoted1.Status)
	}

	deadline := time.Now().Add(10 * time.Second)
	for len(sink.Notifications()) == 0 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	notifs := sink.Notifications()
	if len(notifs) == 0 || notifs[0].Message != "v1 tick" {
		t.Fatalf("expected dynamically scheduled v1 notification, got %+v", notifs)
	}

	runs, err := eng.DB().ListJobRuns(ctx, "dyn_every", 5)
	if err != nil || len(runs) == 0 || !runs[0].Notified || runs[0].TriggerType != "schedule" {
		t.Fatalf("expected notified schedule job_run, got runs=%+v err=%v", runs, err)
	}

	// Update existing job's script via draft -> approve -> dynamically reloaded in scheduler.
	scriptV2 := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json
print(json.dumps({"notify": True, "mode": "direct", "priority": "casual", "message": "v2 tick"}))
`
	if _, _, err := eng.Jobs().SaveDraftPatch("dyn_every", map[string]any{
		"triggers": []map[string]any{{"type": "schedule", "expr": "@every 60ms"}},
	}, &scriptV2, false); err != nil {
		t.Fatalf("SaveDraftPatch v2: %v", err)
	}
	req2, err := eng.RequestApproval(ctx, "dyn_every", "update periodic job", "{}")
	if err != nil {
		t.Fatalf("RequestApproval v2: %v", err)
	}
	if _, err := eng.Approve(ctx, req2.RequestID, "discord:owner"); err != nil {
		t.Fatalf("Approve v2: %v", err)
	}

	seenV2 := false
	deadline2 := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline2) {
		for _, n := range sink.Notifications() {
			if n.Message == "v2 tick" {
				seenV2 = true
				break
			}
		}
		if seenV2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !seenV2 {
		t.Fatalf("expected dynamically reloaded v2 notification, got %+v", sink.Notifications())
	}
}

func TestExistingJobSafeEditingMergeDryRunRevisedApprovalAndRollback(t *testing.T) {
	cfg := setupTestEnv(t)
	jst, _ := time.LoadLocation("Asia/Tokyo")
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, jst)
	clock := newFakeClock(t0)

	if err := os.WriteFile(cfg.Paths.JobSecretsFile, []byte("WEATHER_API_KEY=secret-val-xyz\n"), 0o600); err != nil {
		t.Fatalf("write secrets: %v", err)
	}

	eng, _ := newTestEngine(t, cfg, WithClock(clock.Now))
	ctx := context.Background()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	prodScript := `# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import json, os, sys
inp = json.load(sys.stdin)
city = inp["args"].get("city", "unknown")
has_key = "WEATHER_API_KEY" in os.environ
print(json.dumps({"notify": True, "mode": "direct", "message": f"{city}:{has_key}"}))
`
	writeJobScript(t, cfg, "edit_target", "script.py", prodScript)
	lastRun := t0.Add(-1 * time.Hour)
	if _, err := eng.Jobs().SaveJob(JobMeta{
		ID:                     "edit_target",
		Name:                   "天気監視",
		Description:            "元々の説明",
		Status:                 JobStatusActive,
		Triggers:               []Trigger{{Type: "schedule", Expr: "0 7 * * *"}},
		Args:                   map[string]any{"city": "Tokyo"},
		UseDB:                  false,
		EnvKeys:                []string{"WEATHER_API_KEY"},
		TimeoutSeconds:         30,
		MaxConsecutiveFailures: 3,
		State:                  JobState{LastRunAt: &lastRun},
	}); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	// 1. Reserved env key must be rejected at draft save time.
	if _, _, err := eng.Jobs().SaveDraftPatch("edit_target", map[string]any{
		"env_keys": []string{"PATH"},
	}, nil, false); err == nil {
		t.Fatalf("expected error for reserved env_key PATH")
	}

	// 2. Partial meta-only edit preserves untouched fields (name, description, env_keys, timeout_seconds).
	merged, changedFields, err := eng.Jobs().SaveDraftPatch("edit_target", map[string]any{
		"triggers": []map[string]any{{"type": "schedule", "expr": "0 8 * * *"}},
		"args":     map[string]any{"city": "Osaka"},
	}, nil, false)
	if err != nil {
		t.Fatalf("SaveDraftPatch meta-only: %v", err)
	}
	if merged.Name != "天気監視" || merged.Description != "元々の説明" || len(merged.EnvKeys) != 1 || merged.EnvKeys[0] != "WEATHER_API_KEY" || merged.TimeoutSeconds != 30 {
		t.Fatalf("partial merge lost existing fields: %+v", merged)
	}
	if len(changedFields) != 2 {
		t.Fatalf("changedFields = %v, want [args triggers]", changedFields)
	}

	// 3. DryRun with meta.draft.json only (no script.draft.py) must execute production script.py with draft meta!
	dryRes, err := eng.DryRunJob(ctx, "edit_target", RunScriptInput{Trigger: "manual", UseDraft: true})
	if err != nil {
		t.Fatalf("DryRunJob with meta.draft.json only failed: %v", err)
	}
	if dryRes.Output == nil || dryRes.Output.Message != "Osaka:True" {
		t.Fatalf("dryRes.Output = %+v, want message 'Osaka:True'", dryRes.Output)
	}

	// 4. Superseding approval request marks the earlier pending approval as "revised".
	reqOld, err := eng.RequestApproval(ctx, "edit_target", "大阪へ変更 v1", "{}")
	if err != nil {
		t.Fatalf("RequestApproval old: %v", err)
	}
	cs := ExtractDraftChangeSummary(reqOld.PayloadJSON)
	if cs == nil || cs.Action != "update" || len(cs.ChangedFiles) != 1 || cs.ChangedFiles[0] != "meta.json" {
		t.Fatalf("unexpected change summary: %+v", cs)
	}
	if strings.Contains(reqOld.PayloadJSON, "secret-val-xyz") {
		t.Fatalf("secret value leaked into approval payload_json")
	}

	if _, _, err := eng.Jobs().SaveDraftPatch("edit_target", map[string]any{
		"args": map[string]any{"city": "Kyoto"},
	}, nil, false); err != nil {
		t.Fatalf("SaveDraftPatch v2: %v", err)
	}
	reqNew, err := eng.RequestApproval(ctx, "edit_target", "京都へ変更 v2", "{}")
	if err != nil {
		t.Fatalf("RequestApproval new: %v", err)
	}

	oldAfter, err := eng.DB().GetApproval(ctx, reqOld.RequestID)
	if err != nil || oldAfter.Status != db.ApprovalStatusRevised {
		t.Fatalf("old approval = %+v (err=%v), want status=revised", oldAfter, err)
	}
	if _, err := eng.Approve(ctx, reqOld.RequestID, "discord:owner"); !errors.Is(err, db.ErrApprovalNotPending) {
		t.Fatalf("approving superseded request err = %v, want ErrApprovalNotPending", err)
	}

	// 5. Promote latest approval: LastRunAt and CreatedAt preserved, args/triggers updated.
	clock.Advance(5 * time.Minute)
	promoted, err := eng.Approve(ctx, reqNew.RequestID, "discord:owner")
	if err != nil {
		t.Fatalf("Approve new: %v", err)
	}
	if promoted.Args["city"] != "Kyoto" || promoted.Triggers[0].Expr != "0 8 * * *" {
		t.Fatalf("promoted meta = %+v", promoted)
	}
	if promoted.State.LastRunAt == nil || !promoted.State.LastRunAt.Equal(lastRun) {
		t.Fatalf("promoted LastRunAt = %v, want preserved %v", promoted.State.LastRunAt, lastRun)
	}

	// 6. Rollback restores previous meta.json (Tokyo, 0 7 * * *).
	rolledBack, err := eng.RollbackJob("edit_target")
	if err != nil {
		t.Fatalf("RollbackJob: %v", err)
	}
	if rolledBack.Args["city"] != "Tokyo" || rolledBack.Triggers[0].Expr != "0 7 * * *" {
		t.Fatalf("rolledBack meta = %+v, want Tokyo / 0 7 * * *", rolledBack)
	}

	// 7. DiscardDraft cleans up draft files and marks pending approvals as revised.
	if _, _, err := eng.Jobs().SaveDraftPatch("edit_target", map[string]any{"name": "破棄予定"}, nil, false); err != nil {
		t.Fatalf("SaveDraftPatch for discard: %v", err)
	}
	reqDiscard, err := eng.RequestApproval(ctx, "edit_target", "破棄予定", "{}")
	if err != nil {
		t.Fatalf("RequestApproval discard: %v", err)
	}
	discarded, err := eng.DiscardDraft(ctx, "edit_target", "user")
	if err != nil || !discarded {
		t.Fatalf("DiscardDraft = (%t, %v), want (true, nil)", discarded, err)
	}
	apDiscarded, err := eng.DB().GetApproval(ctx, reqDiscard.RequestID)
	if err != nil || apDiscarded.Status != db.ApprovalStatusRevised {
		t.Fatalf("discarded approval = %+v (err=%v), want revised", apDiscarded, err)
	}

	// 8. ArchiveJob transitions job to archived, and /delete removes it completely.
	archived, err := eng.ArchiveJob("edit_target")
	if err != nil || archived.Status != JobStatusArchived {
		t.Fatalf("ArchiveJob = (%+v, %v), want archived", archived, err)
	}
	if _, _, err := eng.Jobs().SaveDraftPatch("edit_target", map[string]any{"name": "削除前の下書き"}, nil, false); err != nil {
		t.Fatalf("SaveDraftPatch before delete: %v", err)
	}
	reqDelete, err := eng.RequestApproval(ctx, "edit_target", "削除前", "{}")
	if err != nil {
		t.Fatalf("RequestApproval before delete: %v", err)
	}
	handled, cmdReply, err := eng.HandleCommand(ctx, "/delete edit_target")
	if err != nil || !handled || !strings.Contains(cmdReply, "削除しました") {
		t.Fatalf("/delete = (%t, %q, %v), want handled deletion", handled, cmdReply, err)
	}
	if _, err := eng.Jobs().GetJob("edit_target"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("GetJob after /delete err = %v, want ErrJobNotFound", err)
	}
	apDeleted, err := eng.DB().GetApproval(ctx, reqDelete.RequestID)
	if err != nil || apDeleted.Status != db.ApprovalStatusRevised {
		t.Fatalf("approval after /delete = %+v (err=%v), want revised", apDeleted, err)
	}
}
