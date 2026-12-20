package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/diasYuri/y/pkg/agent"
)

func (s *Service) resumeChildren(ctx context.Context, id string, request Request) (Result, bool, error) {
	children, err := s.Work.approvalChildren(ctx, id)
	if err != nil {
		return Result{ID: id, ExitCode: 1}, true, err
	}
	if len(children) == 0 {
		return Result{}, false, nil
	}
	decision := request.Approve
	if decision == "" {
		decision = request.Deny
	}
	target, err := pendingApprovalChildIndex(children, decision)
	if err != nil {
		return Result{ID: id, ExitCode: 1}, true, err
	}
	if target < 0 {
		return Result{}, false, nil
	}
	child := children[target]
	if decision == "" || child.Outcome.Approval.ID != decision {
		return Result{ID: id, State: "waiting_children", ExitCode: 3, Approval: child.Outcome.Approval}, true, nil
	}
	outcome, err := s.Execute(ctx, Request{ID: child.ID, Approve: request.Approve, Deny: request.Deny}, nil)
	if err != nil {
		return outcome, true, err
	}
	if outcome.ExitCode != 0 {
		return Result{ID: id, State: "waiting_children", ExitCode: outcome.ExitCode, Approval: outcome.Approval}, true, nil
	}
	for i, remaining := range children {
		if i != target && remaining.Status != ChildCompleted && remaining.Outcome.Approval != nil {
			return Result{ID: id, State: "waiting_children", ExitCode: 3, Approval: remaining.Outcome.Approval}, true, nil
		}
	}

	return Result{}, false, nil
}

func (w *Work) approvalChildren(ctx context.Context, parent string) ([]Child, error) {
	children, err := w.Children(ctx, parent)
	if err != nil {
		return nil, recoveryPersistenceError("list child assignments before approval routing", err)
	}
	superseded, err := w.supersededDelegationChildren(ctx, parent)
	if err != nil {
		return nil, recoveryPersistenceError("load active child assignments before approval routing", err)
	}
	active := make([]Child, 0, len(children))
	for _, child := range children {
		if _, historical := superseded[child.ID]; !historical {
			active = append(active, child)
		}
	}
	return active, nil
}

func pendingApprovalChildIndex(children []Child, decision string) (int, error) {
	first := -1
	matches := make(map[string]int)
	for i, child := range children {
		if child.Status == ChildCompleted || child.Status == ChildFailed || child.Status == ChildCanceled || child.Outcome.Approval == nil {
			continue
		}
		if first < 0 {
			first = i
		}
		approvalID := child.Outcome.Approval.ID
		if prior, exists := matches[approvalID]; exists {
			return -1, fmt.Errorf("approval ID %q is ambiguous between child runs %q and %q; resume the intended child run by its run ID", approvalID, children[prior].ID, child.ID)
		}
		matches[approvalID] = i
	}
	if decision != "" {
		if target, exists := matches[decision]; exists {
			return target, nil
		}
	}
	return first, nil
}

// recoverChildRuns consumes a decision for a child before parent authorization.
func (s *Service) recoverChildRuns(ctx context.Context, id string, request *Request, result Result) (Result, bool, error) {
	if err := s.Work.checkRecoveryBlockers(ctx, id); err != nil {
		if errors.Is(err, agent.ErrOperationInDoubt) {
			result.State = "in_doubt"
			result.ExitCode = 4
		} else if errors.Is(err, ErrChildrenPending) {
			result.State = "waiting_children"
			result.ExitCode = 3
		} else {
			result.ExitCode = 1
		}
		return result, true, err
	}
	decision := request.Approve
	if decision == "" {
		decision = request.Deny
	}
	consumed := false
	children, e := s.Work.approvalChildren(ctx, id)
	if e != nil {
		return Result{ID: id, ExitCode: 1}, true, e
	}
	for _, child := range children {
		if child.Outcome.Approval != nil && child.Outcome.Approval.ID == decision {
			consumed = true
		}
	}
	if childResult, handled, err := s.resumeChildren(ctx, id, *request); handled || err != nil {
		return childResult, true, err
	}
	if consumed {
		request.Approve = ""
		request.Deny = ""
	}
	if err := s.Work.Recover(ctx, id); err != nil {
		if errors.Is(err, agent.ErrOperationInDoubt) {
			result.State = "in_doubt"
			result.ExitCode = 4
		} else {
			result.ExitCode = 1
		}
		return result, true, err
	}
	return Result{}, false, nil
}
