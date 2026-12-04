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

// RateLimitedClient wraps a Client with a per-day call circuit breaker in the configured timezone.
// If dailyLimit <= 0, no daily cap is enforced.
type RateLimitedClient struct {
	inner      Client
	dailyLimit int
	loc        *time.Location
	now        func() time.Time

	mu     sync.Mutex
	dayKey string
	count  int
}

// NewRateLimitedClient wraps inner with a daily call circuit breaker.
func NewRateLimitedClient(inner Client, dailyLimit int, loc *time.Location, now func() time.Time) *RateLimitedClient {
	if loc == nil {
		loc = time.UTC
	}
	if now == nil {
		now = time.Now
	}
	return &RateLimitedClient{
		inner:      inner,
		dailyLimit: dailyLimit,
		loc:        loc,
		now:        now,
	}
}

// Generate checks and increments today's call count before forwarding to the wrapped Client.
func (c *RateLimitedClient) Generate(ctx context.Context, req GenerateRequest) (GenerateResponse, error) {
	if c.inner == nil {
		return GenerateResponse{}, errors.New("llm client is not configured")
	}

	c.mu.Lock()
	today := c.now().In(c.loc).Format("2006-01-02")
	if today != c.dayKey {
		c.dayKey = today
		c.count = 0
	}
	if c.dailyLimit > 0 && c.count >= c.dailyLimit {
		limit := c.dailyLimit
		c.mu.Unlock()
		return GenerateResponse{}, fmt.Errorf("%w (%d/%d for %s)", ErrDailyCallLimitExceeded, limit, limit, today)
	}
	c.count++
	c.mu.Unlock()

	return c.inner.Generate(ctx, req)
}

// DailyCount returns the number of LLM calls consumed so far today.
func (c *RateLimitedClient) DailyCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	today := c.now().In(c.loc).Format("2006-01-02")
	if today != c.dayKey {
		return 0
	}
	return c.count
}
