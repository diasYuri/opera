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

const maxDelegationCorrectionBytes = 4096

func (w *Work) RetryDelegationNode(ctx context.Context, parent, nodeID string, revision, attempt uint64, correction string) (DelegationPlan, error) {
	if w.delegationModeForRun(parent) != delegationPlanned {
		return DelegationPlan{}, errors.New("delegation retry is not enabled for this execution")
	}
	if parent == "" || nodeID == "" || revision == 0 || attempt == 0 {
		return DelegationPlan{}, errors.New("delegation retry requires a parent, assignment ID, current plan revision, and current attempt")
	}
	correction = strings.TrimSpace(sanitizeBoardText(correction))
	if correction == "" || len(correction) > maxDelegationCorrectionBytes || !validDelegationText(correction) {
		return DelegationPlan{}, fmt.Errorf("delegation correction context must be valid text of at most %d bytes", maxDelegationCorrectionBytes)
	}
	store, ok := w.Store.(batchVersionedRecords)
	if !ok {
		return DelegationPlan{}, errors.New("delegation retries require atomic batch CAS")
	}
	var result DelegationPlan
	for range delegationPlanCASRetries {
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
		if repeatedDelegationRetry(node, revision, attempt, correction) {
			result = plan
			break
		}
		if plan.Revision != revision {
			return DelegationPlan{}, fmt.Errorf("delegation plan revision %d is stale; inspect current revision %d", revision, plan.Revision)
		}
		currentAttempt, err := w.currentDelegationAttempt(ctx, parent, node)
		if err != nil {
			return DelegationPlan{}, err
		}
		if currentAttempt == 0 {
			currentAttempt = 1
		}
		if currentAttempt != attempt {
			return DelegationPlan{}, fmt.Errorf("retry refers to attempt %d; current attempt is %d", attempt, currentAttempt)
		}
		if node.Owner != "child" || node.State != "rejected" {
			return DelegationPlan{}, errors.New("only a rejected child assignment can receive a correction retry")
		}
		if node.AlternativeGroup != "" {
			for _, sibling := range plan.Nodes {
				if sibling.AlternativeGroup == node.AlternativeGroup && sibling.State == "accepted" {
					return DelegationPlan{}, errors.New("alternative group already has an accepted assignment")
				}
			}
		}
		for _, dependencyID := range node.DependsOn {
			if !delegationDependencyAccepted(plan, dependencyID) {
				return DelegationPlan{}, errors.New("assignment dependencies have not been accepted")
			}
		}
		if err := w.validateRetryChild(ctx, parent, node); err != nil {
			return DelegationPlan{}, err
		}
		if currentAttempt == ^uint64(0) {
			return DelegationPlan{}, errors.New("delegation attempt limit reached")
		}
		candidateNode := node
		candidateNode.Attempt = currentAttempt + 1
		candidateNode.State = "pending"
		candidateNode.DeliveryState = ""
		candidateNode.ChildID = ""
		candidateNode.Evidence = ""
		candidateNode.Rejected = ""
		candidateNode.CorrectionContext = correction
		candidatePlan := plan
		candidatePlan.Nodes = append([]DelegationNode(nil), plan.Nodes...)
		candidatePlan.Nodes[index] = candidateNode
		if _, err := delegationBrief(candidatePlan, candidateNode); err != nil {
			return DelegationPlan{}, fmt.Errorf("validate corrected delegation brief: %w", err)
		}
		plan.Nodes[index].History = append(plan.Nodes[index].History, DelegationAttempt{
			Attempt:           currentAttempt,
			Owner:             node.Owner,
			State:             node.State,
			DeliveryState:     node.DeliveryState,
			ChildID:           node.ChildID,
			Evidence:          node.Evidence,
			Rejected:          node.Rejected,
			RetryRevision:     revision,
			CorrectionContext: node.CorrectionContext,
		})
		plan.Nodes[index].Attempt = currentAttempt + 1
		plan.Nodes[index].State = "pending"
		plan.Nodes[index].DeliveryState = ""
		plan.Nodes[index].ChildID = ""
		plan.Nodes[index].Evidence = ""
		plan.Nodes[index].Rejected = ""
		plan.Nodes[index].CorrectionContext = correction
		plan.Revision++
		events := appendDelegationPlanDelta(before, &plan)
		plan.LifecycleEvents = nil
		if err := commitDelegationPlanWithEvents(ctx, w, store, doc.Version, before, plan, events); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return DelegationPlan{}, err
		}
		result = plan
		break
	}
	if result.ParentID == "" {
		return DelegationPlan{}, ErrDelegationPlanConflict
	}
	return w.ScheduleDelegationPlan(ctx, parent)
}

func repeatedDelegationRetry(node DelegationNode, revision, attempt uint64, correction string) bool {
	if node.Owner != "child" || node.Attempt != attempt+1 || node.CorrectionContext != correction || len(node.History) == 0 {
		return false
	}
	prior := node.History[len(node.History)-1]
	return prior.Owner == "child" && prior.Attempt == attempt && prior.State == "rejected" && prior.RetryRevision == revision
}

func (w *Work) validateRetryChild(ctx context.Context, parent string, node DelegationNode) error {
	if node.ChildID == "" {
		return errors.New("rejected assignment has no child run to retry")
	}
	child, err := w.child(ctx, node.ChildID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("assignment child run is missing; inspect the durable child record before retry")
		}
		return fmt.Errorf("load assignment child before retry: %w", err)
	}
	if child.ID != node.ChildID || child.ParentID != parent {
		return ErrDelegationPlanConflict
	}
	if child.Status != ChildCompleted && child.Status != ChildFailed && child.Status != ChildCanceled {
		return errors.New("rejected assignment child has not settled")
	}
	if child.Outcome.State == "in_doubt" || child.Outcome.ExitCode == 4 {
		return agent.ErrOperationInDoubt
	}
	if w.Service == nil || w.Service.Store == nil {
		return nil
	}
	pending, err := w.pendingChildOperation(ctx, child.ID)
	if err != nil {
		return fmt.Errorf("check child effects before retry: %w", err)
	}
	if pending {
		return agent.ErrOperationInDoubt
	}
	return nil
}
