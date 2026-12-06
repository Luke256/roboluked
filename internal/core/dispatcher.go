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
	JobID           string
	Channel         string // Abstract logical channel name ("default", "urgent", "traq_times", etc.)
	TargetChannelID string // Concrete frontend channel ID resolved by Dispatcher when channels config is active
	Priority        string // "urgent" or "casual"
	Message         string
}

// ApprovalPrompt represents an approval request sent to registered frontends.
type ApprovalPrompt struct {
	RequestID       string
	JobID           string
	Channel         string // Abstract logical channel name (e.g. "approval", "default")
	TargetChannelID string // Concrete frontend channel ID resolved by Dispatcher when channels config is active
	Summary         string
	Payload         string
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
// notifications and sends urgent (or permitted casual) notifications to the resolved sinks.
func (d *Dispatcher) DispatchNotification(ctx context.Context, n Notification) (DispatchResult, error) {
	return d.DispatchNotificationChannels(ctx, n, nil)
}

// DispatchNotificationChannels evaluates casual suppression once and dispatches n to one or more
// logical channels. When channels is empty, n.Channel is used.
func (d *Dispatcher) DispatchNotificationChannels(ctx context.Context, n Notification, channels []string) (DispatchResult, error) {
	n.Priority = strings.TrimSpace(strings.ToLower(n.Priority))
	if n.Priority == "" {
		n.Priority = PriorityCasual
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

	logicalChannels := make([]string, 0, max(1, len(channels)))
	if len(channels) > 0 {
		seen := make(map[string]struct{}, len(channels))
		for _, ch := range channels {
			ch = strings.TrimSpace(ch)
			if ch == "" {
				continue
			}
			if _, ok := seen[ch]; ok {
				continue
			}
			seen[ch] = struct{}{}
			logicalChannels = append(logicalChannels, ch)
		}
	}
	if len(logicalChannels) == 0 {
		ch := strings.TrimSpace(n.Channel)
		if ch == "" {
			if n.Priority == PriorityUrgent {
				ch = d.cfg.UrgentNotificationChannel()
			} else {
				ch = d.cfg.DefaultNotificationChannel()
			}
		}
		logicalChannels = []string{ch}
	}

	sinksByName := make(map[string][]FrontendSink, len(sinks))
	for _, s := range sinks {
		key := strings.ToLower(strings.TrimSpace(s.Name()))
		sinksByName[key] = append(sinksByName[key], s)
	}

	var errs []error
	delivered := false

	for _, ch := range logicalChannels {
		msg := n
		msg.Channel = ch
		msg.TargetChannelID = ""

		if d.cfg.HasConfiguredChannels() {
			targets, ok := d.cfg.ResolveChannelTargets(ch, msg.Priority)
			if !ok || len(targets) == 0 {
				errs = append(errs, fmt.Errorf("logical channel %q is not configured", ch))
				continue
			}
			for _, t := range targets {
				matched := sinksByName[t.Frontend]
				if len(matched) == 0 {
					errs = append(errs, fmt.Errorf("no registered sink for frontend %q (channel %q)", t.Frontend, ch))
					continue
				}
				for _, s := range matched {
					perTarget := msg
					perTarget.TargetChannelID = t.ChannelID
					if err := s.SendNotification(ctx, perTarget); err != nil {
						errs = append(errs, fmt.Errorf("sink %s (%s): %w", s.Name(), ch, err))
						continue
					}
					delivered = true
				}
			}
			continue
		}

		// Legacy mode (no top-level `channels:` defined): broadcast to all sinks.
		for _, s := range sinks {
			if err := s.SendNotification(ctx, msg); err != nil {
				errs = append(errs, fmt.Errorf("sink %s: %w", s.Name(), err))
				continue
			}
			delivered = true
		}
	}

	return DispatchResult{Delivered: delivered}, errors.Join(errs...)
}

// DispatchApprovalRequest sends an approval prompt to the configured approval channel's sink(s),
// or broadcasts to all registered sinks in legacy mode (when top-level channels are not configured).
func (d *Dispatcher) DispatchApprovalRequest(ctx context.Context, req ApprovalPrompt) error {
	sinks := d.snapshotSinks()
	if len(sinks) == 0 {
		return nil
	}
	ch := strings.TrimSpace(req.Channel)
	if ch == "" {
		ch = d.cfg.ApprovalNotificationChannel()
	}
	req.Channel = ch
	req.TargetChannelID = ""

	if d.cfg.HasConfiguredChannels() {
		targets, ok := d.cfg.ResolveChannelTargets(ch, PriorityUrgent)
		if !ok || len(targets) == 0 {
			return fmt.Errorf("approval logical channel %q is not configured", ch)
		}
		sinksByName := make(map[string][]FrontendSink, len(sinks))
		for _, s := range sinks {
			key := strings.ToLower(strings.TrimSpace(s.Name()))
			sinksByName[key] = append(sinksByName[key], s)
		}
		var errs []error
		for _, t := range targets {
			matched := sinksByName[t.Frontend]
			if len(matched) == 0 {
				errs = append(errs, fmt.Errorf("no registered sink for frontend %q (approval channel %q)", t.Frontend, ch))
				continue
			}
			for _, s := range matched {
				perTarget := req
				perTarget.TargetChannelID = t.ChannelID
				if err := s.SendApprovalRequest(ctx, perTarget); err != nil {
					errs = append(errs, fmt.Errorf("sink %s (%s): %w", s.Name(), ch, err))
				}
			}
		}
		return errors.Join(errs...)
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

// DispatcherStatus summarizes current delivery sinks and casual notification guardrails.
type DispatcherStatus struct {
	RegisteredSinks       []string   `json:"registered_sinks"`
	QuietHoursEnabled     bool       `json:"quiet_hours_enabled"`
	QuietHoursActive      bool       `json:"quiet_hours_active"`
	QuietHoursStart       string     `json:"quiet_hours_start"`
	QuietHoursEnd         string     `json:"quiet_hours_end"`
	CasualDailyCount      int        `json:"casual_daily_count"`
	CasualDailyLimit      int        `json:"casual_daily_limit"`
	CasualCooldownMinutes int        `json:"casual_cooldown_minutes"`
	LastCasualAt          *time.Time `json:"last_casual_at,omitempty"`
	SuppressedReason      string     `json:"suppressed_reason"`
}

// Status returns a live snapshot of registered sinks, quiet hours, and casual notification quota.
func (d *Dispatcher) Status(ctx context.Context) (DispatcherStatus, error) {
	sinks := d.snapshotSinks()
	sinkNames := make([]string, 0, len(sinks))
	for _, s := range sinks {
		sinkNames = append(sinkNames, s.Name())
	}

	now := d.now()
	st := DispatcherStatus{
		RegisteredSinks:       sinkNames,
		QuietHoursEnabled:     d.cfg.Dispatcher.QuietHours.Enabled,
		QuietHoursStart:       d.cfg.Dispatcher.QuietHours.Start,
		QuietHoursEnd:         d.cfg.Dispatcher.QuietHours.End,
		CasualDailyLimit:      d.cfg.Dispatcher.CasualDailyLimit,
		CasualCooldownMinutes: d.cfg.Dispatcher.CasualCooldownMinutes,
	}

	if d.cfg.Dispatcher.QuietHours.Enabled {
		quiet, err := isInQuietHours(now.In(d.loc), d.cfg.Dispatcher.QuietHours.Start, d.cfg.Dispatcher.QuietHours.End)
		if err != nil {
			return st, err
		}
		st.QuietHoursActive = quiet
	}

	if d.db != nil {
		lastSent, err := d.db.LastCasualNotificationTime(ctx)
		if err != nil {
			return st, err
		}
		st.LastCasualAt = lastSent

		localNow := now.In(d.loc)
		dayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, d.loc).UTC()
		count, err := d.db.CountCasualNotificationsSince(ctx, dayStart)
		if err != nil {
			return st, err
		}
		st.CasualDailyCount = count
	}

	reason, err := d.checkCasualSuppression(ctx)
	if err != nil {
		return st, err
	}
	st.SuppressedReason = reason
	return st, nil
}
