package google

import (
	"context"

	provideradapters "github.com/diasYuri/opera/internal/adapters/providers"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	ygoogle "github.com/diasYuri/y/pkg/providers/google"
)

func Entry() providercatalog.Entry {
	login := &providercatalog.LoginDescriptor{ID: "google", Name: "Google Gemini", Description: "Gemini API key", Methods: []providercatalog.LoginMethod{{ID: "api-key", Name: "Gemini API key", Description: "Use a Gemini API key", Kind: "api-key", ProviderID: "google"}}}
	return providercatalog.Entry{ID: "google", Name: "Google API", Description: "Requires a Gemini API credential", Login: login, KnownModels: func() []ai.Model {
		return providercatalog.EnrichKnownModels("google", ygoogle.CuratedModels())
	}, Factory: func(_ context.Context, cfg config.Resolved, lookup func(context.Context, string) (string, error)) (providers.Provider, error) {
		baseURL := cfg.String("base_url")
		opts := []ygoogle.Option{ygoogle.WithEnvLookup(func(string) string { return "" }), ygoogle.WithHTTPClient(provideradapters.WithErrorDiagnosticsClient(nil))}
		if baseURL != "" {
			opts = append(opts, ygoogle.WithBaseURL(baseURL))
		}
		return googleProvider{Provider: ygoogle.New(opts...), baseURL: baseURL, lookup: lookup}, nil
	}}
}

type googleProvider struct {
	providers.Provider
	baseURL string
	lookup  func(context.Context, string) (string, error)
}

func (p googleProvider) Models(ctx context.Context) ([]ai.Model, error) {
	if p.lookup != nil {
		if key, err := p.lookup(ctx, "google"); err == nil && key != "" {
			opts := []ygoogle.Option{
				ygoogle.WithAPIKey(key),
				ygoogle.WithEnvLookup(func(string) string { return "" }),
				ygoogle.WithHTTPClient(provideradapters.WithErrorDiagnosticsClient(nil)),
			}
			if p.baseURL != "" {
				opts = append(opts, ygoogle.WithBaseURL(p.baseURL))
			}
			live := ygoogle.New(opts...)
			defer func() { _ = live.Close() }()
			if models, err := live.Models(ctx); err == nil && len(models) > 0 {
				return models, nil
			}
		}
	}
	return p.Provider.Models(ctx)
}

func (p googleProvider) DiscoverModelMetadata(ctx context.Context, modelID string) (ai.Model, bool) {
	listed, err := p.Models(ctx)
	if err != nil {
		return ai.Model{}, false
	}
	return providercatalog.MatchDiscoveredModel(listed, modelID)
}
