package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"roboluked/internal/config"
	"roboluked/internal/db"
)

const (
	PriorityUrgent = "urgent"
	PriorityCasual = "casual"
)

// Notification represents a message dispatched from Core to registered frontends.
type Notification struct {
	JobID    string
	Channel  string // Abstract channel name ("default", "urgent", etc.)
	Priority string // "urgent" or "casual"
	Message  string
}

// ApprovalPrompt represents an approval request sent to registered frontends.
type ApprovalPrompt struct {
	RequestID string
	JobID     string
	Summary   string
	Payload   string
}

// FrontendSink is the output port implemented by Discord, Web UI, or test mocks.
type FrontendSink interface {
	Name() string
	SendNotification(ctx context.Context, n Notification) error
	SendApprovalRequest(ctx context.Context, req ApprovalPrompt) error
}

// DispatchResult reports whether a notification was delivered or suppressed.
type DispatchResult struct {
	Delivered        bool
	SuppressedReason string // "", "quiet_hours", "cooldown", "daily_limit", "no_sinks"
}

// Dispatcher fans out notifications and approval prompts to registered FrontendSinks
// while enforcing quiet hours, cooldown, and daily limits for casual notifications.
type Dispatcher struct {
	cfg   *config.Config
	db    *db.DB
	loc   *time.Location
	now   func() time.Time
	mu    sync.RWMutex
	sinks []FrontendSink
}

// NewDispatcher constructs a Dispatcher backed by config and core.db.
func NewDispatcher(cfg *config.Config, coreDB *db.DB, now func() time.Time) (*Dispatcher, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", cfg.Timezone, err)
	}
	if now == nil {
		now = time.Now
	}
	return &Dispatcher{
		cfg: cfg,
		db:  coreDB,
		loc: loc,
		now: now,
	}, nil
}

// RegisterSink adds a FrontendSink to receive notifications and approval requests.
func (d *Dispatcher) RegisterSink(sink FrontendSink) {
	if sink == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sinks = append(d.sinks, sink)
}

func (d *Dispatcher) snapshotSinks() []FrontendSink {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]FrontendSink, len(d.sinks))
	copy(out, d.sinks)
	return out
}

// DispatchNotification evaluates quiet hours / cooldown / daily limit for casual
// notifications and sends urgent (or permitted casual) notifications to all sinks.
func (d *Dispatcher) DispatchNotification(ctx context.Context, n Notification) (DispatchResult, error) {
	n.Priority = strings.TrimSpace(strings.ToLower(n.Priority))
	if n.Priority == "" {
		n.Priority = PriorityCasual
	}
	n.Channel = strings.TrimSpace(n.Channel)
	if n.Channel == "" {
		if n.Priority == PriorityUrgent {
			n.Channel = "urgent"
		} else {
			n.Channel = "default"
		}
	}

	if n.Priority != PriorityUrgent {
		reason, err := d.checkCasualSuppression(ctx)
		if err != nil {
			return DispatchResult{}, err
		}
		if reason != "" {
			return DispatchResult{Delivered: false, SuppressedReason: reason}, nil
		}
	}

	sinks := d.snapshotSinks()
	if len(sinks) == 0 {
		return DispatchResult{Delivered: false, SuppressedReason: "no_sinks"}, nil
	}

	var errs []error
	delivered := false
	for _, s := range sinks {
		if err := s.SendNotification(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("sink %s: %w", s.Name(), err))
			continue
		}
		delivered = true
	}
	return DispatchResult{Delivered: delivered}, errors.Join(errs...)
}

// DispatchApprovalRequest broadcasts an approval prompt to all registered sinks.
func (d *Dispatcher) DispatchApprovalRequest(ctx context.Context, req ApprovalPrompt) error {
	sinks := d.snapshotSinks()
	if len(sinks) == 0 {
		return nil
	}
	var errs []error
	for _, s := range sinks {
		if err := s.SendApprovalRequest(ctx, req); err != nil {
			errs = append(errs, fmt.Errorf("sink %s: %w", s.Name(), err))
		}
	}
	return errors.Join(errs...)
}

func (d *Dispatcher) checkCasualSuppression(ctx context.Context) (string, error) {
	now := d.now()

	// 1. Quiet hours (evaluated in configured timezone).
	if d.cfg.Dispatcher.QuietHours.Enabled {
		quiet, err := isInQuietHours(now.In(d.loc), d.cfg.Dispatcher.QuietHours.Start, d.cfg.Dispatcher.QuietHours.End)
		if err != nil {
			return "", err
		}
		if quiet {
			return "quiet_hours", nil
		}
	}

	if d.db == nil {
		return "", nil
	}

	// 2. Cooldown since the last delivered casual notification in job_runs.
	if cooldownMin := d.cfg.Dispatcher.CasualCooldownMinutes; cooldownMin > 0 {
		lastSent, err := d.db.LastCasualNotificationTime(ctx)
		if err != nil {
			return "", fmt.Errorf("check casual cooldown: %w", err)
		}
		if lastSent != nil && now.UTC().Sub(*lastSent) < time.Duration(cooldownMin)*time.Minute {
			return "cooldown", nil
		}
	}

	// 3. Daily limit (since local midnight in configured timezone).
	dailyLimit := d.cfg.Dispatcher.CasualDailyLimit
	if dailyLimit == 0 {
		return "daily_limit", nil
	}
	localNow := now.In(d.loc)
	dayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, d.loc).UTC()
	count, err := d.db.CountCasualNotificationsSince(ctx, dayStart)
	if err != nil {
		return "", fmt.Errorf("check casual daily limit: %w", err)
	}
	if count >= dailyLimit {
		return "daily_limit", nil
	}

	return "", nil
}

func isInQuietHours(localNow time.Time, startStr, endStr string) (bool, error) {
	startT, err := time.Parse("15:04", startStr)
	if err != nil {
		return false, fmt.Errorf("parse quiet_hours.start %q: %w", startStr, err)
	}
	endT, err := time.Parse("15:04", endStr)
	if err != nil {
		return false, fmt.Errorf("parse quiet_hours.end %q: %w", endStr, err)
	}

	startMin := startT.Hour()*60 + startT.Minute()
	endMin := endT.Hour()*60 + endT.Minute()
	curMin := localNow.Hour()*60 + localNow.Minute()

	if startMin == endMin {
		return false, nil
	}
	if startMin < endMin {
		return curMin >= startMin && curMin < endMin, nil
	}
	// Overnight window (e.g. 23:00 -> 07:00).
	return curMin >= startMin || curMin < endMin, nil
}
