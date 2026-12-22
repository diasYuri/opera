package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

const (
	delegationProgressBucket      = "delegation_progress"
	delegationCompletionBucket    = "delegation_completion_progress"
	delegationCompletionKind      = "repeated_completion"
	delegationCompletionThreshold = 3
)

var errDelegationCompletionStalled = errors.New("delegation completion stalled")

type NoProgressDiagnostic struct {
	Kind             string   `json:"kind"`
	Count            int      `json:"count"`
	Threshold        int      `json:"threshold"`
	NextAction       string   `json:"next_action"`
	AvailableActions []string `json:"available_actions,omitempty"`
}

type delegationProgressState struct {
	Kind       string `json:"kind,omitempty"`
	Signature  string `json:"signature,omitempty"`
	Mark       string `json:"mark,omitempty"`
	Count      int    `json:"count,omitempty"`
	Threshold  int    `json:"threshold,omitempty"`
	NextAction string `json:"next_action,omitempty"`
}

func (w *Work) recordDelegationNoProgress(ctx context.Context, parent, kind, signature string, threshold int, nextAction string, marks ...string) (*NoProgressDiagnostic, error) {
	store, ok := w.Store.(versionedRecords)
	if !ok || parent == "" || kind == "" || signature == "" || threshold < 1 {
		return nil, nil
	}

	hash := sha256.Sum256([]byte(strings.Join(strings.Fields(signature), " ")))
	signature = hex.EncodeToString(hash[:])
	mark := ""
	if len(marks) > 0 {
		markHash := sha256.Sum256([]byte(marks[0]))
		mark = hex.EncodeToString(markHash[:])
	}
	bucket := delegationProgressBucket
	if kind == delegationCompletionKind {
		bucket = delegationCompletionBucket
	}
	for range 8 {
		doc, err := w.Store.Get(ctx, bucket, parent)
		version := uint64(0)
		state := delegationProgressState{}
		if err == nil {
			version = doc.Version
			if err := json.Unmarshal(doc.Data, &state); err != nil {
				state = delegationProgressState{}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if state.Kind == kind && state.Signature == signature && state.Mark == mark && (kind != delegationCompletionKind || state.Count < threshold) {
			state.Count++
		} else {
			state = delegationProgressState{Kind: kind, Signature: signature, Mark: mark, Count: 1}
		}
		state.Threshold = threshold
		state.NextAction = nextAction
		if err := store.CAS(ctx, bucket, parent, version, state); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return nil, err
		}
		if state.Count == threshold {
			w.recordDelegationLifecycleBestEffort(ctx, parent, "", parent, "no_progress", safeNoProgressKind(state.Kind), 0, state.Count, state.Threshold)
		}
		if state.Count < threshold {
			return nil, nil
		}
		return &NoProgressDiagnostic{
			Kind: state.Kind, Count: state.Count, Threshold: state.Threshold, NextAction: state.NextAction,
		}, nil
	}
	return nil, records.ErrConflict
}

func (w *Work) clearDelegationProgress(ctx context.Context, parent string) error {
	store, ok := w.Store.(versionedRecords)
	if !ok || parent == "" {
		return nil
	}
	for range 8 {
		doc, err := w.Store.Get(ctx, delegationProgressBucket, parent)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := store.CAS(ctx, delegationProgressBucket, parent, doc.Version, delegationProgressState{}); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return err
		}
		return nil
	}
	return records.ErrConflict
}

func (w *Work) delegationNoProgress(ctx context.Context, parent string) (*NoProgressDiagnostic, error) {
	if w == nil || w.Store == nil {
		return nil, nil
	}
	diagnostic, err := w.readDelegationNoProgress(ctx, parent, delegationCompletionBucket)
	if err != nil || diagnostic != nil {
		return diagnostic, err
	}
	return w.readDelegationNoProgress(ctx, parent, delegationProgressBucket)
}

func (w *Work) readDelegationNoProgress(ctx context.Context, parent, bucket string) (*NoProgressDiagnostic, error) {
	doc, err := w.Store.Get(ctx, bucket, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state delegationProgressState
	if json.Unmarshal(doc.Data, &state) != nil {
		state = delegationProgressState{}
	}
	if state.Count < state.Threshold || state.Threshold == 0 {
		return nil, nil
	}
	if state.Mark != "" {
		var mark string
		if bucket == delegationCompletionBucket {
			plan, err := w.GetDelegationPlan(ctx, parent)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			mark = delegationCompletionMark(plan)
		} else {
			mark = w.delegationProgressMark(ctx, parent)
		}
		markHash := sha256.Sum256([]byte(mark))
		if state.Mark != hex.EncodeToString(markHash[:]) {
			return nil, nil
		}
	}
	return &NoProgressDiagnostic{Kind: state.Kind, Count: state.Count, Threshold: state.Threshold, NextAction: state.NextAction}, nil
}

func (w *Work) noProgressActions(ctx context.Context, parent string) []string {
	snapshot, err := w.Supervision(ctx, parent)
	if err != nil {
		return []string{"inspect_current_supervision", "continue_useful_work", "change_strategy"}
	}
	return noProgressActionsForAssignments(snapshot.Assignments)
}

func noProgressActionsForAssignments(assignments []SupervisionAssignment) []string {
	actions := []string{"inspect_current_supervision", "continue_useful_work", "change_strategy"}
	seen := make(map[string]bool, len(actions))
	for _, action := range actions {
		seen[action] = true
	}
	for _, assignment := range assignments {
		if assignment.Archived || assignment.NextAction == "" || seen[assignment.NextAction] {
			continue
		}
		seen[assignment.NextAction] = true
		actions = append(actions, assignment.NextAction)
	}
	return actions
}

func preferredNoProgressActions(actions []string, preferred string) []string {
	if preferred == "" {
		return actions
	}
	for _, action := range actions {
		if action == preferred {
			return actions
		}
	}
	return append([]string{preferred}, actions...)
}

func (w *Work) recordDelegationToolError(ctx context.Context, requestName, parent string, err error, identities ...string) error {
	if err == nil {
		return nil
	}
	kind := "repeated_error"
	nextAction := "inspect_current_supervision_and_change_strategy"
	if requestName == "subagent_review" && (strings.Contains(err.Error(), "stale") || strings.Contains(err.Error(), "current attempt") || strings.Contains(err.Error(), "archived")) {
		kind = "stale_review_attempt"
		nextAction = "inspect_current_attempt_and_choose_recovery"
	}
	signature := requestName + ":" + strings.Join(identities, ":") + ":" + err.Error()
	diagnostic, progressErr := w.recordDelegationNoProgress(ctx, parent, kind, signature, 2, nextAction, w.delegationProgressMark(ctx, parent))
	if progressErr != nil {
		return errors.Join(err, fmt.Errorf("record no-progress diagnostic: %w", progressErr))
	}
	if diagnostic == nil {
		return err
	}
	diagnostic.AvailableActions = w.noProgressActions(ctx, parent)
	return fmt.Errorf("%w; repeated equivalent error %d times without progress; recover with %s", err, diagnostic.Count, strings.Join(diagnostic.AvailableActions, ", "))
}

func delegationCompletionMark(plan DelegationPlan) string {
	assignments := make([]string, 0, len(plan.Nodes))
	for _, node := range plan.Nodes {
		assignments = append(assignments, fmt.Sprintf("%q %s %d %s %s", node.ID, node.Owner, node.Attempt, node.State, node.AlternativeGroup))
	}
	sort.Strings(assignments)
	return strings.Join(assignments, "\n")
}

func (w *Work) delegationProgressMark(ctx context.Context, parent string) string {
	type assignmentMark struct {
		ID               string `json:"id"`
		Owner            string `json:"owner"`
		State            string `json:"state"`
		DeliveryState    string `json:"delivery_state,omitempty"`
		AlternativeGroup string `json:"alternative_group,omitempty"`
		ChildID          string `json:"child_id,omitempty"`
		Attempt          uint64 `json:"attempt,omitempty"`
	}
	type childMark struct {
		ID         string      `json:"id"`
		Status     ChildStatus `json:"status"`
		Outcome    string      `json:"outcome,omitempty"`
		Checkpoint uint64      `json:"checkpoint,omitempty"`
	}
	type operationMark struct {
		ToolCallID string `json:"tool_call_id"`
		ToolName   string `json:"tool_name"`
		State      string `json:"state"`
	}
	mark := struct {
		Assignments []assignmentMark `json:"assignments,omitempty"`
		Children    []childMark      `json:"children,omitempty"`
		Operations  []operationMark  `json:"operations,omitempty"`
	}{}
	if plan, err := w.GetDelegationPlan(ctx, parent); err == nil {
		for _, node := range plan.Nodes {
			mark.Assignments = append(mark.Assignments, assignmentMark{
				ID: node.ID, Owner: node.Owner, State: node.State, DeliveryState: node.DeliveryState, AlternativeGroup: node.AlternativeGroup, ChildID: node.ChildID, Attempt: node.Attempt,
			})
		}
		sort.Slice(mark.Assignments, func(i, j int) bool { return mark.Assignments[i].ID < mark.Assignments[j].ID })
	}
	if children, err := w.Children(ctx, parent); err == nil {
		for _, child := range children {
			mark.Children = append(mark.Children, childMark{ID: child.ID, Status: child.Status, Outcome: child.Outcome.State, Checkpoint: child.Outcome.Checkpoint})
		}
		sort.Slice(mark.Children, func(i, j int) bool { return mark.Children[i].ID < mark.Children[j].ID })
	}
	if w.Service != nil && w.Service.Store != nil {
		if operations, err := w.Service.Store.Operations(ctx, parent); err == nil {
			for _, operation := range operations {
				if operation.State != agent.OperationCompleted || isNoProgressTrackedTool(operation.ToolName) || isNonMutatingProgressTool(operation.ToolName) {
					continue
				}
				mark.Operations = append(mark.Operations, operationMark{ToolCallID: operation.ToolCallID, ToolName: operation.ToolName, State: string(operation.State)})
			}
			sort.Slice(mark.Operations, func(i, j int) bool { return mark.Operations[i].ToolCallID < mark.Operations[j].ToolCallID })
		}
	}
	raw, _ := json.Marshal(mark)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func isNonMutatingProgressTool(name string) bool {
	switch name {
	case "subagent_list", "subagent_read", "subagent_wait", "read_file", "list_directory", "search", "search_text", "search_ast", "outline", "find_files",
		"definition", "references", "hover", "symbols", "callers", "callees", "git_status", "git_diff", "git_log", "git_show", "git_blame",
		"git_history", "git_search_history", "task_list", "session_context_read", "skill_catalog", "skill_load", "skill_resource",
		"memory.search", "memory.read", "memory.list":
		return true
	default:
		return false
	}
}

func isNoProgressTrackedTool(name string) bool {
	switch name {
	case "subagent_plan", "subagent_review", "subagent_retry", "subagent_takeover", "subagent_close":
		return true
	default:
		return false
	}
}

func delegationProposalSignature(plan DelegationPlan) string {
	type nodeShape struct {
		ID          string   `json:"id"`
		TaskID      string   `json:"task_id,omitempty"`
		Objective   string   `json:"objective"`
		Deliverable string   `json:"deliverable"`
		Owner       string   `json:"owner"`
		Optional    bool     `json:"optional,omitempty"`
		DependsOn   []string `json:"depends_on,omitempty"`
		ReadScope   []string `json:"read_scope,omitempty"`
		WriteScope  []string `json:"write_scope,omitempty"`
	}
	shape := struct {
		Decision string      `json:"decision"`
		Nodes    []nodeShape `json:"nodes"`
	}{Decision: plan.Decision, Nodes: make([]nodeShape, 0, len(plan.Nodes))}
	for _, node := range plan.Nodes {
		shape.Nodes = append(shape.Nodes, nodeShape{
			ID: node.ID, TaskID: node.TaskID, Objective: strings.TrimSpace(node.Objective), Deliverable: strings.TrimSpace(node.Deliverable),
			Owner: node.Owner, Optional: node.Optional, DependsOn: sortedProgressValues(node.DependsOn),
			ReadScope: sortedProgressValues(node.ReadScope), WriteScope: sortedProgressValues(node.WriteScope),
		})
	}
	sort.Slice(shape.Nodes, func(i, j int) bool { return shape.Nodes[i].ID < shape.Nodes[j].ID })
	raw, _ := json.Marshal(shape)
	return string(raw)
}

func sortedProgressValues(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	copyValues := append([]string(nil), values...)
	sort.Strings(copyValues)
	return copyValues
}

func delegationToolResponseWithDiagnostic(value any, diagnostic *NoProgressDiagnostic) (tools.ToolResponse, error) {
	if diagnostic == nil {
		return delegationToolResponse(value, nil)
	}
	if len(diagnostic.AvailableActions) == 0 {
		diagnostic.AvailableActions = []string{diagnostic.NextAction}
	}
	message := fmt.Sprintf("No progress detected after %d equivalent %s attempts. Recover with: %s.", diagnostic.Count, strings.ReplaceAll(diagnostic.Kind, "_", " "), strings.Join(diagnostic.AvailableActions, ", "))
	return delegationToolResponseWithNotice(value, message)
}

func delegationToolResponseWithNotice(value any, notice string) (tools.ToolResponse, error) {
	response, err := delegationToolResponse(value, nil)
	if err != nil || notice == "" {
		return response, err
	}
	response.Content = append(response.Content, tools.ContentBlock{Type: tools.ContentText, Text: notice})
	return response, nil
}

func (w *Work) hasPendingDelegationApproval(ctx context.Context, parent string) bool {
	children, err := w.Children(ctx, parent)
	if err != nil {
		return false
	}
	for _, child := range children {
		if child.Status == ChildWaitingApproval || child.Outcome.State == "awaiting_approval" || child.Outcome.State == "waiting_approval" {
			return true
		}
	}
	return false
}

func (w *Work) hasActiveDelegationProgress(ctx context.Context, parent string) bool {
	if w.hasPendingDelegationApproval(ctx, parent) {
		return true
	}
	children, err := w.Children(ctx, parent)
	if err != nil {
		return false
	}
	for _, child := range children {
		if child.Status == ChildQueued || child.Status == ChildRunning {
			return true
		}
	}
	return false
}

func (w *Work) reviewAlreadyRecorded(ctx context.Context, parent, nodeID, decision, evidence string, attempt uint64) bool {
	evidence = strings.TrimSpace(evidence)
	plan, err := w.GetDelegationPlan(ctx, parent)
	if err != nil {
		return false
	}
	state := ""
	switch decision {
	case "accept":
		state = "accepted"
	case "reject":
		state = "rejected"
	}
	if state == "" {
		return false
	}
	reviewMatches := func(node DelegationNode) bool {
		if node.ID != nodeID || node.State != state {
			return false
		}
		if decision == "accept" {
			return node.Evidence == evidence
		}
		return node.Rejected == evidence
	}
	node, ok := delegationNodeByID(plan, nodeID)
	if ok {
		currentAttempt := node.Attempt
		if currentAttempt == 0 {
			currentAttempt = 1
		}
		if currentAttempt == attempt && reviewMatches(node) {
			return true
		}
		for _, previous := range node.History {
			if previous.Attempt == attempt && previous.State == state &&
				(decision == "accept" && previous.Evidence == evidence || decision == "reject" && previous.Rejected == evidence) {
				return true
			}
		}
	}
	if decision != "reject" {
		return false
	}
	for _, archived := range plan.RejectedHistory {
		if (archived.Owner == "parent" || archived.Attempt == attempt) && reviewMatches(archived) {
			return true
		}
	}
	return false
}
