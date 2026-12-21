package execution

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"runtime"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
)

const (
	delegationEventTrailKind  = "delegation_lifecycle_events"
	delegationEventRetention  = 512
	delegationEventCASRetries = 4096
)

type delegationEventTrail struct {
	NextSequence uint64            `json:"next_sequence"`
	Events       []json.RawMessage `json:"events,omitempty"`
}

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
	events, malformed := decodeLegacyDelegationEvents(plan)
	trail, trailErr := w.readDelegationEventTrail(ctx, parent)
	if trailErr != nil {
		return nil, trailErr
	}
	if len(trail.Events) > 0 {
		trailEvents, trailMalformed := decodeDelegationEventRows(trail.Events)
		events = trailEvents
		malformed = append(malformed, trailMalformed...)
	} else if len(events) == 0 {
		events = deriveDelegationLifecycleEvents(plan)
	}
	if diagnostic, diagnosticErr := w.delegationNoProgress(ctx, parent); diagnosticErr != nil {
		return nil, diagnosticErr
	} else if diagnostic != nil && !hasNoProgressEvent(events, diagnostic) {
		events = append(events, DelegationLifecycleEvent{
			Sequence:     0,
			PlanID:       plan.ParentID,
			PlanRevision: plan.Revision,
			RunID:        plan.ParentID,
			Type:         "no_progress",
			Code:         safeNoProgressKind(diagnostic.Kind),
			Count:        diagnostic.Count,
			Threshold:    diagnostic.Threshold,
		})
	}
	events = append(events, malformed...)
	return sanitizeDelegationLifecycleEvents(plan, events), nil
}

func decodeLegacyDelegationEvents(plan DelegationPlan) ([]DelegationLifecycleEvent, []DelegationLifecycleEvent) {
	if len(plan.LifecycleEvents) == 0 {
		return nil, nil
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(plan.LifecycleEvents, &rows); err != nil {
		return nil, []DelegationLifecycleEvent{malformedDelegationEvent(plan)}
	}
	return decodeDelegationEventRows(rows)
}

func decodeDelegationEventRows(rows []json.RawMessage) ([]DelegationLifecycleEvent, []DelegationLifecycleEvent) {
	events := make([]DelegationLifecycleEvent, 0, len(rows))
	malformed := make([]DelegationLifecycleEvent, 0)
	for _, row := range rows {
		var event DelegationLifecycleEvent
		trimmed := bytes.TrimSpace(row)
		if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(row, &event) != nil || event.Type == "" || event.Code == "" {
			malformed = append(malformed, DelegationLifecycleEvent{Type: "event_malformed", Code: "malformed_row"})
			continue
		}
		events = append(events, event)
	}
	return events, malformed
}

func malformedDelegationEvent(plan DelegationPlan) DelegationLifecycleEvent {
	return DelegationLifecycleEvent{PlanID: plan.ParentID, PlanRevision: plan.Revision, RunID: plan.ParentID, Type: "event_malformed", Code: "malformed_row"}
}

func (w *Work) readDelegationEventTrail(ctx context.Context, parent string) (delegationEventTrail, error) {
	doc, err := w.Store.Get(ctx, delegationEventTrailKind, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return delegationEventTrail{}, nil
	}
	if err != nil {
		return delegationEventTrail{}, delegationPersistenceError("read delegation event trail", err)
	}
	var trail delegationEventTrail
	if err := json.Unmarshal(doc.Data, &trail); err != nil {
		return delegationEventTrail{}, nil
	}
	return trail, nil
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
		if event.Type == "event_malformed" {
			event = malformedDelegationEvent(plan)
		}
		event.PlanID = plan.ParentID
		if event.PlanRevision == 0 || event.PlanRevision > plan.Revision {
			event.PlanRevision = plan.Revision
		}
		if !nodeIDs[event.NodeID] && !preserveResolvedDependencyIdentity(event) {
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

func preserveResolvedDependencyIdentity(event DelegationLifecycleEvent) bool {
	if event.NodeID == "" || !validDelegationID(event.NodeID) {
		return false
	}
	return event.Type == "assignment_blocked" && event.Code == "dependency_abandoned" ||
		event.Type == "assignment_resolved" && (event.Code == "dependency_revised" || event.Code == "dependency_unblocked" || event.Code == "dependency_closed")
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
		switch code {
		case "canceled", "dependency_revised", "dependency_unblocked", "dependency_closed":
			return code, true
		}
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
	case "event_malformed":
		return "malformed_row", code == "malformed_row"
	}
	return "", false
}

func appendDelegationPlanDelta(before DelegationPlan, after *DelegationPlan) []DelegationLifecycleEvent {
	if len(after.LifecycleEvents) == 0 && len(before.LifecycleEvents) > 0 {
		after.LifecycleEvents = append(json.RawMessage(nil), before.LifecycleEvents...)
	} else if len(after.LifecycleEvents) == 0 && before.Revision > 0 {
		after.LifecycleEvents, _ = json.Marshal(deriveDelegationLifecycleEvents(before))
	}
	var existing []json.RawMessage
	_ = json.Unmarshal(after.LifecycleEvents, &existing)
	firstNew := len(existing)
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
	afterNodes := make(map[string]bool, len(after.Nodes))
	for _, node := range after.Nodes {
		afterNodes[node.ID] = true
		prior, existed := priorNodes[node.ID]
		wasBlocked := existed && delegationNodeDependencyBlocked(prior, before.Nodes)
		isBlocked := delegationNodeDependencyBlocked(node, after.Nodes)
		if !wasBlocked && isBlocked && node.State != "blocked_dependency" {
			appendDelegationLifecycleEvent(after, "assignment_blocked", "dependency_abandoned", node.ID, "", delegationAttempt(node.Attempt), node.ChildID, 0)
		}
		if wasBlocked && !isBlocked {
			code := "dependency_unblocked"
			if node.State == "abandoned" {
				code = "dependency_closed"
			}
			appendDelegationLifecycleEvent(after, "assignment_resolved", code, node.ID, "", delegationAttempt(node.Attempt), node.ChildID, 0)
		}
	}
	for _, prior := range before.Nodes {
		if !afterNodes[prior.ID] && delegationNodeDependencyBlocked(prior, before.Nodes) {
			appendDelegationLifecycleEvent(after, "assignment_resolved", "dependency_revised", prior.ID, "", delegationAttempt(prior.Attempt), prior.ChildID, 0)
		}
	}
	for i := len(before.RejectedHistory); i < len(after.RejectedHistory); i++ {
		node := after.RejectedHistory[i]
		appendDelegationLifecycleEvent(after, "assignment_replanned", "superseded", node.ID, node.SupersededBy, delegationAttempt(node.Attempt), node.ChildID, after.Revision)
	}
	var rows []json.RawMessage
	_ = json.Unmarshal(after.LifecycleEvents, &rows)
	if firstNew > len(rows) {
		firstNew = len(rows)
	}
	events, _ := decodeDelegationEventRows(rows[firstNew:])
	return events
}

func delegationNodeDependencyBlocked(node DelegationNode, nodes []DelegationNode) bool {
	return (node.State == "blocked_dependency" || node.State == "pending") && hasAbandonedDependency(node, nodes)
}

func cloneDelegationPlanForEvents(plan DelegationPlan) DelegationPlan {
	copyPlan := plan
	copyPlan.Nodes = append([]DelegationNode(nil), plan.Nodes...)
	for i := range copyPlan.Nodes {
		copyPlan.Nodes[i].History = append([]DelegationAttempt(nil), plan.Nodes[i].History...)
	}
	copyPlan.RejectedHistory = append([]DelegationNode(nil), plan.RejectedHistory...)
	copyPlan.LifecycleEvents = append(json.RawMessage(nil), plan.LifecycleEvents...)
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
	var rows []json.RawMessage
	_ = json.Unmarshal(plan.LifecycleEvents, &rows)
	event := DelegationLifecycleEvent{
		Sequence:          uint64(len(rows) + 1),
		PlanID:            plan.ParentID,
		PlanRevision:      revision,
		NodeID:            nodeID,
		ReplacementNodeID: replacementNodeID,
		Attempt:           attempt,
		RunID:             runID,
		Type:              eventType,
		Code:              code,
		At:                &now,
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	rows = append(rows, raw)
	plan.LifecycleEvents, _ = json.Marshal(rows)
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
	events := decodedLifecycleEvents(derived.LifecycleEvents)
	for i := range events {
		events[i].At = nil
	}
	return events
}

func decodedLifecycleEvents(raw json.RawMessage) []DelegationLifecycleEvent {
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil
	}
	events, _ := decodeDelegationEventRows(rows)
	return events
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
	plan, err := w.GetDelegationPlan(ctx, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if nodeID == "" && runID != "" {
		if node, logicalAttempt, found := findDelegationRunIdentity(plan, runID); found {
			nodeID, attempt = node, logicalAttempt
		}
	}
	if nodeID != "" && attempt == 0 {
		if logicalAttempt, relatedRun := findDelegationNodeAttempt(plan, nodeID, runID); logicalAttempt > 0 {
			attempt = logicalAttempt
			if runID == "" {
				runID = relatedRun
			}
		}
	}
	now := time.Now().UTC()
	event := DelegationLifecycleEvent{
		PlanID: parent, PlanRevision: plan.Revision, NodeID: nodeID, Attempt: attempt,
		RunID: runID, Type: eventType, Code: code, Count: count, Threshold: threshold, At: &now,
	}
	if err := w.ensureDelegationEventTrail(ctx, plan); err != nil {
		return err
	}
	safe := sanitizeDelegationLifecycleEvents(plan, []DelegationLifecycleEvent{event})
	if len(safe) == 0 {
		return nil
	}
	return w.appendDelegationLifecycleEvents(ctx, parent, safe)
}

func findDelegationRunIdentity(plan DelegationPlan, runID string) (string, uint64, bool) {
	for _, node := range append(append([]DelegationNode(nil), plan.Nodes...), plan.RejectedHistory...) {
		if node.ChildID == runID {
			return node.ID, delegationAttempt(node.Attempt), true
		}
		for _, attempt := range node.History {
			if attempt.ChildID == runID {
				return node.ID, delegationAttempt(attempt.Attempt), true
			}
		}
	}
	return "", 0, false
}

func findDelegationNodeAttempt(plan DelegationPlan, nodeID, runID string) (uint64, string) {
	for _, node := range append(append([]DelegationNode(nil), plan.Nodes...), plan.RejectedHistory...) {
		if node.ID != nodeID {
			continue
		}
		if runID != "" {
			if node.ChildID == runID {
				return delegationAttempt(node.Attempt), node.ChildID
			}
			for _, attempt := range node.History {
				if attempt.ChildID == runID {
					return delegationAttempt(attempt.Attempt), attempt.ChildID
				}
			}
		}
		return delegationAttempt(node.Attempt), node.ChildID
	}
	return 0, ""
}

func (w *Work) appendDelegationLifecycleEvent(ctx context.Context, event DelegationLifecycleEvent) error {
	return w.appendDelegationLifecycleEvents(ctx, event.PlanID, []DelegationLifecycleEvent{event})
}

func (w *Work) appendDelegationLifecycleEvents(ctx context.Context, parent string, events []DelegationLifecycleEvent) error {
	store, ok := w.Store.(versionedRecords)
	if !ok {
		return errors.New("delegation events require a versioned record store")
	}
	w.eventMu.Lock()
	defer w.eventMu.Unlock()
	for range delegationEventCASRetries {
		if err := ctx.Err(); err != nil {
			return err
		}
		doc, err := w.Store.Get(ctx, delegationEventTrailKind, parent)
		version := uint64(0)
		trail := delegationEventTrail{}
		if err == nil {
			version = doc.Version
			if json.Unmarshal(doc.Data, &trail) != nil {
				trail = delegationEventTrail{}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return delegationPersistenceError("load delegation event trail", err)
		}
		rows := make([]json.RawMessage, 0, len(trail.Events)+len(events))
		rows = append(rows, trail.Events...)
		for _, event := range events {
			trail.NextSequence++
			event.Sequence = trail.NextSequence
			event.PlanID = parent
			encoded, err := json.Marshal(event)
			if err != nil {
				return err
			}
			rows = append(rows, encoded)
		}
		if len(rows) > delegationEventRetention {
			rows = append([]json.RawMessage(nil), rows[len(rows)-delegationEventRetention:]...)
		}
		trail.Events = rows
		if err := store.CAS(ctx, delegationEventTrailKind, parent, version, trail); errors.Is(err, records.ErrConflict) {
			runtime.Gosched()
			continue
		} else if err != nil {
			return delegationPersistenceError("append delegation event", err)
		}
		return nil
	}
	return ErrDelegationPlanConflict
}

func (w *Work) ensureDelegationEventTrail(ctx context.Context, plan DelegationPlan) error {
	w.eventMu.Lock()
	defer w.eventMu.Unlock()
	for range delegationEventCASRetries {
		if err := ctx.Err(); err != nil {
			return err
		}
		doc, err := w.Store.Get(ctx, delegationEventTrailKind, plan.ParentID)
		if err == nil {
			var trail delegationEventTrail
			if json.Unmarshal(doc.Data, &trail) != nil || len(trail.Events) > 0 {
				return nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return delegationPersistenceError("load delegation event trail", err)
		}
		legacy, malformed := decodeLegacyDelegationEvents(plan)
		if len(plan.LifecycleEvents) == 0 {
			legacy = deriveDelegationLifecycleEvents(plan)
		}
		legacy = append(legacy, malformed...)
		legacy = sanitizeDelegationLifecycleEvents(plan, legacy)
		if len(legacy) == 0 {
			return nil
		}
		store, ok := w.Store.(versionedRecords)
		if !ok {
			return errors.New("delegation events require a versioned record store")
		}
		version := uint64(0)
		if err == nil {
			version = doc.Version
		}
		trail := delegationEventTrail{NextSequence: maxLegacyDelegationEventSequence(plan.LifecycleEvents)}
		rows := make([]json.RawMessage, 0, len(legacy))
		for _, event := range legacy {
			if event.Sequence == 0 {
				trail.NextSequence++
				event.Sequence = trail.NextSequence
			} else if event.Sequence > trail.NextSequence {
				trail.NextSequence = event.Sequence
			}
			event.PlanID = plan.ParentID
			raw, marshalErr := json.Marshal(event)
			if marshalErr != nil {
				return marshalErr
			}
			rows = append(rows, raw)
		}
		if len(rows) > delegationEventRetention {
			rows = append([]json.RawMessage(nil), rows[len(rows)-delegationEventRetention:]...)
		}
		trail.Events = rows
		if err := store.CAS(ctx, delegationEventTrailKind, plan.ParentID, version, trail); errors.Is(err, records.ErrConflict) {
			runtime.Gosched()
			continue
		} else if err != nil {
			return delegationPersistenceError("initialize delegation event trail", err)
		}
		return nil
	}
	return ErrDelegationPlanConflict
}

func maxLegacyDelegationEventSequence(raw json.RawMessage) uint64 {
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil {
		return 0
	}
	var highest uint64
	for _, row := range rows {
		var event struct {
			Sequence uint64 `json:"sequence"`
		}
		if json.Unmarshal(row, &event) == nil && event.Sequence > highest {
			highest = event.Sequence
		}
	}
	return highest
}

func (w *Work) recordDelegationLifecycleBestEffort(ctx context.Context, parent, nodeID, runID, eventType, code string, attempt uint64, count, threshold int) {
	_ = w.recordDelegationLifecycleEvent(ctx, parent, nodeID, runID, eventType, code, attempt, count, threshold)
}

func delegationEventIdentity(before, after DelegationPlan) DelegationPlan {
	identity := after
	known := make(map[string]bool, len(after.Nodes)+len(after.RejectedHistory))
	for _, node := range after.Nodes {
		known[node.ID] = true
	}
	for _, node := range after.RejectedHistory {
		known[node.ID] = true
	}
	for _, node := range before.Nodes {
		if !known[node.ID] {
			identity.Nodes = append(identity.Nodes, node)
			known[node.ID] = true
		}
	}
	for _, node := range before.RejectedHistory {
		if !known[node.ID] {
			identity.RejectedHistory = append(identity.RejectedHistory, node)
			known[node.ID] = true
		}
	}
	return identity
}

func persistPlanDelegationEvents(ctx context.Context, work *Work, before, after DelegationPlan, events []DelegationLifecycleEvent) error {
	if err := work.ensureDelegationEventTrail(ctx, before); err != nil {
		return err
	}
	safe := sanitizeDelegationLifecycleEvents(delegationEventIdentity(before, after), events)
	if len(safe) > 0 {
		return work.appendDelegationLifecycleEvents(ctx, after.ParentID, safe)
	}
	return nil
}

func commitDelegationPlanWithEvents(ctx context.Context, work *Work, store versionedRecords, planVersion uint64, before, after DelegationPlan, events []DelegationLifecycleEvent) error {
	batch, ok := store.(batchVersionedRecords)
	if !ok {
		if err := store.CAS(ctx, delegationPlanKind, after.ParentID, planVersion, after); err != nil {
			return err
		}
		return persistPlanDelegationEvents(ctx, work, before, after, events)
	}
	trailWrite, hasTrail, err := prepareDelegationEventTrailWrite(ctx, work, before, after, events)
	if err != nil {
		return err
	}
	writes := make([]records.CASWrite, 0, 2)
	writes = append(writes, records.CASWrite{Bucket: delegationPlanKind, Key: after.ParentID, Version: planVersion, Value: after})
	if hasTrail {
		writes = append(writes, trailWrite)
	}
	return batch.CASBatch(ctx, writes)
}

func prepareDelegationEventTrailWrite(ctx context.Context, work *Work, before, after DelegationPlan, events []DelegationLifecycleEvent) (records.CASWrite, bool, error) {
	safe := sanitizeDelegationLifecycleEvents(delegationEventIdentity(before, after), events)
	doc, err := work.Store.Get(ctx, delegationEventTrailKind, after.ParentID)
	version := uint64(0)
	var trail delegationEventTrail
	initialized := false
	if err == nil {
		version = doc.Version
		unmarshalErr := json.Unmarshal(doc.Data, &trail)
		if unmarshalErr == nil && len(trail.Events) > 0 {
			initialized = true
		} else if unmarshalErr != nil && len(safe) == 0 {
			return records.CASWrite{}, false, nil
		} else if unmarshalErr != nil {
			trail = delegationEventTrail{}
			initialized = true
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return records.CASWrite{}, false, delegationPersistenceError("load delegation event trail", err)
	}
	rows := make([]json.RawMessage, 0, len(trail.Events)+len(safe))
	dirty := false
	if !initialized {
		legacy, malformed := decodeLegacyDelegationEvents(before)
		if len(before.LifecycleEvents) == 0 {
			legacy = deriveDelegationLifecycleEvents(before)
		}
		legacy = append(legacy, malformed...)
		legacy = sanitizeDelegationLifecycleEvents(before, legacy)
		if len(legacy) > 0 {
			trail.NextSequence = maxLegacyDelegationEventSequence(before.LifecycleEvents)
			for _, event := range legacy {
				if event.Sequence == 0 {
					trail.NextSequence++
					event.Sequence = trail.NextSequence
				} else if event.Sequence > trail.NextSequence {
					trail.NextSequence = event.Sequence
				}
				event.PlanID = after.ParentID
				encoded, marshalErr := json.Marshal(event)
				if marshalErr != nil {
					return records.CASWrite{}, false, marshalErr
				}
				rows = append(rows, encoded)
			}
			dirty = true
		}
	} else {
		rows = append(rows, trail.Events...)
	}
	for _, event := range safe {
		trail.NextSequence++
		event.Sequence = trail.NextSequence
		event.PlanID = after.ParentID
		encoded, marshalErr := json.Marshal(event)
		if marshalErr != nil {
			return records.CASWrite{}, false, marshalErr
		}
		rows = append(rows, encoded)
		dirty = true
	}
	if !dirty {
		return records.CASWrite{}, false, nil
	}
	if len(rows) > delegationEventRetention {
		rows = append([]json.RawMessage(nil), rows[len(rows)-delegationEventRetention:]...)
	}
	trail.Events = rows
	return records.CASWrite{Bucket: delegationEventTrailKind, Key: after.ParentID, Version: version, Value: trail}, true, nil
}
