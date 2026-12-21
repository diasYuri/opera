package anthropic

import (
	"context"

	provideradapters "github.com/diasYuri/opera/internal/adapters/providers"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	yanthropic "github.com/diasYuri/y/pkg/providers/anthropic"
	"github.com/diasYuri/y/pkg/search"
)

func Entry() providercatalog.Entry {
	login := &providercatalog.LoginDescriptor{ID: "anthropic", Name: "Anthropic", Description: "Claude account or Anthropic API key", Methods: []providercatalog.LoginMethod{
		{ID: "claude", Name: "Sign in with Claude", Description: "Claude Pro/Max OAuth", Kind: "anthropic-oauth", ProviderID: "anthropic", Authenticator: authenticator{}},
		{ID: "api-key", Name: "Anthropic API key", Description: "Use an Anthropic API key", Kind: "api-key", ProviderID: "anthropic"},
	}}
	return providercatalog.Entry{ID: "anthropic", Name: "Anthropic API", Description: "Requires Anthropic credentials", Login: login, KnownModels: func() []ai.Model {
		return providercatalog.EnrichKnownModels("anthropic", yanthropic.CuratedModels())
	}, EnvironmentCredential: EnvironmentCredential, SearchName: "Anthropic · Claude", SearchDescription: "Hosted web search using the selected Claude model and account", SearchAvailable: func(cfg config.Resolved) bool { return cfg.String("base_url") == "" }, SearchFactory: func(cfg config.Resolved, lookup func(context.Context, string) (string, error)) search.Provider {
		return NewSearchProvider(cfg.String("model"), lookup)
	}, Factory: func(_ context.Context, cfg config.Resolved, lookup func(context.Context, string) (string, error)) (providers.Provider, error) {
		baseURL := cfg.String("base_url")
		opts := []yanthropic.Option{yanthropic.WithEnvLookup(func(string) string { return "" }), yanthropic.WithHTTPClient(provideradapters.WithErrorDiagnosticsClient(nil))}
		if baseURL != "" {
			opts = append(opts, yanthropic.WithBaseURL(baseURL))
		}
		return anthropicProvider{Provider: yanthropic.New(opts...), baseURL: baseURL, lookup: lookup}, nil
	}}
}

type anthropicProvider struct {
	providers.Provider
	baseURL string
	lookup  func(context.Context, string) (string, error)
}

func (p anthropicProvider) Models(ctx context.Context) ([]ai.Model, error) {
	if p.lookup != nil {
		if key, err := p.lookup(ctx, "anthropic"); err == nil && key != "" {
			opts := []yanthropic.Option{
				yanthropic.WithAPIKey(key),
				yanthropic.WithEnvLookup(func(string) string { return "" }),
				yanthropic.WithHTTPClient(provideradapters.WithErrorDiagnosticsClient(nil)),
			}
			if p.baseURL != "" {
				opts = append(opts, yanthropic.WithBaseURL(p.baseURL))
			}
			live := yanthropic.New(opts...)
			defer func() { _ = live.Close() }()
			if models, err := live.Models(ctx); err == nil && len(models) > 0 {
				return models, nil
			}
		}
	}
	return p.Provider.Models(ctx)
}

func (p anthropicProvider) DiscoverModelMetadata(ctx context.Context, modelID string) (ai.Model, bool) {
	listed, err := p.Models(ctx)
	if err != nil {
		return ai.Model{}, false
	}
	return providercatalog.MatchDiscoveredModel(listed, modelID)
}
