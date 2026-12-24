package enrich

// Regression test for the 19-20/12/2026 frozen feed: with the model's free
// quota spent, every sweep used to send each pending item to the model (and
// retry it), the queue was served oldest first, and nothing said loudly that
// scoring had stopped. Real Postgres + NATS, as the other enrich tests.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpdev/horizon-go/internal/adapters/llm/ratelimit"
	"github.com/jpdev/horizon-go/internal/adapters/store/postgres"
	"github.com/jpdev/horizon-go/internal/app"
	"github.com/jpdev/horizon-go/internal/domain"
	"github.com/jpdev/horizon-go/internal/ports"
	"github.com/jpdev/horizon-go/internal/retry"
)

// switchLLM records which item titles reached the model and fails with err
// while it is set.
type switchLLM struct {
	mu     sync.Mutex
	err    error
	titles []string
}

func (s *switchLLM) Model() string { return "switch" }
func (s *switchLLM) Chat(_ context.Context, req ports.ChatRequest) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !strings.Contains(req.System, "content curator") {
		// Only the scoring prompt counts (not the pt-BR translation after it).
		return "", s.err
	}
	for _, line := range strings.Split(req.User, "\n") {
		if t, ok := strings.CutPrefix(strings.TrimSpace(line), "Title: "); ok {
			s.titles = append(s.titles, t)
			break
		}
	}
	if s.err != nil {
		return "", s.err
	}
	return `{"score": 7, "reason": "r", "summary": "s", "tags": ["a", "b", "c"]}`, nil
}

func (s *switchLLM) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.titles...)
}

func TestScoringPausesOnSpentQuotaAndServesNewestFirst(t *testing.T) {
	if os.Getenv("HORIZON_SKIP_INTEGRATION") == "1" {
		t.Skip("HORIZON_SKIP_INTEGRATION=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := testDB(t, ctx)
	bus := testBus(t, ctx)
	src, err := postgres.SourceRepo{DB: pool}.Create(ctx, domain.SourceConfig{Kind: domain.KindRSS, Name: "quota", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		it := domain.Item{SourceID: src.ID, ExternalID: fmt.Sprint(i), URL: fmt.Sprintf("https://example.test/%d", i),
			Title: fmt.Sprintf("item-%d", i), PublishedAt: time.Now()}
		if err := it.Prepare(); err != nil {
			t.Fatal(err)
		}
		if _, err := (postgres.ItemRepo{DB: pool}).Upsert(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	until := now.Add(3 * time.Minute)
	llm := &switchLLM{err: retry.Permanent(&ratelimit.LimitedError{Provider: "groq", Until: until})}
	var paused []PauseEvent
	var resumed []time.Duration
	s := &Scorer{
		Repo:          postgres.AIRepo{DB: pool},
		Analyzer:      &app.Analyzer{LLM: llm}, // no embedder: EMBED_PROVIDER=none
		Bus:           bus,
		Workers:       1,
		BackfillEvery: 10 * time.Minute,
		Now:           func() time.Time { return now },
		OnPause:       func(_ context.Context, ev PauseEvent) { paused = append(paused, ev) },
		OnResume:      func(_ context.Context, downFor time.Duration) { resumed = append(resumed, downFor) },
	}

	// 1. Quota spent: one model call (the newest item), no retries, then the
	//    sweep stops instead of failing the other items one by one.
	if err := s.Drain(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := llm.seen(); len(got) != 1 || got[0] != "item-2" {
		t.Fatalf("model calls while the quota is spent = %v, want exactly [item-2]", got)
	}
	var raw, attempts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'raw'), COALESCE(sum(score_attempts), 0) FROM items`).Scan(&raw, &attempts); err != nil {
		t.Fatal(err)
	}
	if raw != 3 || attempts != 0 {
		t.Fatalf("items raw=%d attempts=%d, want all 3 still queued with no attempt spent", raw, attempts)
	}

	// 2. The pause is reported once, loudly, with the queue size and the
	//    moment scoring resumes (the quota's own reset, not a fixed tick).
	var le *ratelimit.LimitedError
	if len(paused) != 1 || paused[0].Pending != 3 || !paused[0].ResumeAt.Equal(until) || !errors.As(paused[0].Err, &le) {
		t.Fatalf("pause events = %+v, want one with Pending=3 ResumeAt=%s", paused, until)
	}
	if d := s.nextSweep(); d != 3*time.Minute {
		t.Fatalf("next sweep in %s, want the 3m left until the quota resets", d)
	}

	// 3. Quota back: the next sweep resumes on its own, newest first.
	now = until
	llm.mu.Lock()
	llm.err, llm.titles = nil, nil
	llm.mu.Unlock()
	if err := s.Drain(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(llm.seen(), ","); got != "item-2,item-1,item-0" {
		t.Fatalf("scoring order = %s, want newest first", got)
	}
	if d := s.nextSweep(); d != 10*time.Minute {
		t.Fatalf("next sweep in %s after recovery, want BackfillEvery", d)
	}
	if len(paused) != 1 {
		t.Fatalf("pause events after recovery = %d, want still 1", len(paused))
	}
	if len(resumed) != 1 || resumed[0] != 3*time.Minute {
		t.Fatalf("resume events = %v, want one after 3m down", resumed)
	}
}

// Review findings: only a real score ends a pause (B1); a request refused for
// one item spends that item's attempt and does not pause the queue (S1); an
// invalid answer while the fallback model is answering spends nothing (S2).
func TestPauseEdgeCases(t *testing.T) {
	if os.Getenv("HORIZON_SKIP_INTEGRATION") == "1" {
		t.Skip("HORIZON_SKIP_INTEGRATION=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := testDB(t, ctx)
	bus := testBus(t, ctx)
	src, err := postgres.SourceRepo{DB: pool}.Create(ctx, domain.SourceConfig{Kind: domain.KindRSS, Name: "edge", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 3)
	for i := range ids {
		it := domain.Item{SourceID: src.ID, ExternalID: fmt.Sprint(i), URL: fmt.Sprintf("https://example.test/e%d", i),
			Title: fmt.Sprintf("edge-%d", i), PublishedAt: time.Now()}
		if err := it.Prepare(); err != nil {
			t.Fatal(err)
		}
		if _, err := (postgres.ItemRepo{DB: pool}).Upsert(ctx, it); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT id FROM items WHERE url = $1`, it.URL).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	repo := postgres.AIRepo{DB: pool}
	// edge-0 is already scored (most items.raw messages after a new collection are).
	if _, err := repo.SaveScore(ctx, ids[0], domain.Analysis{Score: 5, Reason: "r", Summary: "s", Tags: []string{"a"}}, nil); err != nil {
		t.Fatal(err)
	}
	attempts := func() map[int64]int {
		out := map[int64]int{}
		rows, err := pool.Query(ctx, `SELECT id, score_attempts FROM items`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				t.Fatal(err)
			}
			out[id] = n
		}
		return out
	}

	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	llm := &switchLLM{err: retry.Permanent(&ratelimit.LimitedError{Provider: "groq", Until: now.Add(2 * time.Minute)})}
	degraded := false
	var paused, resumed int
	s := &Scorer{
		Repo: repo, Bus: bus, Workers: 1, BackfillEvery: 10 * time.Minute,
		Analyzer: &app.Analyzer{LLM: llm, Retry: retry.Policy{Attempts: 1}},
		Now:      func() time.Time { return now },
		Degraded: func() bool { return degraded },
		OnPause:  func(context.Context, PauseEvent) { paused++ },
		OnResume: func(context.Context, time.Duration) { resumed++ },
	}

	// B1: after the pause ends, a message for an already scored item must not
	// report a recovery the model never proved.
	if err := s.Drain(ctx, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	s.process(ctx, scoreJob{id: ids[0]})
	if paused != 1 || resumed != 0 {
		t.Fatalf("paused=%d resumed=%d after an already scored item, want 1/0", paused, resumed)
	}

	// S1: a request refused for one item (Groq 413) spends that item's
	// attempt, does not pause, and the sweep goes on to the next item.
	llm.mu.Lock()
	llm.err, llm.titles = retry.Permanent(fmt.Errorf("groq chat: status 413: %w", ports.ErrItemRejected)), nil
	llm.mu.Unlock()
	if err := s.Drain(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(llm.seen(), ","); got != "edge-2,edge-1" {
		t.Fatalf("model calls = %s, want the sweep to go on (edge-2,edge-1)", got)
	}
	if a := attempts(); a[ids[1]] != 1 || a[ids[2]] != 1 || paused != 1 {
		t.Fatalf("attempts=%v paused=%d, want 1 attempt each and no new pause", a, paused)
	}

	// S2: invalid output while the fallback answers spends no attempt.
	degraded = true
	llm.mu.Lock()
	llm.err = nil
	llm.mu.Unlock()
	broken := &brokenLLM{}
	s.Analyzer = &app.Analyzer{LLM: broken, Retry: retry.Policy{Attempts: 1}}
	if err := s.Drain(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if a := attempts(); a[ids[1]] != 1 || a[ids[2]] != 1 || broken.calls == 0 {
		t.Fatalf("attempts=%v calls=%d, want unchanged attempts while degraded", a, broken.calls)
	}
}

// brokenLLM answers text with no JSON object (counted calls).
type brokenLLM struct{ calls int }

func (b *brokenLLM) Model() string { return "broken" }
func (b *brokenLLM) Chat(context.Context, ports.ChatRequest) (string, error) {
	b.calls++
	return "sorry, no json", nil
}

// Review N2: the pt-BR step after a score uses TranslateWith (the primary
// model only, in production), so translations never spend the fallback's
// daily cap that scoring needs.
func TestTranslateStepUsesTranslateWith(t *testing.T) {
	if os.Getenv("HORIZON_SKIP_INTEGRATION") == "1" {
		t.Skip("HORIZON_SKIP_INTEGRATION=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := testDB(t, ctx)
	bus := testBus(t, ctx)
	src, err := postgres.SourceRepo{DB: pool}.Create(ctx, domain.SourceConfig{Kind: domain.KindRSS, Name: "tr", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	it := domain.Item{SourceID: src.ID, ExternalID: "t", URL: "https://example.test/t", Title: "A new model is out", PublishedAt: time.Now()}
	if err := it.Prepare(); err != nil {
		t.Fatal(err)
	}
	if _, err := (postgres.ItemRepo{DB: pool}).Upsert(ctx, it); err != nil {
		t.Fatal(err)
	}
	scoring := &switchLLM{}
	translating := &brokenLLM{}
	s := &Scorer{Repo: postgres.AIRepo{DB: pool}, Bus: bus, Workers: 1,
		Analyzer:      &app.Analyzer{LLM: scoring, Retry: retry.Policy{Attempts: 1}},
		TranslateWith: &app.Analyzer{LLM: translating, Retry: retry.Policy{Attempts: 1}},
	}
	if err := s.Drain(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(scoring.seen()) != 1 || translating.calls == 0 {
		t.Fatalf("score calls=%d translate calls=%d, want the translation on TranslateWith", len(scoring.seen()), translating.calls)
	}
}
