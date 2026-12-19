package enrich

import (
	"context"

	"github.com/jpdev/horizon-go/internal/adapters/store/postgres"
	"github.com/jpdev/horizon-go/internal/domain"
)

// FallbackScorer exposes the scorer's queue and guarded write to an external
// fallback scorer (see httpapi.ScoreFallback) for the periods when the
// built-in LLM scorer is rate limited or down. It deliberately writes no
// embedding: the deduper treats an item without one as its own cluster, and
// the translation backfill completes the pt-BR copy once the primary model
// is back. MaxAttempts <= 0 uses DefaultMaxAttempts.
type FallbackScorer struct {
	Repo        postgres.AIRepo
	MaxAttempts int
}

func (f FallbackScorer) maxAttempts() int {
	if f.MaxAttempts <= 0 {
		return DefaultMaxAttempts
	}
	return f.MaxAttempts
}

// PendingScores lists the items the built-in scorer has not scored yet.
func (f FallbackScorer) PendingScores(ctx context.Context, limit int) ([]domain.PendingScore, error) {
	rows, err := f.Repo.PendingScoreRows(ctx, f.maxAttempts(), limit)
	if err != nil {
		return nil, err
	}
	out := make([]domain.PendingScore, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.PendingScore{
			ID:         r.ID,
			Title:      r.Title,
			URL:        r.URL,
			Content:    r.Content,
			Author:     r.Author,
			SourceKind: r.SourceKind,
		})
	}
	return out, nil
}

// SaveScore writes an externally produced analysis through the same guarded
// update the built-in scorer uses (AIRepo.SaveScore with no embedding).
func (f FallbackScorer) SaveScore(ctx context.Context, id int64, a domain.Analysis) (bool, error) {
	return f.Repo.SaveScore(ctx, id, a, nil)
}
