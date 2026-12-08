package db

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestChannelContextRepositoryTTLTrimAndDedup(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	// Insert duplicate message_id in the same channel -> second insert ignored.
	rec1 := ChannelContextRecord{
		Source:       "traq",
		ChannelID:    "ch-1",
		ChannelName:  "traq_times",
		MessageID:    "m-1",
		AuthorID:     "u-owner",
		AuthorName:   "luke",
		Content:      "ろぼるーく、何か提案して",
		CreatedAt:    base,
		ExpiresAt:    base.Add(24 * time.Hour),
	}
	if err := d.RecordChannelContextMessage(ctx, rec1, base, 3); err != nil {
		t.Fatalf("RecordChannelContextMessage 1: %v", err)
	}
	rec1Dup := rec1
	rec1Dup.Content = "重複なので無視されるはず"
	if err := d.RecordChannelContextMessage(ctx, rec1Dup, base.Add(time.Second), 3); err != nil {
		t.Fatalf("RecordChannelContextMessage dup: %v", err)
	}

	// Insert Markov bot and third-party messages in ch-1 (total 3).
	if err := d.RecordChannelContextMessage(ctx, ChannelContextRecord{
		Source:      "traq",
		ChannelID:   "ch-1",
		ChannelName: "traq_times",
		MessageID:   "m-2",
		AuthorID:    "bot-1",
		AuthorName:  "roboluke_markov",
		IsBot:       true,
		Content:     "そういや武蔵小山、目黒、日比谷、神保町",
		CreatedAt:   base.Add(2 * time.Second),
		ExpiresAt:   base.Add(24*time.Hour + 2*time.Second),
	}, base.Add(2*time.Second), 3); err != nil {
		t.Fatalf("RecordChannelContextMessage 2: %v", err)
	}
	if err := d.RecordChannelContextMessage(ctx, ChannelContextRecord{
		Source:       "traq",
		ChannelID:    "ch-1",
		ChannelName:  "traq_times",
		MessageID:    "m-3",
		AuthorID:     "u-alice",
		AuthorName:   "alice",
		IsThirdParty: true,
		Content:      "三田線じゃん",
		CreatedAt:    base.Add(5 * time.Second),
		ExpiresAt:    base.Add(24*time.Hour + 5*time.Second),
	}, base.Add(5*time.Second), 3); err != nil {
		t.Fatalf("RecordChannelContextMessage 3: %v", err)
	}

	// Lookup author for m-3.
	authorID, err := d.LookupChannelContextAuthor(ctx, "traq", "ch-1", "m-3", base.Add(10*time.Second))
	if err != nil {
		t.Fatalf("LookupChannelContextAuthor: %v", err)
	}
	if authorID != "u-alice" {
		t.Fatalf("LookupChannelContextAuthor = %q, want u-alice", authorID)
	}

	// Insert 4th message with maxPerChannel=3 -> oldest (m-1) trimmed.
	if err := d.RecordChannelContextMessage(ctx, ChannelContextRecord{
		Source:      "traq",
		ChannelID:   "ch-1",
		ChannelName: "traq_times",
		MessageID:   "m-4",
		AuthorID:    "u-owner",
		AuthorName:  "luke",
		Content:     "おーわり",
		CreatedAt:   base.Add(10 * time.Second),
		ExpiresAt:   base.Add(24*time.Hour + 10*time.Second),
	}, base.Add(10*time.Second), 3); err != nil {
		t.Fatalf("RecordChannelContextMessage 4: %v", err)
	}

	got, err := d.ListChannelContextMessages(ctx, "traq", "ch-1", base.Add(-time.Hour), base.Add(15*time.Second), 10)
	if err != nil {
		t.Fatalf("ListChannelContextMessages: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3: %+v", len(got), got)
	}
	if got[0].MessageID != "m-2" || got[1].MessageID != "m-3" || got[2].MessageID != "m-4" {
		t.Fatalf("unexpected order/trimming: %+v", got)
	}

	// Add another channel record and verify ListActiveChannelContextMessages returns both.
	if err := d.RecordChannelContextMessage(ctx, ChannelContextRecord{
		Source:       "discord",
		ChannelID:    "d-1",
		ChannelName:  "discord_main",
		MessageID:    "dm-1",
		AuthorID:     "u-bob",
		AuthorName:   "bob",
		IsThirdParty: true,
		Content:      "やっほー",
		CreatedAt:    base.Add(20 * time.Second),
		ExpiresAt:    base.Add(24*time.Hour + 20*time.Second),
	}, base.Add(20*time.Second), 3); err != nil {
		t.Fatalf("RecordChannelContextMessage discord: %v", err)
	}

	active, err := d.ListActiveChannelContextMessages(ctx, base.Add(-time.Hour), base.Add(30*time.Second))
	if err != nil {
		t.Fatalf("ListActiveChannelContextMessages: %v", err)
	}
	if len(active) != 4 {
		t.Fatalf("len(active) = %d, want 4", len(active))
	}

	// After 25 hours, PurgeExpiredChannelContextMessages removes all expired rows.
	later := base.Add(25 * time.Hour)
	purged, err := d.PurgeExpiredChannelContextMessages(ctx, later)
	if err != nil {
		t.Fatalf("PurgeExpiredChannelContextMessages: %v", err)
	}
	if purged != 4 {
		t.Fatalf("purged = %d, want 4", purged)
	}
	afterPurge, err := d.ListActiveChannelContextMessages(ctx, base, later)
	if err != nil {
		t.Fatalf("ListActiveChannelContextMessages after purge: %v", err)
	}
	if len(afterPurge) != 0 {
		t.Fatalf("expected 0 active rows after purge, got %d (%s)", len(afterPurge), fmt.Sprintf("%+v", afterPurge))
	}
}
