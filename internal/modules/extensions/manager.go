package extensions

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	extensionhost "github.com/diasYuri/y/pkg/extensions"
	"github.com/diasYuri/y/pkg/extensions/mcp"
	memoryext "github.com/diasYuri/y/pkg/extensions/memory"
	"github.com/diasYuri/y/pkg/extensions/wasm"
	"github.com/diasYuri/y/pkg/memory/filesystem"
	"github.com/diasYuri/y/pkg/tools"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type SecretLookup func(context.Context, string) (string, error)

const optionalSubagentPlanSchemaField = `,"optional":{"type":"boolean","default":false}`

type historicalRuntimeTools struct {
	agent.ToolRegistry
	descriptors []tools.ToolDescriptor
}

func (r historicalRuntimeTools) List() []tools.ToolDescriptor {
	descriptors := slices.Clone(r.descriptors)
	for i := range descriptors {
		descriptors[i].InputSchema = append(json.RawMessage(nil), descriptors[i].InputSchema...)
		descriptors[i].Capabilities = slices.Clone(descriptors[i].Capabilities)
	}
	return descriptors
}

func preOptionalSubagentPlanDescriptors(descriptors []tools.ToolDescriptor) []tools.ToolDescriptor {
	historical := slices.Clone(descriptors)
	for i := range historical {
		if historical[i].Name == "subagent_plan" {
			schema := strings.Replace(string(historical[i].InputSchema), optionalSubagentPlanSchemaField, "", 1)
			historical[i].InputSchema = json.RawMessage(schema)
		}
	}
	return historical
}

func preSubagentSchemasDescriptors(descriptors []tools.ToolDescriptor) []tools.ToolDescriptor {
	historical, _ := execution.RestorePreSubagentSchemasDescriptors(descriptors)
	return historical
}

func withoutGitReadDescriptors(descriptors []tools.ToolDescriptor) []tools.ToolDescriptor {
	return slices.DeleteFunc(slices.Clone(descriptors), func(tool tools.ToolDescriptor) bool {
		return execution.IsGitReadTool(tool.Name)
	})
}

type Manager struct {
	safePoint               func(context.Context, string, func() error) error
	PreDelegationView       func(context.Context, string, string) bool
	PreTakeoverView         func(context.Context, string, string) bool
	PreOptionalPlanView     func(context.Context, string, string) bool
	PreRetryView            func(context.Context, string, string) bool
	PreCloseView            func(context.Context, string, string) bool
	PreGitReadView          func(context.Context, string, string) bool
	PreAlternativeGroupView func(context.Context, string, string) bool
	PreSubagentSchemasView  func(context.Context, string, string) bool
	PreWorkCriteriaView     func(context.Context, string, string) bool
	WorkContractView        func(context.Context, string, string) bool
	LegacyContextView       func(context.Context, string, string) bool
	IsChildRun              func(context.Context, string) bool
	Host                    *extensionhost.Host
	Registry                *tools.Registry
	WASM                    wasm.Manager
	Memory                  *memoryext.Extension
	Settings                Settings
	Config                  config.Resolved
	Secret                  SecretLookup
	DiscoveryError          string
	Offline                 bool
	mu                      sync.Mutex
	grants                  map[string]map[wasm.Capability]bool
}

func New(ctx context.Context, cfg config.Resolved, registry *tools.Registry, secret SecretLookup, offline bool) (*Manager, error) {
	return NewWithSafePoint(ctx, cfg, registry, secret, offline, nil)
}

func NewWithSafePoint(ctx context.Context, cfg config.Resolved, registry *tools.Registry, secret SecretLookup, offline bool, safePoint func(context.Context, string, func() error) error) (manager *Manager, err error) {
	settings, err := Load(cfg)
	if err != nil {
		return nil, err
	}
	m := &Manager{safePoint: safePoint, Host: extensionhost.NewHost(registry), Registry: registry, Settings: settings, Config: cfg, Secret: secret, Offline: offline}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			err = errors.Join(err, m.Close(cleanup))
		}
	}()
	m.grants = make(map[string]map[wasm.Capability]bool)
	for _, module := range settings.WASM {
		m.grants[module.ID] = make(map[wasm.Capability]bool)
		for _, grant := range module.Grants {
			m.grants[module.ID][wasm.Capability(grant)] = true
		}
	}
	wasmCfg := wasm.DefaultConfig()
	wasmCfg.ExtensionDirs = nil
	wasmCfg.HostVersion = "v1.4.0"
	wasmCfg.MaxLoadedModules = 16
	wasmCfg.DefaultTimeoutMS = uint32(m.timeout().Milliseconds())
	wasmCfg.AllowedCapabilities = []wasm.Capability{wasm.CapYTools, wasm.CapLogs}
	wasmCfg.Policy = wasm.PolicyFunc(func(_ context.Context, req wasm.CapabilityRequest) (wasm.Decision, error) {
		return m.allowCapability(req), nil
	})
	wasmCfg.Invoker = wasm.HostInvokerFunc(m.invokeReadTool)
	for _, module := range settings.WASM {
		wasmCfg.ExtensionDirs = append(wasmCfg.ExtensionDirs, filepath.Dir(module.Directory))
	}
	m.WASM = wasm.NewManager(wasmCfg)
	if err = m.WASM.Discover(ctx); err != nil {
		if !offline {
			return nil, err
		}
		m.DiscoveryError = "WASM discovery failed; inspect configured manifests"
		err = nil
	}
	if settings.Memory.Enabled && !offline {
		root := filepath.Join(cfg.Paths.Data, "memory", fmt.Sprintf("%x", sha256.Sum256([]byte(cfg.Paths.Workspace))))
		store, e := filesystem.NewFilesystemStore(root)
		if e != nil {
			return nil, e
		}
		mc := memoryext.DefaultConfig()
		mc.Enabled = true
		mc.Backend = "filesystem"
		mc.Directory = root
		mc.WorkspaceID = cfg.Paths.Workspace
		mc.MaxReadBytes = int64(min(cfg.Int("limits.output_bytes"), 65536))
		mc.MaxContextTokens = int64(min(cfg.Int("limits.context_tokens")/8, 1500))
		mc.AutoExtract = false
		mc.DedicatedTools = true
		mc.FailOpen = settings.Memory.FailOpen
		m.Memory, err = memoryext.NewWithContext(ctx, memoryext.WithConfig(mc), memoryext.WithStore(store))
		if err != nil {
			return nil, err
		}
		if err = m.Host.InstallContext(ctx, m.Memory); err != nil {
			return nil, err
		}
	}
	if !offline {
		servers := []mcp.ServerConfig{}
		for _, server := range settings.MCP {
			if !server.Enabled {
				continue
			}
			if server.Consent != ServerDigest(server) {
				return nil, fmt.Errorf("MCP %s configuration changed; approve enable again", server.Name)
			}
			converted, e := m.serverConfig(ctx, server)
			if e != nil {
				return nil, e
			}
			servers = append(servers, converted)
		}
		if len(servers) > 0 {
			start, cancel := context.WithTimeout(ctx, m.timeout())
			extension, e := mcp.New(start, mcp.Config{Servers: servers})
			cancel()
			if e != nil {
				return nil, e
			}
			if len(extension.Failures()) > 0 {
				_ = extension.Close(context.Background())
				return nil, errors.New("MCP connection failed; use mcp list/doctor and refresh with an available server")
			}
			if err = m.Host.InstallContext(ctx, extension); err != nil {
				_ = extension.Close(context.Background())
				return nil, err
			}
		}
		for _, module := range settings.WASM {
			if !module.Enabled {
				continue
			}
			digest, e := ModuleDigest(ctx, module)
			if e != nil {
				return nil, e
			}
			if module.Consent != digest {
				return nil, fmt.Errorf("WASM %s changed; approve load again", module.ID)
			}
			if !wasm.HostAvailable() {
				return nil, wasm.ErrHostUnavailable
			}
			if e := m.verifyModule(module); e != nil {
				return nil, e
			}
			definitions, e := wasm.ComponentDefinitions(m.WASM, m.Host, module.ID)
			if e != nil {
				return nil, e
			}
			if err = m.Host.AddDefinitions(ctx, definitions); err != nil {
				return nil, err
			}
			after, e := ModuleDigest(ctx, module)
			if e != nil || after != digest {
				return nil, errors.New("WASM changed while loading")
			}
		}
	} else {
		for _, server := range settings.MCP {
			if !server.Enabled || server.ToolCache == "" {
				continue
			}
			var descriptors []tools.ToolDescriptor
			if err = json.Unmarshal([]byte(server.ToolCache), &descriptors); err != nil {
				return nil, errors.New("invalid cached MCP descriptors")
			}
			for _, desc := range descriptors {
				if err = registry.Add(desc, tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
					return tools.ToolResponse{}, errors.New("offline inspection does not invoke MCP")
				})); err != nil {
					return nil, err
				}
			}
		}
	}
	if err = m.registerManagement(); err != nil {
		return nil, err
	}
	return m, nil
}
func (m *Manager) atSafePoint(ctx context.Context, exceptRun string, apply func() error) error {
	if m.safePoint == nil {
		return apply()
	}
	return m.safePoint(ctx, exceptRun, apply)
}

func (m *Manager) timeout() time.Duration {
	timeout, err := time.ParseDuration(m.Config.String("limits.process_timeout"))
	if err != nil {
		return 2 * time.Minute
	}
	return timeout
}
func (m *Manager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	var err error
	if m.Host != nil {
		err = m.Host.Close(ctx)
	}
	if m.WASM != nil {
		err = errors.Join(err, m.WASM.Close(ctx))
	}
	return err
}
func (m *Manager) serverConfig(ctx context.Context, server Server) (mcp.ServerConfig, error) {
	out := mcp.ServerConfig{Name: server.Name, Transport: mcp.Transport(server.Transport), Command: server.Command, Args: append([]string(nil), server.Args...), Endpoint: server.Endpoint}
	if server.Transport == "stdio" {
		out.Env = map[string]string{}
		for _, key := range []string{"PATH", "HOME", "USERPROFILE", "SYSTEMROOT", "WINDIR", "TEMP", "TMP", "TMPDIR", "LANG", "LC_ALL"} {
			if value, ok := os.LookupEnv(key); ok {
				out.Env[key] = value
			}
		}
		for key, reference := range server.EnvRefs {
			if m.Secret == nil {
				return out, errors.New("MCP credential resolver unavailable")
			}
			value, err := m.Secret(ctx, reference)
			if err != nil {
				return out, errors.New("MCP credential reference could not be resolved")
			}
			out.Env[key] = value
		}
	}
	if server.CredentialRef != "" {
		if m.Secret == nil {
			return out, errors.New("MCP credential resolver unavailable")
		}
		out.TokenSource = tokenSource{m.Secret, server.CredentialRef}
	}
	return out, nil
}

type tokenSource struct {
	lookup    SecretLookup
	reference string
}

func (t tokenSource) Resolve(ctx context.Context, _ string) (string, error) {
	value, err := t.lookup(ctx, t.reference)
	if err != nil {
		return "", errors.New("MCP credential reference could not be resolved")
	}
	return value, nil
}
func (m *Manager) digestLocked() string {
	active := Settings{Version: 1, Memory: m.Settings.Memory}
	for _, server := range m.Settings.MCP {
		if server.Enabled {
			active.MCP = append(active.MCP, server)
		}
	}
	for _, module := range m.Settings.WASM {
		if module.Enabled {
			active.WASM = append(active.WASM, module)
		}
	}
	raw, _ := json.Marshal(active)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (m *Manager) Digest() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.digestLocked()
}

func (m *Manager) ToolGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.toolGenerationLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) WorkToolGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.toolGenerationLocked(m.Registry.List())
}

func (m *Manager) PreWorkCriteriaGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preWorkCriteriaLocked(m.Registry.List())
}

func (m *Manager) preWorkCriteriaLocked(descriptors []tools.ToolDescriptor) string {
	historical, changed := execution.RestorePreWorkCriteriaDescriptors(descriptors)
	if !changed {
		return ""
	}
	return m.toolGenerationLocked(historical)
}

func withoutWorkContractTools(descriptors []tools.ToolDescriptor) []tools.ToolDescriptor {
	return slices.DeleteFunc(slices.Clone(descriptors), func(tool tools.ToolDescriptor) bool {
		return execution.IsWorkContractTool(tool.Name)
	})
}

// PreContextReadGeneration recognizes checkpoints created when session_context_note
// and delegation tools existed, before session_context_read was introduced.
func (m *Manager) PreContextReadGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preContextReadLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) PreTakeoverGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preTakeoverLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) PreCloseGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preCloseLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) PreOptionalPlanGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preOptionalPlanLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) PreRetryGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preRetryLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) PreGitReadGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preGitReadLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) PreSubagentSchemasGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preSubagentSchemasLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) PreAlternativeGroupGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preAlternativeGroupLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) PreAlternativeGroupWorkGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preAlternativeGroupLocked(m.Registry.List())
}

func (m *Manager) preAlternativeGroupLocked(descriptors []tools.ToolDescriptor) string {
	if m.PreAlternativeGroupView == nil {
		return ""
	}
	historical, changed := execution.RestorePreAlternativeGroupDescriptors(descriptors)
	if !changed {
		return ""
	}
	return m.toolGenerationLocked(historical)
}

func (m *Manager) preSubagentSchemasLocked(descriptors []tools.ToolDescriptor) string {
	if m.PreSubagentSchemasView == nil {
		return ""
	}
	historical, changed := execution.RestorePreSubagentSchemasDescriptors(descriptors)
	if !changed {
		return ""
	}
	return m.toolGenerationLocked(historical)
}

func (m *Manager) preGitReadLocked(descriptors []tools.ToolDescriptor) string {
	if m.PreGitReadView == nil {
		return ""
	}
	previous := withoutGitReadDescriptors(preSubagentSchemasDescriptors(descriptors))
	if len(previous) == len(descriptors) {
		return ""
	}
	return m.toolGenerationLocked(previous)
}

func (m *Manager) preTakeoverLocked(descriptors []tools.ToolDescriptor) string {
	if m.PreTakeoverView == nil || !slices.ContainsFunc(descriptors, func(tool tools.ToolDescriptor) bool {
		return tool.Name == "subagent_takeover" || tool.Name == "subagent_retry" || tool.Name == "subagent_close"
	}) {
		return ""
	}
	previous := slices.DeleteFunc(withoutGitReadDescriptors(preSubagentSchemasDescriptors(descriptors)), func(tool tools.ToolDescriptor) bool {
		return tool.Name == "subagent_takeover" || tool.Name == "subagent_retry" || tool.Name == "subagent_close"
	})
	return m.toolGenerationLocked(preOptionalSubagentPlanDescriptors(previous))
}

func (m *Manager) preCloseLocked(descriptors []tools.ToolDescriptor) string {
	if !slices.ContainsFunc(descriptors, func(tool tools.ToolDescriptor) bool { return tool.Name == "subagent_close" }) {
		return ""
	}
	previous := slices.DeleteFunc(withoutGitReadDescriptors(preSubagentSchemasDescriptors(descriptors)), func(tool tools.ToolDescriptor) bool {
		return tool.Name == "subagent_close"
	})
	return m.toolGenerationLocked(preOptionalSubagentPlanDescriptors(previous))
}

func (m *Manager) preOptionalPlanLocked(descriptors []tools.ToolDescriptor) string {
	if m.PreOptionalPlanView == nil || !slices.ContainsFunc(descriptors, func(tool tools.ToolDescriptor) bool { return tool.Name == "subagent_close" }) {
		return ""
	}
	base := withoutGitReadDescriptors(preSubagentSchemasDescriptors(descriptors))
	historical := m.toolGenerationLocked(preOptionalSubagentPlanDescriptors(base))
	if historical == m.toolGenerationLocked(base) {
		return ""
	}
	return historical
}

func (m *Manager) preRetryLocked(descriptors []tools.ToolDescriptor) string {
	if !slices.ContainsFunc(descriptors, func(tool tools.ToolDescriptor) bool {
		return tool.Name == "subagent_retry" || tool.Name == "subagent_close"
	}) {
		return ""
	}
	previous := slices.DeleteFunc(withoutGitReadDescriptors(preSubagentSchemasDescriptors(descriptors)), func(tool tools.ToolDescriptor) bool {
		return tool.Name == "subagent_retry" || tool.Name == "subagent_close"
	})
	return m.toolGenerationLocked(preOptionalSubagentPlanDescriptors(previous))
}

func (m *Manager) preContextReadLocked(descriptors []tools.ToolDescriptor) string {
	if m.LegacyContextView == nil || !slices.ContainsFunc(descriptors, func(tool tools.ToolDescriptor) bool {
		return tool.Name == execution.SessionContextReadToolName || tool.Name == "subagent_takeover" || tool.Name == "subagent_retry" || tool.Name == "subagent_close"
	}) {
		return ""
	}
	previous := slices.DeleteFunc(withoutGitReadDescriptors(preSubagentSchemasDescriptors(descriptors)), func(tool tools.ToolDescriptor) bool {
		return tool.Name == execution.SessionContextReadToolName || tool.Name == "subagent_takeover" || tool.Name == "subagent_retry" || tool.Name == "subagent_close"
	})
	return m.toolGenerationLocked(preOptionalSubagentPlanDescriptors(previous))
}

// PreDelegationGeneration retains every other descriptor and the extension digest.
func (m *Manager) PreDelegationGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preDelegationLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) preDelegationLocked(descriptors []tools.ToolDescriptor) string {
	if m.PreDelegationView == nil {
		return ""
	}
	hasDelegation := false
	previous := slices.DeleteFunc(withoutGitReadDescriptors(preSubagentSchemasDescriptors(descriptors)), func(tool tools.ToolDescriptor) bool {
		if execution.IsDelegationExtensionTool(tool.Name) {
			hasDelegation = true
			return true
		}
		return tool.Name == execution.SessionContextReadToolName
	})
	if !hasDelegation {
		return ""
	}
	return m.toolGenerationLocked(previous)
}

// LegacyToolGeneration recognizes checkpoints created before the session context
// tools and delegation extensions existed. All other descriptors and extension
// configuration remain pinned.
func (m *Manager) LegacyToolGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.legacyToolGenerationLocked(withoutWorkContractTools(m.Registry.List()))
}

// WithoutContextGeneration covers installations that omit only the session context pack.
func (m *Manager) WithoutContextGeneration() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.withoutContextLocked(withoutWorkContractTools(m.Registry.List()))
}

func (m *Manager) withoutContextLocked(descriptors []tools.ToolDescriptor) string {
	return m.withoutContextDescriptorsLocked(descriptors)
}

func (m *Manager) withoutContextDescriptorsLocked(descriptors []tools.ToolDescriptor) string {
	if m.LegacyContextView == nil {
		return ""
	}
	previous := slices.DeleteFunc(slices.Clone(descriptors), func(tool tools.ToolDescriptor) bool {
		return tool.Name == execution.SessionContextNote || tool.Name == execution.SessionContextReadToolName
	})
	if len(previous) == len(descriptors) {
		return ""
	}
	return m.toolGenerationLocked(previous)
}

func (m *Manager) legacyToolGenerationLocked(descriptors []tools.ToolDescriptor) string {
	if m.LegacyContextView == nil || !slices.ContainsFunc(descriptors, func(tool tools.ToolDescriptor) bool {
		return tool.Name == execution.SessionContextNote || tool.Name == execution.SessionContextReadToolName || execution.IsDelegationExtensionTool(tool.Name)
	}) {
		return ""
	}
	legacy := slices.DeleteFunc(withoutGitReadDescriptors(preSubagentSchemasDescriptors(descriptors)), func(tool tools.ToolDescriptor) bool {
		return tool.Name == execution.SessionContextNote || tool.Name == execution.SessionContextReadToolName || execution.IsDelegationExtensionTool(tool.Name)
	})
	return m.toolGenerationLocked(legacy)
}

func (m *Manager) toolGenerationLocked(descriptors []tools.ToolDescriptor) string {
	raw, _ := json.Marshal(descriptors)
	return fmt.Sprintf("%x", sha256.Sum256(append(raw, []byte(m.digestLocked())...)))
}

// VisualContributions returns the bounded UI declarations attached to loaded
// WASM extensions. They are data only; the TUI owns rendering and sanitization.
func (m *Manager) VisualContributions() []VisualContribution {
	if m == nil || m.Offline {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []VisualContribution
	for _, module := range m.Settings.WASM {
		if !module.Enabled || module.Consent == "" {
			continue
		}
		for _, contribution := range module.UI {
			item := contribution
			item.ID = module.ID + ":" + contribution.ID
			out = append(out, item)
			if len(out) == 32 {
				return out
			}
		}
	}
	return out
}
func (m *Manager) allowCapability(request wasm.CapabilityRequest) wasm.Decision {
	if m.grants[request.ExtensionID][request.Capability] {
		return wasm.DecisionAllow
	}
	return wasm.DecisionDeny
}

// Only classified, non-sensitive reads can be bridged. Effectful guest work must
// use separately visible tools; raw filesystem/network/process/secrets are denied.
func (m *Manager) invokeReadTool(ctx context.Context, extensionID, name string, args json.RawMessage) (wasm.HostToolInvokeResult, error) {
	// Agent Skills can include user-level files outside the workspace.
	if name == execution.SessionContextNote || name == execution.SessionContextReadToolName || execution.IsWorkspaceMutation(name) || strings.HasPrefix(name, "wasm_") || strings.HasPrefix(name, "task_") || strings.HasPrefix(name, "subagent_") || strings.HasPrefix(name, "skill_") {
		return wasm.HostToolInvokeResult{}, errors.New("WASM bridge supports classified read tools only")
	}
	view, ok := agent.RuntimeViewFromContext(ctx)
	if !ok {
		return wasm.HostToolInvokeResult{}, errors.New("WASM host calls require a durable runtime view")
	}
	classified := slices.ContainsFunc(view.Tools().List(), func(tool tools.ToolDescriptor) bool {
		return tool.Name == name && !tool.Sensitive
	})
	if !classified {
		return wasm.HostToolInvokeResult{}, errors.New("WASM read tool is unavailable or sensitive")
	}
	parent, ok := execution.ToolRequestFromContext(ctx)
	if !ok {
		return wasm.HostToolInvokeResult{}, errors.New("WASM host call has no operation scope")
	}
	hash := sha256.Sum256(append([]byte(extensionID+"\x00"+name+"\x00"), args...))
	parent.ID = parent.ID + ":host:" + fmt.Sprintf("%x", hash)
	parent.Name = name
	parent.Arguments = append(json.RawMessage(nil), args...)
	parent.Approval = nil
	if parent.IdempotencyKey == "" {
		return wasm.HostToolInvokeResult{}, errors.New("WASM host call has no durable operation key")
	}
	parent.IdempotencyKey += ":host:" + fmt.Sprintf("%x", hash)
	response, err := view.Tools().Handle(ctx, parent)
	if err != nil {
		return wasm.HostToolInvokeResult{}, err
	}
	out := wasm.HostToolInvokeResult{}
	for _, block := range response.Content {
		out.Content = append(out.Content, wasm.ContentBlock{Type: string(block.Type), Text: block.Text, Data: block.Details})
	}
	return out, nil
}

func (m *Manager) AgentOptions() []agent.Option {
	options := m.Host.AgentOptions()
	options = append(options, agent.WithRuntimeViewSource(m))
	if m.Memory != nil {
		options = append(options, func(a *agent.Agent) {
			agent.WithRuntimeHooks(agent.RuntimeHooks{BeforeTool: func(ctx context.Context, call *ai.ToolCall) error {
				if call.Name != "memory.save" && call.Name != "memory.forget" {
					return nil
				}
				snapshot := a.Snapshot()
				isChild := false
				if m.IsChildRun != nil {
					runID := ""
					if req, ok := execution.ToolRequestFromContext(ctx); ok && req.RunID != "" {
						runID = req.RunID
					} else if identity, ok := agent.RuntimeIdentityFromContext(ctx); ok {
						runID = identity.RunID
					}
					if runID != "" {
						isChild = m.IsChildRun(ctx, runID)
					}
				}
				classCtx := summarizer.ClassificationContext{
					IsChild:              isChild,
					DurableTranscript:    len(snapshot.Transcript),
					DurableTranscriptSet: true,
				}
				foundHuman := false
				for i := len(snapshot.Transcript) - 1; i >= 0; i-- {
					message := snapshot.Transcript[i]
					if message.Role != ai.RoleUser {
						continue
					}
					origin := summarizer.ClassifyMessage(i, message, classCtx)
					if origin == summarizer.OriginChildAssignment || origin == summarizer.OriginRuntimeSteer {
						// Never walk backward past a child assignment or runtime steer
						// to inherit consent from an earlier human message.
						break
					}
					if !summarizer.IsHumanVerifiableOrigin(origin) {
						continue
					}
					foundHuman = true
					if hook := m.Memory.Hooks().BeforeMessage; hook != nil {
						return hook(ctx, &message)
					}
					break
				}
				if !foundHuman {
					if hook := m.Memory.Hooks().BeforeMessage; hook != nil {
						empty := ai.Message{Role: ai.RoleUser}
						if err := hook(ctx, &empty); err != nil {
							return err
						}
					}
				}
				return nil
			}})(a)
		})
	}
	return options
}

// A stable, content-derived identity lets an explicitly reviewed approval survive
// a CLI restart while the SDK still owns leases on the exact captured handlers.
func (m *Manager) AcquireRuntimeView(ctx context.Context) (*agent.RuntimeView, error) {
	view, err := m.Host.AcquireRuntimeView(ctx)
	if err != nil {
		return nil, err
	}
	info := view.Info()
	identity, _ := agent.RuntimeIdentityFromContext(ctx)
	runtimeTools := view.Tools()
	descriptors := runtimeTools.List()

	m.mu.Lock()
	fullGeneration := m.toolGenerationLocked(descriptors)
	workView := m.WorkContractView
	preAlternativeGroupWork := m.preAlternativeGroupLocked(descriptors)
	preAlternativeGroupView := m.PreAlternativeGroupView
	preWorkCriteriaWork := m.preWorkCriteriaLocked(descriptors)
	preWorkCriteriaView := m.PreWorkCriteriaView
	m.mu.Unlock()
	baseDescriptors := withoutWorkContractTools(descriptors)
	workContractView := identity.RunID != "" && workView != nil && workView(ctx, identity.RunID, fullGeneration)
	historicalWorkContractView := identity.RunID != "" && preAlternativeGroupWork != "" && preAlternativeGroupView != nil && preAlternativeGroupView(ctx, identity.RunID, preAlternativeGroupWork)
	historicalWorkCriteriaView := identity.RunID != "" && preWorkCriteriaWork != "" && preWorkCriteriaView != nil && preWorkCriteriaView(ctx, identity.RunID, preWorkCriteriaWork)
	if len(baseDescriptors) != len(descriptors) && !workContractView && !historicalWorkContractView && !historicalWorkCriteriaView {
		descriptors = baseDescriptors
		runtimeTools = historicalRuntimeTools{ToolRegistry: runtimeTools, descriptors: descriptors}
	}
	m.mu.Lock()
	generation := m.toolGenerationLocked(descriptors)
	preSubagentSchemas := m.preSubagentSchemasLocked(descriptors)
	preAlternativeGroup := m.preAlternativeGroupLocked(descriptors)
	preGitRead := m.preGitReadLocked(descriptors)
	preContextRead := m.preContextReadLocked(descriptors)
	preTakeover := m.preTakeoverLocked(descriptors)
	preOptionalPlan := m.preOptionalPlanLocked(descriptors)
	preRetry := m.preRetryLocked(descriptors)
	preClose := m.preCloseLocked(descriptors)
	preDelegation := m.preDelegationLocked(descriptors)
	legacy := m.legacyToolGenerationLocked(descriptors)
	withoutContext := m.withoutContextDescriptorsLocked(descriptors)
	legacyView := m.LegacyContextView
	preSubagentSchemasView := m.PreSubagentSchemasView
	preAlternativeGroupView = m.PreAlternativeGroupView
	preGitReadView := m.PreGitReadView
	preTakeoverView := m.PreTakeoverView
	preOptionalPlanView := m.PreOptionalPlanView
	preRetryView := m.PreRetryView
	preCloseView := m.PreCloseView
	preDelegationView := m.PreDelegationView
	m.mu.Unlock()

	historicalSubagentSchemas := false
	historicalPlanSchema := false
	historicalNoGitRead := false
	historicalAlternativeGroup := false
	historicalWorkCriteria := false
	if identity.RunID != "" {
		if historicalWorkCriteriaView {
			generation = preWorkCriteriaWork
			historicalWorkCriteria = true
		} else if preAlternativeGroup != "" && preAlternativeGroupView != nil && preAlternativeGroupView(ctx, identity.RunID, preAlternativeGroup) {
			generation = preAlternativeGroup
			historicalAlternativeGroup = true
		} else if preSubagentSchemas != "" && preSubagentSchemasView != nil && preSubagentSchemasView(ctx, identity.RunID, preSubagentSchemas) {
			generation = preSubagentSchemas
			historicalSubagentSchemas = true
		} else if preGitRead != "" && preGitReadView != nil && preGitReadView(ctx, identity.RunID, preGitRead) {
			generation = preGitRead
			historicalSubagentSchemas = true
			historicalNoGitRead = true
		} else if preOptionalPlan != "" && preOptionalPlanView != nil && preOptionalPlanView(ctx, identity.RunID, preOptionalPlan) {
			generation = preOptionalPlan
			historicalSubagentSchemas = true
			historicalPlanSchema = true
			historicalNoGitRead = true
		} else if preContextRead != "" && legacyView != nil && legacyView(ctx, identity.RunID, preContextRead) {
			generation = preContextRead
			historicalSubagentSchemas = true
			historicalPlanSchema = true
			historicalNoGitRead = true
		} else if preTakeover != "" && preTakeoverView != nil && preTakeoverView(ctx, identity.RunID, preTakeover) {
			generation = preTakeover
			historicalSubagentSchemas = true
			historicalPlanSchema = true
			historicalNoGitRead = true
		} else if preRetry != "" && preRetryView != nil && preRetryView(ctx, identity.RunID, preRetry) {
			generation = preRetry
			historicalSubagentSchemas = true
			historicalPlanSchema = true
			historicalNoGitRead = true
		} else if preClose != "" && preCloseView != nil && preCloseView(ctx, identity.RunID, preClose) {
			generation = preClose
			historicalSubagentSchemas = true
			historicalPlanSchema = true
			historicalNoGitRead = true
		} else if preDelegation != "" && preDelegationView != nil && preDelegationView(ctx, identity.RunID, preDelegation) {
			generation = preDelegation
			historicalSubagentSchemas = true
			historicalNoGitRead = true
		} else if legacy != "" && legacyView != nil && legacyView(ctx, identity.RunID, legacy) {
			generation = legacy
			historicalSubagentSchemas = true
			historicalNoGitRead = true
		} else if withoutContext != "" && legacyView != nil && legacyView(ctx, identity.RunID, withoutContext) {
			generation = withoutContext
		}
	}
	if historicalSubagentSchemas || historicalPlanSchema || historicalNoGitRead || historicalAlternativeGroup || historicalWorkCriteria {
		historicalDescriptors := descriptors
		if historicalWorkCriteria {
			historicalDescriptors, _ = execution.RestorePreWorkCriteriaDescriptors(historicalDescriptors)
		}
		if historicalAlternativeGroup {
			historicalDescriptors, _ = execution.RestorePreAlternativeGroupDescriptors(historicalDescriptors)
		}
		if historicalSubagentSchemas {
			historicalDescriptors = preSubagentSchemasDescriptors(historicalDescriptors)
		}
		if historicalNoGitRead {
			historicalDescriptors = withoutGitReadDescriptors(historicalDescriptors)
		}
		if historicalPlanSchema {
			historicalDescriptors = preOptionalSubagentPlanDescriptors(historicalDescriptors)
		}
		runtimeTools = historicalRuntimeTools{
			ToolRegistry: runtimeTools,
			descriptors:  historicalDescriptors,
		}
	}
	info.ID = "opera:" + identity.RunID + ":" + generation
	wrapped, err := agent.NewRuntimeView(info, runtimeTools, view.ContextResolver(), view.Hooks(), view.Close)
	if err != nil {
		_ = view.Close()
	}
	return wrapped, err
}

func (m *Manager) verifyModule(module Module) error {
	info, err := m.WASM.Get(module.ID)
	if err != nil {
		return err
	}
	actual, err := filepath.EvalSymlinks(info.Dir)
	if err != nil {
		return err
	}
	expected, err := filepath.EvalSymlinks(module.Directory)
	if err != nil {
		return err
	}
	if actual != expected {
		return errors.New("ambiguous WASM ID: discovered module is outside its approved directory")
	}
	return nil
}
