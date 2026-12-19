// Package httpapi is the REST API (chi) consumed by the Vue dashboard.
//
// Reads of the feed go to the feed_view projection only; commands (sources,
// settings, fetch, pipeline run, digest generation) go to the stores and the
// collector, whose items reach the worker through NATS.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/jpdev/horizon-go/internal/adapters/store/postgres"
	"github.com/jpdev/horizon-go/internal/app"
	"github.com/jpdev/horizon-go/internal/domain"
	"github.com/jpdev/horizon-go/internal/ingest"
	"github.com/jpdev/horizon-go/internal/opsalerts"
	"github.com/jpdev/horizon-go/internal/ports"
	"github.com/jpdev/horizon-go/internal/retention"
)

// Store is the read side plus settings.
type Store interface {
	Ping(ctx context.Context) error
	Feed(ctx context.Context, q domain.FeedQuery) (domain.FeedPage, error)
	FeedTimeline(ctx context.Context, q domain.FeedQuery, days int) (domain.FeedTimeline, error)
	Item(ctx context.Context, id int64) (domain.ItemDetail, error)
	ListDigests(ctx context.Context, limit int) ([]domain.Digest, error)
	GetDigest(ctx context.Context, date, language string) (domain.Digest, error)
	ListSourceStatus(ctx context.Context) ([]postgres.SourceStatus, error)
	GetSettings(ctx context.Context) (domain.Settings, error)
	PutSettings(ctx context.Context, s domain.Settings) (domain.Settings, error)
	Metrics(ctx context.Context, days int) (domain.Metrics, error)
}

// Digester generates a digest ("" = today).
type Digester interface {
	Generate(ctx context.Context, date string) (domain.Digest, error)
}

// Collector triggers real collections (items go to NATS items.raw).
type Collector interface {
	Collect(ctx context.Context, since time.Time) (app.Report, error)
	CollectSource(ctx context.Context, id int64, since time.Time) (app.Report, error)
}

// Pusher receives items pushed by an external routine (POST /api/items/ingest).
type Pusher interface {
	Push(ctx context.Context, items []ingest.PushItem) (ingest.PushReport, error)
}

// AlertStore lists the open failures for GET /api/admin/alerts.
type AlertStore interface {
	Alerts(ctx context.Context, since, now time.Time, stale time.Duration) ([]domain.Alert, error)
}

// AlertTester dispatches one test operational alert (POST /api/admin/alerts/test).
type AlertTester interface {
	SendTest(ctx context.Context) opsalerts.NotifyResult
}

// CleanupRunner executes the protected 32-day retention operation.
type CleanupRunner interface {
	Cleanup(ctx context.Context, dryRun bool) (retention.Report, error)
}

// Translations reads the pt-BR backfill counters and asks the worker (which
// owns the model) for a sweep.
type Translations interface {
	TranslationStatus(ctx context.Context) (domain.TranslationStatus, error)
	RequestTranslation(ctx context.Context, limit int) error
}

// ScoreFallback, when set, enables the admin endpoints an external fallback
// scorer uses while the built-in LLM scorer is rate limited or down:
// GET /api/pipeline/pending-scores lists the items waiting for a score and
// POST /api/items/{id}/score saves an externally produced analysis through
// the same guarded write the built-in scorer uses.
type ScoreFallback interface {
	PendingScores(ctx context.Context, limit int) ([]domain.PendingScore, error)
	SaveScore(ctx context.Context, id int64, a domain.Analysis) (bool, error)
}

// VoteStore persists anonymous per-device item votes and short-lived IP rate limits.
type VoteStore interface {
	Vote(ctx context.Context, itemID int64, deviceHash string, vote int) (domain.VoteResult, error)
	CheckAndRecordRate(ctx context.Context, ipHash string, window time.Duration, maxVotes int, ttl time.Duration, now time.Time) (time.Duration, bool, error)
	UserVote(ctx context.Context, itemID int64, deviceHash string) (int, error)
}

// Check is a named dependency probe for /healthz.
type Check struct {
	Name string
	Fn   func(ctx context.Context) error
}

// Server wires the handlers.
type Server struct {
	Store     Store
	Sources   ports.SourceRepo
	Digests   Digester
	Collector Collector
	// Pusher, when set, enables POST /api/items/ingest.
	Pusher Pusher
	// Alerts, when set, enables GET /api/admin/alerts (admin only).
	Alerts AlertStore
	// AlertTester, when set, enables POST /api/admin/alerts/test (admin only).
	AlertTester AlertTester
	// Cleanup, when set, enables POST /api/pipeline/cleanup (admin only).
	Cleanup CleanupRunner
	// Translations, when set, enables GET/POST /api/pipeline/translate (admin only).
	Translations Translations
	// ScoreFallback, when set, enables the external fallback scorer endpoints
	// (admin only): GET /api/pipeline/pending-scores and
	// POST /api/items/{id}/score.
	ScoreFallback ScoreFallback
	// Votes, when set, enables anonymous per-device voting (POST /api/items/{id}/vote).
	Votes          VoteStore
	VoteHashSecret []byte
	VoteMinDwell   time.Duration
	VoteRateWindow time.Duration
	VoteRateMax    int
	VoteRateTTL    time.Duration
	// AlertStale raises an alert when no fetch succeeded for this long
	// (default 14h; negative disables it).
	AlertStale time.Duration
	// ValidateSource builds the adapter to reject bad kinds/configs (400).
	ValidateSource func(domain.SourceConfig) error
	// ValidateCron checks the digest cron spec.
	ValidateCron func(string) error
	Checks       []Check
	// Window is how far back a triggered collection looks (default 24h).
	Window         time.Duration
	AllowedOrigins []string
	// FrontURL is the public frontend origin used in RSS/sitemap/canonical URLs.
	FrontURL string
	// CollectCooldown, when set, rejects a triggered collection (429 with
	// Retry-After) that starts sooner than this after the previous one. It
	// keeps a public deploy from burning the free model quotas.
	CollectCooldown time.Duration
	// OnCollect, when set, is called when a full pipeline collection starts
	// (either via POST /api/pipeline/run or the internal scheduler) to persist
	// last_run_at across restarts.
	OnCollect func(context.Context, time.Time)
	// AdminToken guards every write (Authorization: Bearer). RequireAdmin
	// makes writes fail closed (503) while AdminToken is empty; see auth.go.
	AdminToken   string
	RequireAdmin bool
	// Login enables POST /api/auth/login (username + password -> session).
	Login *Login
	// Reset, when set, enables the "esqueci minha senha" e-mail.
	Reset *PasswordReset
	// Newsletter enables public subscribe/confirm/unsubscribe and protected daily dispatch.
	Newsletter        NewsletterService
	NewsletterLimiter *LoginLimiter
	Log               *slog.Logger

	collecting  sync.Mutex
	lastCollect time.Time // guarded by collecting
}

// SeedLastCollect initializes the in-memory cooldown timestamp from persisted
// state so COLLECT_COOLDOWN continues holding after a restart or cold start.
func (s *Server) SeedLastCollect(t time.Time) {
	if t.IsZero() {
		return
	}
	s.collecting.Lock()
	defer s.collecting.Unlock()
	if t.After(s.lastCollect) {
		s.lastCollect = t
	}
}

func (s *Server) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// Handler returns the router.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID, middleware.RealIP, s.requestLog, middleware.Recoverer, s.cors)
	r.Get("/healthz", s.healthz)
	r.Get("/robots.txt", s.robotsTxt)
	r.Get("/llms.txt", s.llmsTxt)
	r.Get("/llms-full.txt", s.llmsFullTxt)
	r.Get("/sitemap.xml", s.sitemapXML)
	r.Get("/rss.xml", s.rssFeed)
	r.Get("/digests/rss.xml", s.rssDigests)
	r.Get("/items/{id}", s.itemPublicHTML)
	r.Get("/og/items/{file}", s.itemOGImage)
	r.Route("/api", func(r chi.Router) {
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				req.Body = http.MaxBytesReader(w, req.Body, 1<<20)
				next.ServeHTTP(w, req)
			})
		})
		r.Use(s.requireAdmin)
		r.Get("/auth", s.authStatus)
		r.Get("/auth/me", s.me)
		r.Post("/auth/login", s.login)
		r.Post("/auth/logout", s.logout)
		r.Post("/auth/forgot", s.forgot)
		r.Post("/auth/reset", s.reset)
		r.Post("/auth/check", s.authCheck)
		r.Get("/feed", s.feed)
		r.Get("/feed/timeline", s.feedTimeline)
		r.Get("/items/{id}", s.item)
		r.Post("/items/{id}/vote", s.voteItem)
		r.Get("/og/items/{file}", s.itemOGImage)
		r.Get("/rss/feed.xml", s.rssFeed)
		r.Get("/rss/digests.xml", s.rssDigests)
		r.Get("/sitemap.xml", s.sitemapXML)
		r.Get("/llms.txt", s.llmsTxt)
		r.Get("/llms-full.txt", s.llmsFullTxt)
		r.Post("/newsletter/subscribe", s.subscribeNewsletter)
		r.Post("/newsletter/confirm", s.confirmNewsletter)
		r.Get("/newsletter/confirm", s.confirmNewsletter)
		r.Post("/newsletter/unsubscribe", s.unsubscribeNewsletter)
		r.Get("/newsletter/unsubscribe", s.unsubscribeNewsletter)
		r.Post("/newsletter/send", s.sendNewsletter)
		r.Get("/digests", s.listDigests)
		r.Post("/digests/generate", s.generateDigest)
		r.Get("/digests/{date}", s.getDigest)
		r.Get("/stats", s.publicStats)
		r.Get("/sources", s.listSources)
		r.Post("/sources", s.createSource)
		r.Patch("/sources/{id}", s.patchSource)
		r.Delete("/sources/{id}", s.deleteSource)
		r.Post("/sources/{id}/fetch", s.fetchSource)
		r.Get("/settings", s.getSettings)
		r.Put("/settings", s.putSettings)
		r.Get("/metrics", s.metrics)
		r.Post("/pipeline/run", s.runPipeline)
		r.Post("/pipeline/cleanup", s.cleanupPipeline)
		r.Get("/pipeline/translate", s.translationStatus)
		r.Post("/pipeline/translate", s.requestTranslation)
		r.Get("/pipeline/pending-scores", s.pendingScores)
		r.Post("/items/{id}/score", s.saveItemScore)
		r.Post("/items/ingest", s.ingestItems)
		r.Get("/admin/alerts", s.adminAlerts)
		r.Post("/admin/alerts/test", s.adminAlertTest)
	})
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	})
	return r
}

func (s *Server) requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.log().Info("http", "method", r.Method, "path", r.URL.Path, "status", ww.Status(),
			"ms", time.Since(start).Milliseconds(), "req", middleware.GetReqID(r.Context()))
	})
}

// cors allows the configured origins (the Vite dev server) and answers
// preflight requests.
func (s *Server) cors(next http.Handler) http.Handler {
	allowed := map[string]bool{}
	for _, o := range s.AllowedOrigins {
		allowed[strings.TrimRight(strings.TrimSpace(o), "/")] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		ok := origin != "" && (allowed[origin] || allowed["*"])
		if origin != "" {
			w.Header().Add("Vary", "Origin")
		}
		if ok {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			if !ok {
				writeError(w, http.StatusForbidden, "origin not allowed")
				return
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, X-Request-Id, X-Device-Id")
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type errorBody struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorBody{Error: msg})
}

// fail maps store/domain errors to a status; unexpected errors are logged
// and hidden behind a generic 500.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, postgres.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, postgres.ErrConflict):
		writeError(w, http.StatusConflict, "already exists")
	case errors.Is(err, context.Canceled):
		writeError(w, 499, "request cancelled")
	default:
		s.log().Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err, "req", middleware.GetReqID(r.Context()))
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

// decode reads a JSON body strictly (unknown fields are a 400).
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return domain.Invalidf("body: %v", err)
	}
	if dec.More() {
		return domain.Invalidf("body: trailing data")
	}
	return nil
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	out := map[string]string{"status": "ok"}
	status := http.StatusOK
	for _, c := range s.Checks {
		if err := c.Fn(ctx); err != nil {
			out[c.Name] = "error: " + err.Error()
			out["status"] = "degraded"
			status = http.StatusServiceUnavailable
		} else {
			out[c.Name] = "ok"
		}
	}
	writeJSON(w, status, out)
}
