package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

const ExpiredOnceGraceWindow = 1 * time.Hour

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type scheduleSpec interface {
	Next(from time.Time) time.Time
}

type everySchedule struct {
	interval time.Duration
}

func (e everySchedule) Next(from time.Time) time.Time {
	return from.Add(e.interval)
}

type tzCronSchedule struct {
	inner cron.Schedule
	loc   *time.Location
}

func (t tzCronSchedule) Next(from time.Time) time.Time {
	return t.inner.Next(from.In(t.loc))
}

// parseSchedule parses a 5-field cron expression, descriptor (@daily, @hourly, ...),
// or "@every <duration>" interval string. Sub-second @every durations are supported directly
// (robfig/cron rounds <1s up to 1s) so tests can run fast periodic schedules.
func parseSchedule(expr string, loc *time.Location) (scheduleSpec, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, errors.New("empty schedule expression")
	}
	if loc == nil {
		loc = time.UTC
	}
	if strings.HasPrefix(expr, "@every ") {
		rawDur := strings.TrimSpace(strings.TrimPrefix(expr, "@every "))
		d, err := time.ParseDuration(rawDur)
		if err != nil {
			return nil, fmt.Errorf("parse @every duration %q: %w", rawDur, err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("@every duration must be positive: %s", d)
		}
		return everySchedule{interval: d}, nil
	}
	parsed, err := cronParser.Parse(expr)
	if err != nil {
		return nil, err
	}
	return tzCronSchedule{inner: parsed, loc: loc}, nil
}

// TriggerFunc is invoked by Scheduler when a job trigger fires.
type TriggerFunc func(jobID, triggerType string)

// ExpiredOnceFunc is invoked by Scheduler when a `once` job is more than 1 hour overdue on startup.
type ExpiredOnceFunc func(job JobMeta, scheduledAt time.Time)

// Scheduler manages timers for schedule, once, and persisted next_run_at triggers.
type Scheduler struct {
	jobs          *JobManager
	loc           *time.Location
	now           func() time.Time
	onTrigger     TriggerFunc
	onExpiredOnce ExpiredOnceFunc

	mu         sync.Mutex
	started    bool
	runCtx     context.Context
	runCancel  context.CancelFunc
	jobCancels map[string]context.CancelFunc
	wg         sync.WaitGroup
}

// NewScheduler creates a Scheduler using jobs for state restoration.
func NewScheduler(jobs *JobManager, loc *time.Location, now func() time.Time, onTrigger TriggerFunc, onExpiredOnce ExpiredOnceFunc) *Scheduler {
	if loc == nil {
		loc = time.UTC
	}
	if now == nil {
		now = time.Now
	}
	return &Scheduler{
		jobs:          jobs,
		loc:           loc,
		now:           now,
		onTrigger:     onTrigger,
		onExpiredOnce: onExpiredOnce,
		jobCancels:    make(map[string]context.CancelFunc),
	}
}

// Start restores all active jobs from disk and arms their timers.
func (s *Scheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	s.runCtx, s.runCancel = context.WithCancel(ctx)
	s.started = true
	s.mu.Unlock()

	allJobs, err := s.jobs.ListJobs()
	if err != nil {
		s.Stop()
		return fmt.Errorf("scheduler load jobs: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return nil
	}
	activeCount := 0
	for _, job := range allJobs {
		if job.Status == JobStatusActive {
			s.syncJobLocked(job)
			activeCount++
		}
	}
	log.Printf("scheduler: started (loaded=%d active=%d timezone=%s)", len(allJobs), activeCount, s.loc.String())
	return nil
}

// Stop cancels all scheduled timers and waits for timer goroutines to exit.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	s.started = false
	for id, cancel := range s.jobCancels {
		cancel()
		delete(s.jobCancels, id)
	}
	if s.runCancel != nil {
		s.runCancel()
	}
	s.mu.Unlock()

	s.wg.Wait()
}

// SyncJob replaces all timers for meta.ID based on its current status, triggers, and state.next_run_at.
func (s *Scheduler) SyncJob(meta JobMeta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return
	}
	s.syncJobLocked(meta)
}

// RemoveJob unschedules all timers for jobID.
func (s *Scheduler) RemoveJob(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel, ok := s.jobCancels[jobID]; ok {
		cancel()
		delete(s.jobCancels, jobID)
	}
}

func (s *Scheduler) syncJobLocked(job JobMeta) {
	if cancel, ok := s.jobCancels[job.ID]; ok {
		cancel()
		delete(s.jobCancels, job.ID)
	}
	if job.Status != JobStatusActive {
		log.Printf("scheduler: job %q unscheduled (status=%s)", job.ID, job.Status)
		return
	}

	jobCtx, jobCancel := context.WithCancel(s.runCtx)
	s.jobCancels[job.ID] = jobCancel

	now := s.now()
	armed := 0

	for _, tr := range job.Triggers {
		switch tr.Type {
		case "schedule":
			spec, err := parseSchedule(tr.Expr, s.loc)
			if err != nil {
				log.Printf("scheduler: skipping invalid schedule for job %q (%q): %v", job.ID, tr.Expr, err)
				continue
			}
			next := spec.Next(now.In(s.loc))
			log.Printf("scheduler: armed job %q trigger=schedule expr=%q next=%s", job.ID, tr.Expr, next.In(s.loc).Format(time.RFC3339))
			s.spawnScheduleLoopLocked(jobCtx, job.ID, tr.Expr, spec)
			armed++
		case "once":
			at, err := parseTimestamp(tr.At)
			if err != nil {
				log.Printf("scheduler: skipping invalid once timestamp for job %q (%q): %v", job.ID, tr.At, err)
				continue
			}
			if !at.After(now) {
				delay := now.Sub(at)
				if delay <= ExpiredOnceGraceWindow {
					// Overdue within 1 hour: run immediately.
					log.Printf("scheduler: firing overdue once job %q immediately (scheduled=%s delay=%s)", job.ID, at.In(s.loc).Format(time.RFC3339), delay.Round(time.Second))
					if s.onTrigger != nil {
						s.onTrigger(job.ID, "once")
					}
				} else {
					// Overdue more than 1 hour: notify missed execution & archive without running script.
					log.Printf("scheduler: expiring overdue once job %q without running (scheduled=%s delay=%s)", job.ID, at.In(s.loc).Format(time.RFC3339), delay.Round(time.Second))
					if s.onExpiredOnce != nil {
						s.onExpiredOnce(job, at)
					}
				}
				continue
			}
			log.Printf("scheduler: armed job %q trigger=once at=%s", job.ID, at.In(s.loc).Format(time.RFC3339))
			s.spawnOneShotTimerLocked(jobCtx, job.ID, "once", at.Sub(now))
			armed++
		}
	}

	if job.State.NextRunAt != nil {
		target := *job.State.NextRunAt
		wait := target.Sub(now)
		if wait <= 0 {
			log.Printf("scheduler: firing due next_run job %q immediately (target=%s)", job.ID, target.In(s.loc).Format(time.RFC3339))
			if s.onTrigger != nil {
				s.onTrigger(job.ID, "next_run")
			}
		} else {
			log.Printf("scheduler: armed job %q trigger=next_run at=%s", job.ID, target.In(s.loc).Format(time.RFC3339))
			s.spawnOneShotTimerLocked(jobCtx, job.ID, "next_run", wait)
			armed++
		}
	}

	if armed == 0 {
		log.Printf("scheduler: synced active job %q with no active time triggers (triggers=%d)", job.ID, len(job.Triggers))
	}
}

func (s *Scheduler) spawnScheduleLoopLocked(jobCtx context.Context, jobID, expr string, spec scheduleSpec) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			now := s.now()
			next := spec.Next(now.In(s.loc))
			if next.IsZero() {
				return
			}
			wait := next.Sub(now)
			if wait < 0 {
				wait = 0
			}
			timer := time.NewTimer(wait)
			select {
			case <-jobCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
				log.Printf("scheduler: firing job %q trigger=schedule expr=%q", jobID, expr)
				if s.onTrigger != nil {
					s.onTrigger(jobID, "schedule")
				}
			}
		}
	}()
}

func (s *Scheduler) spawnOneShotTimerLocked(jobCtx context.Context, jobID, triggerType string, wait time.Duration) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-jobCtx.Done():
			return
		case <-timer.C:
			log.Printf("scheduler: firing job %q trigger=%s", jobID, triggerType)
			if s.onTrigger != nil {
				s.onTrigger(jobID, triggerType)
			}
		}
	}()
}
