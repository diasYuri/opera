package execution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/tools"
)

func (s *Service) preDelegation(generation string) bool {
	return generation != "" && s.PreDelegationGenerationSource != nil && generation == s.PreDelegationGenerationSource()
}

func (s *Service) preContextRead(generation string) bool {
	return generation != "" && s.PreContextReadGenerationSource != nil && generation == s.PreContextReadGenerationSource()
}

func (s *Service) preTakeover(generation string) bool {
	return generation != "" && s.PreTakeoverGenerationSource != nil && generation == s.PreTakeoverGenerationSource()
}

func (s *Service) preClose(generation string) bool {
	return generation != "" && s.PreCloseGenerationSource != nil && generation == s.PreCloseGenerationSource()
}

func (s *Service) preOptionalPlan(generation string) bool {
	return generation != "" && s.PreOptionalPlanGenerationSource != nil && generation == s.PreOptionalPlanGenerationSource()
}

func (s *Service) preRetry(generation string) bool {
	return generation != "" && s.PreRetryGenerationSource != nil && generation == s.PreRetryGenerationSource()
}

func (s *Service) preGitRead(generation string) bool {
	return generation != "" && s.PreGitReadGenerationSource != nil && generation == s.PreGitReadGenerationSource()
}

func (s *Service) preAlternativeGroup(generation string) bool {
	if generation == "" {
		return false
	}
	return s.PreAlternativeGroupGenerationSource != nil && generation == s.PreAlternativeGroupGenerationSource() ||
		s.PreAlternativeGroupWorkGenerationSource != nil && generation == s.PreAlternativeGroupWorkGenerationSource()
}

func (s *Service) preSubagentSchemas(generation string) bool {
	return generation != "" && s.PreSubagentSchemasGenerationSource != nil && generation == s.PreSubagentSchemasGenerationSource()
}

func (s *Service) preWorkCriteria(generation string) bool {
	return generation != "" && s.PreWorkCriteriaGenerationSource != nil && generation == s.PreWorkCriteriaGenerationSource()
}

func (s *Service) withoutContext(generation string) bool {
	return generation != "" && s.WithoutContextGenerationSource != nil && generation == s.WithoutContextGenerationSource()
}

func (s *Service) prepare(ctx context.Context, id string, request Request) (agent.Snapshot, Metadata, bool, error) {
	if request.ID != "" && !request.newRun {
		metadata, err := s.Metadata(ctx, id)
		if err != nil {
			return agent.Snapshot{}, metadata, false, err
		}
		if metadata.ToolGeneration != "" && metadata.ToolGeneration != s.toolGenerationFor(metadata.WorkContract) &&
			metadata.ToolGeneration != s.toolGeneration() &&
			!s.preDelegation(metadata.ToolGeneration) &&
			!s.preContextRead(metadata.ToolGeneration) &&
			!s.preTakeover(metadata.ToolGeneration) &&
			!s.preOptionalPlan(metadata.ToolGeneration) &&
			!s.preRetry(metadata.ToolGeneration) &&
			!s.preClose(metadata.ToolGeneration) &&
			!s.preGitRead(metadata.ToolGeneration) &&
			!s.preAlternativeGroup(metadata.ToolGeneration) &&
			!s.preSubagentSchemas(metadata.ToolGeneration) &&
			!s.preWorkCriteria(metadata.ToolGeneration) &&
			!s.withoutContext(metadata.ToolGeneration) &&
			(s.LegacyToolGenerationSource == nil || metadata.ToolGeneration != s.LegacyToolGenerationSource()) {
			return agent.Snapshot{}, metadata, false, errors.New("tool generation differs from checkpoint; restore the original tool configuration before resume")
		}
		if metadata.Workspace != s.Workspace || metadata.Provider != s.Provider || metadata.Model != s.Model || metadata.HarnessVersion != HarnessVersion {
			return agent.Snapshot{}, metadata, false, errors.New("resume workspace, provider, model or harness version does not match checkpoint")
		}
		if s.Skills != nil {
			skills := s.Skills.CatalogFor(id)
			if metadata.SkillGeneration != skills.Digest {
				if !skills.MatchesLegacyDigest(metadata.SkillGeneration) {
					return agent.Snapshot{}, metadata, false, errors.New("skill catalog differs from checkpoint; restore the original skills before resume")
				}
				metadata.SkillGeneration = skills.Digest
				if err := s.saveMetadata(ctx, id, metadata); err != nil {
					return agent.Snapshot{}, metadata, false, fmt.Errorf("pin built-in skills for resumed execution: %w", err)
				}
			}
		}
		if metadata.SkillPrompt == "" {
			if request.skillPrompt != "" {
				metadata.SkillPrompt = request.skillPrompt
			} else if metadata.ParentID != "" && s.Work != nil {
				assignmentPrompt, err := s.Work.skillActivationPrompt(ctx, metadata.ParentID, id)
				if err != nil {
					return agent.Snapshot{}, metadata, false, fmt.Errorf("load child assignment for skill activation: %w", err)
				}
				metadata.SkillPrompt = assignmentPrompt
			}
			if metadata.SkillPrompt != "" {
				if err := s.saveMetadata(ctx, id, metadata); err != nil {
					return agent.Snapshot{}, metadata, false, fmt.Errorf("persist child skill activation prompt: %w", err)
				}
			}
		}
		state, err := s.Store.Load(ctx, id)
		if errors.Is(err, agent.ErrStateNotFound) {
			return agent.NewSnapshot(id, agent.AgentSnapshot{RunID: id}), metadata, true, nil
		}
		if err != nil {
			return state, metadata, false, err
		}
		if err := s.recoverControls(ctx, id, &state); err != nil {
			return state, metadata, false, err
		}
		if state.Status == agent.RunAborted && s.QuestionBroker != nil {
			if err := s.closeInterruptedQuestions(ctx, id); err != nil {
				return state, metadata, false, err
			}
		}
		if state.Status != agent.RunCompleted && state.Status != agent.RunWaitingApproval {
			state.Owner = ""
			state.LeaseExpiresAt = time.Time{}
			state.Result = nil
			state.Status = agent.RunRecoverable
			state.Agent.State = agent.StateIdle
			state.Agent.RecoverableErrMsg = ""
		}
		return state, metadata, true, nil
	}
	skillGeneration := ""
	if s.Skills != nil {
		skillGeneration = s.Skills.CatalogFor(id).Digest
	}
	skillActivations := []string(nil)
	if s.Skills != nil {
		skillActivations = s.Skills.ExplicitNames(id, request.skillActivationText(Metadata{}))
	}
	mode, err := ResolveRuntimeMode(request.RuntimeMode)
	if err != nil {
		return agent.Snapshot{}, Metadata{}, false, err
	}
	profile, err := ResolveAgentProfile(request.AgentProfile)
	if err != nil {
		return agent.Snapshot{}, Metadata{}, false, err
	}
	metadata := Metadata{ResponseFormat: s.ResponseFormat, Management: request.Management, ToolGeneration: s.toolGeneration(), SkillGeneration: skillGeneration, SkillActivations: skillActivations, Worker: request.Worker, ParentID: request.ParentID, RuntimeMode: mode.ID, RuntimeModeDigest: mode.Digest(), AgentProfile: profile.ID, ProfileDigest: profile.Digest(), ContextPaths: s.currentContextPaths(), InitialPrompt: request.Prompt, SkillPrompt: request.skillPrompt, Workspace: s.Workspace, Provider: s.Provider, Model: s.Model, SessionID: request.SessionID, HarnessVersion: HarnessVersion}
	if s.Work != nil && request.ParentID == "" && !request.Management {
		metadata.WorkContract = auditContract(request.Prompt)
		if metadata.WorkContract == "" {
			metadata.WorkContract = substantialWorkContract(request.Prompt)
		}
		if metadata.WorkContract == "" {
			metadata.WorkContract = investigationContract(request.Prompt)
		}
		if writableWorkContract(metadata.WorkContract) && (!mode.Tools.AllowMutations || !profile.Tools.AllowMutations) {
			metadata.WorkContract = ""
		}
		metadata.IndependentReview = metadata.WorkContract == auditContractV1 || writableWorkContract(metadata.WorkContract) && requiresIndependentWorkReview(request.Prompt)
		metadata.ToolGeneration = s.toolGenerationFor(metadata.WorkContract)
	}
	if request.newRun && request.ParentID != "" {
		admission, err := s.Metadata(ctx, id)
		if err != nil {
			return agent.Snapshot{}, Metadata{}, false, err
		}
		if admission.ParentID != request.ParentID {
			return agent.Snapshot{}, Metadata{}, false, errors.New("child execution parent does not match its admission")
		}
		metadata.WorkContract = admission.WorkContract
		metadata.AuditRoot = admission.AuditRoot
		metadata.InvestigationRoot = admission.InvestigationRoot
		metadata.WorkReviewMark = admission.WorkReviewMark
		metadata.ToolGeneration = s.toolGenerationFor(metadata.WorkContract)
	}
	if metadata.SessionID == "" {
		metadata.SessionID = id
	}
	state := agent.NewSnapshot(id, agent.AgentSnapshot{RunID: id})
	if request.ContinueFrom != "" {
		prior, err := s.Metadata(ctx, request.ContinueFrom)
		if err != nil || prior.Workspace != s.Workspace {
			return state, metadata, false, errors.New("conversation workspace does not match")
		}
		previous, err := s.Store.Load(ctx, request.ContinueFrom)
		if err != nil {
			return state, metadata, false, err
		}
		if previous.Status != agent.RunCompleted {
			return state, metadata, false, errors.New("resume the pending run before continuing the conversation")
		}
		if s.SessionMemory != nil && prior.ParentID == "" {
			if err := s.useCompletedHead(ctx, request.ContinueFrom, prior); err != nil {
				return state, metadata, false, err
			}
		}
		metadata.ContinuedFrom = request.ContinueFrom
		state.Agent = previous.Agent
		state.Agent.RunID = id
		state.Agent.RunNonce = ""
		state.Agent.RuntimeViewInstanceID = ""
		state.Agent.State = agent.StateIdle
		state.Agent.PolicyIdentity = policy.Identity{}
		state.Agent.IdempotencyKey = ""
		state.Agent.PendingApproval = nil
		state.Agent.RecoverableErrMsg = ""
		metadata.SessionID = prior.SessionID
	}
	if err := s.saveMetadata(ctx, id, metadata); err != nil {
		return state, metadata, true, executionInfrastructureError("persist initial execution metadata", err)
	}
	if err := s.index(ctx, id, metadata, Result{State: "created"}); err != nil {
		return state, metadata, true, executionInfrastructureError("index created execution", err)
	}
	return state, metadata, true, nil
}

// checkRunRecovery blocks ambiguous effects before repairing the boundary or
// entering the approval and child recovery phases.
func (s *Service) checkRunRecovery(ctx context.Context, version uint64, result *Result) ([]agent.OperationRecord, error) {
	id := result.ID
	ops, err := s.Store.Operations(ctx, id)
	if err != nil {
		result.ExitCode = 1
		return nil, err
	}
	for _, op := range ops {
		if op.State == agent.OperationPending {
			result.ExitCode = 4
			result.State = "in_doubt"
			return nil, fmt.Errorf("operation %s has an uncertain effect; reconcile it explicitly before resume", op.IdempotencyKey)
		}
	}
	if s.Records != nil && version > 0 {
		if _, err := s.Records.Get(ctx, "boundaries", fmt.Sprintf("%s:%d", id, version)); errors.Is(err, sql.ErrNoRows) {
			if err := s.Boundary(ctx, id); err != nil {
				*result = Result{ID: id, ExitCode: 1}
				return nil, err
			}
		} else if err != nil {
			*result = Result{ID: id, ExitCode: 1}
			return nil, err
		}
	}
	return ops, nil
}

func repairTranscript(state *agent.Snapshot, operations []agent.OperationRecord) {
	// An interrupted assistant tool call is never executed implicitly on resume.
	// Pending operation records block Execute before the runner is invoked.
	seen := map[string]bool{}
	for _, message := range state.Agent.Transcript {
		if message.ToolResult != nil {
			seen[message.ToolResult.ToolCallID] = true
		}
	}
	var missing []ai.Message
	for _, message := range state.Agent.Transcript {
		for _, call := range message.ToolCalls {
			if !seen[call.ID] {
				if state.Agent.PendingApproval != nil && call.ID == state.Agent.PendingApproval.ToolCall.ID {
					continue
				}
				result := &ai.ToolResult{ToolCallID: call.ID, ToolName: call.Name, IsError: true, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Execution was interrupted. Do not repeat an uncertain effect; ask the user before retrying."}}}
				for _, operation := range operations {
					if operation.ToolCallID == call.ID && operation.ToolName == call.Name && operation.State != agent.OperationPending && operation.Response != nil {
						result.IsError = operation.Response.IsError || operation.Error != nil
						result.Content = nil
						for _, block := range operation.Response.Content {
							result.Content = append(result.Content, ai.ContentBlock{Type: ai.ContentType(block.Type), Text: block.Text})
						}
					}
				}
				missing = append(missing, ai.Message{Role: ai.RoleToolResult, ToolResult: result})
				seen[call.ID] = true
			}
		}
	}
	state.Agent.Transcript = append(state.Agent.Transcript, missing...)
}

// An aborted run loses its in-memory answer channel. Record the missing
// answer as a failure, never as consent or a successful tool result.
func (s *Service) closeInterruptedQuestions(ctx context.Context, id string) error {
	ops, err := s.Store.Operations(ctx, id)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if op.State != agent.OperationPending || !s.QuestionBroker.owns(op.ToolName) {
			continue
		}
		const reason = "question interrupted without a recorded answer"
		response := tools.ToolResponse{IsError: true, Content: []tools.ContentBlock{{Type: tools.ContentText, Text: reason + ". Ask again if needed."}}}
		if err := s.Store.CompleteOperation(ctx, op.IdempotencyKey, response, errors.New(reason)); err != nil {
			return fmt.Errorf("record interrupted question: %w", err)
		}
	}
	return nil
}
