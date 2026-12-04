package db

import (
	"context"
	"testing"
	"time"
)

func TestAttachmentsRepository(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	a1 := Attachment{
		ID:          "att_0001",
		Source:      "discord",
		Filename:    "old.txt",
		ContentType: "text/plain",
		SizeBytes:   10,
		SHA256:      "aaa",
		LocalPath:   "/tmp/att_0001/old.txt",
		CreatedAt:   base.Add(-2 * time.Hour),
		ExpiresAt:   base.Add(-1 * time.Minute), // expired
	}
	a2 := Attachment{
		ID:          "att_0002",
		Source:      "discord",
		Filename:    "mid.db",
		ContentType: "application/x-sqlite3",
		SizeBytes:   2048,
		SHA256:      "bbb",
		LocalPath:   "/tmp/att_0002/mid.db",
		CreatedAt:   base.Add(-30 * time.Minute),
		ExpiresAt:   base.Add(23 * time.Hour),
	}
	a3 := Attachment{
		ID:          "att_0003",
		Source:      "discord",
		Filename:    "new.csv",
		ContentType: "text/csv",
		SizeBytes:   512,
		SHA256:      "ccc",
		LocalPath:   "/tmp/att_0003/new.csv",
		CreatedAt:   base.Add(-5 * time.Minute),
		ExpiresAt:   base.Add(24 * time.Hour),
	}

	for _, rec := range []Attachment{a1, a2, a3} {
		if err := d.InsertAttachment(ctx, rec); err != nil {
			t.Fatalf("InsertAttachment(%s): %v", rec.ID, err)
		}
	}

	got, err := d.GetAttachment(ctx, "att_0002")
	if err != nil {
		t.Fatalf("GetAttachment: %v", err)
	}
	if got.Filename != "mid.db" || got.SizeBytes != 2048 {
		t.Fatalf("GetAttachment = %+v", got)
	}

	active, err := d.ListActiveAttachments(ctx, base)
	if err != nil {
		t.Fatalf("ListActiveAttachments: %v", err)
	}
	if len(active) != 2 || active[0].ID != "att_0003" || active[1].ID != "att_0002" {
		t.Fatalf("ListActiveAttachments = %+v", active)
	}

	expired, err := d.ListExpiredAttachments(ctx, base)
	if err != nil {
		t.Fatalf("ListExpiredAttachments: %v", err)
	}
	if len(expired) != 1 || expired[0].ID != "att_0001" {
		t.Fatalf("ListExpiredAttachments = %+v", expired)
	}

	excess, err := d.ListExcessAttachments(ctx, 1)
	if err != nil {
		t.Fatalf("ListExcessAttachments: %v", err)
	}
	if len(excess) != 2 || excess[0].ID != "att_0001" || excess[1].ID != "att_0002" {
		t.Fatalf("ListExcessAttachments = %+v", excess)
	}

	if err := d.DeleteAttachment(ctx, "att_0001"); err != nil {
		t.Fatalf("DeleteAttachment: %v", err)
	}
	if _, err := d.GetAttachment(ctx, "att_0001"); err != ErrNotFound {
		t.Fatalf("GetAttachment after delete err = %v, want ErrNotFound", err)
	}
}
