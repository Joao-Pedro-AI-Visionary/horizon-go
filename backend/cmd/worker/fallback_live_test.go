package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jpdev/horizon-go/internal/app"
)

// TestCloudflareFallbackLive scores and translates one item with the real
// Workers AI fallback, built exactly as in production (buildFallback). Opt-in:
//
//	HORIZON_LIVE=1 CF_ACCOUNT_ID=... CF_API_TOKEN=... go test ./cmd/worker -run FallbackLive -v
func TestCloudflareFallbackLive(t *testing.T) {
	if os.Getenv("HORIZON_LIVE") != "1" || os.Getenv("CF_ACCOUNT_ID") == "" || os.Getenv("CF_API_TOKEN") == "" {
		t.Skip("set HORIZON_LIVE=1, CF_ACCOUNT_ID and CF_API_TOKEN")
	}
	env := func(k string) string {
		if k == "LLM_PROVIDER" {
			return "groq" // the production primary: makes "auto" pick Cloudflare
		}
		return os.Getenv(k)
	}
	fb, err := buildFallback(env, nil)
	if err != nil || fb == nil {
		t.Fatalf("buildFallback = %v, %v", fb, err)
	}
	an := &app.Analyzer{LLM: fb}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	start := time.Now()
	a, err := an.Analyze(ctx, app.ScoreInput{
		Title:   "Go 1.26 is released",
		URL:     "https://go.dev/blog/go1.26",
		Source:  "rss",
		Content: "The Go team is happy to announce Go 1.26, with a new garbage collector default, faster cgo calls and iterator improvements in the standard library.",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("model=%s score in %s: score=%.1f tags=%v summary=%q", fb.Model(), time.Since(start).Round(time.Millisecond), a.Score, a.Tags, a.Summary)
	tr, err := an.Translate(ctx, "Go 1.26 is released", a.Summary)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("translation: %q / %q", tr.TitlePT, tr.SummaryPT)
}
