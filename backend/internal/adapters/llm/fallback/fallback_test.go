package fallback

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jpdev/horizon-go/internal/adapters/llm/ratelimit"
	"github.com/jpdev/horizon-go/internal/ports"
)

type stubLLM struct {
	model string
	out   string
	err   error
	calls int
}

func (s *stubLLM) Model() string { return s.model }
func (s *stubLLM) Chat(context.Context, ports.ChatRequest) (string, error) {
	s.calls++
	return s.out, s.err
}

func TestPrimaryAnswerSkipsFallback(t *testing.T) {
	p := &stubLLM{model: "p", out: "ok"}
	f := &stubLLM{model: "f", out: "fb"}
	got, err := New(p, f, nil).Chat(context.Background(), ports.ChatRequest{})
	if err != nil || got != "ok" || f.calls != 0 {
		t.Fatalf("got %q, %v, fallback calls %d", got, err, f.calls)
	}
}

func TestRateLimitedPrimaryUsesFallback(t *testing.T) {
	p := &stubLLM{model: "p", err: &ratelimit.LimitedError{Provider: "groq", Until: time.Now().Add(time.Hour)}}
	f := &stubLLM{model: "f", out: "fb"}
	c := New(p, f, nil)
	for range 2 {
		got, err := c.Chat(context.Background(), ports.ChatRequest{})
		if err != nil || got != "fb" {
			t.Fatalf("got %q, %v", got, err)
		}
	}
	if f.calls != 2 {
		t.Fatalf("fallback calls = %d, want 2", f.calls)
	}
}

func TestAnyPrimaryOutageUsesFallback(t *testing.T) {
	p := &stubLLM{model: "p", err: errors.New("groq chat: status 503")}
	f := &stubLLM{model: "f", out: "fb"}
	if got, err := New(p, f, nil).Chat(context.Background(), ports.ChatRequest{}); err != nil || got != "fb" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestCancelledContextDoesNotFallBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := &stubLLM{model: "p", err: context.Canceled}
	f := &stubLLM{model: "f", out: "fb"}
	if _, err := New(p, f, nil).Chat(ctx, ports.ChatRequest{}); !errors.Is(err, context.Canceled) || f.calls != 0 {
		t.Fatalf("err = %v, fallback calls %d", err, f.calls)
	}
}

func TestBothFailingKeepsTheRateLimit(t *testing.T) {
	until := time.Now().Add(time.Hour)
	p := &stubLLM{model: "p", err: &ratelimit.LimitedError{Provider: "groq", Until: until}}
	f := &stubLLM{model: "f", err: errors.New("cloudflare chat: status 429")}
	_, err := New(p, f, nil).Chat(context.Background(), ports.ChatRequest{})
	var le *ratelimit.LimitedError
	if !errors.As(err, &le) || !le.Until.Equal(until) {
		t.Fatalf("err = %v, want it to carry the primary LimitedError", err)
	}
}

func TestModelIsThePrimary(t *testing.T) {
	// The analysis cache key uses Model(); it must not change when the
	// fallback answers, or every item would be re-scored after an outage.
	if m := New(&stubLLM{model: "p"}, &stubLLM{model: "f"}, nil).Model(); m != "p" {
		t.Fatalf("Model() = %q", m)
	}
}

func TestNilFallbackIsThePrimary(t *testing.T) {
	p := &stubLLM{model: "p"}
	if got := New(p, nil, nil); got != ports.LLM(p) {
		t.Fatalf("New(p, nil) = %T, want the primary itself", got)
	}
}

// The fallback shares the Workers AI free allocation with the embeddings: a
// daily cap (UTC day, as the allocation resets) keeps room for them.
func TestDailyCapStopsTheFallback(t *testing.T) {
	now := time.Date(2026, 12, 20, 21, 0, 0, 0, time.UTC)
	p := &stubLLM{model: "p", err: errors.New("down")}
	f := &stubLLM{model: "f", out: "fb"}
	c := NewCapped(p, f, nil, 2, func() time.Time { return now })
	for range 2 {
		if _, err := c.Chat(context.Background(), ports.ChatRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := c.Chat(context.Background(), ports.ChatRequest{})
	var le *ratelimit.LimitedError
	if !errors.As(err, &le) || !le.Until.Equal(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)) || f.calls != 2 {
		t.Fatalf("over the cap: err=%v fallback calls=%d, want a LimitedError until 00:00 UTC and no 3rd call", err, f.calls)
	}
	now = now.Add(4 * time.Hour) // next UTC day
	if got, err := c.Chat(context.Background(), ports.ChatRequest{}); err != nil || got != "fb" {
		t.Fatalf("next day: %q, %v", got, err)
	}
}

// Degraded tells the scorer that answers come from the (unvalidated) fallback,
// so its invalid outputs must not spend the items' attempts.
func TestDegradedFollowsWhoAnswers(t *testing.T) {
	p := &stubLLM{model: "p", err: errors.New("down")}
	f := &stubLLM{model: "f", out: "fb"}
	c := New(p, f, nil).(*Chain)
	if c.Degraded() {
		t.Fatal("degraded before any call")
	}
	_, _ = c.Chat(context.Background(), ports.ChatRequest{})
	if !c.Degraded() {
		t.Fatal("not degraded after a fallback answer")
	}
	p.err, p.out = nil, "ok"
	_, _ = c.Chat(context.Background(), ports.ChatRequest{})
	if c.Degraded() {
		t.Fatal("still degraded after the primary answered")
	}
}

// Review N1: one side refusing the item (e.g. an undocumented parameter on
// the fallback) while the other is down is an outage, not a bad item: it must
// pause the queue, never spend the items' attempts.
func TestRejectionNextToAnOutageIsAnOutage(t *testing.T) {
	limited := &ratelimit.LimitedError{Provider: "groq", Until: time.Now().Add(time.Hour)}
	rejected := fmt.Errorf("cloudflare chat: status 413: %w", ports.ErrItemRejected)
	for name, c := range map[string]struct {
		p, f         error
		wantRejected bool
	}{
		"primary limited, fallback rejects": {limited, rejected, false},
		"primary rejects, fallback down":    {rejected, errors.New("cloudflare chat: status 502"), false},
		"both reject":                       {rejected, rejected, true},
	} {
		_, err := New(&stubLLM{model: "p", err: c.p}, &stubLLM{model: "f", err: c.f}, nil).Chat(context.Background(), ports.ChatRequest{})
		if err == nil || ports.IsItemRejected(err) != c.wantRejected {
			t.Errorf("%s: err=%v rejected=%v, want %v", name, err, ports.IsItemRejected(err), c.wantRejected)
		}
		var le *ratelimit.LimitedError
		if errors.Is(c.p, limited) && !errors.As(err, &le) {
			t.Errorf("%s: lost the LimitedError: %v", name, err)
		}
	}
}
