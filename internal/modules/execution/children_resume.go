package execution

import (
	"context"
	"github.com/diasYuri/y/pkg/extensions/subagents"
)

func (s *Service) resumeChildren(ctx context.Context, id string, request Request) (Result, bool, error) {
	children, err := s.Work.Children(ctx, id)
	if err != nil {
		return Result{ID: id, ExitCode: 1}, true, err
	}
	if len(children) == 0 {
		return Result{}, false, nil
	}
	for _, child := range children {
		if child.Status == subagents.StatusCompleted {
			continue
		}
		if child.Outcome.Approval != nil {
			decision := request.Approve
			if decision == "" {
				decision = request.Deny
			}
			if decision == "" || decision != child.Outcome.Approval.ID {
				return Result{ID: id, State: "waiting_children", ExitCode: 3, Approval: child.Outcome.Approval}, true, nil
			}
			outcome, e := s.Execute(ctx, Request{ID: child.ID, Approve: request.Approve, Deny: request.Deny}, nil)
			if e != nil {
				return outcome, true, e
			}
			if outcome.ExitCode != 0 {
				return Result{ID: id, State: "waiting_children", ExitCode: outcome.ExitCode, Approval: outcome.Approval}, true, nil
			}
			child.Outcome = outcome
			child.Status = subagents.StatusCompleted
			if err := s.Work.finish(child, outcome, nil); err != nil {
				return Result{ID: id, ExitCode: 1}, true, err
			}
			// A child approval never authorizes an operation in the parent.
			request.Approve = ""
			request.Deny = ""
		}
	}

	return Result{}, false, nil
}

// recoverChildRuns consumes a decision for a child before parent authorization.
func (s *Service) recoverChildRuns(ctx context.Context, id string, request *Request, result Result) (Result, bool, error) {
	decision := request.Approve
	if decision == "" {
		decision = request.Deny
	}
	consumed := false
	children, e := s.Work.Children(ctx, id)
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
		result.ExitCode = 1
		return result, true, err
	}
	return Result{}, false, nil
}
