package openai_compatible

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	provideradapters "github.com/diasYuri/opera/internal/adapters/providers"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/openai"
)

// compatibleProvider gives a named OpenAI-compatible endpoint its own provider
// identity and discovers model IDs from that endpoint on explicit catalog
// requests. Streaming and lifecycle remain owned by the published Y adapter.
type compatibleProvider struct {
	providers.Provider
	id         string
	baseURL    string
	httpClient *http.Client
	lookup     func(context.Context, string) (string, error)
}

func (p compatibleProvider) ID() string { return p.id }

func (p compatibleProvider) Models(ctx context.Context) ([]ai.Model, error) {
	if p.lookup == nil {
		return nil, fmt.Errorf("provider %q requires an API credential to list models", p.id)
	}
	key, err := p.lookup(ctx, p.id)
	if err != nil {
		return nil, fmt.Errorf("resolve %s credential for model discovery: %w", p.id, err)
	}
	if key == "" {
		return nil, fmt.Errorf("provider %q requires an API credential to list models", p.id)
	}
	url := strings.TrimRight(p.baseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build %s model discovery request: %w", p.id, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	client := p.httpClient
	if client == nil {
		client = provideradapters.WithErrorDiagnosticsClient(nil)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list %s models: %w", p.id, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var failure struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&failure)
		if failure.Error.Message != "" {
			return nil, fmt.Errorf("list %s models: %s", p.id, provideradapters.SanitizeProviderErrorDetail(failure.Error.Message))
		}
		return nil, fmt.Errorf("list %s models: provider returned HTTP %d", p.id, resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID                  string `json:"id"`
			ContextLength       int64  `json:"context_length"`
			ContextWindow       int64  `json:"context_window"`
			MaxContextLength    int64  `json:"max_context_length"`
			MaxCompletionTokens int64  `json:"max_completion_tokens"`
			MaxOutputTokens     int64  `json:"max_output_tokens"`
			TopProvider         *struct {
				ContextLength       int64 `json:"context_length"`
				MaxCompletionTokens int64 `json:"max_completion_tokens"`
			} `json:"top_provider"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode %s model list: %w", p.id, err)
	}
	if body.Data == nil {
		return nil, fmt.Errorf("decode %s model list: response has no data array", p.id)
	}
	models := make([]ai.Model, 0, len(body.Data))
	for _, item := range body.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" || len(id) > 256 || strings.ContainsAny(id, "\x00\r\n\x1b") {
			continue
		}
		ctxWindow := firstPositiveInt64(item.ContextWindow, item.ContextLength, item.MaxContextLength)
		maxOut := firstPositiveInt64(item.MaxCompletionTokens, item.MaxOutputTokens)
		if item.TopProvider != nil {
			if ctxWindow <= 0 {
				ctxWindow = item.TopProvider.ContextLength
			}
			if maxOut <= 0 {
				maxOut = item.TopProvider.MaxCompletionTokens
			}
		}
		if ctxWindow <= 0 || maxOut <= 0 {
			if known := providercatalog.LookupKnownModel(p.id, id); known.ContextWindow > 0 {
				if ctxWindow <= 0 {
					ctxWindow = known.ContextWindow
				}
				if maxOut <= 0 {
					maxOut = known.MaxTokens
				}
			}
		}
		models = append(models, ai.Model{
			ID:            id,
			API:           "openai-completions",
			Provider:      ai.ProviderID(p.id),
			BaseURL:       p.baseURL,
			Input:         []ai.InputKind{ai.InputText},
			ContextWindow: ctxWindow,
			MaxTokens:     maxOut,
		})
	}
	return models, nil
}

func (p compatibleProvider) DiscoverModelMetadata(ctx context.Context, modelID string) (ai.Model, bool) {
	listed, err := p.Models(ctx)
	if err != nil {
		return ai.Model{}, false
	}
	return providercatalog.MatchDiscoveredModel(listed, modelID)
}

func firstPositiveInt64(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// NamedEntry creates a vendor-specific catalog entry backed by Y's public
// OpenAI-compatible adapter, with explicit credential lookup for model listing.
func NamedEntry(id, name, endpoint string, login *providercatalog.LoginDescriptor) providercatalog.Entry {
	return providercatalog.Entry{ID: id, Name: name, Description: "OpenAI-compatible Chat Completions API", Login: login, Factory: func(_ context.Context, cfg config.Resolved, lookup func(context.Context, string) (string, error)) (providers.Provider, error) {
		baseURL := cfg.String("base_url")
		if baseURL == "" {
			baseURL = endpoint
		}
		client := provideradapters.WithErrorDiagnosticsClient(nil)
		provider := openai.NewCompatible(baseURL, openai.WithEnvLookup(func(string) string { return "" }), openai.WithHTTPClient(client))
		return compatibleProvider{Provider: provider, id: id, baseURL: baseURL, httpClient: client, lookup: lookup}, nil
	}}
}
