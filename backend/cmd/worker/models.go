package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jpdev/horizon-go/internal/adapters/llm/cloudflare"
	"github.com/jpdev/horizon-go/internal/adapters/llm/ollama"
	"github.com/jpdev/horizon-go/internal/adapters/llm/openai"
	"github.com/jpdev/horizon-go/internal/adapters/llm/ratelimit"
	"github.com/jpdev/horizon-go/internal/domain"
	"github.com/jpdev/horizon-go/internal/ports"
)

// embedDims is the size of items.embedding / clusters.centroid (vector(768),
// migrations/00002). Every embedder must return exactly this many dimensions.
const embedDims = 768

// openaiCooldown is how long a primary with a spent quota is left alone
// before it is tried again (the fallback answers meanwhile).
const openaiCooldown = 10 * time.Minute

// buildModels picks the chat and embedding adapters from the environment:
//
//	LLM_PROVIDER    ollama (default) | groq | openai (any OpenAI-compatible API)
//	EMBED_PROVIDER  ollama (default) | cloudflare | none (no embeddings, no semantic dedup)
//
//	ollama      OLLAMA_URL, LLM_MODEL, EMBED_MODEL, LLM_NUM_CTX (local dev, unchanged)
//	groq        GROQ_API_KEY, LLM_MODEL (default openai/gpt-oss-20b), LLM_RPM (default 20)
//	openai      OPENAI_BASE_URL, OPENAI_API_KEY, LLM_MODEL, LLM_RPM (default unpaced)
//	cloudflare  CF_ACCOUNT_ID, CF_API_TOKEN, EMBED_MODEL (default @cf/baai/bge-base-en-v1.5,
//	            768 dims), EMBED_RPM (default 300); a spent daily allocation degrades
//	            to "no embedding" instead of failing
//
// LLM_MAX_TOKENS caps the completion of the hosted chat providers (0 = unset).
func buildModels(env func(string) string, onUsage func(context.Context, domain.TokenUsage)) (ports.LLM, ports.Embedder, error) {
	get := func(k, def string) string {
		if v := strings.TrimSpace(env(k)); v != "" {
			return v
		}
		return def
	}
	num := func(k string) int {
		n, _ := strconv.Atoi(strings.TrimSpace(env(k)))
		return max(n, 0)
	}
	var oc *ollama.Client
	ollamaClient := func() *ollama.Client {
		if oc == nil {
			oc = ollama.New(ollama.Config{
				URL:        get("OLLAMA_URL", ollama.DefaultURL),
				ChatModel:  get("LLM_MODEL", ollama.DefaultChatModel),
				EmbedModel: get("EMBED_MODEL", ollama.DefaultEmbedModel),
				NumCtx:     num("LLM_NUM_CTX"),
				OnUsage:    onUsage,
			})
		}
		return oc
	}

	var llm ports.LLM
	switch p := strings.ToLower(get("LLM_PROVIDER", "ollama")); p {
	case "ollama":
		llm = ollamaClient().LLM()
	case "groq":
		key := env("GROQ_API_KEY")
		if strings.TrimSpace(key) == "" {
			return nil, nil, fmt.Errorf("LLM_PROVIDER=groq needs GROQ_API_KEY")
		}
		llm = openai.NewGroq(openai.GroqConfig{APIKey: key, Model: get("LLM_MODEL", ""), RPM: num("LLM_RPM"),
			MaxTokens: num("LLM_MAX_TOKENS"), OnUsage: onUsage})
	case "openai":
		base := get("OPENAI_BASE_URL", "")
		model := get("LLM_MODEL", "")
		if base == "" || model == "" {
			return nil, nil, fmt.Errorf("LLM_PROVIDER=openai needs OPENAI_BASE_URL and LLM_MODEL")
		}
		// LLM_RPM unset = no pacing; the limiter still carries the cooldown.
		lim := ratelimit.NewPerMinute("openai", num("LLM_RPM"))
		llm = openai.New(openai.Config{Name: "openai", BaseURL: base, APIKey: env("OPENAI_API_KEY"), Model: model,
			ReasoningEffort: get("LLM_REASONING_EFFORT", ""), MaxTokens: num("LLM_MAX_TOKENS"), Limiter: lim,
			Cooldown: openaiCooldown, OnUsage: onUsage})
	default:
		return nil, nil, fmt.Errorf("unknown LLM_PROVIDER %q (ollama, groq or openai)", p)
	}

	var emb ports.Embedder
	switch p := strings.ToLower(get("EMBED_PROVIDER", "ollama")); p {
	case "ollama":
		emb = ollamaClient().Embedder()
	case "cloudflare":
		acc, tok := strings.TrimSpace(env("CF_ACCOUNT_ID")), strings.TrimSpace(env("CF_API_TOKEN"))
		if acc == "" || tok == "" {
			return nil, nil, fmt.Errorf("EMBED_PROVIDER=cloudflare needs CF_ACCOUNT_ID and CF_API_TOKEN")
		}
		rpm := num("EMBED_RPM")
		if rpm == 0 {
			rpm = cloudflare.DefaultRPM
		}
		emb = cloudflare.New(cloudflare.Config{AccountID: acc, APIToken: tok, Model: get("EMBED_MODEL", cloudflare.DefaultModel),
			Dimensions: embedDims, Limiter: ratelimit.NewPerMinute("cloudflare", rpm), OnUsage: onUsage})
	case "none":
		// nil Embedder: items are scored but not embedded; each one becomes its
		// own cluster (duplicate_count 0) and the dedup LLM is never called.
	default:
		return nil, nil, fmt.Errorf("unknown EMBED_PROVIDER %q (ollama, cloudflare or none)", p)
	}
	return llm, emb, nil
}

// Fallback chat model defaults for Workers AI (OpenAI-compatible endpoint).
const (
	cloudflareFallbackModel     = "@cf/openai/gpt-oss-20b"
	cloudflareFallbackRPM       = 60   // well below the 300 RPM Workers AI text-generation limit
	cloudflareFallbackMaxTokens = 2048 // room for low-effort reasoning plus the JSON answer
)

// buildFallback picks the chat model that answers while the primary is rate
// limited or down (see internal/adapters/llm/fallback), or nil for none:
//
//	LLM_FALLBACK_PROVIDER  "" (auto) | groq | cloudflare | none
//	    auto = cloudflare when the primary is hosted (groq, openai) and
//	    CF_ACCOUNT_ID + CF_API_TOKEN are set (the embedding credentials:
//	    no new key); none otherwise. groq needs GROQ_API_KEY and must be
//	    asked for by name.
//	LLM_FALLBACK_MODEL     default openai/gpt-oss-20b (groq), @cf/openai/gpt-oss-20b (cloudflare)
//	LLM_FALLBACK_RPM       default 20 (groq), 60 (cloudflare)
//	LLM_FALLBACK_MAX_TOKENS default unset (groq), 2048 (cloudflare)
//	LLM_FALLBACK_REASONING_EFFORT cloudflare only: default low; "none" omits it
//
// The Workers AI free allocation (10,000 neurons/day, reset 00:00 UTC) is
// shared with the embeddings; on Workers Free a spent allocation fails the
// call (no charge), on Workers Paid the excess is billed.
func buildFallback(env func(string) string, onUsage func(context.Context, domain.TokenUsage)) (ports.LLM, error) {
	get := func(k, def string) string {
		if v := strings.TrimSpace(env(k)); v != "" {
			return v
		}
		return def
	}
	num := func(k string, def int) int {
		if n, err := strconv.Atoi(strings.TrimSpace(env(k))); err == nil && n > 0 {
			return n
		}
		return def
	}
	acc, tok := strings.TrimSpace(env("CF_ACCOUNT_ID")), strings.TrimSpace(env("CF_API_TOKEN"))
	p := strings.ToLower(get("LLM_FALLBACK_PROVIDER", ""))
	switch p {
	case "none":
		return nil, nil
	case "":
		primary := strings.ToLower(get("LLM_PROVIDER", "ollama"))
		if (primary != "groq" && primary != "openai") || acc == "" || tok == "" {
			return nil, nil
		}
	case "groq":
		key := strings.TrimSpace(env("GROQ_API_KEY"))
		if key == "" {
			return nil, fmt.Errorf("LLM_FALLBACK_PROVIDER=groq needs GROQ_API_KEY")
		}
		if strings.EqualFold(get("LLM_PROVIDER", "ollama"), "groq") {
			return nil, fmt.Errorf("LLM_FALLBACK_PROVIDER=groq needs another LLM_PROVIDER: a spent Groq quota would stop both")
		}
		return openai.NewGroq(openai.GroqConfig{APIKey: key, Model: get("LLM_FALLBACK_MODEL", ""),
			RPM: num("LLM_FALLBACK_RPM", 0), MaxTokens: num("LLM_FALLBACK_MAX_TOKENS", 0), OnUsage: onUsage}), nil
	case "cloudflare":
		if acc == "" || tok == "" {
			return nil, fmt.Errorf("LLM_FALLBACK_PROVIDER=cloudflare needs CF_ACCOUNT_ID and CF_API_TOKEN")
		}
	default:
		return nil, fmt.Errorf("unknown LLM_FALLBACK_PROVIDER %q (groq, cloudflare or none)", p)
	}
	effort := get("LLM_FALLBACK_REASONING_EFFORT", "low")
	if strings.EqualFold(effort, "none") {
		effort = ""
	}
	// The Workers AI OpenAI dialect for this model is not documented in detail
	// (JSON mode, reasoning_format): send only the common fields; the scoring
	// and translation parsers already extract the JSON object from the text.
	return openai.New(openai.Config{
		Name:              "cloudflare",
		BaseURL:           "https://api.cloudflare.com/client/v4/accounts/" + acc + "/ai/v1",
		APIKey:            tok,
		Model:             get("LLM_FALLBACK_MODEL", cloudflareFallbackModel),
		ReasoningEffort:   effort,
		NoReasoningFormat: true,
		NoJSONMode:        true,
		LegacyMaxTokens:   true,
		MaxTokens:         num("LLM_FALLBACK_MAX_TOKENS", cloudflareFallbackMaxTokens),
		Limiter:           ratelimit.NewPerMinute("cloudflare", num("LLM_FALLBACK_RPM", cloudflareFallbackRPM)),
		OnUsage:           onUsage,
	}), nil
}

// buildLastResort is the model behind a Groq fallback: Workers AI with its
// defaults, when the Cloudflare credentials are set (nil otherwise). With it,
// scoring stops only when Gemini, Groq and Cloudflare are all unavailable.
// LLM_FALLBACK_* overrides belong to Groq and are not applied here.
func buildLastResort(env func(string) string, onUsage func(context.Context, domain.TokenUsage)) (ports.LLM, error) {
	if !strings.EqualFold(strings.TrimSpace(env("LLM_FALLBACK_PROVIDER")), "groq") ||
		strings.TrimSpace(env("CF_ACCOUNT_ID")) == "" || strings.TrimSpace(env("CF_API_TOKEN")) == "" {
		return nil, nil
	}
	return buildFallback(func(k string) string {
		switch {
		case k == "LLM_FALLBACK_PROVIDER":
			return "cloudflare"
		case strings.HasPrefix(k, "LLM_FALLBACK_"):
			return ""
		}
		return env(k)
	}, onUsage)
}

// cloudflareFallbackDailyCalls caps fallback calls per UTC day. A scoring
// call is ~2K input + ~0.5K output tokens, about 50 neurons for gpt-oss-20b
// (18,182 in / 27,273 out per M tokens): 150 calls use ~7,500 of the 10,000
// free daily neurons and leave the rest to the embeddings.
const cloudflareFallbackDailyCalls = 150

// fallbackDailyCalls reads LLM_FALLBACK_DAILY_CALLS. Groq has no default cap
// (0): its quota is not shared with the embeddings and it answers 429 itself.
func fallbackDailyCalls(env func(string) string) int {
	if n, err := strconv.Atoi(strings.TrimSpace(env("LLM_FALLBACK_DAILY_CALLS"))); err == nil && n > 0 {
		return n
	}
	if strings.EqualFold(strings.TrimSpace(env("LLM_FALLBACK_PROVIDER")), "groq") {
		return 0
	}
	return cloudflareFallbackDailyCalls
}
