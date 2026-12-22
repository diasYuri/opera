package execution

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/diasYuri/opera/internal/modules/workspace"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/tools"
)

type Guard struct {
	ReadApprovalFile  ApprovalFileReader
	Workspace, Mode   string
	Queue             *workspace.Queue
	Work              *Work
	mu                sync.Mutex
	expected          map[string]*Approval
	modes             map[string]RuntimeMode
	profiles          map[string]AgentProfile
	legacyContext     map[string]bool
	legacyContextRead map[string]bool
	legacyGitRead     map[string]bool
	contextReadGrants map[string]ContextReadRootGrant
	delegationModes   map[string]delegationAccess
}

func (g *Guard) SetMode(id string, mode RuntimeMode) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.modes == nil {
		g.modes = map[string]RuntimeMode{}
	}
	g.modes[id] = mode
}

func (g *Guard) SetProfile(id string, profile AgentProfile) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.profiles == nil {
		g.profiles = map[string]AgentProfile{}
	}
	profile.Tools.AllowedTools = append([]string(nil), profile.Tools.AllowedTools...)
	profile.Tools.DeniedTools = append([]string(nil), profile.Tools.DeniedTools...)
	g.profiles[id] = profile
}

func (g *Guard) SetLegacyContext(run string, legacy bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if legacy {
		if g.legacyContext == nil {
			g.legacyContext = make(map[string]bool)
		}
		g.legacyContext[run] = true
	} else {
		delete(g.legacyContext, run)
	}
}

// SetLegacyContextRead hides and blocks only session_context_read for runs
// resumed from a checkpoint generation that already had session_context_note
// (and optionally delegation tools) but predated session_context_read.
func (g *Guard) SetLegacyContextRead(run string, legacy bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if legacy {
		if g.legacyContextRead == nil {
			g.legacyContextRead = make(map[string]bool)
		}
		g.legacyContextRead[run] = true
	} else {
		delete(g.legacyContextRead, run)
	}
}

func (g *Guard) SetLegacyGitRead(run string, legacy bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if legacy {
		if g.legacyGitRead == nil {
			g.legacyGitRead = make(map[string]bool)
		}
		g.legacyGitRead[run] = true
	} else {
		delete(g.legacyGitRead, run)
	}
}

// SetContextReadGrant records an explicit, runtime-bound root-context read
// grant for a child run. Children never inherit root archive access without
// an explicit grant.
func (g *Guard) SetContextReadGrant(run string, grant ContextReadRootGrant) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.contextReadGrants == nil {
		g.contextReadGrants = make(map[string]ContextReadRootGrant)
	}
	cp := grant
	cp.AllowedSegmentIDs = append([]string(nil), grant.AllowedSegmentIDs...)
	g.contextReadGrants[run] = cp
}

// ClearContextReadGrant removes any explicit root-context read grant for run.
func (g *Guard) ClearContextReadGrant(run string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.contextReadGrants, run)
}

// ContextReadGrant returns the explicit root-context read grant for run, if any.
func (g *Guard) ContextReadGrant(run string) (ContextReadRootGrant, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	grant, ok := g.contextReadGrants[run]
	if !ok {
		return ContextReadRootGrant{}, false
	}
	grant.AllowedSegmentIDs = append([]string(nil), grant.AllowedSegmentIDs...)
	return grant, true
}

// AuthorizeContextRead verifies whether runID is allowed to advertise and invoke
// session_context_read under the active checkpoint generation, delegation mode,
// runtime mode, and agent profile constraints.
func (g *Guard) AuthorizeContextRead(runID string) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	mode, configured := g.modes[runID]
	profile, hasProfile := g.profiles[runID]
	legacy := g.legacyContext[runID]
	legacyRead := g.legacyContextRead[runID]
	delegationMode, hasDelegationMode := g.delegationModes[runID]
	g.mu.Unlock()
	if legacy || legacyRead {
		return fmt.Errorf("tool %q is unavailable in this checkpoint generation", SessionContextReadToolName)
	}
	if hasDelegationMode && !delegationToolAllowed(delegationMode, SessionContextReadToolName) {
		return fmt.Errorf("tool %q is unavailable for this run", SessionContextReadToolName)
	}
	if configured && !allowsTool(mode.Tools, SessionContextReadToolName) {
		return fmt.Errorf("tool %q is not available in runtime mode %s", SessionContextReadToolName, mode.Name)
	}
	if hasProfile && !allowsTool(profile.Tools, SessionContextReadToolName) {
		return fmt.Errorf("tool %q is not available to agent profile %s", SessionContextReadToolName, profile.Name)
	}
	return nil
}

// IsContextReadAllowed reports whether session_context_read is authorized for runID.
func (g *Guard) IsContextReadAllowed(runID string) bool {
	return g.AuthorizeContextRead(runID) == nil
}

// IsContextNoteAllowed reports whether session_context_note is authorized for runID.
func (g *Guard) IsContextNoteAllowed(runID string) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	mode, hasMode := g.modes[runID]
	profile, hasProfile := g.profiles[runID]
	legacy := g.legacyContext[runID]
	legacyRead := g.legacyContextRead[runID]
	delegationMode, hasDelegationMode := g.delegationModes[runID]
	g.mu.Unlock()
	if legacy && !legacyRead {
		return false
	}
	if hasDelegationMode && !delegationToolAllowed(delegationMode, SessionContextNote) {
		return false
	}
	if hasMode && !toolAllowed(mode.Tools, SessionContextNote) {
		return false
	}
	if hasProfile && !toolAllowed(profile.Tools, SessionContextNote) {
		return false
	}
	return true
}

func (g *Guard) SetDelegationMode(run string, mode delegationAccess) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.delegationModes == nil {
		g.delegationModes = make(map[string]delegationAccess)
	}
	g.delegationModes[run] = mode
}

func (g *Guard) DelegationModeForRun(run string) (delegationAccess, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	mode, ok := g.delegationModes[run]
	return mode, ok
}

func (g *Guard) ClearDelegationMode(run string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.delegationModes, run)
}

func (g *Guard) ClearProfile(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.profiles, id)
}

func (g *Guard) FilterTools(runID string, advertised []ai.Tool) []ai.Tool {
	return g.FilterToolsContext(context.Background(), runID, advertised)
}

func (g *Guard) FilterToolsContext(ctx context.Context, runID string, advertised []ai.Tool) []ai.Tool {
	g.mu.Lock()
	mode, hasMode := g.modes[runID]
	profile, hasProfile := g.profiles[runID]
	legacy := g.legacyContext[runID]
	legacyRead := g.legacyContextRead[runID]
	legacyGit := g.legacyGitRead[runID]
	delegationMode, hasDelegationMode := g.delegationModes[runID]
	g.mu.Unlock()
	var scope delegationRunScope
	hasScope := false
	if g.Work != nil && runID != "" {
		if resolved, err := g.Work.delegationScopeForRun(ctx, runID); err == nil && (resolved.constrained || resolved.localWriteRestricted) {
			scope = resolved
			hasScope = true
		}
	}
	hasAuditTools := false
	for _, tool := range advertised {
		if IsAuditTool(tool.Name) {
			hasAuditTools = true
			break
		}
	}
	if !hasMode && !hasProfile && !legacy && !legacyRead && !legacyGit && !hasDelegationMode && !hasScope && !hasAuditTools {
		return advertised
	}
	filtered := make([]ai.Tool, 0, len(advertised))
	for _, tool := range advertised {
		if IsAuditTool(tool.Name) && (g.Work == nil || g.Work.authorizeAuditTool(ctx, runID, tool.Name) != nil) {
			continue
		}
		if legacyGit && IsGitReadTool(tool.Name) {
			continue
		}
		if (legacy || legacyRead) && tool.Name == SessionContextReadToolName {
			continue
		}
		if legacy && !legacyRead && tool.Name == SessionContextNote {
			continue
		}
		if legacy && !legacyRead && !hasDelegationMode && IsDelegationExtensionTool(tool.Name) {
			continue
		}
		if hasDelegationMode && !delegationToolAllowed(delegationMode, tool.Name) {
			continue
		}
		if hasMode && !toolAllowed(mode.Tools, tool.Name) {
			continue
		}
		if hasProfile && !toolAllowed(profile.Tools, tool.Name) {
			continue
		}
		if hasScope && !delegationScopeAllowsTool(scope, tool.Name) {
			continue
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

func delegationToolAllowed(mode delegationAccess, name string) bool {
	switch mode {
	case delegationLegacy:
		return !IsDelegationExtensionTool(name) && name != SessionContextReadToolName
	case delegationPlanned:
		return true
	case delegationBoardOnly:
		return name != "subagent_spawn" && !isNewDelegationTool(name)
	case delegationPreTakeover:
		return name != "subagent_takeover" && name != "subagent_retry" && name != "subagent_close"
	case delegationPreRetry:
		return name != "subagent_retry" && name != "subagent_close"
	case delegationPreClose:
		return name != "subagent_close"
	default:
		return name != "subagent_spawn" && !IsDelegationExtensionTool(name)
	}
}

// IsDelegationExtensionTool identifies only tools added after the original work pack.
func IsDelegationExtensionTool(name string) bool {
	return isNewDelegationTool(name) || isBoardTool(name)
}

func isNewDelegationTool(name string) bool {
	return name == "subagent_plan" || name == "subagent_review" || name == "subagent_takeover" || name == "subagent_retry" || name == "subagent_close"
}

func isMutatingTool(name string) bool {
	if name == SessionContextReadToolName {
		return false
	}
	return mutation(name)
}

func toolAllowed(access ToolAccess, name string) bool {
	if len(access.AllowedTools) > 0 && !contains(access.AllowedTools, name) || contains(access.DeniedTools, name) {
		return false
	}
	if !access.AllowMutations && isMutatingTool(name) || !access.AllowDelegation && isDelegationTool(name) || !access.AllowTaskManagement && isTaskTool(name) {
		return false
	}
	return true
}

func (g *Guard) ClearMode(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.modes, id)
}

func (g *Guard) Set(id string, view *Approval) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.expected == nil {
		g.expected = map[string]*Approval{}
	}
	if view == nil {
		delete(g.expected, id)
	} else {
		g.expected[id] = view
	}
}
func (g *Guard) Middleware(ctx context.Context, request tools.ToolRequest, _ tools.ToolDescriptor, next tools.ToolExecutionNext) (tools.ToolResponse, error) {
	ctx = context.WithValue(ctx, toolRequestKey{}, request)
	if g.Work != nil {
		if err := g.Work.ValidateClaim(ctx, request.RunID); err != nil {
			return tools.ToolResponse{}, err
		}
	}
	if IsAuditTool(request.Name) {
		if g.Work == nil {
			return tools.ToolResponse{}, fmt.Errorf("tool %q is unavailable without an active audit", request.Name)
		}
		if err := g.Work.authorizeAuditTool(ctx, request.RunID, request.Name); err != nil {
			return tools.ToolResponse{}, fmt.Errorf("tool %q is unavailable: %w", request.Name, err)
		}
	}
	g.mu.Lock()
	mode, configured := g.modes[request.RunID]
	profile, hasProfile := g.profiles[request.RunID]
	legacy := g.legacyContext[request.RunID]
	legacyRead := g.legacyContextRead[request.RunID]
	legacyGit := g.legacyGitRead[request.RunID]
	delegationMode, hasDelegationMode := g.delegationModes[request.RunID]
	g.mu.Unlock()
	if legacyGit && IsGitReadTool(request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("tool %q is unavailable in this checkpoint generation", request.Name)
	}
	if (legacy || legacyRead) && request.Name == SessionContextReadToolName {
		return tools.ToolResponse{}, fmt.Errorf("tool %q is unavailable in this checkpoint generation", request.Name)
	}
	if legacy && !legacyRead && request.Name == SessionContextNote {
		return tools.ToolResponse{}, fmt.Errorf("tool %q is unavailable in this checkpoint generation", request.Name)
	}
	if legacy && !legacyRead && !hasDelegationMode && IsDelegationExtensionTool(request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("tool %q is unavailable in this checkpoint generation", request.Name)
	}
	if hasDelegationMode && !delegationToolAllowed(delegationMode, request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("tool %q is unavailable for this run", request.Name)
	}
	if configured && !allowsTool(mode.Tools, request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("tool %q is not available in runtime mode %s", request.Name, mode.Name)
	}
	if hasProfile && !allowsTool(profile.Tools, request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("tool %q is not available to agent profile %s", request.Name, profile.Name)
	}
	if configured && !mode.Tools.AllowMutations && isMutatingTool(request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("tool %q cannot run in runtime mode %s", request.Name, mode.Name)
	}
	if hasProfile && !profile.Tools.AllowMutations && isMutatingTool(request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("tool %q cannot run in agent profile %s", request.Name, profile.Name)
	}
	if configured && !mode.Tools.AllowDelegation && isDelegationTool(request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("delegation is disabled in runtime mode %s", mode.Name)
	}
	if hasProfile && !profile.Tools.AllowDelegation && isDelegationTool(request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("delegation is disabled in agent profile %s", profile.Name)
	}
	if configured && !mode.Tools.AllowTaskManagement && isTaskTool(request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("task management is disabled in runtime mode %s", mode.Name)
	}
	if hasProfile && !profile.Tools.AllowTaskManagement && isTaskTool(request.Name) {
		return tools.ToolResponse{}, fmt.Errorf("task management is disabled in agent profile %s", profile.Name)
	}
	if isMutatingTool(request.Name) && g.Work != nil && g.Work.Service != nil && g.Work.Service.Store != nil {
		if root, err := g.Work.auditOwner(ctx, request.RunID); err == nil && root != "" {
			return tools.ToolResponse{}, fmt.Errorf("audit executions do not authorize workspace mutations")
		}
		if metadata, err := g.Work.Service.Metadata(ctx, request.RunID); err == nil &&
			(isInvestigationContract(metadata.WorkContract) || metadata.InvestigationRoot != "") {
			return tools.ToolResponse{}, fmt.Errorf("investigation executions do not authorize workspace mutations")
		}
	}
	if err := g.validateDelegationScope(ctx, request); err != nil {
		return tools.ToolResponse{}, err
	}
	// Preserve the existing workspace mutation queue; the path queue below also
	// orders reads against writes and makes those scopes explicit.
	if isMutatingTool(request.Name) && g.Queue != nil {
		release, err := g.Queue.Acquire(ctx)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		defer release()
	}
	releaseEffect, err := g.acquireToolEffect(ctx, request)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	defer releaseEffect()
	if isMutatingTool(request.Name) {
		g.mu.Lock()
		expected := g.expected[request.RunID]
		g.mu.Unlock()
		if expected != nil && request.Approval != nil && request.Approval.State == policy.ApprovalApproved {
			pending := &agent.PendingApproval{Request: policy.ApprovalRequest{ApprovalID: expected.RuntimeID}, ToolCall: ai.ToolCall{ID: request.ID, Name: request.Name, Arguments: request.Arguments}}
			current, err := approvalFor(ctx, g.Workspace, g.Mode, pending, g.ReadApprovalFile)
			if err != nil {
				return tools.ToolResponse{}, err
			}
			if current.ID != expected.ID {
				return tools.ToolResponse{}, &tools.ApprovalError{Request: policy.ApprovalRequest{ApprovalID: expected.RuntimeID, RequestID: request.RequestID, RunID: request.RunID, ToolCallID: request.ID, ToolName: request.Name, Reason: "file changed after approval; review the new diff"}, Cause: tools.ErrApprovalRequired}
			}
		}
	}
	var metadata Metadata
	var artifact workArtifacts
	if g.Work != nil && g.Work.Service != nil && g.Work.Service.Store != nil {
		switch request.Name {
		case "write_file", "edit", "patch", "bash", "read_file":
			metadata, _ = g.Work.Service.Metadata(ctx, request.RunID)
		}
	}
	if request.Name == "bash" && writableWorkContract(metadata.WorkContract) {
		artifact, err = g.Work.Service.captureWorkArtifacts(ctx, request.RunID)
		if err != nil {
			return tools.ToolResponse{}, err
		}
	}
	response, err := next(ctx, request)
	if err == nil && !response.IsError && metadata.WorkContract != "" {
		if request.Name == "bash" && writableWorkContract(metadata.WorkContract) {
			after, artifactErr := g.Work.Service.refreshWorkArtifacts(ctx, request.RunID)
			if artifactErr != nil {
				return response, artifactErr
			}
			response = workCheckArtifacts(response, artifact, after)
		} else if request.Name == "read_file" && isInvestigationContract(metadata.WorkContract) {
			response = investigationReadResponse(ctx, g.Workspace, request, response, g.Work.Service.AuditRead)
		} else if request.Name != "bash" && request.Name != "read_file" {
			response = g.Work.Service.workEditResponse(ctx, request, response)
		}
	}
	return response, err
}

func allowsTool(access ToolAccess, tool string) bool {
	if len(access.AllowedTools) > 0 && !contains(access.AllowedTools, tool) {
		return false
	}
	return !contains(access.DeniedTools, tool)
}

func isDelegationTool(name string) bool {
	return strings.HasPrefix(name, "subagent_") && !isBoardTool(name)
}

func isTaskTool(name string) bool {
	return strings.HasPrefix(name, "task_") && name != auditReadTool && name != auditInventoryTool
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

type toolRequestKey struct{}

func ToolRequestFromContext(ctx context.Context) (tools.ToolRequest, bool) {
	request, ok := ctx.Value(toolRequestKey{}).(tools.ToolRequest)
	return request, ok
}
func IsWorkspaceMutation(name string) bool { return isMutatingTool(name) }
