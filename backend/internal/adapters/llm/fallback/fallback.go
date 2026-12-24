// Package fallback chains two chat models: when the primary fails (a spent
// free quota, an outage, a refused request), the same request goes to the
// fallback. It exists so a rate-limited primary (Groq) never stops the
// scoring queue, and so the feed never freezes behind it.
package fallback

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jpdev/horizon-go/internal/adapters/llm/ratelimit"
	"github.com/jpdev/horizon-go/internal/ports"
)

// Chain is a ports.LLM. It is safe for concurrent use.
type Chain struct {
	primary, fallback ports.LLM
	log               *slog.Logger
	// maxPerDay caps fallback calls per UTC day (0 = no cap): the Workers AI
	// free allocation resets at 00:00 UTC and is shared with the embeddings.
	maxPerDay int
	now       func() time.Time

	mu   sync.Mutex
	day  time.Time // UTC day of used
	used int
	// degraded is true while the fallback is answering: it drives the
	// transition logs and Degraded.
	degraded atomic.Bool
}

var _ ports.LLM = (*Chain)(nil)

// New returns primary alone when fallback is nil.
func New(primary, fallback ports.LLM, log *slog.Logger) ports.LLM {
	return NewCapped(primary, fallback, log, 0, nil)
}

// NewCapped is New with at most maxPerDay fallback calls per UTC day; over the
// cap the call fails with a *ratelimit.LimitedError until the next UTC day.
// now is for tests (nil = time.Now).
func NewCapped(primary, fallback ports.LLM, log *slog.Logger, maxPerDay int, now func() time.Time) ports.LLM {
	if fallback == nil {
		return primary
	}
	if log == nil {
		log = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	return &Chain{primary: primary, fallback: fallback, log: log, maxPerDay: maxPerDay, now: now}
}

// Model is the primary's: the analysis cache key must not depend on which
// model answered. Token usage is still recorded per real model by each
// adapter's OnUsage.
func (c *Chain) Model() string { return c.primary.Model() }

// Degraded reports whether the last answer came from the fallback.
func (c *Chain) Degraded() bool { return c.degraded.Load() }

// take reserves one fallback call under the daily cap, or returns the end of
// the current UTC day when the cap is spent.
func (c *Chain) take() (time.Time, bool) {
	if c.maxPerDay <= 0 {
		return time.Time{}, true
	}
	now := c.now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !day.Equal(c.day) {
		c.day, c.used = day, 0
	}
	if c.used >= c.maxPerDay {
		return day.AddDate(0, 0, 1), false
	}
	c.used++
	return time.Time{}, true
}

// Chat asks the primary and, on any error except a cancelled context, the
// fallback. When both fail the error joins both causes, so callers can still
// find a *ratelimit.LimitedError (or ports.ErrItemRejected) in it.
func (c *Chain) Chat(ctx context.Context, req ports.ChatRequest) (string, error) {
	out, perr := c.primary.Chat(ctx, req)
	if perr == nil {
		if c.degraded.CompareAndSwap(true, false) {
			c.log.Info("llm primary is back, fallback idle", "primary", c.primary.Model())
		}
		return out, nil
	}
	if ctx.Err() != nil || errors.Is(perr, context.Canceled) || errors.Is(perr, context.DeadlineExceeded) {
		return "", perr
	}
	if until, ok := c.take(); !ok {
		c.log.Warn("llm fallback daily cap reached", "fallback", c.fallback.Model(), "cap", c.maxPerDay, "until", until)
		return "", errors.Join(perr, &ratelimit.LimitedError{Provider: "fallback daily cap", Until: until})
	}
	if c.degraded.CompareAndSwap(false, true) {
		c.log.Error("LLM PRIMARY UNAVAILABLE: using the fallback model",
			"primary", c.primary.Model(), "fallback", c.fallback.Model(), "err", perr)
	}
	out, ferr := c.fallback.Chat(ctx, req)
	if ferr != nil {
		return "", joinFailures(perr, ferr)
	}
	return out, nil
}

// joinFailures keeps both causes. The item is "rejected" only when both
// models refused it: a refusal next to an outage (spent quota, provider down)
// is an outage, so the scorer pauses instead of spending the items' attempts.
func joinFailures(perr, ferr error) error {
	pr, fr := ports.IsItemRejected(perr), ports.IsItemRejected(ferr)
	switch {
	case pr && !fr:
		perr = masked{perr}
	case fr && !pr:
		ferr = masked{ferr}
	}
	return errors.Join(perr, ferr)
}

// masked keeps the message of a refusal but hides it from errors.Is/As.
type masked struct{ err error }

func (m masked) Error() string { return m.err.Error() }
