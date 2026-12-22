package core

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/diasYuri/opera/internal/adapters/context/filesystem"
	provideradapter "github.com/diasYuri/opera/internal/adapters/providers"
	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/component"
	"github.com/diasYuri/y/pkg/providers"
	yruntime "github.com/diasYuri/y/pkg/runtime"
)

func runnerDefinition(keys compositionKeys) component.Definition {
	return componentDefinition("runner", "durable-runner", []component.ServiceRef{component.Reference(keys.runner)}, []component.ServiceRef{component.Reference(keys.settings), component.Reference(yruntime.ProviderKey), component.Reference(yruntime.ToolRegistryKey), component.Reference(keys.store), component.Reference(keys.state), component.Reference(keys.extensions)}, func(ctx context.Context, scope *component.Scope) error {
		settings, err := component.Require(scope, keys.settings)
		if err != nil {
			return err
		}
		cfg, opts := settings.cfg, settings.opts
		state, err := component.Require(scope, keys.state)
		if err != nil {
			return err
		}
		contextPaths, guard, work := state.paths, state.service.Guard, state.service.Work
		provider, err := component.Require(scope, yruntime.ProviderKey)
		if err != nil {
			return err
		}
		providerAdapter, ok := provider.(providers.Provider)
		if !ok || providerAdapter == nil {
			return errors.New("configured provider does not implement providers.Provider")
		}
		registry, err := component.Require(scope, yruntime.ToolRegistryKey)
		if err != nil {
			return err
		}
		store, err := component.Require(scope, keys.store)
		if err != nil {
			return err
		}
		extensions, err := component.Require(scope, keys.extensions)
		if err != nil {
			return err
		}
		timeout, err := time.ParseDuration(cfg.String("limits.process_timeout"))
		if err != nil {
			return err
		}
		idleTimeout, err := time.ParseDuration(cfg.String("limits.stream_idle_timeout"))
		if err != nil {
			return err
		}
		state.service.SummaryTimeout = timeout
		beforeRequestOption := func(a *agent.Agent) {
			agent.WithBeforeRequest(func(ctx context.Context, request *providers.StreamRequest) (*agent.HookedResponse, error) {
				if request.Options.ResponseFormat != nil {
					if err := providers.ValidateStructuredOutputRequest(*request, providerAdapter.ID(), providerAdapter.Capabilities(request.Model.ID)); err != nil {
						return nil, err
					}
				}
				if opts.Thinking != "" && opts.Thinking != "off" && !providerAdapter.Capabilities(request.Model.ID).Reasoning {
					return nil, errors.New("thinking is unsupported by the selected model")
				}
				if guard != nil {
					request.Context.Tools = guard.FilterToolsContext(ctx, request.Options.RunID, request.Context.Tools)
				}
				durableLen := -1
				if a != nil {
					// Deadlock-free per contract-01.md: Y releases a.mu before invoking BeforeRequest.
					durableLen = len(a.Snapshot().Transcript)
					ctx = execution.WithDurableTranscriptLen(ctx, durableLen)
				}
				isChild := false
				if state.service != nil && request.Options.RunID != "" {
					if metadata, metaErr := state.service.Metadata(ctx, request.Options.RunID); metaErr == nil && metadata.ParentID != "" {
						isChild = true
					}
				}
				hydrateClassCtx := summarizer.ClassificationContext{IsChild: isChild}
				if state.service == nil || (state.service.ContextArchive == nil && state.service.SessionMemory == nil) {
					if durableLen >= 0 {
						hydrateClassCtx.DurableTranscript = durableLen
						hydrateClassCtx.DurableTranscriptSet = true
					}
				}
				vision := providerAdapter.Capabilities(request.Model.ID).Vision
				limit := min(cfg.Int("limits.context_tokens")*2, cfg.Int("limits.attachment_bytes"), 256*1024)
				paths := contextPaths.Current()
				// Include transient notices in the measured request, never in the shared projection.
				var notices []ai.Message
				for _, tool := range request.Context.Tools {
					if work != nil && tool.Name == "subagent_read" {
						notice := *request
						notice.Context.Messages = nil
						if err := work.DecorateBoardRequest(ctx, &notice); err != nil {
							return nil, err
						}
						notices = notice.Context.Messages
						break
					}
				}
				if len(notices) > 0 {
					ctx = execution.WithBoardNotices(ctx, notices)
				}
				if err := state.service.PrepareContext(ctx, request, func(ctx context.Context, messages []ai.Message) ([]ai.Message, error) {
					hydrated, err := hydrateRequestImages(ctx, cfg.Paths.Workspace, messages, paths, vision, limit, hydrateClassCtx)
					if err != nil {
						return nil, err
					}
					return append(hydrated[:len(hydrated):len(hydrated)], notices...), nil
				}); err != nil {
					return nil, err
				}
				return nil, nil
			})(a)
		}
		agentOptions := append(extensions.AgentOptions(),
			agent.WithMaxTurns(execution.UnlimitedMaxTurns),
			agent.WithMaxRetries(0),
			agent.WithStreamDefaults(providers.StreamOptions{
				Timeout: timeout, MaxTokens: 4096, Reasoning: ai.ThinkingLevel(opts.Thinking),
				ThinkingBudgets: defaultThinkingBudgets(), ResponseFormat: opts.ResponseFormat,
			}),
			beforeRequestOption,
			work.AgentOption(),
		)
		options := []agent.RunnerOption{
			agent.WithRunnerStateStore(store),
			agent.WithRunnerEventStore(store),
			agent.WithRunnerTranscriptStore(store),
			agent.WithRunnerOperationStore(store),
			agent.WithRunnerAgentOptions(agentOptions...),
		}
		if opts.Credential != nil && !opts.Management {
			options = append(options, agent.WithRunnerCredentialResolver(CredentialResolver{Lookup: opts.Credential}))
		}
		runner := agent.NewAgentRunner(provideradapter.WithStreamIdleTimeout(providerAdapter, idleTimeout), registry, options...)
		if err := scope.Track(runner.Close); err != nil {
			return errors.Join(err, runner.Close(context.WithoutCancel(ctx)))
		}
		return component.Provide(scope, keys.runner, runner)
	})
}

func hydrateRequestImages(ctx context.Context, workspace string, messages []ai.Message, paths []string, vision bool, limit int, classCtx summarizer.ClassificationContext) ([]ai.Message, error) {
	var references []string
	positions := make(map[string]int)
	canonicalImage := func(block ai.ContentBlock) string {
		path := contextdata.ImageReferencePath(block)
		if path == "" {
			return ""
		}
		if !filepath.IsAbs(path) {
			return filepath.Join(workspace, path)
		}
		return filepath.Clean(path)
	}
	isSynthetic := func(origin summarizer.MessageOrigin) bool {
		switch origin {
		case summarizer.OriginContextMode,
			summarizer.OriginLegacySummary,
			summarizer.OriginBoardNotice,
			summarizer.OriginHookResource,
			summarizer.OriginRuntimeSteer:
			return true
		default:
			return false
		}
	}
	for i, message := range messages {
		if message.Role != ai.RoleUser {
			continue
		}
		origin := summarizer.ClassifyMessage(i, message, classCtx)
		if isSynthetic(origin) {
			continue
		}
		for _, block := range message.Content {
			if path := canonicalImage(block); path != "" {
				if _, exists := positions[path]; !exists {
					positions[path] = len(references)
					references = append(references, path)
				}
			}
		}
	}

	attached, err := contextfiles.Images(ctx, workspace, references, vision, limit)
	if err != nil {
		return nil, err
	}
	if len(attached) != len(references) {
		return nil, errors.New("each /image path must reference a supported image")
	}
	images, err := contextfiles.Images(ctx, workspace, paths, vision, limit)
	if err != nil {
		return nil, err
	}
	if len(attached) == 0 && len(images) == 0 {
		return messages, nil
	}
	out := append([]ai.Message(nil), messages...)
	latestHuman := -1
	for i, message := range messages {
		if message.Role != ai.RoleUser {
			continue
		}
		origin := summarizer.ClassifyMessage(i, message, classCtx)
		if isSynthetic(origin) {
			continue
		}
		if summarizer.IsHumanVerifiableOrigin(origin) {
			latestHuman = i
		}
		if len(attached) == 0 {
			continue
		}
		blocks := make([]ai.ContentBlock, 0, len(message.Content))
		for _, block := range message.Content {
			if path := canonicalImage(block); path != "" {
				block = attached[positions[path]]
			}
			blocks = append(blocks, block)
		}
		out[i].Content = blocks
	}
	if latestHuman >= 0 && len(images) > 0 {
		out[latestHuman].Content = append(append([]ai.ContentBlock(nil), out[latestHuman].Content...), images...)
	}
	return out, nil
}

// ThinkingBudgets translates Opera's ordered levels to token budgets below
// the runner's 4096-token output limit.
func defaultThinkingBudgets() map[ai.ThinkingLevel]int64 {
	return map[ai.ThinkingLevel]int64{
		ai.ThinkingMinimal: 1024,
		ai.ThinkingLow:     1536,
		ai.ThinkingMedium:  2048,
		ai.ThinkingHigh:    2560,
		ai.ThinkingXHigh:   3072,
		ai.ThinkingMax:     3072,
	}
}
