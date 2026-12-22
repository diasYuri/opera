package core

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/diasYuri/opera/internal/modules/execution"
	operaext "github.com/diasYuri/opera/internal/modules/extensions"
	"github.com/diasYuri/y/pkg/component"
	"github.com/diasYuri/y/pkg/policy"
	yruntime "github.com/diasYuri/y/pkg/runtime"
	"github.com/diasYuri/y/pkg/tools"
)

func toolsDefinition(keys compositionKeys, packs []ToolPack) component.Definition {
	return componentDefinition("tools", "tool-registry", []component.ServiceRef{component.Reference(yruntime.ToolRegistryKey), component.Reference(keys.extensions)}, []component.ServiceRef{component.Reference(keys.settings), component.Reference(keys.state)}, func(ctx context.Context, scope *component.Scope) error {
		settings, err := component.Require(scope, keys.settings)
		if err != nil {
			return err
		}
		state, err := component.Require(scope, keys.state)
		if err != nil {
			return err
		}
		cfg, opts := settings.cfg, settings.opts
		service := state.service
		records, guard := service.Records, service.Guard
		audit := policy.AuditSinkFunc(func(ctx context.Context, event policy.AuditEvent) error {
			return records.Put(ctx, "decisions", event.EventID, event)
		})
		engine := execution.ContextReadPolicy(execution.Policy(cfg.String("policy"), audit), audit)
		timeout, err := time.ParseDuration(cfg.String("limits.process_timeout"))
		if err != nil {
			return err
		}
		registry := tools.NewRegistry(tools.WithPolicy(engine))
		if err := scope.Track(registry.Close); err != nil {
			return err
		}
		if err := registry.AddExecutionMiddleware(execution.OutputLimit(cfg.Int("limits.output_bytes"), func(ctx context.Context, req tools.ToolRequest, response tools.ToolResponse) error {
			return records.Put(context.WithoutCancel(ctx), "tool-output", req.RunID+":"+req.ID, struct {
				RunID, ToolCallID, Tool string
				Response                tools.ToolResponse
			}{req.RunID, req.ID, req.Name, response})
		})); err != nil {
			return err
		}
		if err := registry.AddExecutionMiddleware(execution.ToolTimeout(timeout, service.QuestionBroker)); err != nil {
			return err
		}
		if err := registry.AddExecutionMiddleware(guard.Middleware); err != nil {
			return err
		}
		limits := tools.ToolLimits{MaxOutputBytes: int64(cfg.Int("limits.output_bytes"))}
		searchProvider, err := settings.search.create(cfg, opts)
		if err != nil {
			return err
		}
		if err := installToolPacks(ctx, registry, ToolPackContext{Config: cfg, Policy: engine, Limits: limits, Guard: guard, Questions: service.QuestionBroker, Skills: state.skills, Work: service.Work, Service: service, Search: searchProvider}, packs); err != nil {
			return err
		}
		extensions, err := operaext.NewWithSafePoint(ctx, cfg, registry, opts.Secret, opts.Offline, service.AtReconfigurationPoint)
		if err != nil {
			return err
		}
		extensions.PreDelegationView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			if err != nil || metadata.ToolGeneration != generation {
				return false
			}
			guard.SetLegacyContextRead(run, true)
			return true
		}
		extensions.PreTakeoverView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.ToolGeneration == generation
		}
		extensions.PreOptionalPlanView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.ToolGeneration == generation
		}
		extensions.PreRetryView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.ToolGeneration == generation
		}
		extensions.PreCloseView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.ToolGeneration == generation
		}
		extensions.PreGitReadView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.ToolGeneration == generation
		}
		extensions.PreSubagentSchemasView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.ToolGeneration == generation
		}
		extensions.PreAlternativeGroupView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.ToolGeneration == generation
		}
		extensions.PreWorkCriteriaView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.WorkContract != "" && metadata.ToolGeneration == generation
		}
		extensions.WorkContractView = func(ctx context.Context, run, generation string) bool {
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.WorkContract != "" && metadata.ToolGeneration == generation
		}
		extensions.IsChildRun = func(ctx context.Context, run string) bool {
			if run == "" {
				return false
			}
			metadata, err := service.Metadata(ctx, run)
			return err == nil && metadata.ParentID != ""
		}
		if service.SessionMemory != nil && slices.ContainsFunc(packs, func(pack ToolPack) bool { return pack.ID == "session-context" }) {
			var preContextReadGen string
			extensions.LegacyContextView = func(ctx context.Context, run, generation string) bool {
				metadata, err := service.Metadata(ctx, run)
				if err != nil || metadata.ToolGeneration != generation {
					return false
				}
				if preContextReadGen != "" && generation == preContextReadGen {
					guard.SetLegacyContextRead(run, true)
				}
				return true
			}
			preContextReadGen = extensions.PreContextReadGeneration()
			if opts.ResumeID != "" && preContextReadGen != "" {
				if metadata, metaErr := service.Metadata(ctx, opts.ResumeID); metaErr == nil && metadata.ToolGeneration == preContextReadGen {
					guard.SetLegacyContextRead(opts.ResumeID, true)
				}
			}
		}
		if err := scope.Track(extensions.Close); err != nil {
			return errors.Join(err, extensions.Close(context.WithoutCancel(ctx)))
		}
		if err := component.Provide(scope, keys.extensions, extensions); err != nil {
			return err
		}
		return component.Provide(scope, yruntime.ToolRegistryKey, registry)
	})
}
