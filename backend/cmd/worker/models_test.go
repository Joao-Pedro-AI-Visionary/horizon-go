package main

import (
	"strings"
	"testing"
	"time"

	"github.com/jpdev/horizon-go/internal/adapters/llm/cloudflare"
	"github.com/jpdev/horizon-go/internal/adapters/llm/ollama"
	"github.com/jpdev/horizon-go/internal/adapters/llm/openai"
	"github.com/jpdev/horizon-go/internal/config"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestBuildModelsDefaultsToOllama(t *testing.T) {
	llm, emb, err := buildModels(envOf(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if llm.Model() != ollama.DefaultChatModel || emb.Model() != ollama.DefaultEmbedModel {
		t.Errorf("llm=%s emb=%s", llm.Model(), emb.Model())
	}
	if _, ok := llm.(*ollama.Chat); !ok {
		t.Errorf("llm is %T", llm)
	}
}

func TestBuildModelsProduction(t *testing.T) {
	llm, emb, err := buildModels(envOf(map[string]string{
		"LLM_PROVIDER": "groq", "GROQ_API_KEY": "gsk", "EMBED_PROVIDER": "none",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := llm.(*openai.Chat); !ok || llm.Model() != openai.GroqDefaultModel {
		t.Errorf("llm = %T %s", llm, llm.Model())
	}
	if emb != nil {
		t.Errorf("EMBED_PROVIDER=none must give a nil embedder, got %T", emb)
	}
	llm, emb, err = buildModels(envOf(map[string]string{
		"LLM_PROVIDER": "groq", "GROQ_API_KEY": "gsk", "EMBED_PROVIDER": "cloudflare", "CF_ACCOUNT_ID": "acc", "CF_API_TOKEN": "tok",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := emb.(*cloudflare.Embedder); !ok || emb.Model() != cloudflare.DefaultModel {
		t.Errorf("emb = %T", emb)
	}
	// Mixed: hosted chat, local embeddings.
	llm, emb, err = buildModels(envOf(map[string]string{"LLM_PROVIDER": "groq", "GROQ_API_KEY": "gsk", "LLM_MODEL": "qwen/qwen3.8-27b"}), nil)
	if err != nil || llm.Model() != "qwen/qwen3.8-27b" || emb.Model() != ollama.DefaultEmbedModel {
		t.Errorf("mixed: %v %v %v", err, llm, emb)
	}
}

func TestBuildModelsErrors(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"groq without key":    {"LLM_PROVIDER": "groq"},
		"gemini (removed)":    {"EMBED_PROVIDER": "gemini"},
		"cloudflare no token": {"EMBED_PROVIDER": "cloudflare", "CF_ACCOUNT_ID": "acc"},
		"openai without url":  {"LLM_PROVIDER": "openai", "LLM_MODEL": "m"},
		"unknown llm":         {"LLM_PROVIDER": "nope"},
		"unknown embedder":    {"EMBED_PROVIDER": "nope"},
	} {
		if _, _, err := buildModels(envOf(env), nil); err == nil || !strings.Contains(err.Error(), "_") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestCollectInterval(t *testing.T) {
	for _, c := range []struct {
		in   string
		want time.Duration
	}{
		{"", 30 * time.Minute}, {"off", 0}, {"0", 0}, {"OFF", 0}, {"12h", 12 * time.Hour}, {"junk", 30 * time.Minute},
	} {
		if got := config.CollectInterval(c.in, 30*time.Minute); got != c.want {
			t.Errorf("%q: got %v want %v", c.in, got, c.want)
		}
	}
}

func TestBuildFallback(t *testing.T) {
	cf := map[string]string{"LLM_PROVIDER": "groq", "GROQ_API_KEY": "gsk", "CF_ACCOUNT_ID": "acc", "CF_API_TOKEN": "tok"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range cf {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	// Production (Groq + Cloudflare credentials already set): the Workers AI
	// fallback turns on by itself, with no new key.
	fb, err := buildFallback(envOf(cf), nil)
	if err != nil || fb == nil || fb.Model() != cloudflareFallbackModel {
		t.Fatalf("auto fallback = %v, %v", fb, err)
	}
	if _, ok := fb.(*openai.Chat); !ok {
		t.Errorf("fallback is %T", fb)
	}
	fb, err = buildFallback(envOf(with(map[string]string{"LLM_FALLBACK_MODEL": "@cf/meta/llama-3.1-8b-instruct"})), nil)
	if err != nil || fb.Model() != "@cf/meta/llama-3.1-8b-instruct" {
		t.Errorf("model override = %v, %v", fb, err)
	}
	for name, env := range map[string]map[string]string{
		"disabled":          with(map[string]string{"LLM_FALLBACK_PROVIDER": "none"}),
		"local ollama":      {"CF_ACCOUNT_ID": "acc", "CF_API_TOKEN": "tok"},
		"no cf credentials": {"LLM_PROVIDER": "groq", "GROQ_API_KEY": "gsk"},
	} {
		if fb, err := buildFallback(envOf(env), nil); err != nil || fb != nil {
			t.Errorf("%s: fallback = %v, %v; want none", name, fb, err)
		}
	}
	for name, env := range map[string]map[string]string{
		"explicit without creds": {"LLM_PROVIDER": "groq", "LLM_FALLBACK_PROVIDER": "cloudflare"},
		"unknown":                with(map[string]string{"LLM_FALLBACK_PROVIDER": "nope"}),
	} {
		if _, err := buildFallback(envOf(env), nil); err == nil || !strings.Contains(err.Error(), "LLM_FALLBACK_PROVIDER") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// Production: Gemini (OpenAI-compatible endpoint) scores, Groq is the reserve.
func TestGeminiPrimaryGroqFallback(t *testing.T) {
	m := map[string]string{
		"LLM_PROVIDER": "openai", "OPENAI_BASE_URL": "https://generativelanguage.googleapis.com/v1beta/openai",
		"OPENAI_API_KEY": "key", "LLM_MODEL": "gemini-3.5-flash-lite", "EMBED_PROVIDER": "none",
		"LLM_FALLBACK_PROVIDER": "groq", "GROQ_API_KEY": "gsk", "CF_ACCOUNT_ID": "acc", "CF_API_TOKEN": "tok",
	}
	llm, _, err := buildModels(envOf(m), nil)
	if err != nil || llm.Model() != "gemini-3.5-flash-lite" {
		t.Fatalf("primary = %v, %v", llm, err)
	}
	fb, err := buildFallback(envOf(m), nil)
	if err != nil || fb == nil || fb.Model() != openai.GroqDefaultModel {
		t.Fatalf("fallback = %v, %v", fb, err)
	}
	if got := fallbackDailyCalls(envOf(m)); got != 0 {
		t.Errorf("groq daily cap = %d, want none", got)
	}
	delete(m, "GROQ_API_KEY")
	if _, err := buildFallback(envOf(m), nil); err == nil || !strings.Contains(err.Error(), "GROQ_API_KEY") {
		t.Errorf("missing key: err = %v", err)
	}
	m["GROQ_API_KEY"], m["LLM_PROVIDER"] = "gsk", "groq"
	if _, err := buildFallback(envOf(m), nil); err == nil || !strings.Contains(err.Error(), "LLM_PROVIDER") {
		t.Errorf("groq behind groq: err = %v", err)
	}
}

func TestBuildLastResort(t *testing.T) {
	m := map[string]string{"LLM_PROVIDER": "openai", "LLM_FALLBACK_PROVIDER": "groq", "GROQ_API_KEY": "gsk",
		"LLM_FALLBACK_MODEL": "some-groq-model", "CF_ACCOUNT_ID": "acc", "CF_API_TOKEN": "tok"}
	last, err := buildLastResort(envOf(m), nil)
	if err != nil || last == nil || last.Model() != cloudflareFallbackModel {
		t.Fatalf("last resort = %v, %v", last, err)
	}
	for k, v := range map[string]string{"CF_API_TOKEN": "", "LLM_FALLBACK_PROVIDER": "cloudflare"} {
		old := m[k]
		m[k] = v
		if last, err := buildLastResort(envOf(m), nil); err != nil || last != nil {
			t.Errorf("%s=%q: last resort = %v, %v; want none", k, v, last, err)
		}
		m[k] = old
	}
}

func TestFallbackDailyCalls(t *testing.T) {
	if got := fallbackDailyCalls(envOf(nil)); got != cloudflareFallbackDailyCalls {
		t.Errorf("default = %d", got)
	}
	if got := fallbackDailyCalls(envOf(map[string]string{"LLM_FALLBACK_DAILY_CALLS": "40"})); got != 40 {
		t.Errorf("override = %d", got)
	}
}
