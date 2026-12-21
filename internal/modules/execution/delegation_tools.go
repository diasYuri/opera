package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/diasYuri/y/pkg/tools"
)

func (w *Work) registerDelegationTools(registry *tools.Registry) error {
	if err := registry.Add(subagentToolDescriptor("subagent_plan"), tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
		mode := w.delegationModeForRun(request.RunID)
		if !mode.planned() {
			return tools.ToolResponse{}, errors.New("delegation planning is unavailable for this execution generation")
		}
		type planNodeInput struct {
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
		var input struct {
			Decision string          `json:"decision"`
			Reason   string          `json:"reason"`
			Nodes    []planNodeInput `json:"nodes"`
		}
		if err := json.Unmarshal(request.Arguments, &input); err != nil {
			return tools.ToolResponse{}, fmt.Errorf("decode delegation plan: %w", err)
		}
		nodes := make([]DelegationNode, len(input.Nodes))
		for i, n := range input.Nodes {
			nodes[i] = DelegationNode{
				ID:          n.ID,
				TaskID:      n.TaskID,
				Objective:   n.Objective,
				Deliverable: n.Deliverable,
				Owner:       n.Owner,
				Optional:    n.Optional,
				DependsOn:   n.DependsOn,
				ReadScope:   n.ReadScope,
				WriteScope:  n.WriteScope,
			}
		}
		proposed := DelegationPlan{Decision: input.Decision, Reason: input.Reason, Nodes: nodes}
		plan, err := w.SubmitDelegationPlan(ctx, request.RunID, proposed)
		if err != nil {
			return delegationToolResponse(plan, w.recordDelegationToolError(ctx, request.Name, request.RunID, err))
		}
		if w.hasActiveDelegationProgress(ctx, request.RunID) {
			if err := w.clearDelegationProgress(ctx, request.RunID); err != nil {
				return delegationToolResponseWithNotice(plan, "The plan was recorded, but the previous no-progress diagnostic could not be cleared. Refresh supervision before taking recovery action.")
			}
			return delegationToolResponse(plan, nil)
		}
		diagnostic, err := w.recordDelegationNoProgress(ctx, request.RunID, "equivalent_replanning", delegationProposalSignature(plan), 3, "change_strategy_or_continue_useful_work", w.delegationProgressMark(ctx, request.RunID))
		if err != nil {
			return delegationToolResponseWithNotice(plan, "The plan was recorded, but its no-progress diagnostic could not be persisted.")
		}
		if diagnostic != nil {
			diagnostic.AvailableActions = w.noProgressActions(ctx, request.RunID)
		}
		return delegationToolResponseWithDiagnostic(plan, diagnostic)
	})); err != nil {
		return err
	}
	if err := registry.Add(subagentToolDescriptor("subagent_takeover"), tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
		if w.delegationModeForRun(request.RunID) != delegationPlanned {
			return tools.ToolResponse{}, errors.New("delegation takeover is unavailable for this execution generation")
		}
		var input struct {
			NodeID   string `json:"node_id"`
			Revision uint64 `json:"revision"`
			Attempt  uint64 `json:"attempt"`
		}
		if err := json.Unmarshal(request.Arguments, &input); err != nil {
			return tools.ToolResponse{}, fmt.Errorf("decode delegation takeover: %w", err)
		}
		if input.Revision == 0 {
			return tools.ToolResponse{}, errors.New("delegation takeover requires the current plan revision")
		}
		plan, err := w.TakeoverDelegationNode(ctx, request.RunID, input.NodeID, input.Revision, input.Attempt)
		if err != nil {
			err = w.recordDelegationToolError(ctx, request.Name, request.RunID, err)
		} else if clearErr := w.clearDelegationProgress(ctx, request.RunID); clearErr != nil {
			return delegationToolResponseWithNotice(plan, "The assignment was taken over, but the previous no-progress diagnostic could not be cleared. Refresh supervision before taking recovery action.")
		}
		return delegationToolResponse(plan, err)
	})); err != nil {
		return err
	}
	if err := registry.Add(subagentToolDescriptor("subagent_retry"), tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
		if w.delegationModeForRun(request.RunID) != delegationPlanned {
			return tools.ToolResponse{}, errors.New("delegation retry is unavailable for this execution generation")
		}
		var input struct {
			NodeID     string `json:"node_id"`
			Revision   uint64 `json:"revision"`
			Attempt    uint64 `json:"attempt"`
			Correction string `json:"correction"`
		}
		if err := json.Unmarshal(request.Arguments, &input); err != nil {
			return tools.ToolResponse{}, fmt.Errorf("decode delegation retry: %w", err)
		}
		plan, err := w.RetryDelegationNode(ctx, request.RunID, input.NodeID, input.Revision, input.Attempt, input.Correction)
		if err != nil {
			err = w.recordDelegationToolError(ctx, request.Name, request.RunID, err)
		} else if clearErr := w.clearDelegationProgress(ctx, request.RunID); clearErr != nil {
			return delegationToolResponseWithNotice(plan, "The correction attempt was started, but the previous no-progress diagnostic could not be cleared. Refresh supervision before taking recovery action.")
		}
		return delegationToolResponse(plan, err)
	})); err != nil {
		return err
	}
	if err := registry.Add(subagentToolDescriptor("subagent_close"), tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
		if w.delegationModeForRun(request.RunID) != delegationPlanned {
			return tools.ToolResponse{}, errors.New("delegation close is unavailable for this execution generation")
		}
		var input struct {
			NodeID   string `json:"node_id"`
			Revision uint64 `json:"revision"`
			Attempt  uint64 `json:"attempt"`
			Reason   string `json:"reason"`
		}
		if err := json.Unmarshal(request.Arguments, &input); err != nil {
			return tools.ToolResponse{}, fmt.Errorf("decode delegation close: %w", err)
		}
		if input.Revision == 0 {
			return tools.ToolResponse{}, errors.New("delegation close requires the current plan revision")
		}
		plan, err := w.CloseDelegationNode(ctx, request.RunID, input.NodeID, input.Revision, input.Attempt, input.Reason)
		if err != nil {
			err = w.recordDelegationToolError(ctx, request.Name, request.RunID, err)
		} else if clearErr := w.clearDelegationProgress(ctx, request.RunID); clearErr != nil {
			return delegationToolResponseWithNotice(plan, "The assignment was closed, but the previous no-progress diagnostic could not be cleared. Refresh supervision before taking recovery action.")
		}
		return delegationToolResponse(plan, err)
	})); err != nil {
		return err
	}
	return registry.Add(subagentToolDescriptor("subagent_review"), tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
		if !w.delegationModeForRun(request.RunID).planned() {
			return tools.ToolResponse{}, errors.New("delegation review is unavailable for this execution generation")
		}
		var input struct {
			Attempt  uint64 `json:"attempt"`
			NodeID   string `json:"node_id"`
			Decision string `json:"decision"`
			Evidence string `json:"evidence"`
		}
		if err := json.Unmarshal(request.Arguments, &input); err != nil {
			return tools.ToolResponse{}, fmt.Errorf("decode delegation review: %w", err)
		}
		if input.Attempt == 0 {
			input.Attempt = 1
		}
		repeatedReview := w.reviewAlreadyRecorded(ctx, request.RunID, input.NodeID, input.Decision, input.Evidence, input.Attempt)
		plan, err := w.ReviewDelegationNode(ctx, request.RunID, input.NodeID, input.Decision, input.Evidence, input.Attempt)
		if err != nil {
			return delegationToolResponse(plan, w.recordDelegationToolError(ctx, request.Name, request.RunID, err, input.NodeID))
		}
		if !repeatedReview {
			if err := w.clearDelegationProgress(ctx, request.RunID); err != nil {
				return delegationToolResponseWithNotice(plan, "The review was recorded, but the previous no-progress diagnostic could not be cleared. Refresh supervision before taking recovery action.")
			}
			return delegationToolResponse(plan, nil)
		}
		signature := fmt.Sprintf("%s:%d:%s:%s", input.NodeID, input.Attempt, input.Decision, strings.TrimSpace(input.Evidence))
		diagnostic, err := w.recordDelegationNoProgress(ctx, request.RunID, "equivalent_review", signature, 3, "inspect_current_attempt_and_choose_recovery", w.delegationProgressMark(ctx, request.RunID))
		if err != nil {
			return delegationToolResponseWithNotice(plan, "The review result is current, but its no-progress diagnostic could not be persisted.")
		}
		if diagnostic != nil {
			diagnostic.AvailableActions = w.noProgressActions(ctx, request.RunID)
		}
		return delegationToolResponseWithDiagnostic(plan, diagnostic)
	}))
}

func delegationToolResponse(value any, err error) (tools.ToolResponse, error) {
	if err != nil {
		return tools.ToolResponse{}, err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: string(raw)}}, Details: raw}, nil
}
