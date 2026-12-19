package httpapi

import (
	"io"
	"net/http"
	"strconv"

	"github.com/jpdev/horizon-go/internal/app"
	"github.com/jpdev/horizon-go/internal/domain"
)

// pendingScores (GET /api/pipeline/pending-scores?limit=25, admin only) lists
// the items the built-in scorer has not scored yet, with the fields an
// external fallback scorer needs to build the scoring prompt. The route is
// not a public read path, so requireAdmin demands the admin token.
func (s *Server) pendingScores(w http.ResponseWriter, r *http.Request) {
	if s.ScoreFallback == nil {
		writeError(w, http.StatusNotFound, "score fallback not enabled")
		return
	}
	limit := 25
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			s.fail(w, r, domain.Invalidf("limit must be 1..100"))
			return
		}
		limit = n
	}
	items, err := s.ScoreFallback.PendingScores(r.Context(), limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if items == nil {
		items = []domain.PendingScore{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// saveItemScore (POST /api/items/{id}/score, admin only) saves an analysis
// produced by an external fallback scorer. The body is the scorer output
// contract ({"score","reason","summary","tags"}) and is validated by the
// same parser the built-in scorer applies to model output. The underlying
// write is guarded by "score IS NULL": when the built-in scorer already won
// the race, the save is a no-op reported as saved=false.
func (s *Server) saveItemScore(w http.ResponseWriter, r *http.Request) {
	if s.ScoreFallback == nil {
		writeError(w, http.StatusNotFound, "score fallback not enabled")
		return
	}
	id, err := pathID(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	a, err := app.ParseAnalysis(string(body))
	if err != nil {
		s.fail(w, r, domain.Invalidf("invalid analysis: %v", err))
		return
	}
	saved, err := s.ScoreFallback.SaveScore(r.Context(), id, a)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": saved})
}
