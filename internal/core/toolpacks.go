package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/diasYuri/opera/internal/adapters/skills/filesystem"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/search"
	"github.com/diasYuri/y/pkg/tools"
)

// ToolPackContext contains only the services needed while registering a pack.
type ToolPackContext struct {
	Config    config.Resolved
	Policy    policy.Engine
	Limits    tools.ToolLimits
	Guard     *execution.Guard
	Questions *execution.QuestionBroker
	Skills    *skills.Manager
	Work      *execution.Work
	Service   *execution.Service
	Search    search.Provider
}

// ToolPack is an explicitly selected group of related tools.
type ToolPack struct {
	ID       string
	Register func(context.Context, *tools.Registry, ToolPackContext) error
}

func defaultToolPacks() []ToolPack {
	return []ToolPack{
		{ID: "filesystem", Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error {
			return tools.RegisterFilesystem(r, tools.FilesystemOptions{WorkspaceRoot: c.Config.Paths.Workspace, Policy: c.Policy, Limits: c.Limits})
		}},
		{ID: "shell", Register: registerBash},
		{ID: "git", Register: registerGitRead},
		{ID: "code-search", Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error {
			return tools.RegisterCodeSearch(r, tools.CodeSearchOptions{WorkspaceRoot: c.Config.Paths.Workspace, Policy: c.Policy, Limits: c.Limits})
		}},
		{ID: "lsp", Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error {
			return tools.RegisterLSP(r, tools.LSPOptions{WorkspaceRoot: c.Config.Paths.Workspace, Policy: c.Policy, Limits: c.Limits})
		}},
		{ID: "skills", Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error { return c.Skills.Register(r) }},
		{ID: "session-context", Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error {
			if c.Service == nil {
				return nil
			}
			if err := c.Service.RegisterContextTools(r); err != nil {
				return err
			}
			if c.Service.SessionMemory == nil {
				return nil
			}
			return c.Service.RegisterContextReadTool(r, execution.WithContextReadMaxBytes(int(c.Limits.MaxOutputBytes)))
		}},
		{ID: "work", Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error { return c.Work.Register(r) }},
		{ID: "user-question", Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error { return c.Questions.Register(r) }},
		{ID: "web-search", Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error {
			if c.Search == nil {
				return nil
			}
			_, err := tools.RegisterWebSearchProvider(r, c.Search)
			return err
		}},
	}
}

type gitReadToolNameKey struct{}

func registerGitRead(ctx context.Context, registry *tools.Registry, c ToolPackContext) error {
	gitRegistry := tools.NewRegistry()
	policy := c.Policy
	if policy != nil {
		policy = tools.PolicyFunc(func(ctx context.Context, request tools.PolicyRequest) (tools.PolicyDecision, error) {
			if request.ToolName == "git" && request.Capability == string(tools.CapabilityGitRead) && !request.Sensitive {
				if toolName, ok := ctx.Value(gitReadToolNameKey{}).(string); ok && execution.IsGitReadTool(toolName) {
					request.ToolName = toolName
				}
			}
			return c.Policy.Decide(ctx, request)
		})
	}
	if err := tools.RegisterGit(gitRegistry, tools.GitOptions{WorkspaceRoot: c.Config.Paths.Workspace, Policy: policy, Limits: c.Limits}); err != nil {
		return errors.Join(err, gitRegistry.Close(context.WithoutCancel(ctx)))
	}
	type gitEntry struct {
		descriptor tools.ToolDescriptor
		handler    tools.ToolHandler
	}
	names := execution.GitReadToolNames()
	entries := make([]gitEntry, 0, len(names))
	for _, name := range names {
		descriptor, handler, ok := gitRegistry.Get(name)
		if !ok {
			return errors.Join(fmt.Errorf("git tool registration omitted %s", name), gitRegistry.Close(context.WithoutCancel(ctx)))
		}
		toolName := name
		inner := handler
		wrapped := tools.ToolHandlerFunc(func(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
			return inner.Handle(context.WithValue(ctx, gitReadToolNameKey{}, toolName), req)
		})
		entries = append(entries, gitEntry{descriptor: descriptor, handler: wrapped})
	}
	if err := registry.AddCloser(gitRegistry.Close); err != nil {
		return errors.Join(err, gitRegistry.Close(context.WithoutCancel(ctx)))
	}
	for _, entry := range entries {
		if err := registry.Add(entry.descriptor, entry.handler); err != nil {
			return err
		}
	}
	return nil
}

func registerBash(ctx context.Context, registry *tools.Registry, c ToolPackContext) error {
	shellRegistry := tools.NewRegistry()
	policy := c.Policy
	if policy != nil {
		policy = tools.PolicyFunc(func(ctx context.Context, request tools.PolicyRequest) (tools.PolicyDecision, error) {
			if request.ToolName == "run_command" {
				request.ToolName = "bash"
			}
			return c.Policy.Decide(ctx, request)
		})
	}
	if err := tools.RegisterShell(shellRegistry, tools.ShellOptions{WorkspaceRoot: c.Config.Paths.Workspace, Policy: policy, Limits: c.Limits}); err != nil {
		return errors.Join(err, shellRegistry.Close(context.WithoutCancel(ctx)))
	}
	descriptor, handler, ok := shellRegistry.Get("run_command")
	if !ok {
		return errors.Join(errors.New("shell tool registration omitted run_command"), shellRegistry.Close(context.WithoutCancel(ctx)))
	}
	if err := registry.AddCloser(shellRegistry.Close); err != nil {
		return errors.Join(err, shellRegistry.Close(context.WithoutCancel(ctx)))
	}
	descriptor.Name = "bash"
	return registry.Add(descriptor, handler)
}

func selectToolPacks(custom []ToolPack, disabled []string) ([]ToolPack, error) {
	all := append(defaultToolPacks(), custom...)
	selected := make(map[string]ToolPack, len(all))
	for _, pack := range all {
		if pack.ID == "" || pack.Register == nil {
			return nil, errors.New("tool pack requires ID and registration function")
		}
		if _, exists := selected[pack.ID]; exists {
			return nil, fmt.Errorf("duplicate tool pack %q", pack.ID)
		}
		selected[pack.ID] = pack
	}
	for _, id := range disabled {
		if _, ok := selected[id]; !ok {
			return nil, fmt.Errorf("tool pack %q is not registered", id)
		}
		delete(selected, id)
	}
	packs := make([]ToolPack, 0, len(selected))
	for _, pack := range all {
		if _, ok := selected[pack.ID]; ok {
			packs = append(packs, pack)
		}
	}
	return packs, nil
}

func installToolPacks(ctx context.Context, registry *tools.Registry, inputs ToolPackContext, packs []ToolPack) error {
	for _, pack := range packs {
		if err := pack.Register(ctx, registry, inputs); err != nil {
			return fmt.Errorf("register tool pack %q: %w", pack.ID, err)
		}
	}
	return nil
}
