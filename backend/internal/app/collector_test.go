package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpdev/horizon-go/internal/domain"
)

type fakeSource struct {
	name  string
	items []domain.Item
	err   error
	delay time.Duration
	panic bool
}

func (f fakeSource) Name() string { return f.name }
func (f fakeSource) Fetch(ctx context.Context, _ time.Time) ([]domain.Item, error) {
	if f.panic {
		panic("boom")
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.items, f.err
}

type fakePublisher struct {
	mu    sync.Mutex
	runID string
	items []domain.Item
}

func (p *fakePublisher) PublishRaw(_ context.Context, runID string, items []domain.Item) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runID = runID
	p.items = append(p.items, items...)
	return nil
}

type fakeRuns struct {
	mu   sync.Mutex
	runs []domain.FetchRun
}

func (r *fakeRuns) Insert(_ context.Context, f domain.FetchRun) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, f)
	return int64(len(r.runs)), nil
}

func TestCollectorFanOutDedupAndReport(t *testing.T) {
	pub, runs := &fakePublisher{}, &fakeRuns{}
	c := Collector{Publisher: pub, Runs: runs, Timeout: 200 * time.Millisecond}
	jobs := []Job{
		{SourceID: 1, Source: fakeSource{name: "hn", items: []domain.Item{
			{SourceID: 1, ExternalID: "1", URL: "https://www.example.com/post/?utm_source=hn", Title: "A", Content: "short"},
			{SourceID: 1, ExternalID: "2", URL: "https://example.com/other", Title: "B"},
			{SourceID: 1, ExternalID: "3", URL: "notaurl", Title: "bad"},
		}}},
		{SourceID: 2, Source: fakeSource{name: "reddit", items: []domain.Item{
			{SourceID: 2, ExternalID: "x", URL: "https://example.com/post#comments", Title: "A again", Content: "much longer content"},
		}}},
		{SourceID: 3, Source: fakeSource{name: "slow", delay: 5 * time.Second}},
		{SourceID: 4, Source: fakeSource{name: "broken", err: errors.New("upstream 500")}},
		{SourceID: 5, Source: fakeSource{name: "panics", panic: true}},
	}

	start := time.Now()
	rep, err := c.Run(context.Background(), jobs, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("per-source timeout not applied, took %v", elapsed)
	}

	if rep.Fetched != 4 || rep.Invalid != 1 || rep.Duplicates != 1 || rep.Published != 2 {
		t.Fatalf("report counts: %+v", rep)
	}
	if len(pub.items) != 2 || pub.runID != rep.RunID || rep.RunID == "" {
		t.Fatalf("published %d items run=%q report=%q", len(pub.items), pub.runID, rep.RunID)
	}
	var merged domain.Item
	for _, it := range pub.items {
		if it.URLHash == "" || it.URLNormalized == "" {
			t.Fatalf("item not normalized before publish: %+v", it)
		}
		if it.URLNormalized == "https://example.com/post" {
			merged = it
		}
	}
	if merged.Content != "much longer content" {
		t.Fatalf("dedup must keep the richest content, got %+v", merged)
	}

	if len(runs.runs) != 5 {
		t.Fatalf("want one fetch_run per source, got %d", len(runs.runs))
	}
	byID := map[int64]domain.FetchRun{}
	for _, r := range runs.runs {
		if r.RunID != rep.RunID || r.StartedAt.IsZero() || r.FinishedAt.Before(r.StartedAt) {
			t.Fatalf("bad run row: %+v", r)
		}
		byID[r.SourceID] = r
	}
	if r := byID[1]; r.Status != domain.FetchOK || r.ItemCount != 3 {
		t.Fatalf("hn run: %+v", r)
	}
	if r := byID[2]; r.Status != domain.FetchOK || r.ItemCount != 1 {
		t.Fatalf("reddit run: %+v", r)
	}
	for _, id := range []int64{3, 4, 5} {
		if r := byID[id]; r.Status != domain.FetchError || r.Error == "" {
			t.Fatalf("source %d must be reported as error: %+v", id, r)
		}
	}
	if byID[3].Error != context.DeadlineExceeded.Error() {
		t.Fatalf("slow source error = %q", byID[3].Error)
	}
}

func TestCollectorRecordsSkippedSourceAsNonFatal(t *testing.T) {
	runs := &fakeRuns{}
	skip := fmt.Errorf("wrapped: %w", &domain.SkippedError{Reason: "reddit rate limited (429); retry after 60s", RetryAfter: time.Minute})
	jobs := []Job{
		{SourceID: 1, Source: fakeSource{name: "ok", items: []domain.Item{{SourceID: 1, ExternalID: "a", URL: "https://ex.com/a", Title: "A"}}}},
		{SourceID: 2, Source: fakeSource{name: "r/golang", err: skip}},
	}
	rep, err := (&Collector{Publisher: &fakePublisher{}, Runs: runs}).Run(context.Background(), jobs, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("a skipped source must not fail the run: %v", err)
	}
	if rep.Published != 1 {
		t.Fatalf("other sources must still publish: %+v", rep)
	}
	for _, r := range runs.runs {
		if r.SourceID == 2 && (r.Status != domain.FetchSkipped || r.Error != "reddit rate limited (429); retry after 60s" || r.ItemCount != 0) {
			t.Fatalf("skipped run: %+v", r)
		}
		if r.SourceID == 1 && r.Status != domain.FetchOK {
			t.Fatalf("ok run: %+v", r)
		}
	}
}

func TestCollectorNoJobs(t *testing.T) {
	pub := &fakePublisher{}
	rep, err := (&Collector{Publisher: pub, Runs: &fakeRuns{}}).Run(context.Background(), nil, time.Now())
	if err != nil || rep.Published != 0 || len(pub.items) != 0 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
}

// gaugeSource counts how many fetches run at the same time.
type gaugeSource struct {
	name     string
	now, max *atomic.Int32
	onFetch  func()
}

func (g gaugeSource) Name() string { return g.name }
func (g gaugeSource) Fetch(context.Context, time.Time) ([]domain.Item, error) {
	n := g.now.Add(1)
	defer g.now.Add(-1)
	for m := g.max.Load(); n > m && !g.max.CompareAndSwap(m, n); m = g.max.Load() {
	}
	if g.onFetch != nil {
		g.onFetch()
	}
	time.Sleep(10 * time.Millisecond)
	return []domain.Item{
		{ExternalID: g.name, URL: "https://ex.com/" + g.name, Title: g.name},
		{ExternalID: "same", URL: "https://ex.com/same", Title: "same"},
	}, nil
}

func TestCollectorRunsInBatches(t *testing.T) {
	pub := &fakePublisher{}
	var now, max atomic.Int32
	var jobs []Job
	for i := range 7 {
		jobs = append(jobs, Job{SourceID: int64(i), Source: gaugeSource{name: fmt.Sprint("s", i), now: &now, max: &max}})
	}
	rep, err := (&Collector{Publisher: pub, Runs: &fakeRuns{}, BatchSize: 3}).Run(context.Background(), jobs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if max.Load() > 3 {
		t.Errorf("%d sources at the same time, want at most 3", max.Load())
	}
	if rep.Fetched != 14 || rep.Published != 8 || rep.Duplicates != 6 || len(pub.items) != 8 || len(rep.Sources) != 7 {
		t.Errorf("report: %+v, published %d", rep, len(pub.items))
	}
}

func TestCollectorKeepsFinishedBatchesWhenStopped(t *testing.T) {
	pub := &fakePublisher{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var now, max atomic.Int32
	jobs := []Job{
		{SourceID: 1, Source: gaugeSource{name: "a", now: &now, max: &max}},
		{SourceID: 2, Source: gaugeSource{name: "b", now: &now, max: &max, onFetch: cancel}},
		{SourceID: 3, Source: gaugeSource{name: "c", now: &now, max: &max}},
	}
	rep, err := (&Collector{Publisher: pub, Runs: &fakeRuns{}, BatchSize: 1}).Run(ctx, jobs, time.Now())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if len(pub.items) < 2 || len(rep.Sources) != 2 {
		t.Errorf("published %d, sources %d", len(pub.items), len(rep.Sources))
	}
}
