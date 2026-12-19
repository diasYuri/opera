package core_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
)

func TestOpenResolvesRealModelContextWindowFromCatalogAndLiveDiscovery(t *testing.T) {
	t.Run("curated catalog models resolve real window and default 256k fallback", func(t *testing.T) {
		cases := []struct {
			provider   string
			model      string
			wantWindow int64
		}{
			{"openai", "gpt-5", 400_000},
			{"openai-subscription", "gpt-5.3-codex", 272_000},
			{"anthropic", "claude-sonnet-4-5", 200_000},
			{"google", "gemini-2.5-pro", 1_048_576},
			{"openai", "gpt-6.3-astra", 1_050_000},
			{"openai-subscription", "gpt-6.2-sol", 500_000},
			{"anthropic", "claude-opus-5-5", 1_000_000},
			{"google", "gemini-4-neon", 1_048_576},
			{"deepseek", "deepseek-flash", 1_048_576},
			{"openrouter", "moonshotai/kimi-k3.1-pro", 1_048_576},
		}
		for _, tc := range cases {
			cfg := configuration(t)
			cfg.Values["provider"] = config.Value{Value: tc.provider, Source: "flag"}
			cfg.Values["model"] = config.Value{Value: tc.model, Source: "flag"}
			r, err := core.Open(context.Background(), cfg, core.Options{
				Credential: func(context.Context, string) (string, error) { return "test-key", nil },
			})
			if err != nil {
				t.Fatalf("%s/%s: core.Open failed: %v", tc.provider, tc.model, err)
			}
			gotWindow := r.Service.ModelInfo.ContextWindow
			gotMax := r.Service.MaxTokens
			gotDefault := r.Service.ContextLimitDefault
			closeRuntime(t, r)
			if gotWindow != tc.wantWindow {
				t.Errorf("%s/%s: ModelInfo.ContextWindow = %d, want %d", tc.provider, tc.model, gotWindow, tc.wantWindow)
			}
			if gotMax != 256_000 || !gotDefault {
				t.Errorf("%s/%s: MaxTokens=%d ContextLimitDefault=%t, want 256000/true", tc.provider, tc.model, gotMax, gotDefault)
			}
		}
	})

	t.Run("live discovery fetches context_length for unknown openrouter model", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":             "acme/brand-new-300k",
						"context_length": 300000,
						"top_provider": map[string]any{
							"context_length":        300000,
							"max_completion_tokens": 32768,
						},
					},
				},
			})
		}))
		defer server.Close()

		cfg := configuration(t)
		cfg.Values["provider"] = config.Value{Value: "openrouter", Source: "flag"}
		cfg.Values["model"] = config.Value{Value: "acme/brand-new-300k", Source: "flag"}
		cfg.Values["base_url"] = config.Value{Value: server.URL, Source: "flag"}
		r, err := core.Open(context.Background(), cfg, core.Options{
			Credential: func(context.Context, string) (string, error) { return "router-key", nil },
		})
		if err != nil {
			t.Fatalf("core.Open failed: %v", err)
		}
		defer closeRuntime(t, r)

		if r.Service.ModelInfo.ContextWindow != 300_000 || r.Service.ModelInfo.MaxTokens != 32_768 {
			t.Fatalf("expected live discovered model window 300000/32768, got %+v", r.Service.ModelInfo)
		}
	})

	t.Run("explicit limits.context_tokens marks ContextLimitDefault false", func(t *testing.T) {
		cfg := configuration(t)
		cfg.Values["provider"] = config.Value{Value: "openai", Source: "flag"}
		cfg.Values["model"] = config.Value{Value: "gpt-5", Source: "flag"}
		cfg.Values["limits.context_tokens"] = config.Value{Value: 80_000, Source: "user"}
		r, err := core.Open(context.Background(), cfg, core.Options{
			Credential: func(context.Context, string) (string, error) { return "test-key", nil },
		})
		if err != nil {
			t.Fatalf("core.Open failed: %v", err)
		}
		defer closeRuntime(t, r)

		if r.Service.MaxTokens != 80_000 || r.Service.ContextLimitDefault {
			t.Fatalf("expected explicit limit 80000 with ContextLimitDefault=false, got MaxTokens=%d ContextLimitDefault=%t", r.Service.MaxTokens, r.Service.ContextLimitDefault)
		}
	})
}
