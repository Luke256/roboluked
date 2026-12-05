package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRemindersRepository(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)

	base := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	id1, err := d.InsertReminder(ctx, Reminder{
		Message:   "17時に出発",
		Priority:  "urgent",
		Channel:   "default",
		RemindAt:  base.Add(3 * time.Hour),
		CreatedAt: base,
	})
	if err != nil {
		t.Fatalf("InsertReminder 1: %v", err)
	}
	id2, err := d.InsertReminder(ctx, Reminder{
		Message:   "15時に会議",
		Priority:  "casual",
		Channel:   "default",
		RemindAt:  base.Add(1 * time.Hour),
		CreatedAt: base,
	})
	if err != nil {
		t.Fatalf("InsertReminder 2: %v", err)
	}

	pending, err := d.ListPendingReminders(ctx)
	if err != nil {
		t.Fatalf("ListPendingReminders: %v", err)
	}
	if len(pending) != 2 || pending[0].ID != id2 || pending[1].ID != id1 {
		t.Fatalf("pending order = %+v, want [%d, %d]", pending, id2, id1)
	}

	// MarkReminderSent is atomic: first succeeds, second returns false.
	changed, err := d.MarkReminderSent(ctx, id2, base.Add(1*time.Hour))
	if err != nil || !changed {
		t.Fatalf("MarkReminderSent 1 = (%v, %v), want (true, nil)", changed, err)
	}
	changed, err = d.MarkReminderSent(ctx, id2, base.Add(1*time.Hour))
	if err != nil || changed {
		t.Fatalf("MarkReminderSent 2 = (%v, %v), want (false, nil)", changed, err)
	}

	// Cancelling an already-sent reminder returns ErrReminderNotPending.
	if err := d.CancelReminder(ctx, id2, base.Add(2*time.Hour)); !errors.Is(err, ErrReminderNotPending) {
		t.Fatalf("CancelReminder(sent) err = %v, want ErrReminderNotPending", err)
	}
	// Cancelling a missing reminder returns ErrNotFound.
	if err := d.CancelReminder(ctx, 9999, base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CancelReminder(missing) err = %v, want ErrNotFound", err)
	}

	// Cancel pending reminder #1.
	if err := d.CancelReminder(ctx, id1, base.Add(30*time.Minute)); err != nil {
		t.Fatalf("CancelReminder(pending): %v", err)
	}
	got, err := d.GetReminder(ctx, id1)
	if err != nil {
		t.Fatalf("GetReminder: %v", err)
	}
	if got.Status != ReminderStatusCancelled || got.FiredAt == nil {
		t.Fatalf("cancelled reminder = %+v", got)
	}
	pending, err = d.ListPendingReminders(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after cancel = %+v, err=%v", pending, err)
	}
}
