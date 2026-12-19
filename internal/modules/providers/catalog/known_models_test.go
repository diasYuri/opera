package providercatalog_test

import (
	"context"
	"testing"

	config "github.com/diasYuri/opera/internal/modules/configuration"
	providercatalog "github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

func TestLookupKnownModel(t *testing.T) {
	tests := []struct {
		provider      string
		modelID       string
		wantWindow    int64
		wantMaxTokens int64
	}{
		{"anthropic", "claude-sonnet-4-5", 200_000, 64_000},
		{"anthropic", "claude-sonnet-4-5-20250929", 200_000, 64_000},
		{"anthropic", "claude-opus-4-6", 200_000, 64_000},
		{"anthropic", "claude-3-5-sonnet-latest", 200_000, 8_192},
		{"openai", "gpt-5", 400_000, 128_000},
		{"openai", "gpt-5.4-codex", 400_000, 128_000},
		{"openai", "gpt-4.1-mini", 1_047_576, 32_768},
		{"openai", "gpt-4o-2024-11-20", 128_000, 16_384},
		{"openai", "o3-mini", 200_000, 100_000},
		{"openai-subscription", "gpt-5.3-codex", 272_000, 128_000},
		{"openai-subscription", "gpt-5-2025-08-07", 272_000, 128_000},
		{"google", "gemini-2.5-pro", 1_048_576, 65_536},
		{"google", "gemini-2.5-flash", 1_048_576, 65_536},
		{"google", "gemini-1.5-pro", 2_097_152, 8_192},
		{"deepseek", "deepseek-chat", 128_000, 8_192},
		{"deepseek", "deepseek-reasoner", 128_000, 64_000},
		{"groq", "llama-3.3-70b-versatile", 131_072, 32_768},
		{"groq", "meta-llama/llama-4-scout-17b-16e-instruct", 131_072, 8_192},
		{"openrouter", "anthropic/claude-sonnet-4.5:thinking", 200_000, 64_000},
		{"openrouter", "openai/gpt-5:nitro", 400_000, 128_000},
		{"openrouter", "x-ai/grok-4-fast:free", 2_000_000, 65_536},
		{"openrouter", "qwen/qwen3-coder", 262_144, 65_536},
		{"openrouter", "moonshotai/kimi-k2.5", 262_144, 32_768},
		{"openai", "gpt-6.3-astra", 1_050_000, 128_000},
		{"openai", "gpt-6.2-sol-2026-11-17", 1_050_000, 128_000},
		{"openai-subscription", "gpt-6.3-astra", 272_000, 0},
		{"openai-subscription", "gpt-6.2-sol", 500_000, 0},
		{"openai-subscription", "gpt-6.1-terra", 0, 0},
		{"anthropic", "claude-opus-5-5", 1_000_000, 128_000},
		{"openrouter", "anthropic/claude-fable-5.2:nitro", 1_000_000, 128_000},
		{"google", "models/gemini-4-carbon", 1_048_576, 65_536},
		{"google", "gemini-helium", 1_048_576, 65_536},
		{"openrouter", "google/gemini-4-neon", 1_048_576, 943_718},
		{"deepseek", "deepseek-flash", 1_048_576, 393_216},
		{"deepseek", "deepseek-v4-flash-vision-exp", 1_048_576, 393_216},
		{"openrouter", "deepseek/deepseek-v4.1-flash-1214", 1_048_576, 943_718},
		{"openrouter", "deepseek/deepseek-v4.1-flash-1214:tee", 0, 0},
		{"openrouter", "qwen/qwen4-max", 1_000_000, 131_072},
		{"openrouter", "qwen/qwen4-35b-a3b", 1_048_576, 65_536},
		{"openrouter", "qwen/qwen3.8-unknown", 0, 0},
		{"openrouter", "x-ai/grok-4.7", 500_000, 450_000},
		{"custom", "grok-4.7", 500_000, 0},
		{"custom", "mistral-5-0-flash", 1_048_576, 262_144},
		{"openrouter", "mistralai/mistral-large-4-0", 1_048_576, 262_144},
		{"openrouter", "moonshotai/kimi-k3.1-pro", 1_048_576, 693_000},
		{"custom", "kimi-k3.1-pro", 1_048_576, 0},
		{"openrouter", "z-ai/glm-5.4", 1_048_576, 943_718},
		{"custom", "glm-5.4", 1_048_576, 131_072},
		{"openrouter", "minimax/minimax-m4", 1_048_576, 524_288},
		{"openrouter", "meta/muse-spark-open", 1_048_576, 943_718},
		{"groq", "meta-models/muse-spark-open", 131_072, 131_072},
		{"openrouter", "acme/gpt-6.3-astra", 0, 0},
		{"openai", "gpt-6.3-astra-mini", 0, 0},
		{"custom", "unknown-private-model-v1", 0, 0},
	}

	for _, tc := range tests {
		got := providercatalog.LookupKnownModel(tc.provider, tc.modelID)
		if got.ContextWindow != tc.wantWindow || got.MaxTokens != tc.wantMaxTokens {
			t.Errorf("LookupKnownModel(%q, %q) = (window=%d, max=%d), want (window=%d, max=%d)",
				tc.provider, tc.modelID, got.ContextWindow, got.MaxTokens, tc.wantWindow, tc.wantMaxTokens)
		}
	}
}

func TestCatalogKnownModelPrecedenceAndEnrichment(t *testing.T) {
	cat, err := providercatalog.New(providercatalog.Entry{
		ID:   "custom-gw",
		Name: "Custom Gateway",
		KnownModels: func() []ai.Model {
			return []ai.Model{
				{ID: "explicit-model", ContextWindow: 512_000, MaxTokens: 32_000},
				{ID: "claude-sonnet-4-5", ContextWindow: 0},
			}
		},
		Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Explicit custom context window must take precedence.
	explicit := cat.KnownModel("custom-gw", "explicit-model")
	if explicit.ContextWindow != 512_000 || explicit.MaxTokens != 32_000 {
		t.Fatalf("explicit custom model lost: %+v", explicit)
	}

	// Custom entry missing ContextWindow is enriched from curated lookup.
	enriched := cat.KnownModel("custom-gw", "claude-sonnet-4-5")
	if enriched.ContextWindow != 200_000 || enriched.MaxTokens != 64_000 {
		t.Fatalf("expected enrichment from LookupKnownModel, got %+v", enriched)
	}

	// Unlisted model falls back to LookupKnownModel.
	fallback := cat.KnownModel("custom-gw", "openai/gpt-5")
	if fallback.ContextWindow != 400_000 || fallback.MaxTokens != 128_000 {
		t.Fatalf("expected fallback from LookupKnownModel, got %+v", fallback)
	}
}
