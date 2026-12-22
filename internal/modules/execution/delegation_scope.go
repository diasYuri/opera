package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/diasYuri/y/pkg/tools"
)

type delegationRunScope struct {
	node                 DelegationNode
	constrained          bool
	inherited            bool
	localWriteScope      []string
	localWriteRestricted bool
}

const workspaceSymlinkHopLimit = 255

func (w *Work) delegationScopeForRun(ctx context.Context, runID string) (delegationRunScope, error) {
	if child, err := w.child(ctx, runID); err == nil && child.ParentID != "" {
		scope := delegationRunScope{inherited: true}
		plan, planErr := w.GetDelegationPlan(ctx, child.ParentID)
		if planErr != nil && !errors.Is(planErr, sql.ErrNoRows) {
			return delegationRunScope{}, planErr
		}
		if planErr == nil {
			for _, node := range append(plan.Nodes, plan.RejectedHistory...) {
				if node.ChildID == runID {
					scope.node = node
					scope.constrained = len(node.ReadScope)+len(node.WriteScope) > 0 || node.AlternativeGroup != ""
					break
				}
			}
		}
		localPlan, localErr := w.GetDelegationPlan(ctx, runID)
		if localErr != nil && !errors.Is(localErr, sql.ErrNoRows) {
			return delegationRunScope{}, localErr
		}
		if localErr == nil {
			for _, local := range localPlan.Nodes {
				if local.Owner == "parent" && local.State == "running" {
					scope.localWriteScope = append(scope.localWriteScope, local.WriteScope...)
					scope.localWriteRestricted = true
				}
			}
		}
		return scope, nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return delegationRunScope{}, err
	}
	plan, err := w.GetDelegationPlan(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return delegationRunScope{}, nil
	}
	if err != nil {
		return delegationRunScope{}, err
	}
	var parentNode *DelegationNode
	for i := range plan.Nodes {
		if plan.Nodes[i].Owner == "parent" && plan.Nodes[i].State == "running" {
			if parentNode == nil {
				copy := plan.Nodes[i]
				parentNode = &copy
				continue
			}
			parentNode.ReadScope = append(parentNode.ReadScope, plan.Nodes[i].ReadScope...)
			parentNode.WriteScope = append(parentNode.WriteScope, plan.Nodes[i].WriteScope...)
		}
	}
	if parentNode == nil {
		return delegationRunScope{}, nil
	}
	return delegationRunScope{node: *parentNode, constrained: len(parentNode.ReadScope)+len(parentNode.WriteScope) > 0}, nil
}

func (g *Guard) validateDelegationScope(ctx context.Context, request tools.ToolRequest) error {
	if g.Work == nil {
		return nil
	}
	scope, err := g.Work.delegationScopeForRun(ctx, request.RunID)
	if err != nil {
		return err
	}
	if scope.node.AlternativeGroup != "" && !alternativeSearchReadTool(request.Name) {
		return fmt.Errorf("tool %q is not read-only for an alternative search assignment", request.Name)
	}
	if isWorkspaceControlTool(request.Name) {
		return nil
	}
	if !scope.constrained && !scope.localWriteRestricted {
		return nil
	}
	write := IsWorkspaceMutation(request.Name)
	if !write && (!scope.inherited || !scope.constrained) && isWorkspaceScopeTool(request.Name) {
		return g.validateWorkspaceRead(request)
	}
	if !isWorkspaceScopeTool(request.Name) {
		if write {
			return fmt.Errorf("tool %q has an uncertain effect scope outside the declared assignment scope", request.Name)
		}
		return nil
	}
	paths, recognized, err := scopedPaths(g.Workspace, request.Name, request.Arguments)
	if err != nil {
		return err
	}
	if !recognized || len(paths) == 0 {
		return fmt.Errorf("tool %q has an uncertain effect scope outside the declared assignment scope", request.Name)
	}
	for _, value := range paths {
		relative, err := workspaceRelativePath(g.Workspace, value)
		if err != nil {
			return err
		}
		if scope.inherited && scope.constrained {
			allowed := scope.node.WriteScope
			if !write {
				allowed = append(append([]string(nil), scope.node.ReadScope...), scope.node.WriteScope...)
			}
			if err := validatePathInScope(g.Workspace, request.Name, relative, allowed, write); err != nil {
				return err
			}
		}
		if write && scope.localWriteRestricted {
			if err := validatePathInScope(g.Workspace, request.Name, relative, scope.localWriteScope, true); err != nil {
				return err
			}
		} else if write && !scope.inherited && scope.constrained {
			if err := validatePathInScope(g.Workspace, request.Name, relative, scope.node.WriteScope, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePathInScope(workspace, name, relative string, allowed []string, write bool) error {
	if len(allowed) == 0 {
		return fmt.Errorf("tool %q is outside the declared %s scope", name, scopeKind(write))
	}
	for _, declaredScope := range allowed {
		pathScope, err := workspaceScopePath(workspace, declaredScope)
		if err != nil {
			continue
		}
		pathScope = directoryScope(pathScope)
		match, _ := path.Match(pathScope, relative)
		if pathScope == "." || relative == pathScope || strings.HasPrefix(relative, pathScope+"/") || (name == "read_file" || IsGitReadTool(name)) && relative != "." && match {
			return nil
		}
	}
	return fmt.Errorf("tool %q path is outside the declared assignment scope", name)
}

func delegationScopeAllowsTool(scope delegationRunScope, name string) bool {
	if scope.node.AlternativeGroup != "" {
		if !alternativeSearchReadTool(name) || len(scope.node.ReadScope) == 0 && isWorkspaceScopeTool(name) {
			return false
		}
	}
	if !scope.constrained && !scope.localWriteRestricted {
		return true
	}
	if isBoardTool(name) || isWorkspaceControlTool(name) {
		return true
	}
	if !isMutatingTool(name) {
		return true
	}
	if !isWorkspaceScopeTool(name) {
		return false
	}
	if scope.inherited && scope.constrained && len(scope.node.WriteScope) == 0 {
		return false
	}
	if scope.localWriteRestricted && len(scope.localWriteScope) == 0 {
		return false
	}
	if !scope.inherited && scope.constrained && len(scope.node.WriteScope) == 0 {
		return false
	}
	return true
}

func alternativeSearchReadTool(name string) bool {
	if IsGitReadTool(name) {
		return true
	}
	switch name {
	case SessionContextReadToolName,
		"read_file", "list_directory", "list_files", "search", "search_text", "search_ast", "outline", "find_files",
		"definition", "references", "implementations", "hover", "document_symbols", "workspace_symbols", "callers", "callees", "type_definition",
		"web_search", "memory.search", "memory.read", "memory.list", "task_list", "skill_catalog", "skill_load", "skill_resource",
		auditInventoryTool, auditReadTool:
		return true
	default:
		return false
	}
}

func workspaceScopePath(workspace, scope string) (string, error) {
	scope = path.Clean(filepath.ToSlash(scope))
	wildcard := strings.IndexAny(scope, "*?[")
	if wildcard < 0 {
		return workspaceRelativePath(workspace, scope)
	}
	separator := strings.LastIndex(scope[:wildcard], "/")
	base := "."
	pattern := scope
	if separator >= 0 {
		base = scope[:separator]
		pattern = scope[separator+1:]
	}
	relative, err := workspaceRelativePath(workspace, base)
	if err != nil {
		return "", err
	}
	return path.Join(relative, pattern), nil
}

func (g *Guard) validateWorkspaceRead(request tools.ToolRequest) error {
	paths, recognized, err := scopedPaths(g.Workspace, request.Name, request.Arguments)
	if err != nil {
		return err
	}
	if !recognized {
		return fmt.Errorf("tool %q has an uncertain workspace read scope", request.Name)
	}
	for _, value := range paths {
		if _, err := workspaceRelativePath(g.Workspace, value); err != nil {
			return err
		}
	}
	return nil
}

func isWorkspaceScopeTool(name string) bool {
	if IsGitReadTool(name) {
		return true
	}
	switch name {
	case "read_file", auditReadTool, "write_file", "edit", "patch", "list_directory", "list_files", "search", "search_text", "search_ast", "outline", "find_files",
		"definition", "references", "implementations", "hover", "document_symbols", "workspace_symbols", "callers", "callees", "type_definition":
		return true
	default:
		return false
	}
}

func (w *Work) validateNestedDelegationScopes(ctx context.Context, parent string, plan DelegationPlan) error {
	if _, err := w.child(ctx, parent); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	outer, err := w.delegationScopeForRun(ctx, parent)
	if err != nil || !outer.constrained && !outer.localWriteRestricted {
		return err
	}
	if w.Service == nil || w.Service.Workspace == "" {
		return errors.New("nested delegation scope validation requires an active workspace")
	}
	workspace := w.Service.Workspace
	var outerRead, outerWrite []string
	if outer.constrained {
		outerRead, err = canonicalScopePaths(workspace, append(append([]string(nil), outer.node.ReadScope...), outer.node.WriteScope...))
		if err != nil {
			return fmt.Errorf("resolve supervising read scope: %w", err)
		}
		outerWrite, err = canonicalScopePaths(workspace, outer.node.WriteScope)
		if err != nil {
			return fmt.Errorf("resolve supervising write scope: %w", err)
		}
	}
	localWrite, err := canonicalScopePaths(workspace, outer.localWriteScope)
	if err != nil {
		return fmt.Errorf("resolve local supervising write scope: %w", err)
	}
	for _, node := range plan.Nodes {
		if len(node.ReadScope)+len(node.WriteScope) == 0 {
			return fmt.Errorf("nested node %q must declare a scope inside its parent assignment", node.ID)
		}
		for _, declared := range node.ReadScope {
			if !outer.constrained {
				continue
			}
			scope, err := workspaceScopePath(workspace, declared)
			if err != nil || !scopeWithinAny(scope, outerRead) {
				return fmt.Errorf("nested node %q read scope exceeds its parent assignment", node.ID)
			}
		}
		for _, declared := range node.WriteScope {
			scope, err := workspaceScopePath(workspace, declared)
			if err != nil || outer.constrained && !scopeWithinAny(scope, outerWrite) || outer.localWriteRestricted && !scopeWithinAny(scope, localWrite) {
				return fmt.Errorf("nested node %q write scope exceeds its parent assignment", node.ID)
			}
		}
	}
	return nil
}

func canonicalScopePaths(workspace string, scopes []string) ([]string, error) {
	paths := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		canonical, err := workspaceScopePath(workspace, scope)
		if err != nil {
			return nil, err
		}
		paths = append(paths, canonical)
	}
	return paths, nil
}

func scopeWithinAny(scope string, allowed []string) bool {
	for _, parent := range allowed {
		parent = directoryScope(parent)
		if parent == "." || scope == parent || strings.HasPrefix(scope, parent+"/") {
			return true
		}
	}
	return false
}

func scopeKind(write bool) string {
	if write {
		return "write"
	}
	return "read"
}

func workspaceRelativePath(workspace, value string) (string, error) {
	if strings.TrimSpace(value) == "" || !validDelegationText(value) || strings.ContainsAny(value, "\r\n\t") {
		return "", errors.New("tool path is empty or contains unsupported control characters")
	}
	root, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	seen := make(map[string]struct{})
	hops := 0
	root, err = resolveWorkspacePath(root, seen, &hops)
	if err != nil {
		return "", err
	}
	resolved := value
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(root, resolved)
	}
	resolved, err = filepath.Abs(filepath.Clean(resolved))
	if err != nil {
		return "", err
	}
	resolved, err = resolveWorkspacePath(resolved, seen, &hops)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("tool path is outside the assignment workspace")
	}
	return filepath.ToSlash(relative), nil
}

func resolveWorkspacePath(value string, seen map[string]struct{}, hops *int) (string, error) {
	if !filepath.IsAbs(value) {
		absolute, err := filepath.Abs(value)
		if err != nil {
			return "", err
		}
		value = absolute
	}
	return resolveWorkspacePathFrom("", value, seen, hops)
}

func resolveWorkspacePathFrom(base, value string, seen map[string]struct{}, hops *int) (string, error) {
	current := base
	components := value
	if filepath.IsAbs(value) {
		current = workspacePathRoot(value)
		components = strings.TrimPrefix(value, filepath.VolumeName(value))
	} else if current == "" {
		absolute, err := filepath.Abs(".")
		if err != nil {
			return "", err
		}
		current = absolute
	}
	for _, component := range strings.FieldsFunc(components, func(r rune) bool {
		return r == rune(filepath.Separator) || filepath.Separator == '\\' && r == '/'
	}) {
		switch component {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}
		candidate := filepath.Join(current, component)
		info, err := os.Lstat(candidate)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			current = candidate
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			current = candidate
			continue
		}
		if _, exists := seen[candidate]; exists {
			return "", fmt.Errorf("resolve workspace path %q: symlink cycle", candidate)
		}
		*hops = *hops + 1
		if *hops > workspaceSymlinkHopLimit {
			return "", fmt.Errorf("resolve workspace path %q: exceeded symlink hop limit %d", candidate, workspaceSymlinkHopLimit)
		}
		seen[candidate] = struct{}{}
		target, err := os.Readlink(candidate)
		if err != nil {
			delete(seen, candidate)
			return "", err
		}
		resolved, err := resolveWorkspacePathFrom(current, target, seen, hops)
		delete(seen, candidate)
		if err != nil {
			return "", err
		}
		current = resolved
	}
	return canonicalizeExistingPrefix(current)
}

func canonicalizeExistingPrefix(value string) (string, error) {
	prefix := value
	var missing []string
	for {
		_, err := os.Lstat(prefix)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(prefix)
		if parent == prefix {
			return "", err
		}
		missing = append(missing, filepath.Base(prefix))
		prefix = parent
	}
	canonical, err := canonicalizeExistingPath(prefix)
	if err != nil {
		return "", err
	}
	for i := len(missing) - 1; i >= 0; i-- {
		canonical = filepath.Join(canonical, missing[i])
	}
	return filepath.Clean(canonical), nil
}

func canonicalizeExistingPath(value string) (string, error) {
	volume := filepath.VolumeName(value)
	current := workspacePathRoot(value)
	components := strings.TrimPrefix(value, volume)
	for _, component := range strings.FieldsFunc(components, func(r rune) bool {
		return r == rune(filepath.Separator) || filepath.Separator == '\\' && r == '/'
	}) {
		entries, err := os.ReadDir(current)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return filepath.EvalSymlinks(value)
			}
			return "", err
		}
		name := component
		matched := false
		candidateInfo, candidateErr := os.Lstat(filepath.Join(current, component))
		for _, entry := range entries {
			if entry.Name() == component {
				name = entry.Name()
				matched = true
				break
			}
		}
		if !matched {
			for _, entry := range entries {
				if strings.EqualFold(entry.Name(), component) {
					name = entry.Name()
					matched = true
					break
				}
			}
		}
		if !matched && candidateErr == nil {
			for _, entry := range entries {
				entryInfo, err := os.Lstat(filepath.Join(current, entry.Name()))
				if err == nil && os.SameFile(candidateInfo, entryInfo) {
					name = entry.Name()
					matched = true
					break
				}
			}
		}
		current = filepath.Join(current, name)
	}
	return filepath.EvalSymlinks(current)
}

func workspacePathRoot(value string) string {
	volume := filepath.VolumeName(value)
	remainder := strings.TrimPrefix(value, volume)
	if len(remainder) > 0 && os.IsPathSeparator(remainder[0]) {
		return volume + string(remainder[0])
	}
	return volume
}

func scopedPaths(workspace, name string, raw json.RawMessage) ([]string, bool, error) {
	if !isWorkspaceScopeTool(name) {
		return nil, false, nil
	}
	if IsGitReadTool(name) {
		return scopedGitReadPaths(workspace, name, raw)
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, true, err
	}
	var paths []string
	for _, key := range []string{"path", "file", "directory", "file_path", "directory_path", "source", "destination", "base", "target"} {
		var value string
		if err := json.Unmarshal(values[key], &value); err == nil && value != "" {
			paths = append(paths, value)
		}
	}
	for _, key := range []string{"paths", "files"} {
		var items []string
		if err := json.Unmarshal(values[key], &items); err == nil {
			paths = append(paths, items...)
		}
	}
	if len(paths) == 0 && name == "patch" {
		var patchText string
		for _, key := range []string{"patch", "diff"} {
			if json.Unmarshal(values[key], &patchText) == nil && patchText != "" {
				break
			}
		}
		for _, line := range strings.Split(patchText, "\n") {
			if !strings.HasPrefix(line, "--- ") && !strings.HasPrefix(line, "+++ ") {
				continue
			}
			value := strings.SplitN(strings.TrimSpace(line[4:]), "\t", 2)[0]
			if value == "/dev/null" {
				continue
			}
			paths = append(paths, strings.TrimPrefix(strings.TrimPrefix(value, "a/"), "b/"))
		}
	}
	return paths, true, nil
}

func scopedGitReadPaths(workspace, name string, raw json.RawMessage) ([]string, bool, error) {
	values := map[string]json.RawMessage{}
	if strings.TrimSpace(string(raw)) != "" {
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, true, err
		}
	}
	cwdRel := "."
	if rawCWD, ok := values["cwd"]; ok && string(rawCWD) != "null" {
		var cwd string
		if err := json.Unmarshal(rawCWD, &cwd); err != nil {
			return nil, true, err
		}
		if strings.TrimSpace(cwd) != "" {
			rel, err := workspaceRelativePath(workspace, cwd)
			if err != nil {
				return nil, true, err
			}
			cwdRel = rel
		}
	}
	var targets []string
	switch name {
	case "git_status":
		return []string{"."}, true, nil
	case "git_diff", "git_log":
		if rawPaths, ok := values["paths"]; ok && string(rawPaths) != "null" {
			var items []string
			if err := json.Unmarshal(rawPaths, &items); err != nil {
				return nil, true, err
			}
			for _, item := range items {
				resolved, err := scopedGitTargetPath(cwdRel, item)
				if err != nil {
					return nil, true, err
				}
				targets = append(targets, resolved)
			}
		}
	case "git_show", "git_history", "git_blame", "git_search_history":
		if rawPath, ok := values["path"]; ok && string(rawPath) != "null" {
			var item string
			if err := json.Unmarshal(rawPath, &item); err != nil {
				return nil, true, err
			}
			if strings.TrimSpace(item) != "" {
				resolved, err := scopedGitTargetPath(cwdRel, item)
				if err != nil {
					return nil, true, err
				}
				targets = append(targets, resolved)
			}
		}
	}
	if len(targets) == 0 {
		return []string{"."}, true, nil
	}
	return targets, true, nil
}

func scopedGitTargetPath(cwdRel, value string) (string, error) {
	if strings.TrimSpace(value) == "" || !validDelegationText(value) || strings.ContainsAny(value, "\r\n\t") {
		return "", errors.New("tool path is empty or contains unsupported control characters")
	}
	if strings.HasPrefix(value, ":") {
		return "", errors.New("git pathspec magic is not allowed in scoped assignments")
	}
	if filepath.IsAbs(value) || path.IsAbs(value) {
		return "", errors.New("git path must be relative to the workspace")
	}
	clean := filepath.Clean(value)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("git path escapes the workspace")
	}
	if cwdRel == "." {
		return filepath.ToSlash(clean), nil
	}
	return filepath.ToSlash(filepath.Join(filepath.FromSlash(cwdRel), clean)), nil
}
