package execution

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// delegationAccess is derived from the run's permissions, depth and checkpoint generation.
type delegationAccess uint8

const (
	delegationPlanned delegationAccess = iota
	delegationLegacy
	delegationRestricted
	delegationBoardOnly
	delegationPreTakeover
	delegationPreRetry
	delegationPreClose
)
const (
	delegationPlanKind      = "delegation_plans"
	maxDelegationNodes      = 32
	maxDelegationScopeBytes = 4 * 1024
)

func (mode delegationAccess) planned() bool {
	return mode == delegationPlanned || mode == delegationPreTakeover || mode == delegationPreRetry || mode == delegationPreClose
}

// DelegationPlan is one parent's versioned decision and work graph. The plan
// is persisted separately from child run records so acceptance remains an
// explicit scheduling decision owned by the parent.
type DelegationPlan struct {
	Workspace               string           `json:"workspace"`
	RootID                  string           `json:"root_id"`
	ParentID                string           `json:"parent_id"`
	Revision                uint64           `json:"revision"`
	Decision                string           `json:"decision"`
	RequireCompleteDelivery bool             `json:"require_complete_delivery,omitempty"`
	Reason                  string           `json:"reason,omitempty"`
	Nodes                   []DelegationNode `json:"nodes,omitempty"`
	RejectedHistory         []DelegationNode `json:"rejected_history,omitempty"`
	LifecycleEvents         json.RawMessage  `json:"lifecycle_events,omitempty"`
}

type DelegationNode struct {
	ID                      string                `json:"id"`
	TaskID                  string                `json:"task_id,omitempty"`
	WorkCriterion           string                `json:"work_criterion,omitempty"`
	Objective               string                `json:"objective"`
	Deliverable             string                `json:"deliverable"`
	Owner                   string                `json:"owner"` // "parent" or "child".
	Optional                bool                  `json:"optional,omitempty"`
	AlternativeGroup        string                `json:"alternative_group,omitempty"`
	DependsOn               []string              `json:"depends_on,omitempty"`
	ReadScope               []string              `json:"read_scope,omitempty"`
	WriteScope              []string              `json:"write_scope,omitempty"`
	State                   string                `json:"state,omitempty"`
	DeliveryState           string                `json:"delivery_state,omitempty"`
	DeliveryContractVersion uint8                 `json:"delivery_contract_version,omitempty"`
	ChildID                 string                `json:"child_id,omitempty"`
	Attempt                 uint64                `json:"attempt,omitempty"`
	History                 []DelegationAttempt   `json:"history,omitempty"`
	Evidence                string                `json:"evidence,omitempty"`
	Rejected                string                `json:"rejected,omitempty"`
	AbandonedBy             string                `json:"abandoned_by,omitempty"`
	AbandonReason           string                `json:"abandon_reason,omitempty"`
	AbandonRevision         uint64                `json:"abandon_revision,omitempty"`
	CorrectionContext       string                `json:"correction_context,omitempty"`
	SupersededBy            string                `json:"superseded_by,omitempty"`
	ContextReadGrant        *ContextReadRootGrant `json:"context_read_grant,omitempty"`
}

type DelegationAttempt struct {
	Attempt           uint64 `json:"attempt"`
	Owner             string `json:"owner"`
	State             string `json:"state"`
	DeliveryState     string `json:"delivery_state,omitempty"`
	ChildID           string `json:"child_id,omitempty"`
	Evidence          string `json:"evidence,omitempty"`
	Rejected          string `json:"rejected,omitempty"`
	CorrectionContext string `json:"correction_context,omitempty"`
	TakeoverRevision  uint64 `json:"takeover_revision,omitempty"`
	RetryRevision     uint64 `json:"retry_revision,omitempty"`
}

// ValidateDelegationPlan checks the complete proposed graph before it can be
// persisted or dispatched. Scope paths are workspace relative; an empty scope
// means the child may touch the whole workspace and therefore conflicts with
// every other child assignment.
func ValidateDelegationPlan(plan DelegationPlan, workspace string) error {
	if plan.Decision != "local" && plan.Decision != "delegate" {
		return errors.New("delegation decision must be local or delegate")
	}
	if plan.Decision == "local" && len(plan.Nodes) != 0 {
		return errors.New("a local delegation decision cannot include child nodes")
	}
	if plan.Decision == "delegate" && len(plan.Nodes) == 0 {
		return errors.New("a delegated plan requires at least one node")
	}
	if len(plan.Nodes) > maxDelegationNodes {
		return fmt.Errorf("delegation plan exceeds the %d node limit", maxDelegationNodes)
	}
	if strings.TrimSpace(workspace) == "" {
		return errors.New("delegation plan requires a workspace root")
	}
	if !validDelegationText(plan.Reason) || strings.TrimSpace(plan.Reason) == "" || len(plan.Reason) > 2048 {
		return errors.New("delegation plan requires a valid reason of at most 2048 bytes")
	}
	ids := make(map[string]bool, len(plan.Nodes))
	groups := make(map[string][]DelegationNode)
	for _, node := range plan.Nodes {
		if !validDelegationID(node.ID) || ids[node.ID] {
			return fmt.Errorf("delegation node has an empty, invalid, or duplicate ID %q", node.ID)
		}
		ids[node.ID] = true
		if node.Owner != "parent" && node.Owner != "child" {
			return fmt.Errorf("delegation node %q owner must be parent or child", node.ID)
		}
		if node.AlternativeGroup != "" {
			if !validDelegationID(node.AlternativeGroup) {
				return fmt.Errorf("delegation node %q has an invalid alternative group", node.ID)
			}
			if node.Owner != "child" || len(node.ReadScope) == 0 || len(node.WriteScope) > 0 {
				return fmt.Errorf("alternative group %q must contain read-only child assignments with an explicit read scope", node.AlternativeGroup)
			}
			groups[node.AlternativeGroup] = append(groups[node.AlternativeGroup], node)
		}
		if strings.TrimSpace(node.Objective) == "" || strings.TrimSpace(node.Deliverable) == "" ||
			!validDelegationText(node.Objective) || !validDelegationText(node.Deliverable) {
			return fmt.Errorf("delegation node %q requires an objective and deliverable", node.ID)
		}
		if len(node.Objective) > 4096 || len(node.Deliverable) > 4096 {
			return fmt.Errorf("delegation node %q objective or deliverable exceeds 4096 bytes", node.ID)
		}
		if len(node.TaskID) > 128 || !validDelegationText(node.TaskID) {
			return fmt.Errorf("delegation node %q has an invalid task ID", node.ID)
		}
		if node.ContextReadGrant != nil {
			return fmt.Errorf("delegation node %q cannot specify context_read_grant", node.ID)
		}
		scopeBytes := 0
		for _, scope := range append(append([]string(nil), node.ReadScope...), node.WriteScope...) {
			normalized, err := normalizeDelegationScope(workspace, scope)
			if err != nil {
				return fmt.Errorf("delegation node %q has an invalid scope: %w", node.ID, err)
			}
			scopeBytes += len(normalized) + 2
		}
		if scopeBytes > maxDelegationScopeBytes {
			return fmt.Errorf("delegation node %q declared scopes exceed %d bytes", node.ID, maxDelegationScopeBytes)
		}
	}
	for _, node := range plan.Nodes {
		seen := make(map[string]bool, len(node.DependsOn))
		for _, dependency := range node.DependsOn {
			if !ids[dependency] || dependency == node.ID || seen[dependency] {
				return fmt.Errorf("delegation node %q has an invalid dependency %q", node.ID, dependency)
			}
			seen[dependency] = true
		}
	}
	for group, nodes := range groups {
		if len(nodes) < 2 {
			return fmt.Errorf("alternative group %q requires at least two assignments", group)
		}
		first := nodes[0]
		for _, node := range nodes[1:] {
			if node.TaskID != first.TaskID || node.Optional != first.Optional || !sameDelegationDependencies(node.DependsOn, first.DependsOn) {
				return fmt.Errorf("alternative group %q assignments must share task ID, optional status, and prerequisites", group)
			}
		}
		for _, node := range nodes {
			for _, dependency := range node.DependsOn {
				if byID, found := delegationNodeByID(plan, dependency); found && byID.AlternativeGroup == group {
					return fmt.Errorf("alternative group %q assignments cannot depend on each other", group)
				}
			}
		}
	}
	if hasDelegationCycle(plan.Nodes) {
		return errors.New("delegation plan contains a dependency cycle")
	}
	return nil
}

func sameDelegationDependencies(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	leftSorted := append([]string(nil), left...)
	rightSorted := append([]string(nil), right...)
	sort.Strings(leftSorted)
	sort.Strings(rightSorted)
	for index := range leftSorted {
		if leftSorted[index] != rightSorted[index] {
			return false
		}
	}
	return true
}

func delegationDependencyAccepted(plan DelegationPlan, id string) bool {
	_, accepted := acceptedDelegationDependency(plan, id)
	return accepted
}

func acceptedDelegationDependency(plan DelegationPlan, id string) (DelegationNode, bool) {
	node, found := delegationNodeByID(plan, id)
	if !found {
		return DelegationNode{}, false
	}
	if node.State == "accepted" {
		return node, true
	}
	if node.AlternativeGroup == "" {
		return DelegationNode{}, false
	}
	for _, candidate := range plan.Nodes {
		if candidate.AlternativeGroup == node.AlternativeGroup && candidate.State == "accepted" {
			return candidate, true
		}
	}
	return DelegationNode{}, false
}

func delegationAlternativeGroupAccepted(plan DelegationPlan, group string) bool {
	if group == "" {
		return false
	}
	for _, node := range plan.Nodes {
		if node.AlternativeGroup == group && node.State == "accepted" {
			return true
		}
	}
	return false
}

func normalizeDelegationScope(workspace, scope string) (string, error) {
	scope = strings.TrimSpace(strings.ReplaceAll(scope, "\\", "/"))
	windowsDrivePath := len(scope) >= 2 && ((scope[0] >= 'a' && scope[0] <= 'z') || (scope[0] >= 'A' && scope[0] <= 'Z')) && scope[1] == ':'
	if scope == "" || filepath.IsAbs(scope) || path.IsAbs(scope) || windowsDrivePath ||
		len(scope) > 512 || !validDelegationText(scope) || strings.ContainsAny(scope, "\r\n\t") {
		return "", errors.New("scope must be a non-empty workspace-relative path")
	}
	clean := path.Clean(scope)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("scope escapes the workspace")
	}
	root, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.Abs(filepath.Join(root, filepath.FromSlash(clean)))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("scope escapes the workspace")
	}
	return filepath.ToSlash(relative), nil
}

func validDelegationText(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r == '\n' || r == '\t' {
			continue
		}
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return false
		}
	}
	return true
}

func normalizeDelegationPlan(plan DelegationPlan, workspace string) (DelegationPlan, error) {
	if err := ValidateDelegationPlan(plan, workspace); err != nil {
		return DelegationPlan{}, err
	}
	copyPlan := plan
	copyPlan.RejectedHistory = nil
	copyPlan.Nodes = append([]DelegationNode(nil), plan.Nodes...)
	for i := range copyPlan.Nodes {
		copyPlan.Nodes[i].DependsOn = append([]string(nil), plan.Nodes[i].DependsOn...)
		copyPlan.Nodes[i].ReadScope = normalizeScopes(workspace, plan.Nodes[i].ReadScope)
		copyPlan.Nodes[i].WriteScope = normalizeScopes(workspace, plan.Nodes[i].WriteScope)
		copyPlan.Nodes[i].State = "pending"
		copyPlan.Nodes[i].WorkCriterion = ""
		copyPlan.Nodes[i].DeliveryState = ""
		copyPlan.Nodes[i].DeliveryContractVersion = 0
		if copyPlan.Nodes[i].Owner == "child" {
			copyPlan.Nodes[i].DeliveryContractVersion = 1
		}
		copyPlan.Nodes[i].ChildID = ""
		copyPlan.Nodes[i].Attempt = 0
		copyPlan.Nodes[i].Evidence = ""
		copyPlan.Nodes[i].Rejected = ""
		copyPlan.Nodes[i].CorrectionContext = ""
		copyPlan.Nodes[i].History = nil
		copyPlan.Nodes[i].SupersededBy = ""
	}
	copyPlan.Workspace = workspace
	return copyPlan, nil
}

func normalizeScopes(workspace string, scopes []string) []string {
	result := make([]string, 0, len(scopes))
	seen := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		clean, _ := normalizeDelegationScope(workspace, scope)
		if !seen[clean] {
			seen[clean] = true
			result = append(result, clean)
		}
	}
	sort.Strings(result)
	return result
}

func validDelegationID(id string) bool {
	if id == "" || len(id) > 80 {
		return false
	}
	for _, r := range id {
		valid := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-'
		if !valid {
			return false
		}
	}
	return true
}

func hasDelegationCycle(nodes []DelegationNode) bool {
	byID := make(map[string]DelegationNode, len(nodes))
	for _, node := range nodes {
		byID[node.ID] = node
	}
	state := make(map[string]uint8, len(nodes))
	var visit func(string) bool
	visit = func(id string) bool {
		if state[id] == 1 {
			return true
		}
		if state[id] == 2 {
			return false
		}
		state[id] = 1
		for _, dependency := range byID[id].DependsOn {
			if visit(dependency) {
				return true
			}
		}
		state[id] = 2
		return false
	}
	for _, node := range nodes {
		if visit(node.ID) {
			return true
		}
	}
	return false
}

func delegationScopesConflict(left, right DelegationNode) bool {
	if len(left.ReadScope)+len(left.WriteScope) == 0 || len(right.ReadScope)+len(right.WriteScope) == 0 {
		return true
	}
	return scopeSetsOverlap(left.WriteScope, append(append([]string(nil), right.ReadScope...), right.WriteScope...)) ||
		scopeSetsOverlap(right.WriteScope, left.ReadScope)
}

func scopeSetsOverlap(left, right []string) bool {
	for _, a := range left {
		for _, b := range right {
			if scopesOverlap(a, b) {
				return true
			}
		}
	}
	return false
}

func directoryScope(scope string) string {
	if scope == "**" {
		return "."
	}
	return strings.TrimSuffix(scope, "/**")
}

// Reserve the entire static prefix when checking conflicts with file patterns.
func scopePrefix(scope string) string {
	scope = directoryScope(path.Clean(filepath.ToSlash(scope)))
	if i := strings.IndexAny(scope, "*?["); i >= 0 {
		return path.Dir(scope[:i])
	}
	return scope
}

func scopesOverlap(left, right string) bool {
	left, right = scopePrefix(left), scopePrefix(right)
	if left == "." || right == "." || left == right {
		return true
	}
	return strings.HasPrefix(left, right+"/") || strings.HasPrefix(right, left+"/")
}

func readyDelegationNodes(plan DelegationPlan, capacity int) []string {
	if capacity < 1 || plan.Decision != "delegate" {
		return nil
	}
	var selected []DelegationNode
	for _, candidate := range plan.Nodes {
		if candidate.Owner != "child" || candidate.State != "" && candidate.State != "pending" {
			continue
		}
		if delegationAlternativeGroupAccepted(plan, candidate.AlternativeGroup) {
			continue
		}
		ready := true
		for _, dependency := range candidate.DependsOn {
			if !delegationDependencyAccepted(plan, dependency) {
				ready = false
				break
			}
		}
		if !ready {
			continue
		}
		conflict := false
		for _, running := range plan.Nodes {
			if running.State == "queued" || running.State == "running" {
				if delegationAlternativeReadPeers(candidate, running) {
					continue
				}
				if delegationScopesConflict(candidate, running) {
					conflict = true
					break
				}
			}
		}
		if conflict {
			continue
		}
		for _, earlier := range selected {
			if delegationAlternativeReadPeers(candidate, earlier) {
				continue
			}
			if delegationScopesConflict(candidate, earlier) {
				conflict = true
				break
			}
		}
		if conflict {
			continue
		}
		selected = append(selected, candidate)
		if len(selected) >= capacity {
			break
		}
	}
	out := make([]string, len(selected))
	for i := range selected {
		out[i] = selected[i].ID
	}
	return out
}

func delegationAlternativeReadPeers(left, right DelegationNode) bool {
	return left.AlternativeGroup != "" && left.AlternativeGroup == right.AlternativeGroup && len(left.WriteScope) == 0 && len(right.WriteScope) == 0
}
