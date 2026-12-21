package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/agent"
)

func (w *Work) TakeoverDelegationNode(ctx context.Context, parent, nodeID string, revision, attempt uint64) (DelegationPlan, error) {
	if w.delegationModeForRun(parent) != delegationPlanned {
		return DelegationPlan{}, errors.New("delegation takeover is not enabled for this execution")
	}
	if parent == "" || nodeID == "" {
		return DelegationPlan{}, errors.New("delegation takeover requires a parent and assignment ID")
	}
	store, ok := w.Store.(versionedRecords)
	if !ok {
		return DelegationPlan{}, errors.New("delegation takeover requires a versioned record store")
	}
	for range 8 {
		doc, err := w.Store.Get(ctx, delegationPlanKind, parent)
		if err != nil {
			return DelegationPlan{}, err
		}
		var plan DelegationPlan
		if err := json.Unmarshal(doc.Data, &plan); err != nil {
			return DelegationPlan{}, fmt.Errorf("decode delegation plan: %w", err)
		}
		before := cloneDelegationPlanForEvents(plan)
		if plan.ParentID != parent {
			return DelegationPlan{}, errors.New("delegation plan does not belong to this parent")
		}
		index := -1
		for i := range plan.Nodes {
			if plan.Nodes[i].ID == nodeID {
				index = i
				break
			}
		}
		if index < 0 {
			return DelegationPlan{}, errors.New("delegation assignment does not belong to this parent")
		}
		node := plan.Nodes[index]
		if repeatedDelegationTakeover(node, plan.Revision, revision, attempt) {
			return plan, nil
		}
		if plan.Revision != revision {
			return DelegationPlan{}, fmt.Errorf("delegation plan revision %d is stale; inspect current revision %d", revision, plan.Revision)
		}
		currentAttempt, err := w.currentDelegationAttempt(ctx, parent, node)
		if err != nil {
			return DelegationPlan{}, err
		}
		if currentAttempt != attempt {
			return DelegationPlan{}, fmt.Errorf("takeover refers to attempt %d; current attempt is %d", attempt, currentAttempt)
		}
		if !takeoverAssignmentEligible(node) {
			return DelegationPlan{}, errors.New("only a blocked or rejected child assignment can be taken over")
		}
		if err := w.validateTakeoverChild(ctx, parent, node); err != nil {
			return DelegationPlan{}, err
		}
		plan.Nodes[index].History = append(plan.Nodes[index].History, DelegationAttempt{
			Attempt:           currentAttempt,
			Owner:             node.Owner,
			State:             node.State,
			DeliveryState:     node.DeliveryState,
			ChildID:           node.ChildID,
			Evidence:          node.Evidence,
			Rejected:          node.Rejected,
			CorrectionContext: node.CorrectionContext,
			TakeoverRevision:  revision,
		})
		plan.Nodes[index].Owner = "parent"
		plan.Nodes[index].State = "running"
		plan.Nodes[index].Attempt = currentAttempt + 1
		if plan.Nodes[index].Attempt == 0 {
			plan.Nodes[index].Attempt = 1
		}
		plan.Nodes[index].ChildID = ""
		plan.Nodes[index].Evidence = ""
		plan.Nodes[index].Rejected = ""
		plan.Nodes[index].DeliveryState = ""
		plan.Nodes[index].DeliveryContractVersion = 0
		plan.Revision++
		events := appendDelegationPlanDelta(before, &plan)
		plan.LifecycleEvents = nil
		if err := store.CAS(ctx, delegationPlanKind, parent, doc.Version, plan); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return DelegationPlan{}, err
		}
		if err := persistPlanDelegationEvents(ctx, w, before, plan, events); err != nil {
			return DelegationPlan{}, err
		}
		return plan, nil
	}
	return DelegationPlan{}, ErrDelegationPlanConflict
}

func repeatedDelegationTakeover(node DelegationNode, planRevision, revision, attempt uint64) bool {
	if node.Owner != "parent" || node.ChildID != "" || len(node.History) == 0 {
		return false
	}
	prior := node.History[len(node.History)-1]
	nextAttempt := attempt + 1
	if nextAttempt == 0 {
		nextAttempt = 1
	}
	if node.Attempt != nextAttempt || prior.Owner != "child" || prior.Attempt != attempt || prior.State != "blocked" && prior.State != "rejected" {
		return false
	}
	if prior.TakeoverRevision != 0 {
		return prior.TakeoverRevision == revision
	}
	if planRevision <= revision {
		return false
	}
	revisionDistance := planRevision - revision
	switch node.State {
	case "running":
		return revisionDistance == 1
	case "accepted":
		return revisionDistance == 1 || revisionDistance == 2
	default:
		return false
	}
}

func (w *Work) validateTakeoverChild(ctx context.Context, parent string, node DelegationNode) error {
	if node.ChildID == "" {
		return nil
	}
	child, err := w.child(ctx, node.ChildID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			readiness, readinessErr := w.takeoverChildReadiness(ctx, parent, node, Child{}, false)
			if readinessErr != nil {
				return readinessErr
			}
			if readiness == takeoverChildMissing {
				return errors.New("assignment child run is missing; inspect the durable child record before takeover")
			}
		}
		return fmt.Errorf("load assignment child before takeover: %w", err)
	}
	readiness, err := w.takeoverChildReadiness(ctx, parent, node, child, true)
	if err != nil {
		return err
	}
	switch readiness {
	case takeoverChildReady:
		return nil
	case takeoverChildActive:
		if node.State == "rejected" {
			return errors.New("rejected assignment child has not settled")
		}
		return errors.New("blocked assignment child has not settled")
	case takeoverChildEffectUncertain:
		return agent.ErrOperationInDoubt
	default:
		return errors.New("assignment child run is missing; inspect the durable child record before takeover")
	}
}

type takeoverChildReadiness uint8

const (
	takeoverChildReady takeoverChildReadiness = iota
	takeoverChildIneligible
	takeoverChildMissing
	takeoverChildActive
	takeoverChildEffectUncertain
)

func takeoverAssignmentEligible(node DelegationNode) bool {
	return node.Owner == "child" && (node.State == "blocked" || node.State == "rejected")
}

func (w *Work) takeoverChildReadiness(ctx context.Context, parent string, node DelegationNode, child Child, hasChild bool) (takeoverChildReadiness, error) {
	if !takeoverAssignmentEligible(node) {
		return takeoverChildIneligible, nil
	}
	if node.ChildID == "" {
		return takeoverChildReady, nil
	}
	if !hasChild {
		return takeoverChildMissing, nil
	}
	if child.ID != node.ChildID || child.ParentID != parent {
		return takeoverChildMissing, ErrDelegationPlanConflict
	}
	if node.State == "rejected" && child.Status != ChildCompleted && child.Status != ChildFailed && child.Status != ChildCanceled {
		return takeoverChildActive, nil
	}
	if node.State == "blocked" && child.Status != ChildFailed && child.Status != ChildCanceled {
		return takeoverChildActive, nil
	}
	if child.Outcome.State == "in_doubt" || child.Outcome.ExitCode == 4 {
		return takeoverChildEffectUncertain, nil
	}
	pending, err := w.pendingChildOperation(ctx, child.ID)
	if err != nil {
		return takeoverChildReady, fmt.Errorf("check child effects before takeover: %w", err)
	}
	if pending {
		return takeoverChildEffectUncertain, nil
	}
	return takeoverChildReady, nil
}

func (w *Work) delegationTakeoverReadiness(ctx context.Context, parent string, node DelegationNode) (takeoverChildReadiness, Child, error) {
	if !takeoverAssignmentEligible(node) {
		return takeoverChildIneligible, Child{}, nil
	}
	if node.ChildID == "" {
		readiness, err := w.takeoverChildReadiness(ctx, parent, node, Child{}, false)
		return readiness, Child{}, err
	}
	child, err := w.child(ctx, node.ChildID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			readiness, readinessErr := w.takeoverChildReadiness(ctx, parent, node, Child{}, false)
			return readiness, Child{}, readinessErr
		}
		return takeoverChildIneligible, Child{}, fmt.Errorf("load assignment child before takeover readiness: %w", err)
	}
	readiness, err := w.takeoverChildReadiness(ctx, parent, node, child, true)
	return readiness, child, err
}
