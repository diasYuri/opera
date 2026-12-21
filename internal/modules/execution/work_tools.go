package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	taskmanager "github.com/diasYuri/y/pkg/extensions/task-manager"
	"github.com/diasYuri/y/pkg/tools"
)

func (w *Work) Register(registry *tools.Registry) error {
	if err := w.registerTaskTools(registry); err != nil {
		return err
	}
	if err := w.registerChildTools(registry); err != nil {
		return err
	}
	if err := w.registerDelegationTools(registry); err != nil {
		return err
	}
	if err := w.RegisterBoard(registry); err != nil {
		return fmt.Errorf("register subagent board: %w", err)
	}
	if err := w.registerWorkCriteria(registry); err != nil {
		return err
	}
	return w.registerAuditTools(registry)
}

func (w *Work) registerTaskTools(registry *tools.Registry) error {
	sample := taskmanager.New()
	source := tools.NewRegistry()
	defer func() { _ = source.Close(context.Background()) }()
	if err := sample.Register(source); err != nil {
		return err
	}
	for _, name := range []string{"task_create", "task_list", "task_start", "task_complete", "task_refine"} {
		desc, _, ok := source.Get(name)
		if !ok {
			return fmt.Errorf("task descriptor unavailable")
		}
		name := name
		if err := registry.Add(desc, tools.ToolHandlerFunc(func(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
			w.taskMu.Lock()
			defer w.taskMu.Unlock()
			if name == "task_complete" && w.delegationModeForRun(req.RunID).planned() {
				var input struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(req.Arguments, &input); err != nil {
					return tools.ToolResponse{}, err
				}
				if err := w.checkTaskReview(ctx, req.RunID, strings.TrimSpace(input.ID)); err != nil {
					return tools.ToolResponse{}, err
				}
			}
			snap, err := w.Tasks(ctx, req.RunID)
			if err != nil {
				return tools.ToolResponse{}, err
			}
			manager := taskmanager.New()
			if err := manager.Restore(snap); err != nil {
				return tools.ToolResponse{}, err
			}
			r := tools.NewRegistry()
			defer func() { _ = r.Close(context.Background()) }()
			if err := manager.Register(r); err != nil {
				return tools.ToolResponse{}, err
			}
			_, handler, _ := r.Get(name)
			result, err := handler.Handle(ctx, req)
			if err == nil && !result.IsError && name == "task_complete" && manager.AllComplete() {
				work, workErr := w.workCompletion(ctx, req.RunID)
				if workErr != nil {
					return tools.ToolResponse{}, workErr
				}
				if remaining, _ := pendingWork(work); len(remaining) != 0 {
					return tools.ToolResponse{}, fmt.Errorf("required work criteria remain open: %s", strings.Join(remaining, " "))
				}
			}
			if err == nil {
				err = w.Store.Put(ctx, "tasks", req.RunID, manager.Snapshot())
			}
			return result, err
		})); err != nil {
			return err
		}
	}
	return nil
}

func (w *Work) registerChildTools(registry *tools.Registry) error {
	for _, name := range []string{"subagent_spawn", "subagent_list", "subagent_wait", "subagent_cancel"} {
		name := name
		schema := json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"},"name":{"type":"string"},"id":{"type":"string"},"task_id":{"type":"string"}},"additionalProperties":false}`)
		if err := registry.Add(tools.ToolDescriptor{Name: name, Description: "Manage process-owned local child executions. Spawn returns an ID; list/wait shows durable results and approvals. Children share the workspace.", InputSchema: schema}, tools.ToolHandlerFunc(func(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
			var in struct {
				Prompt, Name, ID string
				TaskID           string `json:"task_id"`
			}
			if err := json.Unmarshal(req.Arguments, &in); err != nil {
				return tools.ToolResponse{}, err
			}
			var value any
			var err error
			var noProgress *NoProgressDiagnostic
			var supervisionSnapshot *SupervisionSnapshot
			var listedChildren []Child
			switch name {
			case "subagent_spawn":
				mode := w.delegationModeForRun(req.RunID)
				if mode == delegationRestricted || mode == delegationBoardOnly {
					return tools.ToolResponse{}, errors.New("child execution is disabled in this delegation mode")
				}
				idempotencyKey := req.IdempotencyKey
				if idempotencyKey == "" {
					idempotencyKey = req.RequestID
				}
				if idempotencyKey == "" {
					idempotencyKey = req.ID
				}
				if mode.planned() {
					if in.Name == "" || in.Prompt == "" {
						return tools.ToolResponse{}, errors.New("name and prompt are required for an ad hoc assignment")
					}
					value, err = w.addAdHocDelegation(ctx, req.RunID, idempotencyKey, in.Name, in.Prompt, in.TaskID)
					break
				}
				w.Service.activeMu.Lock()
				root := w.Service.active[req.RunID].ctx
				w.Service.activeMu.Unlock()
				if root == nil {
					return tools.ToolResponse{}, errors.New("parent execution is not active")
				}
				value, err = w.SpawnIdempotent(root, req.RunID, in.Name, in.Prompt, in.TaskID, idempotencyKey)
			case "subagent_list":
				children, listErr := w.Children(ctx, req.RunID)
				if listErr != nil {
					return tools.ToolResponse{}, listErr
				}
				useSupervision := w.delegationModeForRun(req.RunID).planned()
				if !useSupervision && w.Store != nil {
					_, planErr := w.GetDelegationPlan(ctx, req.RunID)
					if planErr == nil {
						useSupervision = true
					} else if !errors.Is(planErr, sql.ErrNoRows) {
						return tools.ToolResponse{}, planErr
					}
				}
				if useSupervision {
					supervision, supervisionErr := w.Supervision(ctx, req.RunID)
					if supervisionErr != nil {
						return tools.ToolResponse{}, supervisionErr
					}
					supervisionSnapshot = &supervision
					noProgress = supervision.NoProgress
					byRun := make(map[string]SupervisionAssignment, len(supervision.Assignments))
					planRevision := uint64(0)
					if supervision.Plan != nil {
						planRevision = supervision.Plan.Revision
					}
					for _, assignment := range supervision.Assignments {
						if assignment.RunID != "" {
							byRun[assignment.RunID] = assignment
						}
					}
					for i := range children {
						c := &children[i]
						assignment, hasAssignment := byRun[c.ID]
						if hasAssignment && assignment.Archived {
							redactArchivedChild(c)
						}
						if c.Extra == nil {
							c.Extra = make(map[string]json.RawMessage)
						}
						attempt := c.attempt
						if hasAssignment {
							attempt = assignment.Attempt
						}
						c.Extra["attempt"], err = json.Marshal(attempt)
						if err != nil {
							return tools.ToolResponse{}, err
						}
						c.Extra["plan_revision"], err = json.Marshal(planRevision)
						if err != nil {
							return tools.ToolResponse{}, err
						}
						if hasAssignment {
							for key, value := range map[string]any{
								"node_id": assignment.NodeID, "run_state": assignment.RunState,
								"delivery_state": assignment.DeliveryState, "archived": assignment.Archived,
								"assignment_owner": assignment.AssignmentOwner, "assignment_state": assignment.State,
								"optional":          assignment.Optional,
								"assignment_reason": assignment.Reason, "assignment_next_action": assignment.NextAction,
								"abandoned_by": assignment.AbandonedBy, "abandon_reason": assignment.AbandonReason,
								"review_decision": assignment.ReviewDecision,
							} {
								c.Extra[key], err = json.Marshal(value)
								if err != nil {
									return tools.ToolResponse{}, err
								}
							}
							if assignment.CurrentNodeID != "" {
								c.Extra["current_node_id"], err = json.Marshal(assignment.CurrentNodeID)
								if err != nil {
									return tools.ToolResponse{}, err
								}
								c.Extra["current_attempt"], err = json.Marshal(assignment.CurrentAttempt)
								if err != nil {
									return tools.ToolResponse{}, err
								}
								c.Extra["current_owner"], err = json.Marshal(assignment.CurrentOwner)
								if err != nil {
									return tools.ToolResponse{}, err
								}
							}
						}
					}
				}
				value = children
				listedChildren = children
			case "subagent_wait":
				if in.ID == "" {
					err = w.WaitChildren(ctx, req.RunID)
					value = "children settled"
				} else {
					child, e := w.child(ctx, in.ID)
					if e != nil || child.ParentID != req.RunID {
						return tools.ToolResponse{}, errors.New("child does not belong to parent")
					}
					w.yield(req.RunID)
					err = w.waitChildWithEvents(ctx, req.RunID, in.ID)
					if err == nil {
						child, err = w.child(ctx, in.ID)
					}
					if err == nil {
						var supervision SupervisionSnapshot
						supervision, err = w.Supervision(ctx, req.RunID)
						if err == nil {
							for _, assignment := range supervision.Assignments {
								if assignment.RunID != child.ID || !assignment.Archived {
									continue
								}
								planRevision := uint64(0)
								if supervision.Plan != nil {
									planRevision = supervision.Plan.Revision
								}
								if err = markArchivedChild(&child, assignment, planRevision); err != nil {
									break
								}
								break
							}
							value = child
						}
					}
				}
			case "subagent_cancel":
				if err := w.CancelChild(ctx, req.RunID, in.ID); err != nil {
					return tools.ToolResponse{}, err
				}
				value = "cancellation requested"
			}
			if err != nil {
				return tools.ToolResponse{}, err
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return tools.ToolResponse{}, err
			}
			if noProgress != nil {
				value = struct {
					Children   []Child               `json:"children"`
					NoProgress *NoProgressDiagnostic `json:"no_progress"`
				}{Children: listedChildren, NoProgress: noProgress}
				raw, err = json.Marshal(value)
				if err != nil {
					return tools.ToolResponse{}, err
				}
			}
			response := tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: string(raw)}}, Details: raw}
			if noProgress != nil {
				message := fmt.Sprintf("No progress detected for %s after %d attempts (threshold %d). Preferred action: %s. Available actions: %s.", strings.ReplaceAll(noProgress.Kind, "_", " "), noProgress.Count, noProgress.Threshold, noProgress.NextAction, strings.Join(noProgress.AvailableActions, ", "))
				response.Content = append(response.Content, tools.ContentBlock{Type: tools.ContentText, Text: message})
			}
			if supervisionSnapshot != nil && (supervisionSnapshot.Plan != nil || len(supervisionSnapshot.Assignments) > 0) {
				currentGeneration := w.delegationModeForRun(req.RunID) == delegationPlanned
				if currentGeneration {
					supervisionSnapshot.Assignments = slices.Clone(supervisionSnapshot.Assignments)
					slices.SortStableFunc(supervisionSnapshot.Assignments, func(a, b SupervisionAssignment) int {
						if a.Archived == b.Archived {
							return 0
						}
						if a.Archived {
							return 1
						}
						return -1
					})
				}
				supervisionJSON, marshalErr := json.Marshal(supervisionSnapshot)
				if marshalErr != nil {
					return tools.ToolResponse{}, marshalErr
				}
				block := tools.ContentBlock{Type: tools.ContentText, Text: string(supervisionJSON)}
				if currentGeneration {
					response.Content = slices.Insert(response.Content, 0, block)
				} else {
					response.Content = append(response.Content, block)
				}
			}
			return response, nil
		})); err != nil {
			return err
		}
	}
	return nil
}

func redactArchivedChild(child *Child) {
	child.Name = ""
	child.Request.Name = ""
	child.Request.Prompt = ""
	child.Request.Extra = nil
	child.LegacyResult = nil
	child.Error = ""
	child.Outcome = Result{
		ID:         child.Outcome.ID,
		SessionID:  child.Outcome.SessionID,
		State:      child.Outcome.State,
		ExitCode:   child.Outcome.ExitCode,
		Checkpoint: child.Outcome.Checkpoint,
	}
	child.Extra = nil
}

func markArchivedChild(child *Child, assignment SupervisionAssignment, revision uint64) error {
	redactArchivedChild(child)
	child.nodeID = assignment.NodeID
	child.Extra = make(map[string]json.RawMessage)
	for key, value := range map[string]any{
		"attempt": assignment.Attempt, "plan_revision": revision, "node_id": assignment.NodeID,
		"run_state": assignment.RunState, "delivery_state": assignment.DeliveryState,
		"archived": true, "assignment_owner": assignment.AssignmentOwner, "review_decision": assignment.ReviewDecision,
		"current_node_id": assignment.CurrentNodeID, "current_attempt": assignment.CurrentAttempt,
		"current_owner": assignment.CurrentOwner,
	} {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		child.Extra[key] = raw
	}
	return nil
}

func (w *Work) checkTaskReview(ctx context.Context, parent, task string) error {
	plan, err := w.GetDelegationPlan(ctx, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, node := range plan.Nodes {
		if task != "" && node.TaskID == task && node.State != "accepted" {
			return fmt.Errorf("task %q awaits review of assignment %q", task, node.ID)
		}
	}
	return nil
}
