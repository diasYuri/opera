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
	planSchema := json.RawMessage(`{"type":"object","properties":{"decision":{"type":"string","enum":["local","delegate"]},"reason":{"type":"string"},"nodes":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"task_id":{"type":"string"},"objective":{"type":"string"},"deliverable":{"type":"string"},"owner":{"type":"string","enum":["parent","child"]},"optional":{"type":"boolean","default":false},"depends_on":{"type":"array","items":{"type":"string"}},"read_scope":{"type":"array","items":{"type":"string"}},"write_scope":{"type":"array","items":{"type":"string"}}},"required":["id","objective","deliverable","owner"],"additionalProperties":false}}},"required":["decision","reason"],"additionalProperties":false}`)
	if err := registry.Add(tools.ToolDescriptor{
		Name: "subagent_plan", Description: "Record a local decision or a complete, validated graph of independently deliverable assignments. Only conflict-free nodes are scheduled.", InputSchema: planSchema,
	}, tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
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
	takeoverSchema := json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string"},"revision":{"type":"integer","minimum":1},"attempt":{"type":"integer","minimum":0}},"required":["node_id","revision","attempt"],"additionalProperties":false}`)
	if err := registry.Add(tools.ToolDescriptor{
		Name: "subagent_takeover", Description: "Atomically take over a blocked or rejected assignment as its parent while preserving the assignment ID and archiving the prior attempt. Supply the current plan revision and attempt from supervision; pending or uncertain effects block takeover.", InputSchema: takeoverSchema,
	}, tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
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
	retrySchema := json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string"},"revision":{"type":"integer","minimum":1},"attempt":{"type":"integer","minimum":1},"correction":{"type":"string","maxLength":4096}},"required":["node_id","revision","attempt","correction"],"additionalProperties":false}`)
	if err := registry.Add(tools.ToolDescriptor{
		Name: "subagent_retry", Description: "Request a bounded correction and start one new child run for the current rejected assignment attempt. Supply its current plan revision and attempt; unresolved or uncertain effects block retry.", InputSchema: retrySchema,
	}, tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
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
	closeSchema := json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string"},"revision":{"type":"integer","minimum":1},"attempt":{"type":"integer","minimum":0},"reason":{"type":"string"}},"required":["node_id","revision","attempt","reason"],"additionalProperties":false}`)
	if err := registry.Add(tools.ToolDescriptor{
		Name: "subagent_close", Description: "Abandon an unaccepted optional assignment with an explicit reason. This does not accept the assignment or cancel a run; dependents remain blocked until the plan changes or they are closed. Supply the current plan revision and attempt from supervision.", InputSchema: closeSchema,
	}, tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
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
	reviewSchema := json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string"},"attempt":{"type":"integer","minimum":1,"description":"Child attempt being reviewed. Defaults to the first attempt."},"decision":{"type":"string","enum":["accept","reject"]},"evidence":{"type":"string"}},"required":["node_id","decision","evidence"],"additionalProperties":false}`)
	return registry.Add(tools.ToolDescriptor{
		Name: "subagent_review", Description: "Explicitly accept a settled child result or a completed parent-owned assignment with evidence, or reject it with a reason. Acceptance releases dependent work.", InputSchema: reviewSchema,
	}, tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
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
