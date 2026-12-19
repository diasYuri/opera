package core

import (
	"context"
	"errors"
	"os"

	"github.com/diasYuri/opera/internal/adapters/approvals/filesystem"
	"github.com/diasYuri/opera/internal/adapters/context/filesystem"
	"github.com/diasYuri/opera/internal/adapters/skills/filesystem"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/opera/internal/modules/workspace"
	"github.com/diasYuri/y/pkg/component"
)

// executionState owns the product state needed while wiring tools and the
// runner. Only application publishes the assembled execution service.
type executionState struct {
	service *execution.Service
	skills  *skills.Manager
	paths   *contextPathState
}

func executionStateDefinition(keys compositionKeys) component.Definition {
	return componentDefinition("execution-state", "execution-state",
		[]component.ServiceRef{component.Reference(keys.state)},
		[]component.ServiceRef{component.Reference(keys.settings), component.Reference(keys.store), component.Reference(keys.records)},
		func(ctx context.Context, scope *component.Scope) error {
			service, settings, err := baseExecutionService(keys, scope)
			if err != nil {
				return err
			}
			cfg := settings.cfg
			if !settings.opts.Management {
				if service.SessionMemory == nil {
					return errors.New("execution records must support compare-and-swap for session context")
				}
				if service.ContextArchive != nil {
					cache, err := contextfiles.NewSegmentCache(cfg.Paths.Data)
					if err != nil {
						return err
					}
					service.ContextArchive.Cache = cache
					service.ContextArchive.ReadOnly = false
					service.ContextArchive.MaxCacheBytes = execution.DefaultContextCacheMaxBytes
					// Clean orphan temp/cache files on startup without failing activation.
					_, _, _ = service.ContextArchive.PruneCache(ctx, service.ContextArchive.MaxCacheBytes)
					// Register cache pruning BEFORE Backstage so LIFO teardown drains
					// Backstage first and prunes cache while durable storage is still open.
					archive := service.ContextArchive
					if err := scope.Track(func(closeCtx context.Context) error {
						_, _, _ = archive.PruneCache(closeCtx, archive.MaxCacheBytes)
						return nil
					}); err != nil {
						return err
					}
				}
				backstage := execution.NewBackstage()
				if err := scope.Track(backstage.Close); err != nil {
					return errors.Join(err, backstage.Close(context.WithoutCancel(ctx)))
				}
				service.Backstage = backstage
			}
			paths := newContextPathState(settings.opts.ContextPaths)
			home, _ := os.UserHomeDir()
			skillManager := skills.NewManager(cfg.Paths.Workspace, home)
			service.ContextPathSource = paths
			service.Skills = skillManager
			service.Guard = &execution.Guard{ReadApprovalFile: approvalfiles.Read, Workspace: cfg.Paths.Workspace, Mode: cfg.String("policy"), Queue: workspace.NewQueue()}
			service.Guard.Work = service.Work
			service.QuestionBroker = execution.NewQuestionBroker()
			return component.Provide(scope, keys.state, &executionState{service: service, skills: skillManager, paths: paths})
		})
}

func baseExecutionService(keys compositionKeys, scope *component.Scope) (*execution.Service, startupSettings, error) {
	settings, err := component.Require(scope, keys.settings)
	if err != nil {
		return nil, settings, err
	}
	store, err := component.Require(scope, keys.store)
	if err != nil {
		return nil, settings, err
	}
	records, err := component.Require(scope, keys.records)
	if err != nil {
		return nil, settings, err
	}
	cfg := settings.cfg
	service := &execution.Service{
		ReadApprovalFile: approvalfiles.Read, ResponseFormat: settings.opts.ResponseFormat,
		Store: store, Records: records, Workspace: cfg.Paths.Workspace, MaxTokens: cfg.Int("limits.context_tokens"),
		ContextLimitDefault: cfg.Values["limits.context_tokens"].Source == "default",
		Provider:            cfg.String("provider"), Model: cfg.String("model"), Mode: cfg.String("policy"),
	}
	if store, ok := records.(summarizer.Store); ok && !settings.opts.Management {
		service.SessionMemory = &summarizer.Memory{Store: store, File: contextfiles.SessionContext{Data: cfg.Paths.Data, Workspace: cfg.Paths.Workspace}}
	}
	if archiveStore, ok := records.(execution.ContextArchiveStore); ok {
		// Passive read-only default preserves offline inspection without writing
		// cache files or starting Backstage workers.
		service.ContextArchive = &execution.ContextArchive{
			Store:         archiveStore,
			Records:       records,
			ReadOnly:      true,
			MaxCacheBytes: execution.DefaultContextCacheMaxBytes,
		}
	}
	service.Work = execution.NewWork(records, cfg.Int("agents.max_concurrent"), cfg.Int("agents.max_depth"))
	service.Work.MaxBudget = int64(cfg.Int("limits.worker_tokens")) // 0 means unlimited.
	service.Work.Service = service
	if service.Guard != nil {
		service.Guard.Work = service.Work
	}
	return service, settings, nil
}
