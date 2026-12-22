package core

import (
	"context"
	"errors"
	"time"

	"github.com/diasYuri/opera/internal/adapters/context/filesystem"
	providercatalog "github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/component"
	"github.com/diasYuri/y/pkg/providers"
	yruntime "github.com/diasYuri/y/pkg/runtime"
)

const modelDiscoveryTimeout = 2 * time.Second

func unwrapProvider(provider providers.Provider) providers.Provider {
	for provider != nil {
		unwrapper, ok := provider.(interface{ Unwrap() providers.Provider })
		if !ok {
			break
		}
		next := unwrapper.Unwrap()
		if next == nil || next == provider {
			break
		}
		provider = next
	}
	return provider
}

func resolveModelInfo(ctx context.Context, catalog *providercatalog.Catalog, provider providers.Provider, providerID, modelID string) ai.Model {
	model := catalog.KnownModel(providerID, modelID)
	if model.ContextWindow <= 0 && provider != nil && modelID != "" {
		if discoverer, ok := unwrapProvider(provider).(providercatalog.ModelMetadataDiscoverer); ok {
			discoverCtx, cancel := context.WithTimeout(ctx, modelDiscoveryTimeout)
			defer cancel()
			if discovered, found := discoverer.DiscoverModelMetadata(discoverCtx, modelID); found {
				model = discovered
			}
		}
	}
	if model.ID == "" && modelID != "" {
		model.ID = modelID
	}
	if model.Provider == "" && providerID != "" {
		model.Provider = ai.ProviderID(providerID)
	}
	return model
}

func applicationDefinition(keys compositionKeys) component.Definition {
	return componentDefinition("application", "execute", []component.ServiceRef{component.Reference(keys.service)}, []component.ServiceRef{component.Reference(keys.settings), component.Reference(keys.state), component.Reference(keys.runner), component.Reference(yruntime.ProviderKey), component.Reference(keys.extensions)}, func(ctx context.Context, scope *component.Scope) error {
		settings, err := component.Require(scope, keys.settings)
		if err != nil {
			return err
		}
		cfg, opts := settings.cfg, settings.opts
		state, err := component.Require(scope, keys.state)
		if err != nil {
			return err
		}
		runner, err := component.Require(scope, keys.runner)
		if err != nil {
			return err
		}
		provider, err := component.Require(scope, yruntime.ProviderKey)
		if err != nil {
			return err
		}
		extensions, err := component.Require(scope, keys.extensions)
		if err != nil {
			return err
		}
		visionProvider, ok := provider.(providers.Provider)
		if !ok || visionProvider == nil {
			return errors.New("configured provider does not implement providers.Provider")
		}
		service := state.service
		service.Runner = runner
		service.WaitForContext = opts.Profile == ProfileHeadless
		service.ContextBudget = min(service.MaxTokens*2, cfg.Int("limits.attachment_bytes"), 256*1024)
		service.LoadContext = contextfiles.Load
		service.AuditInventory = contextfiles.AuditInventory
		service.UntrackedInventory = contextfiles.UntrackedInventory
		service.InvestigationInventory = contextfiles.InvestigationInventory
		service.InvestigationGit = contextfiles.InvestigationGit
		service.InvestigationExclusion = contextfiles.InvestigationExclusion
		service.AuditRead = contextfiles.AuditRead
		service.LoadImages = func(ctx context.Context, paths []string) ([]ai.ContentBlock, error) {
			images, err := contextfiles.Images(ctx, cfg.Paths.Workspace, paths, visionProvider.Capabilities(cfg.String("model")).Vision, min(cfg.Int("limits.context_tokens")*2, cfg.Int("limits.attachment_bytes"), 256*1024))
			if err == nil && len(images) != len(paths) {
				return nil, errors.New("each /image path must reference a supported image")
			}
			return images, err
		}
		service.ToolGenerationSource = extensions.ToolGeneration
		service.WorkToolGenerationSource = extensions.WorkToolGeneration
		service.LegacyToolGenerationSource = extensions.LegacyToolGeneration
		service.WithoutContextGenerationSource = extensions.WithoutContextGeneration
		service.PreDelegationGenerationSource = extensions.PreDelegationGeneration
		service.PreTakeoverGenerationSource = extensions.PreTakeoverGeneration
		service.PreContextReadGenerationSource = extensions.PreContextReadGeneration
		service.PreOptionalPlanGenerationSource = extensions.PreOptionalPlanGeneration
		service.PreRetryGenerationSource = extensions.PreRetryGeneration
		service.PreCloseGenerationSource = extensions.PreCloseGeneration
		service.PreGitReadGenerationSource = extensions.PreGitReadGeneration
		service.PreAlternativeGroupGenerationSource = extensions.PreAlternativeGroupGeneration
		service.PreAlternativeGroupWorkGenerationSource = extensions.PreAlternativeGroupWorkGeneration
		service.PreSubagentSchemasGenerationSource = extensions.PreSubagentSchemasGeneration
		service.PreWorkCriteriaGenerationSource = extensions.PreWorkCriteriaGeneration
		if !opts.Management {
			service.ModelInfo = resolveModelInfo(ctx, opts.ProviderCatalog, visionProvider, cfg.String("provider"), cfg.String("model"))
			service.Summarizer = summaryProvider{provider: visionProvider, credential: opts.Credential, timeout: cfg.String("limits.process_timeout")}
		}
		if err := scope.Track(service.Close); err != nil {
			return errors.Join(err, service.Close(context.WithoutCancel(ctx)))
		}
		return component.Provide(scope, keys.service, service)
	})
}
