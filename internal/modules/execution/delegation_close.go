package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/agent"
)

func (w *Work) CloseDelegationNode(ctx context.Context, parent, nodeID string, revision, attempt uint64, reason string) (DelegationPlan, error) {
	if w.delegationModeForRun(parent) != delegationPlanned {
		return DelegationPlan{}, errors.New("delegation close is not enabled for this execution")
	}
	if parent == "" || nodeID == "" {
		return DelegationPlan{}, errors.New("delegation close requires a parent and assignment ID")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 2048 || !validDelegationText(reason) {
		return DelegationPlan{}, errors.New("delegation close requires a valid reason of at most 2048 bytes")
	}
	store, ok := w.Store.(versionedRecords)
	if !ok {
		return DelegationPlan{}, errors.New("delegation close requires a versioned record store")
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
		if node.State == "abandoned" && node.Attempt == attempt && node.AbandonedBy == parent && node.AbandonRevision == revision && node.AbandonReason == reason {
			return plan, nil
		}
		if !node.Optional {
			return DelegationPlan{}, fmt.Errorf("delegation assignment %q is required and cannot be abandoned; only optional assignments can be closed", nodeID)
		}
		if plan.Revision != revision {
			return DelegationPlan{}, fmt.Errorf("delegation plan revision %d is stale; inspect current revision %d", revision, plan.Revision)
		}
		if node.Attempt != attempt {
			return DelegationPlan{}, fmt.Errorf("close refers to attempt %d; current attempt is %d", attempt, node.Attempt)
		}
		if node.State == "accepted" || node.State == "rejected" || node.State == "abandoned" {
			return DelegationPlan{}, errors.New("delegation assignment already has a final decision")
		}
		if node.Owner == "child" && node.ChildID != "" {
			if err := w.validateCloseChild(ctx, parent, node); err != nil {
				return DelegationPlan{}, err
			}
		} else if node.Owner == "child" && node.State != "pending" {
			return DelegationPlan{}, errors.New("child assignment must be admitted or settled before abandonment")
		} else if node.Owner != "parent" && node.Owner != "child" {
			return DelegationPlan{}, errors.New("delegation assignment has an invalid owner")
		}
		plan.Nodes[index].State = "abandoned"
		plan.Nodes[index].AbandonedBy = parent
		plan.Nodes[index].AbandonReason = reason
		plan.Nodes[index].AbandonRevision = revision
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

func (w *Work) validateCloseChild(ctx context.Context, parent string, node DelegationNode) error {
	child, err := w.child(ctx, node.ChildID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("assignment child run is missing; inspect the durable child record before abandonment")
		}
		return fmt.Errorf("load assignment child before abandonment: %w", err)
	}
	if child.ID != node.ChildID || child.ParentID != parent {
		return ErrDelegationPlanConflict
	}
	if child.Outcome.State == "in_doubt" || child.Outcome.ExitCode == 4 {
		return agent.ErrOperationInDoubt
	}
	switch child.Status {
	case ChildCompleted, ChildFailed, ChildCanceled:
	case ChildWaitingApproval:
		return ErrChildrenPending
	default:
		return errors.New("assignment child must settle before abandonment")
	}
	if err := w.Wait(ctx, child.ID); err != nil {
		if !errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return fmt.Errorf("drain assignment child before abandonment: %w", err)
		}
	}
	pending, err := w.pendingChildOperation(ctx, child.ID)
	if err != nil {
		return fmt.Errorf("check child effects before abandonment: %w", err)
	}
	if pending {
		return agent.ErrOperationInDoubt
	}
	return nil
}
