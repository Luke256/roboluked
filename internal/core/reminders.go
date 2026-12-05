package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"roboluked/internal/db"
)

// CreateReminder schedules a code-free one-shot reminder without requiring user approval.
func (e *Engine) CreateReminder(ctx context.Context, message string, remindAt time.Time, priority, channel string) (db.Reminder, error) {
	if e.db == nil {
		return db.Reminder{}, errors.New("core db is not configured")
	}
	msg := strings.TrimSpace(message)
	if msg == "" {
		return db.Reminder{}, errors.New("message must not be empty")
	}
	if remindAt.IsZero() {
		return db.Reminder{}, errors.New("remind_at must not be zero")
	}
	prio := strings.ToLower(strings.TrimSpace(priority))
	if prio == "" {
		prio = PriorityUrgent
	}
	if prio != PriorityUrgent && prio != PriorityCasual {
		return db.Reminder{}, fmt.Errorf("invalid reminder priority %q (must be urgent or casual)", priority)
	}
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = e.cfg.DefaultNotificationChannel()
	}

	now := e.now().UTC()
	rem := db.Reminder{
		Message:   msg,
		Priority:  prio,
		Channel:   ch,
		RemindAt:  remindAt.UTC(),
		Status:    db.ReminderStatusPending,
		CreatedAt: now,
	}
	id, err := e.db.InsertReminder(ctx, rem)
	if err != nil {
		return db.Reminder{}, err
	}
	rem.ID = id

	e.armReminderIfRunning(rem)
	return rem, nil
}

// ListPendingReminders returns all pending one-shot reminders ordered by scheduled time.
func (e *Engine) ListPendingReminders(ctx context.Context) ([]db.Reminder, error) {
	if e.db == nil {
		return nil, nil
	}
	return e.db.ListPendingReminders(ctx)
}

// CancelReminder cancels a pending reminder and disarms its timer.
func (e *Engine) CancelReminder(ctx context.Context, id int64) error {
	if e.db == nil {
		return errors.New("core db is not configured")
	}
	if id <= 0 {
		return errors.New("reminder id must be positive")
	}
	if err := e.db.CancelReminder(ctx, id, e.now().UTC()); err != nil {
		return err
	}
	e.disarmReminder(id)
	return nil
}

// ParseReminderTime resolves either an absolute "at" timestamp or relative "after" duration.
func ParseReminderTime(atStr, afterStr string, now time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	atStr = strings.TrimSpace(atStr)
	afterStr = strings.TrimSpace(afterStr)
	if atStr == "" && afterStr == "" {
		return time.Time{}, errors.New("either 'at' or 'after' must be provided")
	}
	if atStr != "" && afterStr != "" {
		return time.Time{}, errors.New("specify only one of 'at' or 'after', not both")
	}
	if afterStr != "" {
		d, err := time.ParseDuration(afterStr)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid 'after' duration %q: %w", afterStr, err)
		}
		if d <= 0 {
			return time.Time{}, fmt.Errorf("'after' duration must be positive: %s", afterStr)
		}
		return now.Add(d).UTC(), nil
	}

	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, atStr); err == nil {
			return t.UTC(), nil
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, atStr, loc); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid 'at' timestamp %q (use RFC3339 e.g. 2026-12-05T17:00:00+09:00)", atStr)
}

func (e *Engine) startReminders(runCtx context.Context) error {
	if e.db == nil {
		return nil
	}
	pending, err := e.db.ListPendingReminders(runCtx)
	if err != nil {
		return fmt.Errorf("load pending reminders: %w", err)
	}
	now := e.now().UTC()
	for _, r := range pending {
		if !r.RemindAt.After(now) {
			if now.Sub(r.RemindAt) > ExpiredOnceGraceWindow {
				e.expireReminderAsync(runCtx, r)
			} else {
				e.fireReminderAsync(runCtx, r)
			}
			continue
		}
		e.armReminder(runCtx, r)
	}
	return nil
}

func (e *Engine) stopReminders() {
	e.reminderMu.Lock()
	for id, cancel := range e.reminderCancels {
		cancel()
		delete(e.reminderCancels, id)
	}
	e.reminderMu.Unlock()
	e.reminderWG.Wait()
}

func (e *Engine) armReminderIfRunning(r db.Reminder) {
	e.lifecycleMu.Lock()
	runCtx := e.runCtx
	e.lifecycleMu.Unlock()
	if runCtx == nil {
		return
	}
	now := e.now().UTC()
	if !r.RemindAt.After(now) {
		e.fireReminderAsync(runCtx, r)
		return
	}
	e.armReminder(runCtx, r)
}

func (e *Engine) armReminder(runCtx context.Context, r db.Reminder) {
	e.reminderMu.Lock()
	if oldCancel, ok := e.reminderCancels[r.ID]; ok {
		oldCancel()
	}
	rCtx, cancel := context.WithCancel(runCtx)
	e.reminderCancels[r.ID] = cancel
	e.reminderMu.Unlock()

	e.reminderWG.Add(1)
	go func() {
		defer e.reminderWG.Done()
		defer func() {
			e.reminderMu.Lock()
			delete(e.reminderCancels, r.ID)
			e.reminderMu.Unlock()
			cancel()
		}()

		delay := time.Until(r.RemindAt)
		if nowFn := e.now; nowFn != nil {
			delay = r.RemindAt.Sub(nowFn().UTC())
		}
		if delay < 0 {
			delay = 0
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()

		select {
		case <-rCtx.Done():
			return
		case <-timer.C:
			e.fireReminderAsync(runCtx, r)
		}
	}()
}

func (e *Engine) disarmReminder(id int64) {
	e.reminderMu.Lock()
	if cancel, ok := e.reminderCancels[id]; ok {
		cancel()
		delete(e.reminderCancels, id)
	}
	e.reminderMu.Unlock()
}

func (e *Engine) fireReminderAsync(runCtx context.Context, r db.Reminder) {
	e.beginAsyncTask()
	go func() {
		defer e.endAsyncTask()
		e.deliverReminder(runCtx, r)
	}()
}

func (e *Engine) expireReminderAsync(runCtx context.Context, r db.Reminder) {
	e.beginAsyncTask()
	go func() {
		defer e.endAsyncTask()
		e.expireReminder(runCtx, r)
	}()
}

func (e *Engine) deliverReminder(ctx context.Context, r db.Reminder) {
	if e.db == nil {
		return
	}
	now := e.now().UTC()
	changed, err := e.db.MarkReminderSent(ctx, r.ID, now)
	if err != nil {
		log.Printf("engine: mark reminder %d sent failed: %v", r.ID, err)
		return
	}
	if !changed {
		return
	}

	prio := r.Priority
	if prio == "" {
		prio = PriorityUrgent
	}
	ch := r.Channel
	if ch == "" {
		ch = e.cfg.DefaultNotificationChannel()
	}

	var (
		dRes DispatchResult
		dErr error
	)
	notif := Notification{
		JobID:    fmt.Sprintf("reminder:%d", r.ID),
		Channel:  ch,
		Priority: prio,
		Message:  r.Message,
	}
	if prio == PriorityUrgent {
		dRes, dErr = e.dispatcher.DispatchNotification(ctx, notif)
	} else {
		e.casualDispatchMu.Lock()
		dRes, dErr = e.dispatcher.DispatchNotification(ctx, notif)
		e.casualDispatchMu.Unlock()
	}
	if dErr != nil {
		log.Printf("engine: dispatch reminder %d failed: %v", r.ID, dErr)
	}
	if dRes.Delivered {
		if _, err := e.db.InsertMessage(ctx, db.Message{
			SessionID: db.DefaultSessionID,
			Role:      "job_notification",
			Source:    "reminder",
			Channel:   ch,
			Content:   r.Message,
			CreatedAt: now,
		}); err != nil {
			log.Printf("engine: record reminder %d message failed: %v", r.ID, err)
		}
	} else if dRes.SuppressedReason != "" {
		log.Printf("engine: reminder %d suppressed (%s)", r.ID, dRes.SuppressedReason)
	}
}

func (e *Engine) expireReminder(ctx context.Context, r db.Reminder) {
	if e.db == nil {
		return
	}
	now := e.now().UTC()
	changed, err := e.db.MarkReminderExpired(ctx, r.ID, now)
	if err != nil {
		log.Printf("engine: mark reminder %d expired failed: %v", r.ID, err)
		return
	}
	if !changed {
		return
	}
	msg := fmt.Sprintf("リマインダー #%d（予定時刻 %s）は1時間以上過ぎていたためスキップしました: %s",
		r.ID, r.RemindAt.In(e.loc).Format("01/02 15:04"), r.Message)
	sysCh := e.cfg.SystemLogNotificationChannel()
	dRes, dErr := e.dispatcher.DispatchNotification(ctx, Notification{
		JobID:    fmt.Sprintf("reminder:%d", r.ID),
		Channel:  sysCh,
		Priority: PriorityUrgent,
		Message:  msg,
	})
	if dErr != nil {
		log.Printf("engine: dispatch expired reminder %d failed: %v", r.ID, dErr)
	}
	if dRes.Delivered {
		_, _ = e.db.InsertMessage(ctx, db.Message{
			SessionID: db.DefaultSessionID,
			Role:      "job_notification",
			Source:    "reminder",
			Channel:   sysCh,
			Content:   msg,
			CreatedAt: now,
		})
	}
}
