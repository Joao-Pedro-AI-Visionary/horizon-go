// Command worker runs the pipeline: enabled sources -> collector -> NATS
// items.raw -> persister -> items; then scorer (LLM rubric + embedding, N
// workers) -> items.scored -> deduper (pgvector + LLM) -> clusters, feed_view
// -> items.deduped; plus the daily digest cron (settings: digest_cron in the
// settings timezone, default 07:00 America/Sao_Paulo). Every model call adds
// its prompt_eval_count/eval_count to llm_usage.
//
//	worker --once [--seed] [--window 24h]   one cycle, then print the report
//	worker --once --skip-collect            score and dedup what is in the database
//	worker --once --ai=false                collect only (Phase 1 behaviour)
//	worker [--interval 30m] [--digest=true] collect periodically, run every stage continuously and the digest cron
//	worker --interval 0                      never collect on its own: collections come from POST /api/pipeline/run
//
// DATABASE_URL, NATS_URL, OLLAMA_URL, LLM_MODEL, LLM_NUM_CTX and EMBED_MODEL override the
// local defaults from CLAUDE.md. LLM_PROVIDER=groq and EMBED_PROVIDER=none switch
// to the hosted free-tier setup used in production (see models.go and docs/deploy.md).
// COLLECT_INTERVAL overrides --interval ("0" or "off" disables the worker's own
// collections; the hosted deploy triggers them on a schedule instead).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // America/Sao_Paulo without a system zoneinfo

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/jpdev/horizon-go/internal/adapters/bus/natsbus"
	"github.com/jpdev/horizon-go/internal/adapters/llm/fallback"
	"github.com/jpdev/horizon-go/internal/adapters/store/postgres"
	"github.com/jpdev/horizon-go/internal/app"
	"github.com/jpdev/horizon-go/internal/config"
	"github.com/jpdev/horizon-go/internal/digest"
	"github.com/jpdev/horizon-go/internal/domain"
	"github.com/jpdev/horizon-go/internal/enrich"
	"github.com/jpdev/horizon-go/internal/ingest"
)

const (
	defaultNATS = "nats://localhost:4230"
)

type aiOptions struct {
	enabled     bool
	skipCollect bool
	workers     int
	dedupWindow time.Duration
	th          domain.Thresholds
	timeout     time.Duration
	translate   bool
	transBatch  int
	transEvery  time.Duration
}

func main() {
	once := flag.Bool("once", false, "run a single collect+persist cycle and exit")
	seed := flag.Bool("seed", false, "insert the default sources when the sources table is empty")
	window := flag.Duration("window", 24*time.Hour, "only keep items published within this window")
	timeout := flag.Duration("timeout", app.DefaultSourceTimeout, "per-source fetch timeout")
	interval := flag.Duration("interval", config.CollectInterval(os.Getenv("COLLECT_INTERVAL"), config.DefaultCollectInterval), "collect interval in continuous mode, 0 = never (env COLLECT_INTERVAL, \"off\" = 0)")
	withDigest := flag.Bool("digest", true, "continuous mode: run the digest cron")
	var o aiOptions
	flag.BoolVar(&o.enabled, "ai", true, "run the scoring and dedup stages")
	flag.BoolVar(&o.skipCollect, "skip-collect", false, "with --once: do not collect, only process items already in the database")
	flag.IntVar(&o.workers, "score-workers", envInt("SCORE_WORKERS", enrich.DefaultWorkers), "scorer worker pool size (env SCORE_WORKERS)")
	flag.DurationVar(&o.dedupWindow, "dedup-window", enrich.DefaultWindow, "neighbour search window around the item time")
	flag.Float64Var(&o.th.Duplicate, "dup-threshold", domain.DefaultThresholds.Duplicate, "cosine similarity for a direct duplicate")
	flag.Float64Var(&o.th.Ambiguous, "ambiguous-threshold", domain.DefaultThresholds.Ambiguous, "cosine similarity from which the LLM decides")
	flag.DurationVar(&o.timeout, "ai-timeout", 2*time.Hour, "with --once: bound for the scoring and dedup stages")
	flag.BoolVar(&o.translate, "translate", envBool("TRANSLATE_ENABLED", true), "run the pt-BR translation backfill (env TRANSLATE_ENABLED)")
	flag.IntVar(&o.transBatch, "translate-batch", envInt("TRANSLATE_BATCH", enrich.DefaultTranslateBatch), "items per translation sweep (env TRANSLATE_BATCH)")
	flag.DurationVar(&o.transEvery, "translate-every", envDuration("TRANSLATE_EVERY", enrich.DefaultBackfillEvery), "period of the translation sweep (env TRANSLATE_EVERY)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, log, *once, *seed, *window, *timeout, *interval, *withDigest, o); err != nil {
		log.Error("worker failed", "err", err)
		os.Exit(1)
	}
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envDuration(k string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(k)); err == nil && d > 0 {
		return d
	}
	return def
}

func envBool(k string, def bool) bool {
	if b, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(k))); err == nil {
		return b
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return def
}

type aiStages struct {
	scorer     *enrich.Scorer
	deduper    *enrich.Deduper
	rawCons    jetstream.Consumer
	scoredCons jetstream.Consumer
	// translator is nil with --translate=false.
	translator *enrich.Translator
	transCons  jetstream.Consumer
}

func newAIStages(ctx context.Context, log *slog.Logger, pool *pgxpool.Pool, bus *natsbus.Bus, o aiOptions) (*aiStages, error) {
	usage := postgres.UsageRepo{DB: pool}
	llm, emb, err := buildModels(os.Getenv, func(ctx context.Context, u domain.TokenUsage) {
		if err := usage.Record(context.WithoutCancel(ctx), u); err != nil {
			log.Warn("record token usage", "err", err)
		}
	})
	if err != nil {
		return nil, err
	}
	fb, err := buildFallback(os.Getenv, func(ctx context.Context, u domain.TokenUsage) {
		if err := usage.Record(context.WithoutCancel(ctx), u); err != nil {
			log.Warn("record token usage", "err", err)
		}
	})
	if err != nil {
		return nil, err
	}
	last, err := buildLastResort(os.Getenv, func(ctx context.Context, u domain.TokenUsage) {
		if err := usage.Record(context.WithoutCancel(ctx), u); err != nil {
			log.Warn("record token usage", "err", err)
		}
	})
	if err != nil {
		return nil, err
	}
	if fb != nil && last != nil {
		log.Info("llm last resort ready", "after", fb.Model(), "model", last.Model(), "daily_calls", cloudflareFallbackDailyCalls)
		fb = fallback.NewCapped(fb, last, log, cloudflareFallbackDailyCalls, nil)
	}
	primary := llm
	var degraded func() bool
	if fb != nil {
		daily := fallbackDailyCalls(os.Getenv)
		log.Info("llm fallback ready", "primary", llm.Model(), "fallback", fb.Model(), "daily_calls", daily)
		chain := fallback.NewCapped(llm, fb, log, daily, nil).(*fallback.Chain)
		llm, degraded = chain, chain.Degraded
	}
	// items.embedding is vector(768) (nomic-embed-text). emb is nil with
	// EMBED_PROVIDER=none: no embeddings, every item its own cluster.
	an := &app.Analyzer{LLM: llm, Embedder: emb, Cache: postgres.AICache{DB: pool}, Dims: embedDims}
	// Translation is best-effort with its own backfill: it uses the primary
	// model only and never spends the fallback's daily cap (scoring and dedup
	// keep the fallback, since the feed waits on them).
	anPrimary := &app.Analyzer{LLM: primary, Embedder: emb, Cache: postgres.AICache{DB: pool}, Dims: embedDims}
	repo := postgres.AIRepo{DB: pool}
	rawCons, err := bus.Consumer(ctx, enrich.ScorerDurable, bus.RawSubject(), enrich.AckWait)
	if err != nil {
		return nil, err
	}
	scoredCons, err := bus.Consumer(ctx, enrich.DeduperDurable, bus.ScoredSubject(), enrich.AckWait)
	if err != nil {
		return nil, err
	}
	embName := "none"
	if emb != nil {
		embName = emb.Model()
	}
	log.Info("ai stages ready", "llm", an.LLM.Model(), "embedder", embName, "workers", o.workers,
		"dup", o.th.Duplicate, "ambiguous", o.th.Ambiguous, "window", o.dedupWindow)
	st := &aiStages{
		scorer:     scorerWithAlerts(&enrich.Scorer{Repo: repo, Analyzer: an, Bus: bus, Workers: o.workers, Log: log, Degraded: degraded, TranslateWith: anPrimary}, pool, log),
		deduper:    &enrich.Deduper{Repo: repo, Analyzer: an, Bus: bus, Thresholds: o.th, Window: o.dedupWindow, Log: log},
		rawCons:    rawCons,
		scoredCons: scoredCons,
	}
	if o.translate {
		// Same primary LLM client and LLM_RPM limiter as the scorer: the
		// backfill never adds a second request budget nor spends the fallback.
		if st.transCons, err = bus.Consumer(ctx, enrich.TranslatorDurable, bus.TranslateSubject(), enrich.AckWait); err != nil {
			return nil, err
		}
		st.translator = &enrich.Translator{Repo: repo, Model: anPrimary, Batch: o.transBatch, BackfillEvery: o.transEvery, Log: log}
		log.Info("translation backfill ready", "batch", o.transBatch, "every", o.transEvery)
	}
	return st, nil
}

func run(ctx context.Context, log *slog.Logger, once, seed bool, window, timeout, interval time.Duration, withDigest bool, o aiOptions) error {
	pool, err := postgres.Connect(ctx, config.DatabaseURL())
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	bus, err := natsbus.Connect(ctx, natsbus.Config{URL: getenv("NATS_URL", defaultNATS)})
	if err != nil {
		return err
	}
	defer bus.Close()

	sources := postgres.SourceRepo{DB: pool}
	if seed {
		seed, err = seedNeeded(ctx, sources)
		if err != nil {
			return fmt.Errorf("seed: %w", err)
		}
	}
	if seed {
		for _, s := range ingest.DefaultSources() {
			row, err := sources.Ensure(ctx, s)
			if err != nil {
				return fmt.Errorf("seed %s: %w", s.Name, err)
			}
			log.Info("source ready", "id", row.ID, "kind", row.Kind, "name", row.Name, "enabled", row.Enabled)
		}
	}

	persister, err := bus.NewPersister(ctx, natsbus.DefaultDurable, postgres.ItemRepo{DB: pool}, log)
	if err != nil {
		return err
	}
	p := &ingest.Pipeline{
		Sources:   sources,
		Collector: &app.Collector{Publisher: bus, Runs: postgres.FetchRunRepo{DB: pool}, Timeout: timeout, Log: log},
		Persister: persister,
		Client:    &http.Client{Timeout: timeout},
		Log:       log,
	}

	var ai *aiStages
	if o.enabled {
		if ai, err = newAIStages(ctx, log, pool, bus, o); err != nil {
			return err
		}
	}

	if once {
		if !o.skipCollect {
			cctx, cancel := context.WithTimeout(ctx, timeout+2*time.Minute)
			res, err := p.Once(cctx, time.Now().Add(-window))
			cancel()
			printReport(ctx, pool, res)
			if err != nil {
				return err
			}
		}
		if ai == nil {
			return nil
		}
		actx, cancel := context.WithTimeout(ctx, o.timeout)
		defer cancel()
		start := time.Now()
		serr := ai.scorer.Drain(actx, ai.rawCons)
		scoredIn := time.Since(start)
		derr := ai.deduper.Drain(actx, ai.scoredCons)
		var terr error
		if ai.translator != nil {
			terr = ai.translator.Drain(actx, ai.transCons)
		}
		printAIReport(ctx, pool, ai, scoredIn, time.Since(start))
		return errors.Join(serr, derr, terr)
	}

	go func() {
		if err := persister.Run(ctx); err != nil {
			log.Error("persister stopped", "err", err)
		}
	}()
	if ai != nil {
		go func() {
			if err := ai.scorer.Run(ctx, ai.rawCons); err != nil {
				log.Error("scorer stopped", "err", err)
			}
		}()
		go func() {
			if err := ai.deduper.Run(ctx, ai.scoredCons); err != nil {
				log.Error("deduper stopped", "err", err)
			}
		}()
		if ai.translator != nil {
			go func() {
				if err := ai.translator.Run(ctx, ai.transCons); err != nil {
					log.Error("translator stopped", "err", err)
				}
			}()
		}
	}
	if withDigest {
		read := postgres.ReadRepo{DB: pool}
		sched := &digest.Scheduler{Service: &digest.Service{Store: read, Failures: read}, Log: log}
		if err := sched.Sync(ctx); err != nil {
			return fmt.Errorf("digest cron: %w", err)
		}
		go func() {
			if err := sched.Run(ctx); err != nil {
				log.Error("digest cron stopped", "err", err)
			}
		}()
	}
	if interval <= 0 {
		log.Info("periodic collection off: waiting for scheduled or manual collections")
		<-ctx.Done()
		return nil
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		rep, err := p.Collect(ctx, time.Now().Add(-window))
		if err != nil {
			log.Error("collect failed", "err", err)
		}
		log.Info("collect done", "run", rep.RunID, "fetched", rep.Fetched, "published", rep.Published, "duplicates", rep.Duplicates)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// seedNeeded is true only for an empty sources table, so sources removed or
// edited from the dashboard are not brought back on every start.
func seedNeeded(ctx context.Context, sources postgres.SourceRepo) (bool, error) {
	rows, err := sources.List(ctx, false)
	if err != nil {
		return false, err
	}
	return len(rows) == 0, nil
}

func printReport(ctx context.Context, pool *pgxpool.Pool, res ingest.Result) {
	r := res.Report
	fmt.Printf("\nrun %s\n", r.RunID)
	fmt.Printf("%-14s %-6s %6s  %s\n", "SOURCE", "STATUS", "ITEMS", "ERROR")
	for _, s := range r.Sources {
		fmt.Printf("%-14s %-6s %6d  %s\n", s.SourceName, s.Status, s.ItemCount, s.Error)
	}
	fmt.Printf("fetched=%d invalid=%d duplicates=%d published=%d persisted=%d\n",
		r.Fetched, r.Invalid, r.Duplicates, r.Published, res.Persisted)

	rows, err := pool.Query(ctx, `SELECT s.name, count(i.id) FROM sources s LEFT JOIN items i ON i.source_id = s.id GROUP BY s.id, s.name ORDER BY s.id`)
	if err != nil {
		fmt.Println("count items:", err)
		return
	}
	defer rows.Close()
	fmt.Println("\nitems in database by source:")
	total := 0
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err == nil {
			fmt.Printf("  %-14s %d\n", name, n)
			total += n
		}
	}
	fmt.Printf("  %-14s %d\n", "TOTAL", total)
}

// printQuery prints every row of q, columns separated by " | ".
func printQuery(ctx context.Context, pool *pgxpool.Pool, title, q string) {
	fmt.Println("\n" + title)
	rows, err := pool.Query(ctx, q)
	if err != nil {
		fmt.Println("  error:", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			fmt.Println("  error:", err)
			return
		}
		cols := make([]string, len(vals))
		for i, v := range vals {
			cols[i] = fmt.Sprint(v)
		}
		fmt.Println("  " + strings.Join(cols, " | "))
	}
}

func printAIReport(ctx context.Context, pool *pgxpool.Pool, ai *aiStages, scoredIn, total time.Duration) {
	st := &ai.scorer.Stats
	fmt.Printf("\nscorer: scored=%d skipped=%d failed=%d in %s\n",
		st.Scored.Load(), st.Skipped.Load(), st.Failed.Load(), scoredIn.Round(time.Second))
	d := ai.deduper.Stats
	fmt.Printf("deduper: processed=%d new_clusters=%d joined=%d direct=%d llm_asked=%d llm_confirmed=%d skipped=%d failed=%d (total %s)\n",
		d.Processed, d.NewClusters, d.Joined, d.Direct, d.AskedLLM, d.Confirmed, d.Skipped, d.Failed, total.Round(time.Second))
	if t := ai.translator; t != nil {
		fmt.Printf("translator: translated=%d copied=%d skipped=%d failed=%d\n",
			t.Stats.Translated.Load(), t.Stats.Copied.Load(), t.Stats.Skipped.Load(), t.Stats.Failed.Load())
	}

	printQuery(ctx, pool, "items by status (status | n):",
		`SELECT status, count(*) FROM items GROUP BY status ORDER BY status`)
	printQuery(ctx, pool, "score distribution (bucket | n):", `
SELECT CASE WHEN score >= 9 THEN '9-10' WHEN score >= 7 THEN '7-8' WHEN score >= 5 THEN '5-6' WHEN score >= 3 THEN '3-4' ELSE '0-2' END, count(*)
FROM items WHERE score IS NOT NULL GROUP BY 1 ORDER BY 1 DESC`)
	printQuery(ctx, pool, "score stats (n | min | avg | max):",
		`SELECT count(score), min(score), round(avg(score)::numeric, 2)::float8, max(score) FROM items`)
	printQuery(ctx, pool, "clusters (total | with duplicates | items in those | feed_view rows):", `
SELECT (SELECT count(*) FROM clusters), (SELECT count(*) FROM clusters WHERE item_count > 1),
       (SELECT COALESCE(sum(item_count), 0) FROM clusters WHERE item_count > 1), (SELECT count(*) FROM feed_view)`)
	printQuery(ctx, pool, "multi-item clusters (id | size | primary score | members):", `
SELECT c.id, c.item_count, p.score, string_agg(left(i.title, 60), ' || ' ORDER BY i.score DESC)
FROM clusters c JOIN items p ON p.id = c.representative_item_id JOIN items i ON i.cluster_id = c.id
WHERE c.item_count > 1 GROUP BY c.id, c.item_count, p.score ORDER BY c.item_count DESC, c.id`)
	printQuery(ctx, pool, "top feed_view (score | dups | source | title):",
		`SELECT score, duplicate_count, source_kind, left(title, 70) FROM feed_view ORDER BY score DESC, published_at DESC LIMIT 10`)
	printQuery(ctx, pool, "ai_cache (kind | rows):",
		`SELECT kind, count(*) FROM ai_cache GROUP BY kind ORDER BY kind`)
}
