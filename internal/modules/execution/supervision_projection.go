package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/diasYuri/y/pkg/agent"
)

// SupervisionSnapshot is a presentation-safe view of a run's delegation plan.
// It deliberately excludes objectives, prompts, messages, review text, tokens,
// and process ownership data.
type SupervisionSnapshot struct {
	RunID       string                  `json:"run_id"`
	Plan        *SupervisionPlan        `json:"plan,omitempty"`
	Assignments []SupervisionAssignment `json:"assignments"`
	NoProgress  *NoProgressDiagnostic   `json:"no_progress,omitempty"`
}

type SupervisionPlan struct {
	Decision   string `json:"decision"`
	Reason     string `json:"reason"`
	Revision   uint64 `json:"revision"`
	State      string `json:"state"`
	NextAction string `json:"next_action"`
}

type SupervisionAssignment struct {
	Objective          string             `json:"-"`
	Elapsed            *time.Duration     `json:"-"`
	NodeID             string             `json:"node_id,omitempty"`
	RunID              string             `json:"run_id,omitempty"`
	AssignmentOwner    string             `json:"assignment_owner,omitempty"`
	Optional           bool               `json:"optional,omitempty"`
	AlternativeGroup   string             `json:"alternative_group,omitempty"`
	SupersededBy       string             `json:"superseded_by,omitempty"`
	State              string             `json:"state"`
	RunState           string             `json:"run_state,omitempty"`
	DeliveryState      string             `json:"delivery_state,omitempty"`
	DeliveryDiagnostic string             `json:"delivery_diagnostic,omitempty"`
	ReviewDecision     string             `json:"review_decision,omitempty"`
	Archived           bool               `json:"archived,omitempty"`
	CurrentNodeID      string             `json:"current_node_id,omitempty"`
	CurrentAttempt     uint64             `json:"current_attempt,omitempty"`
	CurrentOwner       string             `json:"current_owner,omitempty"`
	AbandonedBy        string             `json:"abandoned_by,omitempty"`
	AbandonReason      string             `json:"abandon_reason,omitempty"`
	Reason             string             `json:"reason"`
	Attempt            uint64             `json:"attempt"`
	Evidence           EvidenceProjection `json:"evidence"`
	NextAction         string             `json:"next_action"`
	RetryAt            *time.Time         `json:"retry_at,omitempty"`
	Legacy             bool               `json:"legacy,omitempty"`
}

type EvidenceProjection struct {
	Available  bool   `json:"available"`
	Kind       string `json:"kind,omitempty"`
	Checkpoint uint64 `json:"checkpoint,omitempty"`
}

// Supervision returns only state and operational guidance. It is read-only and
// does not reconcile, resume, migrate, or activate a provider.
func (w *Work) Supervision(ctx context.Context, parent string) (SupervisionSnapshot, error) {
	return w.supervision(ctx, parent, false)
}

func (w *Work) InteractiveSupervision(ctx context.Context, parent string) (SupervisionSnapshot, error) {
	return w.supervision(ctx, parent, true)
}

func (w *Work) supervision(ctx context.Context, parent string, includeObjectives bool) (SupervisionSnapshot, error) {
	view := SupervisionSnapshot{RunID: parent, Assignments: []SupervisionAssignment{}}
	if w == nil || w.Store == nil {
		return view, nil
	}
	diagnostic, err := w.delegationNoProgress(ctx, parent)
	if err != nil {
		return view, err
	}
	view.NoProgress = diagnostic
	plan, planErr := w.GetDelegationPlan(ctx, parent)
	if planErr != nil && !errors.Is(planErr, sql.ErrNoRows) {
		return view, planErr
	}
	children, err := w.Children(ctx, parent)
	if err != nil {
		return view, err
	}
	byID := make(map[string]Child, len(children))
	for _, child := range children {
		byID[child.ID] = child
	}
	now := time.Now().UTC()
	usedChildren := make(map[string]bool, len(children))
	if planErr == nil {
		view.Plan = &SupervisionPlan{
			Decision: safePlanDecision(plan.Decision),
			Reason:   safePlanReason(plan.Decision),
			Revision: plan.Revision,
		}
		activeAssignments := make([]SupervisionAssignment, 0, len(plan.Nodes))
		byNode := make(map[string]SupervisionAssignment, len(plan.Nodes))
		for _, node := range plan.Nodes {
			child, hasChild := byID[node.ChildID]
			if hasChild {
				usedChildren[child.ID] = true
			}
			assignment := projectDelegationAssignment(node, child, hasChild, hasAcceptedDependencies(node, plan.Nodes), hasAbandonedDependency(node, plan.Nodes), now)
			if includeObjectives {
				assignment.Objective = node.Objective
			}
			if plan.RequireCompleteDelivery && !node.Optional && assignment.DeliveryState == "partial" && assignment.NextAction == "inspect_evidence_and_review" {
				assignment.NextAction = "reject_or_replan"
			}
			if takeoverAssignmentEligible(node) {
				readiness, readinessErr := w.takeoverChildReadiness(ctx, parent, node, child, hasChild)
				if readinessErr != nil {
					return view, fmt.Errorf("check takeover eligibility for delegation node %q: %w", node.ID, readinessErr)
				}
				applyTakeoverReadiness(&assignment, child, readiness)
			}
			activeAssignments = append(activeAssignments, assignment)
			byNode[node.ID] = assignment
		}
		for _, archived := range plan.RejectedHistory {
			child, hasChild := byID[archived.ChildID]
			if hasChild {
				usedChildren[child.ID] = true
			}
			current, hasCurrent := currentDelegationAttempt(plan, archived)
			currentAssignment, hasCurrentAssignment := byNode[current.ID]
			view.Assignments = append(view.Assignments, projectArchivedRejection(archived, child, hasChild, current, hasCurrent && hasCurrentAssignment, currentAssignment, now))
			for _, prior := range archived.History {
				priorChild, hasPriorChild := byID[prior.ChildID]
				if hasPriorChild {
					usedChildren[priorChild.ID] = true
				}
				view.Assignments = append(view.Assignments, projectArchivedAttempt(archived, current, hasCurrent && hasCurrentAssignment, prior, priorChild, hasPriorChild, now))
			}
		}
		for _, node := range plan.Nodes {
			for _, archived := range node.History {
				child, hasChild := byID[archived.ChildID]
				if hasChild {
					usedChildren[child.ID] = true
				}
				view.Assignments = append(view.Assignments, projectArchivedAttempt(node, node, true, archived, child, hasChild, now))
			}
		}
		view.Assignments = append(view.Assignments, activeAssignments...)
		view.Plan.State, view.Plan.NextAction = projectPlanState(plan.Decision, view.Assignments)
	}
	for _, child := range children {
		if usedChildren[child.ID] {
			continue
		}
		view.Assignments = append(view.Assignments, projectLegacyChild(child, now))
	}
	if view.NoProgress != nil {
		view.NoProgress.AvailableActions = preferredNoProgressActions(noProgressActionsForAssignments(view.Assignments), view.NoProgress.NextAction)
	}
	return view, nil
}

func applyTakeoverReadiness(assignment *SupervisionAssignment, child Child, readiness takeoverChildReadiness) {
	switch readiness {
	case takeoverChildIneligible:
		assignment.Reason = "takeover_unavailable"
		assignment.NextAction = "review_or_replan"
	case takeoverChildMissing:
		assignment.Reason = "child_record_missing"
		assignment.NextAction = "review_or_replan"
	case takeoverChildActive:
		switch child.Status {
		case ChildQueued:
			assignment.Reason = "child_queued"
			assignment.NextAction = "wait_for_child_start"
		case ChildRunning:
			assignment.Reason = "child_running"
			assignment.NextAction = "monitor_child"
		case ChildWaitingApproval:
			assignment.Reason = "approval_required"
			assignment.NextAction = "resolve_child_approval"
		case ChildInterrupted:
			assignment.Reason = "execution_interrupted"
			assignment.NextAction = "resume_parent_explicitly"
		default:
			assignment.Reason = "child_not_settled"
			assignment.NextAction = "review_or_replan"
		}
	case takeoverChildEffectUncertain:
		assignment.Reason = "uncertain_effect"
		assignment.NextAction = "reconcile_uncertain_effect"
	}
}

func safePlanDecision(decision string) string {
	switch decision {
	case "local", "delegate":
		return decision
	default:
		return "unknown"
	}
}

func safePlanReason(decision string) string {
	if decision == "local" {
		return "local_execution_selected"
	}
	if decision == "delegate" {
		return "delegation_selected"
	}
	return "plan_state_unknown"
}

func hasAcceptedDependencies(node DelegationNode, nodes []DelegationNode) bool {
	plan := DelegationPlan{Nodes: nodes}
	for _, dependency := range node.DependsOn {
		if !delegationDependencyAccepted(plan, dependency) {
			return false
		}
	}
	return true
}

func hasAbandonedDependency(node DelegationNode, nodes []DelegationNode) bool {
	byID := make(map[string]DelegationNode, len(nodes))
	for _, candidate := range nodes {
		byID[candidate.ID] = candidate
	}
	var reachesAbandoned func(string, map[string]bool) bool
	reachesAbandoned = func(id string, visited map[string]bool) bool {
		if visited[id] {
			return false
		}
		visited[id] = true
		dependency, ok := byID[id]
		if !ok {
			return false
		}
		if dependency.State == "abandoned" {
			if dependency.AlternativeGroup == "" {
				return true
			}
			for _, sibling := range nodes {
				if sibling.AlternativeGroup != dependency.AlternativeGroup {
					continue
				}
				if sibling.State == "accepted" || sibling.State != "abandoned" && !reachesAbandoned(sibling.ID, maps.Clone(visited)) {
					return false
				}
			}
			return true
		}
		for _, ancestorID := range dependency.DependsOn {
			if reachesAbandoned(ancestorID, visited) {
				return true
			}
		}
		return false
	}
	for _, dependencyID := range node.DependsOn {
		if reachesAbandoned(dependencyID, make(map[string]bool, len(nodes))) {
			return true
		}
	}
	return false
}

func projectDelegationAssignment(node DelegationNode, child Child, hasChild, dependenciesAccepted, dependencyAbandoned bool, now time.Time) SupervisionAssignment {
	state := node.State
	if hasChild && (state == "" || state == "pending" || state == "queued" || state == "running" || state == "blocked_approval") {
		state = childPlanState(child.Status)
	}
	if state == "pending" && dependencyAbandoned {
		state = "blocked_dependency"
	}
	attempt := node.Attempt
	if hasChild && attempt == 0 {
		attempt = 1
	}
	childDelivery := ""
	if hasChild {
		childDelivery = classifyChildDelivery(child, node.DeliveryContractVersion)
	} else if node.Owner == "child" && node.DeliveryContractVersion > 0 && state == "review" {
		childDelivery = "invalid"
	}
	assignment := SupervisionAssignment{
		NodeID:           node.ID,
		AssignmentOwner:  node.Owner,
		Optional:         node.Optional,
		AlternativeGroup: node.AlternativeGroup,
		SupersededBy:     node.SupersededBy,
		State:            state,
		DeliveryState:    deliveryStateForPlanState(state),
		AbandonedBy:      node.AbandonedBy,
		AbandonReason:    node.AbandonReason,
		Attempt:          attempt,
	}
	if node.Owner == "child" && node.DeliveryContractVersion > 0 && state == "review" {
		assignment.DeliveryState = "invalid"
	} else if node.DeliveryState != "" {
		assignment.DeliveryState = node.DeliveryState
	}
	if hasChild {
		assignment.RunID = child.ID
		assignment.RunState = string(child.Status)
		assignment.Elapsed = childElapsed(child, now)
		if child.Status != ChildCanceled && !child.retryAt.IsZero() {
			retryAt := child.retryAt
			assignment.RetryAt = &retryAt
		}
		assignment.Evidence = childEvidenceForState(child, childDelivery)
		if node.State != "accepted" && node.State != "rejected" {
			assignment.DeliveryState = childDelivery
		}
	}
	assignment.Reason, assignment.NextAction = assignmentReasonAction(state, child, hasChild, dependenciesAccepted, node.Optional, now)
	if node.Owner == "parent" && state == "rejected" {
		assignment.Reason = "parent_attempt_rejected"
		assignment.NextAction = "review_or_replan"
	}
	if state != "abandoned" && state != "superseded" && node.Owner == "child" && node.State != "accepted" && node.State != "rejected" {
		if !requiredRecoveryAction(assignment.NextAction) {
			switch childDelivery {
			case "partial":
				assignment.Reason = "partial_delivery"
				assignment.NextAction = "inspect_evidence_and_review"
			case "invalid":
				assignment.Reason = "invalid_delivery"
				if hasChild && child.Status == ChildCompleted && max(child.DeliveryContractVersion, node.DeliveryContractVersion) > 0 {
					_, assignment.DeliveryDiagnostic = validateStructuredDelivery(child.Outcome)
				}
				assignment.NextAction = "reject_or_replan"
			case "refused":
				assignment.Reason = "provider_refusal"
				assignment.NextAction = "reject_or_replan"
			case "blocked", "failure", "canceled":
				assignment.Reason = "delivery_" + childDelivery
				assignment.NextAction = "review_or_replan"
			}
		}
	}
	takeoverEligible := takeoverAssignmentEligible(node)
	if takeoverEligible && !requiredRecoveryAction(assignment.NextAction) && invalidDeliveryCount(node, assignment.DeliveryState) >= 2 {
		assignment.Reason = "repeated_invalid_delivery"
		assignment.NextAction = "takeover_preferred_or_change_retry_strategy"
	} else if takeoverEligible && !requiredRecoveryAction(assignment.NextAction) && rejectedDeliveryCount(node) >= 2 {
		assignment.Reason = "repeated_rejection"
		assignment.NextAction = "takeover_preferred_or_change_retry_strategy"
	}
	if takeoverEligible && node.State == "blocked" && assignment.NextAction == "review_or_replan" {
		assignment.Reason = "takeover_available"
		assignment.NextAction = "takeover_or_replan"
	}
	if node.Owner == "parent" && state == "running" {
		assignment.Reason = "parent_work_active"
		assignment.NextAction = "continue_parent_work"
	}
	if node.State == "accepted" {
		assignment.ReviewDecision = "accepted"
		if strings.TrimSpace(node.Evidence) != "" {
			assignment.Evidence = EvidenceProjection{Available: true, Kind: "parent_review"}
		}
	}
	if node.State == "rejected" && strings.TrimSpace(node.Rejected) != "" && !assignment.Evidence.Available {
		assignment.Evidence = EvidenceProjection{Available: true, Kind: "review_recorded"}
	}
	if node.State == "rejected" {
		assignment.ReviewDecision = "rejected"
	}
	return assignment
}

func invalidDeliveryCount(node DelegationNode, currentDelivery string) int {
	count := 0
	for _, attempt := range node.History {
		if attempt.DeliveryState == "invalid" {
			count++
		}
	}
	if node.Owner == "child" && currentDelivery == "invalid" {
		count++
	}
	return count
}

func rejectedDeliveryCount(node DelegationNode) int {
	count := 0
	for _, attempt := range node.History {
		if attempt.State == "rejected" {
			count++
		}
	}
	if node.State == "rejected" {
		count++
	}
	return count
}

func requiredRecoveryAction(action string) bool {
	switch action {
	case "resolve_child_approval", "reconcile_uncertain_effect", "wait_for_retry", "resume_parent_explicitly":
		return true
	default:
		return false
	}
}

func projectArchivedRejection(node DelegationNode, child Child, hasChild bool, current DelegationNode, hasCurrent bool, currentAssignment SupervisionAssignment, now time.Time) SupervisionAssignment {
	deliveryState := node.DeliveryState
	if deliveryState == "" {
		deliveryState = deliveryStateForPlanState(node.State)
	}
	assignment := SupervisionAssignment{
		NodeID:          node.ID,
		AssignmentOwner: node.Owner,
		State:           "rejected",
		DeliveryState:   deliveryState,
		ReviewDecision:  "rejected",
		Archived:        true,
		Attempt:         node.Attempt,
		Reason:          "rejected_archived",
		NextAction:      "inspect_history_and_current_attempt",
		Evidence:        EvidenceProjection{Available: strings.TrimSpace(node.Rejected) != "", Kind: "review_recorded"},
	}
	if hasChild {
		assignment.RunID = child.ID
		assignment.RunState = string(child.Status)
		assignment.Elapsed = childElapsed(child, now)
		assignment.Evidence = childEvidence(child)
		if node.DeliveryState == "" {
			assignment.DeliveryState = classifyChildDelivery(child, node.DeliveryContractVersion)
			assignment.Evidence = childEvidenceForState(child, assignment.DeliveryState)
		}
		if assignment.Attempt == 0 {
			assignment.Attempt = 1
		}
	}
	if hasCurrent {
		assignment.CurrentNodeID = current.ID
		assignment.CurrentAttempt = current.Attempt
		assignment.CurrentOwner = currentAssignment.AssignmentOwner
		if currentAssignment.Attempt > assignment.CurrentAttempt {
			assignment.CurrentAttempt = currentAssignment.Attempt
		}
	}
	return assignment
}

func projectArchivedAttempt(node, current DelegationNode, hasCurrent bool, prior DelegationAttempt, child Child, hasChild bool, now time.Time) SupervisionAssignment {
	deliveryState := prior.DeliveryState
	if deliveryState == "" {
		if hasChild {
			deliveryState = classifyChildDelivery(child, node.DeliveryContractVersion)
		} else {
			deliveryState = deliveryStateForPlanState(prior.State)
		}
	}
	assignment := SupervisionAssignment{
		NodeID:          node.ID,
		AssignmentOwner: prior.Owner,
		State:           prior.State,
		DeliveryState:   deliveryState,
		ReviewDecision:  reviewDecisionForState(prior.State),
		Archived:        true,
		Reason:          "attempt_archived",
		Attempt:         prior.Attempt,
		NextAction:      "inspect_history_and_current_attempt",
		Evidence:        EvidenceProjection{Available: strings.TrimSpace(prior.Evidence+prior.Rejected) != "", Kind: "review_recorded"},
	}
	if hasCurrent {
		assignment.CurrentNodeID = current.ID
		assignment.CurrentAttempt = current.Attempt
		assignment.CurrentOwner = current.Owner
	}
	if hasChild {
		if assignment.Attempt == 0 {
			assignment.Attempt = 1
		}
		assignment.RunID = child.ID
		assignment.RunState = string(child.Status)
		assignment.Elapsed = childElapsed(child, now)
		if prior.DeliveryState == "" {
			assignment.Evidence = childEvidenceForState(child, deliveryState)
		} else {
			assignment.Evidence = childEvidence(child)
		}
	}
	return assignment
}

func deliveryStateForPlanState(state string) string {
	switch state {
	case "accepted":
		return "ready_for_review"
	case "abandoned":
		return "abandoned"
	case "superseded":
		return "canceled"
	case "blocked_dependency":
		return "blocked"
	case "rejected":
		return "ready_for_review"
	case "review":
		return "ready_for_review"
	case "pending":
		return "pending"
	case "queued", "running":
		return "in_progress"
	case "blocked", "blocked_approval", "interrupted", "canceled":
		return "blocked"
	default:
		return "unknown"
	}
}

func childDeliveryState(child Child) string {
	return classifyChildDelivery(child, child.DeliveryContractVersion)
}

func reviewDecisionForState(state string) string {
	if state == "accepted" || state == "rejected" {
		return state
	}
	return ""
}

func projectLegacyChild(child Child, now time.Time) SupervisionAssignment {
	attempt := child.attempt
	if attempt == 0 {
		attempt = 1 // Legacy records predate persisted attempt numbers.
	}
	state := childPlanState(child.Status)
	assignment := SupervisionAssignment{
		Elapsed: childElapsed(child, now), RunID: child.ID, State: state, RunState: string(child.Status), AssignmentOwner: "child",
		DeliveryState: childDeliveryState(child), Attempt: attempt, Evidence: childEvidence(child), Legacy: true,
	}
	if child.Status != ChildCanceled && !child.retryAt.IsZero() {
		retryAt := child.retryAt
		assignment.RetryAt = &retryAt
	}
	assignment.Reason, assignment.NextAction = assignmentReasonAction(state, child, true, true, false, now)
	return assignment
}

func childElapsed(child Child, now time.Time) *time.Duration {
	if child.StartedAt.IsZero() {
		return nil
	}
	end := child.FinishedAt
	if child.Status == ChildRunning {
		end = now
	}
	if end.Before(child.StartedAt) {
		return nil
	}
	elapsed := end.Sub(child.StartedAt)
	return &elapsed
}

func childPlanState(status ChildStatus) string {
	switch status {
	case ChildQueued:
		return "queued"
	case ChildRunning:
		return "running"
	case ChildWaitingApproval:
		return "blocked_approval"
	case ChildCompleted:
		return "review"
	case ChildFailed:
		return "blocked"
	case ChildCanceled:
		return "canceled"
	case ChildInterrupted:
		return "interrupted"
	default:
		return "unknown"
	}
}

func childEvidence(child Child) EvidenceProjection {
	return childEvidenceForState(child, childDeliveryState(child))
}

func childEvidenceForState(child Child, deliveryState string) EvidenceProjection {
	switch deliveryState {
	case "refused":
		return EvidenceProjection{Available: true, Kind: "provider_signal", Checkpoint: child.Outcome.Checkpoint}
	case "invalid":
		return EvidenceProjection{Available: true, Kind: "invalid_delivery", Checkpoint: child.Outcome.Checkpoint}
	case "blocked":
		if child.Status == ChildCompleted {
			return EvidenceProjection{Available: true, Kind: "delivery_blocker", Checkpoint: child.Outcome.Checkpoint}
		}
	case "failure":
		if child.Error != "" {
			return EvidenceProjection{Available: true, Kind: "execution_error", Checkpoint: child.Outcome.Checkpoint}
		}
	case "canceled":
		return EvidenceProjection{Available: true, Kind: "run_state", Checkpoint: child.Outcome.Checkpoint}
	}
	if child.Outcome.State == "" && child.Outcome.Checkpoint == 0 && child.Outcome.Text == "" && len(child.Outcome.StructuredOutput) == 0 && len(child.LegacyResult) == 0 {
		return EvidenceProjection{}
	}
	kind := "execution_outcome"
	if child.Outcome.State == "completed" || child.Status == ChildCompleted {
		kind = "child_result"
	}
	return EvidenceProjection{Available: true, Kind: kind, Checkpoint: child.Outcome.Checkpoint}
}

func assignmentReasonAction(state string, child Child, hasChild, dependenciesAccepted, optional bool, now time.Time) (string, string) {
	if state == "superseded" {
		return "alternative_satisfied", "continue_dependent_work"
	}
	if state == "abandoned" {
		return "assignment_abandoned", "inspect_abandonment"
	}
	if state == "blocked_dependency" {
		if optional {
			return "required_dependency_abandoned", "revise_or_close_assignment"
		}
		return "required_dependency_abandoned", "revise_plan"
	}
	if hasChild {
		switch child.Outcome.State {
		case "in_doubt":
			return "uncertain_effect", "reconcile_uncertain_effect"
		case "recovery_blocked":
			return "recovery_attempts_exhausted", "review_or_replan"
		case "awaiting_approval", "waiting_approval":
			return "approval_required", "resolve_child_approval"
		}
		if child.ExplicitCancel {
			return "explicitly_canceled", "review_or_replan"
		}
		if child.Status != ChildCanceled && !child.retryAt.IsZero() && child.retryAt.After(now) {
			return "retry_scheduled", "wait_for_retry"
		}
	}
	switch state {
	case "pending":
		if !dependenciesAccepted {
			return "dependencies_not_accepted", "wait_for_dependencies"
		}
		return "ready_for_admission", "schedule_ready_work"
	case "queued":
		return "waiting_for_capacity", "wait_for_child_start"
	case "running":
		return "child_running", "monitor_child"
	case "interrupted":
		return "execution_interrupted", "resume_parent_explicitly"
	case "review":
		return "awaiting_parent_review", "inspect_evidence_and_review"
	case "accepted":
		return "accepted_by_parent", "continue_dependent_work"
	case "rejected":
		return "returned_by_parent", "request_correction_retry_or_takeover"
	case "blocked_approval":
		return "approval_required", "resolve_child_approval"
	case "blocked":
		return "child_failed", "review_or_replan"
	case "canceled":
		return "child_canceled", "review_or_replan"
	case "local":
		return "local_execution_selected", "continue_locally"
	default:
		return "state_unknown", "inspect_supervision_state"
	}
}

func projectPlanState(decision string, assignments []SupervisionAssignment) (string, string) {
	if decision == "local" {
		return "local", "continue_locally"
	}
	if decision != "delegate" {
		return "unknown", "inspect_supervision_state"
	}
	activeCount := 0
	for _, assignment := range assignments {
		if !assignment.Archived {
			activeCount++
		}
	}
	if activeCount == 0 {
		return "planned", "inspect_supervision_state"
	}
	for _, assignment := range assignments {
		if !assignment.Archived && (assignment.State == "blocked" || assignment.State == "blocked_dependency" || assignment.State == "blocked_approval" || assignment.State == "rejected" || assignment.State == "interrupted" || assignment.State == "canceled") {
			return "blocked", assignment.NextAction
		}
	}
	for _, assignment := range assignments {
		if !assignment.Archived && assignment.State == "review" && (assignment.DeliveryState == "invalid" || assignment.DeliveryState == "refused") {
			return "review", assignment.NextAction
		}
	}
	for _, assignment := range assignments {
		if !assignment.Archived && assignment.State == "review" {
			return "review", "inspect_evidence_and_review"
		}
	}
	anyAbandoned := false
	for _, assignment := range assignments {
		if assignment.Archived {
			continue
		}
		if assignment.State == "abandoned" {
			anyAbandoned = true
			continue
		}
		if assignment.State != "accepted" && assignment.State != "superseded" {
			return "in_progress", assignment.NextAction
		}
	}
	if anyAbandoned {
		return "closed", "inspect_abandonment"
	}
	return "accepted", "continue_dependent_work"
}

func safeEventPayload(payload json.RawMessage) (json.RawMessage, []string) {
	var value any
	if json.Unmarshal(payload, &value) != nil {
		return payload, nil
	}
	tools := map[string]bool{}
	ownershipRedacted := false
	var scrub func(any, bool) any
	scrub = func(current any, inMessage bool) any {
		switch typed := current.(type) {
		case map[string]any:
			before := len(tools)
			for key, child := range typed {
				if privateOwnershipField(key) {
					delete(typed, key)
					ownershipRedacted = true
					continue
				}
				switch key {
				case "tool_call":
					if call, ok := child.(map[string]any); ok {
						if name, ok := call["name"].(string); ok && strings.HasPrefix(name, "subagent_") {
							tools[name] = true
							typed[key] = map[string]any{"id": safeToolCallID(call["id"]), "name": name}
							continue
						}
					}
				case "tool_result":
					if result, ok := child.(map[string]any); ok {
						if name, ok := result["tool_name"].(string); ok && strings.HasPrefix(name, "subagent_") {
							tools[name] = true
							typed[key] = map[string]any{
								"tool_call_id": safeToolCallID(result["tool_call_id"]),
								"tool_name":    name,
								"is_error":     result["is_error"] == true,
							}
							continue
						}
					}
				case "tool_progress":
					if progress, ok := child.(map[string]any); ok {
						if name, ok := progress["tool_name"].(string); ok && strings.HasPrefix(name, "subagent_") {
							tools[name] = true
							typed[key] = map[string]any{"tool_call_id": safeToolCallID(progress["tool_call_id"]), "tool_name": name}
							continue
						}
					}
				case "tool_calls":
					typed[key] = sanitizeMessageToolCalls(child, tools)
					continue
				}
				typed[key] = scrub(child, inMessage || key == "message")
			}
			if inMessage && len(tools) > before {
				if _, hasContent := typed["content"]; hasContent {
					typed["content"] = []any{}
				}
			}
			return typed
		case []any:
			for i := range typed {
				typed[i] = scrub(typed[i], inMessage)
			}
			return typed
		default:
			return current
		}
	}
	value = scrub(value, false)
	if len(tools) == 0 && !ownershipRedacted {
		return payload, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return payload, nil
	}
	used := make([]string, 0, len(tools))
	for name := range tools {
		used = append(used, name)
	}
	return encoded, used
}

func safeToolCallID(value any) string {
	id, _ := value.(string)
	if id == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(id))
	return "subagent-call-" + hex.EncodeToString(digest[:16])
}

func privateOwnershipField(key string) bool {
	key = strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", ""))
	switch key {
	case "owner", "ownerid", "ownertoken", "leaseowner", "leaseexpiresat",
		"toolownerid", "toolownergeneration", "runtimeviewid", "runtimeviewinstanceid",
		"runnonce", "idempotencykey", "correlationid":
		return true
	default:
		return false
	}
}

func sanitizeMessageToolCalls(value any, tools map[string]bool) any {
	calls, ok := value.([]any)
	if !ok {
		return value
	}
	copyCalls := make([]any, 0, len(calls))
	for _, raw := range calls {
		call, ok := raw.(map[string]any)
		if !ok {
			copyCalls = append(copyCalls, raw)
			continue
		}
		function, _ := call["function"].(map[string]any)
		name, _ := function["name"].(string)
		if name == "" {
			name, _ = call["name"].(string)
		}
		if !strings.HasPrefix(name, "subagent_") {
			copyCalls = append(copyCalls, raw)
			continue
		}
		tools[name] = true
		id := safeToolCallID(call["id"])
		if _, nested := call["function"]; nested {
			copyCalls = append(copyCalls, map[string]any{"id": id, "function": map[string]any{"name": name}})
		} else {
			copyCalls = append(copyCalls, map[string]any{"id": id, "name": name})
		}
	}
	return copyCalls
}

func safeEventEnvelope(event agent.EventEnvelope) (agent.EventEnvelope, []string) {
	payload, names := safeEventPayload(event.Payload)
	event.Payload = payload
	if len(names) > 0 {
		event.IdempotencyKey = ""
		event.CorrelationID = ""
		if event.Error != nil {
			event.Error = &agent.EventError{
				Code: event.Error.Code, Message: "delegation event failed", Retryable: event.Error.Retryable,
			}
		}
	}
	return event, names
}

func isSupervisionMutation(names []string) bool {
	for _, name := range names {
		switch name {
		case "subagent_plan", "subagent_review", "subagent_takeover", "subagent_retry", "subagent_close", "subagent_spawn", "subagent_wait", "subagent_cancel":
			return true
		}
	}
	return false
}
