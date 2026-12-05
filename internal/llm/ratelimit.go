package llm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrDailyCallLimitExceeded is returned when llm.daily_call_limit has been reached for today.
var ErrDailyCallLimitExceeded = errors.New("llm daily call limit exceeded")

// DailyLimiter enforces a shared per-day call circuit breaker in the configured timezone
// across one or more LLM clients. If dailyLimit <= 0, no daily cap is enforced.
type DailyLimiter struct {
	dailyLimit int
	loc        *time.Location
	now        func() time.Time

	mu     sync.Mutex
	dayKey string
	count  int
}

// NewDailyLimiter constructs a shared daily call limiter.
func NewDailyLimiter(dailyLimit int, loc *time.Location, now func() time.Time) *DailyLimiter {
	if loc == nil {
		loc = time.UTC
	}
	if now == nil {
		now = time.Now
	}
	return &DailyLimiter{
		dailyLimit: dailyLimit,
		loc:        loc,
		now:        now,
	}
}

// Allow checks and increments today's call count, returning ErrDailyCallLimitExceeded if capped.
func (l *DailyLimiter) Allow() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	today := l.now().In(l.loc).Format("2006-01-02")
	if today != l.dayKey {
		l.dayKey = today
		l.count = 0
	}
	if l.dailyLimit > 0 && l.count >= l.dailyLimit {
		return fmt.Errorf("%w (%d/%d for %s)", ErrDailyCallLimitExceeded, l.dailyLimit, l.dailyLimit, today)
	}
	l.count++
	return nil
}

// DailyCount returns the number of LLM calls consumed so far today.
func (l *DailyLimiter) DailyCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	today := l.now().In(l.loc).Format("2006-01-02")
	if today != l.dayKey {
		return 0
	}
	return l.count
}

// Wrap returns a RateLimitedClient backed by this shared DailyLimiter.
func (l *DailyLimiter) Wrap(inner Client) *RateLimitedClient {
	return &RateLimitedClient{
		inner:   inner,
		limiter: l,
	}
}

// RateLimitedClient wraps a Client with a per-day call circuit breaker in the configured timezone.
// If dailyLimit <= 0, no daily cap is enforced.
type RateLimitedClient struct {
	inner   Client
	limiter *DailyLimiter
}

// NewRateLimitedClient wraps inner with a dedicated daily call circuit breaker.
func NewRateLimitedClient(inner Client, dailyLimit int, loc *time.Location, now func() time.Time) *RateLimitedClient {
	return NewDailyLimiter(dailyLimit, loc, now).Wrap(inner)
}

// Generate checks and increments today's call count before forwarding to the wrapped Client.
func (c *RateLimitedClient) Generate(ctx context.Context, req GenerateRequest) (GenerateResponse, error) {
	if c.inner == nil {
		return GenerateResponse{}, errors.New("llm client is not configured")
	}
	if c.limiter != nil {
		if err := c.limiter.Allow(); err != nil {
			return GenerateResponse{}, err
		}
	}
	return c.inner.Generate(ctx, req)
}

// DailyCount returns the number of LLM calls consumed so far today.
func (c *RateLimitedClient) DailyCount() int {
	if c.limiter == nil {
		return 0
	}
	return c.limiter.DailyCount()
}
