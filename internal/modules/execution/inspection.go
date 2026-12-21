package execution

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/policy"
)

type InspectFilter struct {
	Type, Tool, ID string
	After          uint64
	Limit          int
}

func (s *Service) InspectRecords(ctx context.Context, run, kind string, filter InspectFilter) (json.RawMessage, error) {
	if filter.Limit < 1 || filter.Limit > 1000 {
		return nil, errors.New("inspection limit must be 1..1000")
	}
	view, err := s.Inspect(ctx, run)
	if err != nil {
		return nil, err
	}
	var value any
	switch kind {
	case "decisions":
		rows := []policy.AuditEvent{}
		for i, event := range view.Decisions {
			if uint64(i) < filter.After || filter.Type != "" && string(event.Decision) != filter.Type || filter.ID != "" && event.EventID != filter.ID && event.ToolCallID != filter.ID || filter.Tool != "" && event.ToolName != filter.Tool {
				continue
			}
			rows = append(rows, event)
			if len(rows) == filter.Limit {
				break
			}
		}
		value = rows
	case "events":
		type inspectedEvent struct {
			agent.EventEnvelope
			Supervision *SupervisionSnapshot `json:"supervision,omitempty"`
		}
		rows := []any{}
		for _, event := range view.Events {
			if event.Sequence <= filter.After {
				continue
			}
			if filter.Type != "" && string(event.Type) != filter.Type {
				continue
			}
			if filter.ID != "" && event.EventID != filter.ID {
				continue
			}
			if filter.Tool != "" {
				var payload struct {
					ToolCall struct {
						Name string `json:"name"`
					} `json:"tool_call"`
					ToolResult struct {
						ToolName string `json:"tool_name"`
					} `json:"tool_result"`
				}
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					return nil, err
				}
				if payload.ToolCall.Name != filter.Tool && payload.ToolResult.ToolName != filter.Tool {
					continue
				}
			}
			safeEvent, names := safeEventEnvelope(event)
			if safeEvent.Type == "tool_completed" && isSupervisionMutation(names) && s.Work != nil {
				snapshot, err := s.Work.Supervision(ctx, safeEvent.RunID)
				if err != nil {
					return nil, err
				}
				rows = append(rows, inspectedEvent{EventEnvelope: safeEvent, Supervision: &snapshot})
			} else {
				rows = append(rows, safeEvent)
			}
			if len(rows) == filter.Limit {
				break
			}
		}
		value = rows
	case "operations":
		rows := []agent.OperationRecord{}
		for i, op := range view.Operations {
			if uint64(i) < filter.After || filter.Tool != "" && op.ToolName != filter.Tool || filter.ID != "" && op.IdempotencyKey != filter.ID && op.ToolCallID != filter.ID {
				continue
			}
			rows = append(rows, safeOperationRecord(op))
			if len(rows) == filter.Limit {
				break
			}
		}
		value = rows
	case "supervision", "plan":
		if s.Work == nil {
			value = SupervisionSnapshot{RunID: run, Assignments: []SupervisionAssignment{}}
			break
		}
		value, err = s.Work.Supervision(ctx, run)
		if err != nil {
			return nil, err
		}
	case "delegation-events":
		if filter.Tool != "" {
			return nil, errors.New("delegation event inspection does not support a tool filter")
		}
		rows := make([]DelegationLifecycleEvent, 0, len(view.DelegationEvents))
		for _, event := range view.DelegationEvents {
			if event.Sequence > 0 && event.Sequence <= filter.After || filter.Type != "" && event.Type != filter.Type || filter.ID != "" && event.PlanID != filter.ID && event.NodeID != filter.ID && event.RunID != filter.ID && event.ReplacementNodeID != filter.ID {
				continue
			}
			rows = append(rows, event)
			if len(rows) == filter.Limit {
				break
			}
		}
		value = rows
	case "output":
		if filter.ID == "" {
			return nil, errors.New("output inspection requires --operation-id <tool-call-id>")
		}
		doc, err := s.Records.Get(ctx, "tool-output", run+":"+filter.ID)
		if err != nil {
			return nil, err
		}
		value = doc.Data
		for _, operation := range view.Operations {
			if operation.ToolCallID == filter.ID && strings.HasPrefix(operation.ToolName, "subagent_") {
				value = map[string]string{"tool_name": operation.ToolName, "state": "redacted"}
				break
			}
		}
	default:
		return nil, errors.New("unknown inspection record kind")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var redacted any
	if err := json.Unmarshal(policy.Redact(raw), &redacted); err != nil {
		return nil, err
	}
	scrub(redacted)
	return json.Marshal(redacted)
}
