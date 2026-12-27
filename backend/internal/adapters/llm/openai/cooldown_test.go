package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpdev/horizon-go/internal/adapters/llm/fallback"
	"github.com/jpdev/horizon-go/internal/adapters/llm/ratelimit"
	"github.com/jpdev/horizon-go/internal/ports"
)

// A spent quota costs the retries once; until the cooldown ends the fallback
// answers without touching the primary, and then the primary is used again.
func TestCooldownSendsSpentQuotaStraightToFallback(t *testing.T) {
	var hits, spareHits atomic.Int32
	var spent atomic.Bool
	spent.Store(true)
	answer := func(w http.ResponseWriter, s string) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"` + s + `"}}]}`))
	}
	main := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if spent.Load() {
			w.WriteHeader(http.StatusTooManyRequests) // no usable hint
			return
		}
		answer(w, "main")
	}))
	defer main.Close()
	spare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		spareHits.Add(1)
		answer(w, "spare")
	}))
	defer spare.Close()

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	lim := &ratelimit.Limiter{Provider: "main", Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }}
	llm := fallback.New(New(Config{BaseURL: main.URL, Model: "m", Limiter: lim, Retries: 2, Cooldown: 10 * time.Minute}),
		New(Config{BaseURL: spare.URL, Model: "s"}), nil)
	ask := func(want string) {
		t.Helper()
		if got, err := llm.Chat(context.Background(), ports.ChatRequest{User: "x"}); err != nil || got != want {
			t.Fatalf("answer = %q, %v; want %q", got, err, want)
		}
	}
	ask("spare")
	if hits.Load() != 3 {
		t.Fatalf("primary calls = %d, want 1 + 2 retries", hits.Load())
	}
	ask("spare")
	ask("spare")
	if hits.Load() != 3 || spareHits.Load() != 3 {
		t.Fatalf("during the cooldown: primary=%d spare=%d", hits.Load(), spareHits.Load())
	}
	spent.Store(false)
	now = now.Add(11 * time.Minute)
	ask("main")
}
