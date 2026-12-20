package execution

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type DelegationLifecycleEvent struct {
	Sequence          uint64     `json:"sequence"`
	PlanID            string     `json:"plan_id"`
	PlanRevision      uint64     `json:"plan_revision"`
	NodeID            string     `json:"node_id,omitempty"`
	ReplacementNodeID string     `json:"replacement_node_id,omitempty"`
	Attempt           uint64     `json:"attempt,omitempty"`
	RunID             string     `json:"run_id"`
	Type              string     `json:"type"`
	Code              string     `json:"code"`
	Count             int        `json:"count,omitempty"`
	Threshold         int        `json:"threshold,omitempty"`
	At                *time.Time `json:"at,omitempty"`
}

func (w *Work) DelegationEvents(ctx context.Context, parent string) ([]DelegationLifecycleEvent, error) {
	plan, err := w.GetDelegationPlan(ctx, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return []DelegationLifecycleEvent{}, nil
	}
	if err != nil {
		return nil, err
	}
	events := append([]DelegationLifecycleEvent(nil), plan.LifecycleEvents...)
	if len(events) == 0 {
		events = deriveDelegationLifecycleEvents(plan)
	}
	if diagnostic, diagnosticErr := w.delegationNoProgress(ctx, parent); diagnosticErr != nil {
		return nil, diagnosticErr
	} else if diagnostic != nil && !hasNoProgressEvent(events, diagnostic) {
		events = append(events, DelegationLifecycleEvent{
			Sequence:     uint64(len(events) + 1),
			PlanID:       plan.ParentID,
			PlanRevision: plan.Revision,
			RunID:        plan.ParentID,
			Type:         "no_progress",
			Code:         safeNoProgressKind(diagnostic.Kind),
			Count:        diagnostic.Count,
			Threshold:    diagnostic.Threshold,
		})
	}
	return sanitizeDelegationLifecycleEvents(plan, events), nil
}

func sanitizeDelegationLifecycleEvents(plan DelegationPlan, events []DelegationLifecycleEvent) []DelegationLifecycleEvent {
	nodeIDs := make(map[string]bool)
	runIDs := map[string]bool{plan.ParentID: true}
	for _, node := range plan.Nodes {
		nodeIDs[node.ID] = true
		if node.ChildID != "" {
			runIDs[node.ChildID] = true
		}
		for _, attempt := range node.History {
			if attempt.ChildID != "" {
				runIDs[attempt.ChildID] = true
			}
		}
	}
	for _, node := range plan.RejectedHistory {
		nodeIDs[node.ID] = true
		if node.ChildID != "" {
			runIDs[node.ChildID] = true
		}
		for _, attempt := range node.History {
			if attempt.ChildID != "" {
				runIDs[attempt.ChildID] = true
			}
		}
	}
	safe := make([]DelegationLifecycleEvent, 0, len(events))
	for _, event := range events {
		code, valid := safeDelegationEventCode(event.Type, event.Code)
		if !valid {
			continue
		}
		event.Sequence = uint64(len(safe) + 1)
		event.PlanID = plan.ParentID
		if event.PlanRevision == 0 || event.PlanRevision > plan.Revision {
			event.PlanRevision = plan.Revision
		}
		if !nodeIDs[event.NodeID] {
			event.NodeID = ""
		}
		if !nodeIDs[event.ReplacementNodeID] {
			event.ReplacementNodeID = ""
		}
		if !runIDs[event.RunID] {
			event.RunID = plan.ParentID
		}
		if event.NodeID != "" && event.Attempt == 0 {
			event.Attempt = 1
		}
		event.Code = code
		safe = append(safe, event)
	}
	return safe
}

func safeDelegationEventCode(eventType, code string) (string, bool) {
	switch eventType {
	case "plan_decided", "plan_revised":
		if code == "decision_local" || code == "decision_delegate" || code == "decision_unknown" {
			return code, true
		}
	case "assignment_admitted":
		if code == "owner_child" || code == "owner_parent" || code == "owner_unknown" {
			return code, true
		}
	case "assignment_pending":
		return "pending", code == "pending"
	case "assignment_queued":
		return "queued", code == "queued"
	case "assignment_started":
		return "running", code == "running"
	case "delivery_ready_for_review", "assignment_rejected":
		safe := safeDeliveryCode(code)
		return safe, safe == code
	case "assignment_accepted":
		return "accepted", code == "accepted"
	case "assignment_closed":
		return "abandoned", code == "abandoned"
	case "assignment_blocked":
		switch code {
		case "child_blocked", "approval_required", "dependency_abandoned", "execution_interrupted":
			return code, true
		}
	case "assignment_resolved":
		return "canceled", code == "canceled"
	case "assignment_retried":
		if code == "retry_scheduled" || code == "attempt_advanced" {
			return code, true
		}
	case "assignment_transferred":
		return "owner_parent", code == "owner_parent"
	case "assignment_replanned":
		return "superseded", code == "superseded"
	case "assignment_run_bound":
		return "child_run", code == "child_run"
	case "wait_started":
		return "child_wait", code == "child_wait"
	case "wait_resolved":
		switch code {
		case "completed", "failed", "canceled", "approval_required", "interrupted", "pending", "wait_canceled", "unknown":
			return code, true
		}
	case "recovery_started":
		return "resume_requested", code == "resume_requested"
	case "recovery_resolved":
		switch code {
		case "recovered", "recovery_blocked", "recovery_canceled", "uncertain_effect":
			return code, true
		}
	case "no_progress":
		safe := safeNoProgressKind(code)
		return safe, safe == code
	}
	return "", false
}

func appendDelegationPlanDelta(before DelegationPlan, after *DelegationPlan) {
	if len(after.LifecycleEvents) == 0 && len(before.LifecycleEvents) > 0 {
		after.LifecycleEvents = append([]DelegationLifecycleEvent(nil), before.LifecycleEvents...)
	} else if len(after.LifecycleEvents) == 0 && before.Revision > 0 {
		after.LifecycleEvents = deriveDelegationLifecycleEvents(before)
	}
	if before.Revision == 0 && after.Revision > 0 {
		appendDelegationLifecycleEvent(after, "plan_decided", "decision_"+safePlanDecision(after.Decision), "", "", 0, "", 0)
	} else if after.Revision != before.Revision {
		appendDelegationLifecycleEvent(after, "plan_revised", "decision_"+safePlanDecision(after.Decision), "", "", 0, "", 0)
	}
	priorNodes := make(map[string]DelegationNode, len(before.Nodes))
	for _, node := range before.Nodes {
		priorNodes[node.ID] = node
	}
	for _, node := range after.Nodes {
		prior, existed := priorNodes[node.ID]
		if !existed {
			appendDelegationLifecycleEvent(after, "assignment_admitted", safeOwnerCode(node.Owner), node.ID, "", delegationAttempt(node.Attempt), node.ChildID, 0)
			appendDelegationStateEvent(after, node)
			continue
		}
		for i := len(prior.History); i < len(node.History); i++ {
			attempt := node.History[i]
			if attempt.RetryRevision > 0 {
				appendDelegationLifecycleEvent(after, "assignment_retried", "retry_scheduled", node.ID, "", delegationAttempt(attempt.Attempt), attempt.ChildID, attempt.RetryRevision)
			}
			if attempt.TakeoverRevision > 0 {
				appendDelegationLifecycleEvent(after, "assignment_transferred", "owner_parent", node.ID, "", delegationAttempt(attempt.Attempt), attempt.ChildID, attempt.TakeoverRevision)
			}
		}
		if prior.Attempt != node.Attempt && node.Attempt > prior.Attempt && len(node.History) == len(prior.History) {
			appendDelegationLifecycleEvent(after, "assignment_retried", "attempt_advanced", node.ID, "", delegationAttempt(node.Attempt), node.ChildID, 0)
		}
		if prior.ChildID != node.ChildID && node.ChildID != "" {
			appendDelegationLifecycleEvent(after, "assignment_run_bound", "child_run", node.ID, "", delegationAttempt(node.Attempt), node.ChildID, 0)
		}
		if prior.State != node.State {
			appendDelegationStateEvent(after, node)
		}
	}
	for i := len(before.RejectedHistory); i < len(after.RejectedHistory); i++ {
		node := after.RejectedHistory[i]
		appendDelegationLifecycleEvent(after, "assignment_replanned", "superseded", node.ID, node.SupersededBy, delegationAttempt(node.Attempt), node.ChildID, after.Revision)
	}
}

func cloneDelegationPlanForEvents(plan DelegationPlan) DelegationPlan {
	copyPlan := plan
	copyPlan.Nodes = append([]DelegationNode(nil), plan.Nodes...)
	for i := range copyPlan.Nodes {
		copyPlan.Nodes[i].History = append([]DelegationAttempt(nil), plan.Nodes[i].History...)
	}
	copyPlan.RejectedHistory = append([]DelegationNode(nil), plan.RejectedHistory...)
	copyPlan.LifecycleEvents = append([]DelegationLifecycleEvent(nil), plan.LifecycleEvents...)
	return copyPlan
}

func appendDelegationStateEvent(plan *DelegationPlan, node DelegationNode) {
	typeName, code := delegationStateEvent(node.State, node.DeliveryState)
	if typeName == "" {
		return
	}
	appendDelegationLifecycleEvent(plan, typeName, code, node.ID, "", delegationAttempt(node.Attempt), node.ChildID, 0)
}

func delegationStateEvent(state, delivery string) (string, string) {
	switch state {
	case "pending":
		return "assignment_pending", "pending"
	case "queued":
		return "assignment_queued", "queued"
	case "running":
		return "assignment_started", "running"
	case "review":
		return "delivery_ready_for_review", safeDeliveryCode(delivery)
	case "accepted":
		return "assignment_accepted", "accepted"
	case "rejected":
		return "assignment_rejected", safeDeliveryCode(delivery)
	case "abandoned":
		return "assignment_closed", "abandoned"
	case "blocked":
		return "assignment_blocked", "child_blocked"
	case "blocked_approval":
		return "assignment_blocked", "approval_required"
	case "blocked_dependency":
		return "assignment_blocked", "dependency_abandoned"
	case "interrupted":
		return "assignment_blocked", "execution_interrupted"
	case "canceled":
		return "assignment_resolved", "canceled"
	default:
		return "", ""
	}
}

func appendDelegationLifecycleEvent(plan *DelegationPlan, eventType, code, nodeID, replacementNodeID string, attempt uint64, runID string, revision uint64) {
	if runID == "" {
		runID = plan.ParentID
	}
	if revision == 0 {
		revision = plan.Revision
	}
	now := time.Now().UTC()
	plan.LifecycleEvents = append(plan.LifecycleEvents, DelegationLifecycleEvent{
		Sequence:          uint64(len(plan.LifecycleEvents) + 1),
		PlanID:            plan.ParentID,
		PlanRevision:      revision,
		NodeID:            nodeID,
		ReplacementNodeID: replacementNodeID,
		Attempt:           attempt,
		RunID:             runID,
		Type:              eventType,
		Code:              code,
		At:                &now,
	})
}

func deriveDelegationLifecycleEvents(plan DelegationPlan) []DelegationLifecycleEvent {
	derived := DelegationPlan{ParentID: plan.ParentID, Revision: plan.Revision}
	if plan.Revision > 0 {
		appendDelegationLifecycleEvent(&derived, "plan_decided", "decision_"+safePlanDecision(plan.Decision), "", "", 0, plan.ParentID, plan.Revision)
	}
	for _, node := range plan.RejectedHistory {
		appendDerivedNodeEvents(&derived, node)
		appendDelegationLifecycleEvent(&derived, "assignment_replanned", "superseded", node.ID, node.SupersededBy, delegationAttempt(node.Attempt), node.ChildID, plan.Revision)
	}
	for _, node := range plan.Nodes {
		appendDerivedNodeEvents(&derived, node)
	}
	for i := range derived.LifecycleEvents {
		derived.LifecycleEvents[i].At = nil
	}
	return derived.LifecycleEvents
}

func appendDerivedNodeEvents(plan *DelegationPlan, node DelegationNode) {
	for _, attempt := range node.History {
		appendDelegationLifecycleEvent(plan, "assignment_admitted", safeOwnerCode(attempt.Owner), node.ID, "", delegationAttempt(attempt.Attempt), attempt.ChildID, plan.Revision)
		if typeName, code := delegationStateEvent(attempt.State, attempt.DeliveryState); typeName != "" {
			appendDelegationLifecycleEvent(plan, typeName, code, node.ID, "", delegationAttempt(attempt.Attempt), attempt.ChildID, plan.Revision)
		}
		if attempt.RetryRevision > 0 {
			appendDelegationLifecycleEvent(plan, "assignment_retried", "retry_scheduled", node.ID, "", delegationAttempt(attempt.Attempt), attempt.ChildID, attempt.RetryRevision)
		}
		if attempt.TakeoverRevision > 0 {
			appendDelegationLifecycleEvent(plan, "assignment_transferred", "owner_parent", node.ID, "", delegationAttempt(attempt.Attempt), attempt.ChildID, attempt.TakeoverRevision)
		}
	}
	appendDelegationLifecycleEvent(plan, "assignment_admitted", safeOwnerCode(node.Owner), node.ID, "", delegationAttempt(node.Attempt), node.ChildID, plan.Revision)
	appendDelegationStateEvent(plan, node)
}

func safeOwnerCode(owner string) string {
	switch owner {
	case "child":
		return "owner_child"
	case "parent":
		return "owner_parent"
	default:
		return "owner_unknown"
	}
}

func safeDeliveryCode(delivery string) string {
	switch delivery {
	case "ready_for_review", "partial", "blocked", "failure", "canceled", "invalid", "refused", "in_progress", "pending", "abandoned":
		return delivery
	default:
		return "delivery_unknown"
	}
}

func safeNoProgressKind(kind string) string {
	switch kind {
	case "repeated_error", "stale_review_attempt", "equivalent_replanning", "equivalent_review":
		return kind
	default:
		return "other"
	}
}

func delegationAttempt(attempt uint64) uint64 {
	if attempt == 0 {
		return 1
	}
	return attempt
}

func safeChildWaitCode(status ChildStatus) string {
	switch status {
	case ChildCompleted:
		return "completed"
	case ChildFailed:
		return "failed"
	case ChildCanceled:
		return "canceled"
	case ChildWaitingApproval:
		return "approval_required"
	case ChildInterrupted:
		return "interrupted"
	case ChildQueued, ChildRunning:
		return "pending"
	default:
		return "unknown"
	}
}

func hasNoProgressEvent(events []DelegationLifecycleEvent, diagnostic *NoProgressDiagnostic) bool {
	for _, event := range events {
		if event.Type == "no_progress" && event.Code == safeNoProgressKind(diagnostic.Kind) && event.Count == diagnostic.Count {
			return true
		}
	}
	return false
}

func (w *Work) recordDelegationLifecycleEvent(ctx context.Context, parent, nodeID, runID, eventType, code string, attempt uint64, count, threshold int) error {
	if parent == "" {
		return nil
	}
	_, err := w.updateDelegationPlan(ctx, parent, func(plan *DelegationPlan) error {
		revision := plan.Revision
		if nodeID == "" && runID != "" {
			for _, node := range plan.Nodes {
				if node.ChildID == runID {
					nodeID = node.ID
					attempt = delegationAttempt(node.Attempt)
					break
				}
				for _, prior := range node.History {
					if prior.ChildID == runID {
						nodeID = node.ID
						attempt = delegationAttempt(prior.Attempt)
						break
					}
				}
				if nodeID != "" {
					break
				}
			}
		}
		if nodeID != "" && attempt == 0 {
			for _, node := range plan.Nodes {
				if node.ID == nodeID {
					attempt = delegationAttempt(node.Attempt)
					if runID == "" {
						runID = node.ChildID
					}
					break
				}
			}
		}
		appendDelegationLifecycleEvent(plan, eventType, code, nodeID, "", attempt, runID, revision)
		last := &plan.LifecycleEvents[len(plan.LifecycleEvents)-1]
		last.Count = count
		last.Threshold = threshold
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}
