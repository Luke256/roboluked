package db

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "data", "core.db")
	d, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestOpenPragmasAndIdempotentMigrations(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	var journalMode string
	if err := d.SQL().QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}

	var busyTimeout int
	if err := d.SQL().QueryRowContext(ctx, "PRAGMA busy_timeout;").Scan(&busyTimeout); err != nil {
		t.Fatalf("query busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", busyTimeout)
	}

	var foreignKeys int
	if err := d.SQL().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&foreignKeys); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Errorf("foreign_keys = %d, want 1", foreignKeys)
	}

	// Re-running Migrate should be a no-op.
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate() error = %v", err)
	}
}

func TestMessagesRepository(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	jobID := "weather_alert"

	if _, err := d.InsertMessage(ctx, Message{
		Role:      "user",
		Source:    "discord",
		Content:   "おはよう",
		CreatedAt: base,
	}); err != nil {
		t.Fatalf("InsertMessage 1: %v", err)
	}
	if _, err := d.InsertMessage(ctx, Message{
		Role:      "job_notification",
		Source:    "job",
		JobID:     &jobID,
		Content:   "夕方から雨予報だよ",
		CreatedAt: base.Add(1 * time.Hour),
	}); err != nil {
		t.Fatalf("InsertMessage 2: %v", err)
	}
	if _, err := d.InsertMessage(ctx, Message{
		Role:      "assistant",
		Source:    "discord",
		Content:   "傘を持っていこうね",
		CreatedAt: base.Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("InsertMessage 3: %v", err)
	}

	// Limit 2 should return the latest 2 in chronological order.
	msgs, err := d.ListRecentMessages(ctx, "", 2, nil)
	if err != nil {
		t.Fatalf("ListRecentMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("len(msgs) = %d, want 2", len(msgs))
	}
	if msgs[0].Content != "夕方から雨予報だよ" || msgs[0].JobID == nil || *msgs[0].JobID != "weather_alert" {
		t.Errorf("msgs[0] = %+v", msgs[0])
	}
	if msgs[1].Content != "傘を持っていこうね" || msgs[1].SessionID != DefaultSessionID {
		t.Errorf("msgs[1] = %+v", msgs[1])
	}

	// Filter by since.
	since := base.Add(90 * time.Minute)
	recent, err := d.ListRecentMessages(ctx, "global", 10, &since)
	if err != nil {
		t.Fatalf("ListRecentMessages(since): %v", err)
	}
	if len(recent) != 1 || recent[0].Content != "傘を持っていこうね" {
		t.Fatalf("unexpected recent messages: %+v", recent)
	}

	// Insert traQ message with channel and test source filtering.
	if _, err := d.InsertMessage(ctx, Message{
		Role:      "user",
		Source:    "traq",
		Channel:   "traq_times",
		Content:   "traQからつぶやき",
		CreatedAt: base.Add(3 * time.Hour),
	}); err != nil {
		t.Fatalf("InsertMessage traq: %v", err)
	}
	traqMsgs, err := d.ListRecentMessagesForSources(ctx, "", []string{"traq"}, 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessagesForSources: %v", err)
	}
	if len(traqMsgs) != 1 || traqMsgs[0].Channel != "traq_times" || traqMsgs[0].Content != "traQからつぶやき" {
		t.Fatalf("unexpected traqMsgs: %+v", traqMsgs)
	}
	nonTraqMsgs, err := d.ListRecentMessagesExcludingSources(ctx, "", []string{"traq", "job"}, 10, nil)
	if err != nil {
		t.Fatalf("ListRecentMessagesExcludingSources: %v", err)
	}
	if len(nonTraqMsgs) != 2 || nonTraqMsgs[0].Source != "discord" || nonTraqMsgs[1].Source != "discord" {
		t.Fatalf("unexpected nonTraqMsgs: %+v", nonTraqMsgs)
	}
}

func TestSearchMessagesAndAround(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	base := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
	seed := []Message{
		{Role: "user", Source: "discord", Channel: "discord_main", Content: "毎朝の天気ジョブ tokyo_weather_report を作りたい", CreatedAt: base},
		{Role: "assistant", Source: "discord", Channel: "discord_main", Content: "了解、天気ジョブの下書きを作るよ", CreatedAt: base.Add(1 * time.Minute)},
		{Role: "user", Source: "discord", Channel: "discord_listen", Content: "買い物メモ: コーヒー豆 100% アラビカ", CreatedAt: base.Add(2 * time.Hour)},
		{Role: "user", Source: "traq", Channel: "traq_playground", Content: "新しい Rust クレートを試したいな", CreatedAt: base.Add(3 * time.Hour)},
		{Role: "user", Source: "traq", Channel: "", Content: "明日15時にミーティングがある", CreatedAt: base.Add(4 * time.Hour)},
		{Role: "job_notification", Source: "job", Channel: "discord_main", Content: "定期巡回の通知です", CreatedAt: base.Add(5 * time.Hour)},
	}
	ids := make([]int64, len(seed))
	for i, m := range seed {
		id, err := d.InsertMessage(ctx, m)
		if err != nil {
			t.Fatalf("InsertMessage[%d]: %v", i, err)
		}
		ids[i] = id
	}

	// 1. Multi-term AND query with full-width space and ASCII case insensitivity.
	res, err := d.SearchMessages(ctx, MessageSearchFilter{Query: "rust　クレート"})
	if err != nil {
		t.Fatalf("SearchMessages(query): %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].ID != ids[3] || res.HasMore {
		t.Fatalf("unexpected rust query result: %+v", res)
	}

	// 2. LIKE wildcard escaping ('_' and '%').
	res, err = d.SearchMessages(ctx, MessageSearchFilter{Query: "tokyo_weather"})
	if err != nil {
		t.Fatalf("SearchMessages(underscore): %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].ID != ids[0] {
		t.Fatalf("unexpected underscore result: %+v", res)
	}
	res, err = d.SearchMessages(ctx, MessageSearchFilter{Query: "100%"})
	if err != nil {
		t.Fatalf("SearchMessages(percent): %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].ID != ids[2] {
		t.Fatalf("unexpected percent result: %+v", res)
	}
	res, err = d.SearchMessages(ctx, MessageSearchFilter{Query: "1000%"})
	if err != nil {
		t.Fatalf("SearchMessages(non-matching percent): %v", err)
	}
	if len(res.Messages) != 0 {
		t.Fatalf("expected 0 results for 1000%%, got %+v", res.Messages)
	}

	// 3. Filter by source, channel, role, and time window without query.
	since := base.Add(2 * time.Hour)
	until := base.Add(4 * time.Hour)
	res, err = d.SearchMessages(ctx, MessageSearchFilter{
		Source: "traq",
		Role:   "user",
		Since:  &since,
		Until:  &until,
	})
	if err != nil {
		t.Fatalf("SearchMessages(traq window): %v", err)
	}
	if len(res.Messages) != 2 || res.Messages[0].ID != ids[3] || res.Messages[1].ID != ids[4] {
		t.Fatalf("unexpected traq window results: %+v", res)
	}

	// 4. Backward pagination via BeforeID.
	page1, err := d.SearchMessages(ctx, MessageSearchFilter{Limit: 2})
	if err != nil {
		t.Fatalf("SearchMessages(page1): %v", err)
	}
	if len(page1.Messages) != 2 || !page1.HasMore || page1.Messages[0].ID != ids[4] || page1.Messages[1].ID != ids[5] {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	page2, err := d.SearchMessages(ctx, MessageSearchFilter{BeforeID: page1.Messages[0].ID, Limit: 2})
	if err != nil {
		t.Fatalf("SearchMessages(page2): %v", err)
	}
	if len(page2.Messages) != 2 || !page2.HasMore || page2.Messages[0].ID != ids[2] || page2.Messages[1].ID != ids[3] {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// 5. Forward pagination via AfterID.
	fwd, err := d.SearchMessages(ctx, MessageSearchFilter{AfterID: ids[1], Limit: 2})
	if err != nil {
		t.Fatalf("SearchMessages(after): %v", err)
	}
	if len(fwd.Messages) != 2 || !fwd.HasMore || fwd.Messages[0].ID != ids[2] || fwd.Messages[1].ID != ids[3] {
		t.Fatalf("unexpected fwd: %+v", fwd)
	}

	// 6. ListMessagesAround returns chronological context around anchor.
	around, err := d.ListMessagesAround(ctx, "", ids[3], "", "", 3)
	if err != nil {
		t.Fatalf("ListMessagesAround: %v", err)
	}
	if len(around.Messages) != 3 || !around.HasMore || around.Messages[0].ID != ids[2] || around.Messages[1].ID != ids[3] || around.Messages[2].ID != ids[4] {
		t.Fatalf("unexpected around: %+v", around)
	}

	// Not found anchor returns ErrNotFound.
	if _, err := d.ListMessagesAround(ctx, "", 999999, "", "", 5); err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestMemoriesRepository(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	past := now.Add(-1 * time.Hour)
	future := now.Add(24 * time.Hour)
	jobID := "weather_alert"

	permID, err := d.InsertMemory(ctx, Memory{
		Category: "preference",
		Content:  "コーヒーはブラック派",
	})
	if err != nil {
		t.Fatalf("InsertMemory perm: %v", err)
	}
	if _, err := d.InsertMemory(ctx, Memory{
		Category:    "job_note",
		Content:     "期限切れメモ",
		SourceJobID: &jobID,
		ExpiresAt:   &past,
	}); err != nil {
		t.Fatalf("InsertMemory expired: %v", err)
	}
	activeNoteID, err := d.InsertMemory(ctx, Memory{
		Category:    "job_note",
		Content:     "12/4の東京は夕方から雨予報",
		SourceJobID: &jobID,
		ExpiresAt:   &future,
	})
	if err != nil {
		t.Fatalf("InsertMemory active: %v", err)
	}

	active, err := d.ListActiveMemories(ctx, now)
	if err != nil {
		t.Fatalf("ListActiveMemories: %v", err)
	}
	if len(active) != 2 {
		t.Fatalf("len(active) = %d, want 2", len(active))
	}
	if active[0].ID != permID || active[1].ID != activeNoteID {
		t.Errorf("active IDs = [%d, %d], want [%d, %d]", active[0].ID, active[1].ID, permID, activeNoteID)
	}

	if err := d.UpdateMemory(ctx, permID, "コーヒーは浅煎りブラック派", nil); err != nil {
		t.Fatalf("UpdateMemory: %v", err)
	}

	purged, err := d.PurgeExpiredMemories(ctx, now)
	if err != nil {
		t.Fatalf("PurgeExpiredMemories: %v", err)
	}
	if purged != 1 {
		t.Errorf("purged = %d, want 1", purged)
	}

	if err := d.DeleteMemory(ctx, activeNoteID); err != nil {
		t.Fatalf("DeleteMemory: %v", err)
	}
	if err := d.DeleteMemory(ctx, activeNoteID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteMemory err = %v, want ErrNotFound", err)
	}
}

func TestApprovalsAtomicResolution(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	err := d.CreateApproval(ctx, Approval{
		RequestID:   "req-001",
		JobID:       "weather_alert",
		Summary:     "朝の傘アラートを有効化",
		PayloadJSON: `{"action":"promote"}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	pending, err := d.ListPendingApprovals(ctx)
	if err != nil {
		t.Fatalf("ListPendingApprovals: %v", err)
	}
	if len(pending) != 1 || pending[0].RequestID != "req-001" {
		t.Fatalf("pending = %+v", pending)
	}

	// Simulate concurrent approvals from multiple frontends (Discord & Web UI).
	var winners atomic.Int32
	var alreadyResolved atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := d.ResolveApproval(ctx, "req-001", ApprovalStatusApproved, "discord")
			if err == nil {
				winners.Add(1)
			} else if errors.Is(err, ErrApprovalNotPending) {
				alreadyResolved.Add(1)
			} else {
				t.Errorf("goroutine %d unexpected err: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	if winners.Load() != 1 || alreadyResolved.Load() != 7 {
		t.Fatalf("winners=%d alreadyResolved=%d, want 1 and 7", winners.Load(), alreadyResolved.Load())
	}

	got, err := d.GetApproval(ctx, "req-001")
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	if got.Status != ApprovalStatusApproved || got.ResolvedAt == nil || got.ResolvedBy == nil || *got.ResolvedBy != "discord" {
		t.Fatalf("resolved approval = %+v", got)
	}

	if _, err := d.ResolveApproval(ctx, "does-not-exist", ApprovalStatusApproved, "web"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing approval err = %v, want ErrNotFound", err)
	}
}

func TestJobRunsRepository(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	base := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	casual := "casual"
	urgent := "urgent"
	errSummary := "network timeout"

	// Not notified casual run (should not count).
	if _, err := d.InsertJobRun(ctx, JobRun{
		JobID:       "weather_alert",
		TriggerType: "schedule",
		ExitCode:    0,
		Notified:    false,
		Priority:    &casual,
		DurationMS:  120,
		RanAt:       base,
	}); err != nil {
		t.Fatalf("InsertJobRun 1: %v", err)
	}
	// Notified urgent run (should not count as casual).
	if _, err := d.InsertJobRun(ctx, JobRun{
		JobID:        "weather_alert",
		TriggerType:  "schedule",
		ExitCode:     1,
		Notified:     true,
		Priority:     &urgent,
		DurationMS:   500,
		ErrorSummary: &errSummary,
		RanAt:        base.Add(30 * time.Minute),
	}); err != nil {
		t.Fatalf("InsertJobRun 2: %v", err)
	}
	// Notified casual run #1.
	t1 := base.Add(1 * time.Hour)
	if _, err := d.InsertJobRun(ctx, JobRun{
		JobID:       "weather_alert",
		TriggerType: "schedule",
		ExitCode:    0,
		Notified:    true,
		Priority:    &casual,
		DurationMS:  250,
		RanAt:       t1,
	}); err != nil {
		t.Fatalf("InsertJobRun 3: %v", err)
	}
	// Notified casual run #2 (different job).
	t2 := base.Add(3 * time.Hour)
	if _, err := d.InsertJobRun(ctx, JobRun{
		JobID:       "news_digest",
		TriggerType: "schedule",
		ExitCode:    0,
		Notified:    true,
		Priority:    &casual,
		DurationMS:  400,
		RanAt:       t2,
	}); err != nil {
		t.Fatalf("InsertJobRun 4: %v", err)
	}

	runs, err := d.ListJobRuns(ctx, "weather_alert", 10)
	if err != nil {
		t.Fatalf("ListJobRuns: %v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("len(runs) = %d, want 3", len(runs))
	}
	if !runs[0].RanAt.Equal(t1) {
		t.Errorf("newest run = %v, want %v", runs[0].RanAt, t1)
	}

	lastCasual, err := d.LastCasualNotificationTime(ctx)
	if err != nil {
		t.Fatalf("LastCasualNotificationTime: %v", err)
	}
	if lastCasual == nil || !lastCasual.Equal(t2) {
		t.Errorf("lastCasual = %v, want %v", lastCasual, t2)
	}

	cnt, err := d.CountCasualNotificationsSince(ctx, base)
	if err != nil {
		t.Fatalf("CountCasualNotificationsSince: %v", err)
	}
	if cnt != 2 {
		t.Errorf("CountCasualNotificationsSince = %d, want 2", cnt)
	}
}
