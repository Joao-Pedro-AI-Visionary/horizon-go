package enrich

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jpdev/horizon-go/internal/adapters/llm/ratelimit"
	"github.com/jpdev/horizon-go/internal/adapters/store/postgres"
	"github.com/jpdev/horizon-go/internal/app"
	"github.com/jpdev/horizon-go/internal/ports"
)

// MinPause is the shortest scoring pause after an outage, and the first step
// of the backoff when the error gives no retry time.
const MinPause = time.Minute

// PauseEvent is reported (Scorer.OnPause) when scoring stops because the
// model is unavailable: new items wait and the feed stops updating.
type PauseEvent struct {
	Pending  int       // items waiting for a score
	ResumeAt time.Time // when the next sweep tries again
	Err      error     // the outage that paused the queue
}

// pauseState is the scorer's circuit breaker. A sweep that meets an outage
// (spent quota, provider down, database error) stops at once instead of
// failing every pending item, and the next sweep runs when the outage should
// be over: the quota reset when the provider said it, else an exponential
// backoff from MinPause up to BackfillEvery.
type pauseState struct {
	mu       sync.Mutex
	until    time.Time
	since    time.Time // start of the current outage; zero while healthy
	failures int
}

func (s *Scorer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Scorer) every() time.Duration {
	if s.BackfillEvery <= 0 {
		return DefaultBackfillEvery
	}
	return s.BackfillEvery
}

// pausedUntil is the end of the current pause, or the zero time.
func (s *Scorer) pausedUntil() time.Time {
	s.pause.mu.Lock()
	defer s.pause.mu.Unlock()
	if s.now().Before(s.pause.until) {
		return s.pause.until
	}
	return time.Time{}
}

// nextSweep is the wait before the next database sweep: the end of the pause
// while paused, else BackfillEvery.
func (s *Scorer) nextSweep() time.Duration {
	if until := s.pausedUntil(); !until.IsZero() {
		return until.Sub(s.now())
	}
	return s.every()
}

// isOutage tells errors that pause the whole queue from those of one item
// (invalid model output, a vanished row) and from shutdown.
func isOutage(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() == nil &&
		!errors.Is(err, app.ErrInvalidOutput) && !ports.IsItemRejected(err) && !errors.Is(err, postgres.ErrNotFound) &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// pauseFor opens (or extends) the pause after an outage and logs it: one
// ERROR when scoring stops, a WARN for each later failed retry.
func (s *Scorer) pauseFor(ctx context.Context, err error) {
	now := s.now()
	every := s.every()
	s.pause.mu.Lock()
	first := s.pause.since.IsZero()
	if first {
		s.pause.since = now
	}
	var until time.Time
	var le *ratelimit.LimitedError
	if errors.As(err, &le) && le.Until.After(now) {
		until = le.Until
	} else {
		until = now.Add(MinPause << min(s.pause.failures, 16))
	}
	if lo := now.Add(MinPause); until.Before(lo) {
		until = lo
	}
	if hi := now.Add(every); until.After(hi) {
		until = hi
	}
	s.pause.failures++
	if until.After(s.pause.until) {
		s.pause.until = until
	}
	until = s.pause.until
	since := s.pause.since
	s.pause.mu.Unlock()

	pending := -1
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	if n, perr := s.Repo.CountPendingScore(cctx, s.maxAttempts()); perr == nil {
		pending = n
	}
	cancel()
	if !first {
		s.log().Warn("scoring still paused: the model is unavailable", "pending", pending,
			"down_for", now.Sub(since).Round(time.Second), "resume_at", until, "err", err)
		return
	}
	s.log().Error("SCORING PAUSED: the model is unavailable, new items wait and the feed stops updating",
		"pending", pending, "resume_at", until, "err", err)
	if s.OnPause != nil {
		s.OnPause(ctx, PauseEvent{Pending: pending, ResumeAt: until, Err: err})
	}
}

// resume closes the pause after a successful score.
func (s *Scorer) resume(ctx context.Context) {
	s.pause.mu.Lock()
	since := s.pause.since
	s.pause.until, s.pause.since, s.pause.failures = time.Time{}, time.Time{}, 0
	s.pause.mu.Unlock()
	if since.IsZero() {
		return
	}
	down := s.now().Sub(since)
	s.log().Info("scoring resumed", "down_for", down.Round(time.Second))
	if s.OnResume != nil {
		s.OnResume(ctx, down)
	}
}
