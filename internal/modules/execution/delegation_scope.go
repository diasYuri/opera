package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/diasYuri/y/pkg/tools"
)

func (w *Work) delegationScopeForRun(ctx context.Context, runID string) (DelegationNode, bool, error) {
	if child, err := w.child(ctx, runID); err == nil && child.ParentID != "" {
		plan, planErr := w.GetDelegationPlan(ctx, child.ParentID)
		if errors.Is(planErr, sql.ErrNoRows) {
			return DelegationNode{}, false, nil
		}
		if planErr != nil {
			return DelegationNode{}, false, planErr
		}
		for _, node := range append(plan.Nodes, plan.RejectedHistory...) {
			if node.ChildID == runID {
				return node, len(node.ReadScope)+len(node.WriteScope) > 0, nil
			}
		}
		return DelegationNode{}, false, nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DelegationNode{}, false, err
	}
	plan, err := w.GetDelegationPlan(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return DelegationNode{}, false, nil
	}
	if err != nil {
		return DelegationNode{}, false, err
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
		return DelegationNode{}, false, nil
	}
	return *parentNode, len(parentNode.ReadScope)+len(parentNode.WriteScope) > 0, nil
}

func (g *Guard) validateDelegationScope(ctx context.Context, request tools.ToolRequest) error {
	if g.Work == nil || isWorkspaceControlTool(request.Name) {
		return nil
	}
	node, constrained, err := g.Work.delegationScopeForRun(ctx, request.RunID)
	if err != nil || !constrained {
		return err
	}
	if !isWorkspaceScopeTool(request.Name) {
		if IsWorkspaceMutation(request.Name) {
			return fmt.Errorf("tool %q has an uncertain effect scope outside the declared assignment scope", request.Name)
		}
		return nil
	}
	paths, recognized, err := scopedPaths(request.Name, request.Arguments)
	if err != nil {
		return err
	}
	if !recognized || len(paths) == 0 {
		return fmt.Errorf("tool %q has an uncertain effect scope outside the declared assignment scope", request.Name)
	}
	write := IsWorkspaceMutation(request.Name)
	allowed := node.WriteScope
	if !write {
		allowed = append(append([]string(nil), node.ReadScope...), node.WriteScope...)
	}
	if len(allowed) == 0 {
		return fmt.Errorf("tool %q is outside the declared %s scope", request.Name, scopeKind(write))
	}
	for _, value := range paths {
		relative, err := workspaceRelativePath(g.Workspace, value)
		if err != nil {
			return err
		}
		inside := false
		for _, scope := range allowed {
			scope = directoryScope(scope)
			match, _ := path.Match(scope, relative)
			if scope == "." || relative == scope || strings.HasPrefix(relative, scope+"/") || request.Name == "read_file" && relative != "." && match {
				inside = true
				break
			}
		}
		if !inside {
			if relative == "." && strings.HasPrefix(request.Name, "git_") {
				return fmt.Errorf("%s needs repository-wide read_scope [\".\"]; for a narrower review use git_diff with literal paths inside your scope", request.Name)
			}
			return fmt.Errorf("tool %q path is outside the declared assignment scope", request.Name)
		}
	}
	return nil
}

func isWorkspaceScopeTool(name string) bool {
	switch name {
	case "read_file", "write_file", "edit", "patch", "list_directory", "list_files", "search", "search_text", "search_ast", "outline", "find_files",
		"git_status", "git_diff", "git_log", "git_history", "git_show", "git_blame", "git_search_history",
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
	outer, constrained, err := w.delegationScopeForRun(ctx, parent)
	if err != nil || !constrained {
		return err
	}
	outerRead := append(append([]string(nil), outer.ReadScope...), outer.WriteScope...)
	for _, node := range plan.Nodes {
		if len(node.ReadScope)+len(node.WriteScope) == 0 {
			return fmt.Errorf("nested node %q must declare a scope inside its parent assignment", node.ID)
		}
		for _, scope := range node.ReadScope {
			if !scopeWithinAny(scope, outerRead) {
				return fmt.Errorf("nested node %q read scope exceeds its parent assignment", node.ID)
			}
		}
		for _, scope := range node.WriteScope {
			if !scopeWithinAny(scope, outer.WriteScope) {
				return fmt.Errorf("nested node %q write scope exceeds its parent assignment", node.ID)
			}
		}
	}
	return nil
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
	resolved := value
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(root, resolved)
	}
	resolved, err = filepath.Abs(filepath.Clean(resolved))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("tool path is outside the assignment workspace")
	}
	return filepath.ToSlash(relative), nil
}

func scopedPaths(name string, raw json.RawMessage) ([]string, bool, error) {
	if !isWorkspaceScopeTool(name) {
		return nil, false, nil
	}
	if name == "git_status" || name == "git_diff" || name == "git_log" {
		return gitReadPaths(name, raw)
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

// cwd selects the repository. Only literal path arguments narrow a Git read.
func gitReadPaths(name string, raw json.RawMessage) ([]string, bool, error) {
	var input struct {
		CWD   string   `json:"cwd"`
		Paths []string `json:"paths"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, true, err
		}
	}
	if name == "git_status" || len(input.Paths) == 0 {
		return []string{"."}, true, nil
	}
	for i, value := range input.Paths {
		if value == "" || filepath.IsAbs(value) || strings.ContainsAny(value, `:*?[\`) {
			return []string{"."}, true, nil
		}
		input.Paths[i] = filepath.Join(input.CWD, value)
	}
	return input.Paths, true, nil
}
