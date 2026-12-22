package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
)

const correctionContractV1 = "correction.v1"
const implementationContractV1 = "implementation.v1"
const diagnosisContractV1 = "diagnosis.v1"
const assignmentContractV1 = "assignment.v1"

var errWorkIncomplete = errors.New("required work remains incomplete")
var errWorkerBudget = errors.New("shared worker token budget exhausted; increase limits.worker_tokens explicitly")

func (w *Work) pendingDelegatedWork(ctx context.Context, id, reason string) error {
	work, err := w.workCompletion(ctx, id)
	if err != nil {
		return err
	}
	if work == nil {
		return errors.New(reason)
	}
	return fmt.Errorf("%w: %s: %w", errWorkIncomplete, reason, agent.ErrRetry)
}

const correctionContractGuidance = "This run has a verified correction contract. Inspect it with task_criteria. Reproduce the reported failure with the relevant test command, change the affected source through workspace edit tools, and rerun the same test after the final edit. Use direct command arguments rather than a shell pipeline. A prose claim does not satisfy a criterion. If the required check is unavailable, explain the specific blocker so the unfinished work can be resumed."

type WorkCompletion struct {
	Contract           string                   `json:"contract"`
	Revision           uint64                   `json:"revision"`
	Criteria           []WorkCriterion          `json:"criteria"`
	Observed           []WorkObservation        `json:"observed,omitempty"`
	AuditChanges       []AuditChange            `json:"audit_changes,omitempty"`
	Findings           []AuditFinding           `json:"findings,omitempty"`
	Instructions       []WorkInstruction        `json:"instructions,omitempty"`
	CheckReplacements  []WorkCheckReplacement   `json:"check_replacements,omitempty"`
	ReviewContext      []WorkCriterion          `json:"review_context,omitempty"`
	Located            *investigationHit        `json:"located,omitempty"`
	CoverageExclusions []InvestigationExclusion `json:"coverage_exclusions,omitempty"`
	evidence           map[string]string
	evidenceRefs       map[string]string
}

type WorkObservation struct {
	Operation     string `json:"operation_id"`
	Tool          string `json:"tool"`
	ToolCall      string `json:"tool_call_id,omitempty"`
	ObservationID string `json:"observation_id,omitempty"`
	Path          string `json:"path,omitempty"`
	Line          int    `json:"line,omitempty"`
}

type WorkCriterion struct {
	ID        string `json:"id"`
	Parent    string `json:"parent,omitempty"`
	Objective string `json:"objective,omitempty"`
	Remaining string `json:"remaining,omitempty"`
	Operation string `json:"operation_id,omitempty"`
	Partial   bool   `json:"partial,omitempty"`
}

type InvestigationExclusion struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

func (c *WorkCompletion) VerifiedCount() int {
	if c == nil {
		return 0
	}
	count := 0
	for _, criterion := range c.Criteria {
		if criterion.Remaining == "" && !criterion.Partial {
			count++
		}
	}
	return count
}

func (c *WorkCompletion) FindingCounts() (verified, hypotheses, limitations int) {
	if c == nil {
		return 0, 0, 0
	}
	for _, finding := range c.Findings {
		switch finding.Classification {
		case "verified":
			verified++
		case "documented_limitation":
			limitations++
		default:
			hypotheses++
		}
	}
	return verified, hypotheses, limitations
}

func workCriterionByID(work *WorkCompletion, id string) *WorkCriterion {
	if work != nil && id != "" {
		for i := range work.Criteria {
			if work.Criteria[i].ID == id {
				return &work.Criteria[i]
			}
		}
	}
	return nil
}
func substantialWorkContract(prompt string) string {
	intent := strings.ToLower(prompt)
	words := strings.FieldsFunc(intent, func(r rune) bool { return !unicode.IsLetter(r) })
	scope := slices.ContainsFunc(words, func(word string) bool {
		return slices.Contains([]string{"substancial", "substantial", "complexo", "complexa", "complex", "amplo", "ampla", "crosscutting", "migration", "migração", "multi", "multiplataforma", "integral", "todos", "todas", "grande"}, word)
	})
	scope = scope || requiresIndependentWorkReview(prompt) || len(requestedOutcomes(prompt)) > 1 ||
		strings.Contains(intent, "de ponta a ponta") || strings.Contains(intent, "end-to-end") ||
		strings.Contains(intent, "modo profundo") || strings.Contains(intent, "deep work")
	if !scope {
		return ""
	}
	has := func(v ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return slices.Contains(v, word) })
	}
	switch {
	case has("corrija", "corrigir", "conserte", "consertar", "fix", "repair", "resolva", "resolver"):
		return correctionContractV1
	case has("implemente", "implementar", "migre", "migrar", "refatore", "refatorar", "implement", "migrate", "refactor"):
		return implementationContractV1
	case has("investigue", "investigar", "diagnostique", "diagnosticar", "investigate", "diagnose"):
		return diagnosisContractV1
	}
	return ""
}

func writableWorkContract(contract string) bool {
	return contract == correctionContractV1 || contract == implementationContractV1
}

func (s *Service) workCompletion(ctx context.Context, runID string, metadata Metadata) (*WorkCompletion, error) {
	contract := metadata.WorkContract
	if contract == "" {
		return nil, nil
	}
	if !writableWorkContract(contract) && contract != diagnosisContractV1 && contract != assignmentContractV1 && contract != auditContractV1 && !isInvestigationContract(contract) {
		return nil, fmt.Errorf("unsupported work completion contract %q", contract)
	}
	operations, err := s.Store.Operations(ctx, runID)
	if err != nil {
		return nil, err
	}
	if contract == assignmentContractV1 {
		out := &WorkCompletion{Contract: contract, Observed: workObservations(runID, operations)}
		if metadata.WorkReviewMark != "" && metadata.ParentID != "" {
			source, err := s.Metadata(ctx, metadata.ParentID)
			if err != nil {
				return nil, err
			}
			if source.WorkContract != assignmentContractV1 {
				context, err := s.workCompletion(ctx, metadata.ParentID, source)
				if err != nil {
					return nil, err
				}
				if context != nil {
					for _, criterion := range context.Criteria {
						if criterion.ID != independentReviewCriterion {
							out.ReviewContext = append(out.ReviewContext, criterion)
						}
					}
				}
			}
		}
		return out, nil
	}
	if contract == auditContractV1 {
		result, err := s.auditCompletion(ctx, runID, operations)
		if err != nil {
			return nil, err
		}
		if err := s.addWorkInstructions(ctx, runID, result); err != nil {
			return nil, err
		}
		return s.withWorkReview(ctx, runID, metadata, result)
	}
	if contract == diagnosisContractV1 {
		result := observedDiagnosis(runID, operations)
		return result, s.addWorkInstructions(ctx, runID, result)
	}
	if isInvestigationContract(contract) {
		plan, _, err := loadWorkPlan(ctx, s.Records, runID)
		if err != nil {
			return nil, err
		}
		result := investigationCompletion(ctx, s.Workspace, runID, contract, plan, operations, s.AuditRead, s.UntrackedInventory, s.InvestigationInventory)
		if contract == broadInvestigationContractV1 {
			s.applyPartialInvestigation(ctx, runID, plan, operations, result)
		}
		if contract != pointInvestigationContractV1 && result.Criteria[0].Remaining == "" && !investigationGitCurrent(ctx, s.Workspace, runID, operations, s.InvestigationGit) {
			result.Criteria[0].Remaining = "Git status or diff evidence changed or could not be rechecked. Repeat git_status and the complete staged and unstaged diffs."
			result.Criteria[0].Operation = ""
		}
		if contract == broadInvestigationContractV1 && result.Located == nil && result.Criteria[0].Remaining == "" && (result.Criteria[2].Remaining == "" || result.Criteria[2].Partial) {
			result.Criteria[1].Partial = true
			result.Criteria[1].Remaining = "Inconclusive: no target was confirmed. The observed coverage does not prove absence."
		}
		return result, nil
	}
	if s.Work != nil {
		accepted, err := s.Work.acceptedWorkEdits(ctx, runID)
		if err != nil {
			return nil, err
		}
		operations = append(operations, accepted...)
	}
	artifacts, err := s.workArtifacts(ctx, runID)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(operations, func(a, b agent.OperationRecord) int {
		return a.CompletedAt.Compare(b.CompletedAt)
	})
	result := &WorkCompletion{Contract: contract, Criteria: []WorkCriterion{
		{ID: "reproduce", Remaining: "Observe the failure with a relevant direct test command."},
		{ID: "correct", Remaining: "Apply a workspace correction after reproducing the failure."},
		{ID: "verify", Remaining: "Rerun the reproducing test successfully after the final change."},
	}}
	isCorrection := contract == correctionContractV1
	if !isCorrection {
		result.Criteria[1].Remaining = "Apply the required workspace change."
		result.Criteria[2].Remaining = "Run the relevant integration check after the final change."
	}
	reproduced, corrected, verified := &result.Criteria[0], &result.Criteria[1], &result.Criteria[2]
	failedChecks := make(map[[32]byte]agent.OperationRecord)
	pathEdits := map[string]agent.OperationRecord{}
	result.evidence = make(map[string]string)
	result.evidenceRefs = make(map[string]string)
	counts := operationCallCounts(operations)
	recordEvidence := func(op agent.OperationRecord, kind string) {
		ref := workOperationRef(op)
		if kind == "" {
			delete(result.evidence, ref)
		} else {
			result.evidence[ref] = kind
			result.evidenceRefs[ref] = ref
		}
		if counts[op.ToolCallID] == 1 {
			if kind == "" {
				delete(result.evidence, op.ToolCallID)
			} else {
				result.evidence[op.ToolCallID] = kind
				result.evidenceRefs[op.ToolCallID] = ref
			}
		}
	}
	var change agent.OperationRecord
	for _, operation := range operations {
		if operation.State != agent.OperationCompleted || operation.Error != nil || operation.Response == nil || operation.ToolCallID == "" || operation.CompletedAt.IsZero() {
			continue
		}
		key, exit, check := observedTest(operation)
		if check {
			if exit == 1 {
				failedChecks[key] = operation
				reproduced.Operation = workOperationRef(operation)
				recordEvidence(operation, "reproduce")
				if verified.Operation != "" {
					clearCheckEvidence(result.evidence)
					verified.Operation = ""
				}
			}
			if baseline, ok := failedChecks[key]; exit == 0 && !change.CompletedAt.IsZero() && change.CompletedAt.Before(operation.StartedAt) && (!isCorrection || ok && baseline.CompletedAt.Before(change.StartedAt)) && checkObservedArtifacts(operation, artifacts) {
				if isCorrection {
					reproduced.Operation = workOperationRef(baseline)
				}
				verified.Operation = workOperationRef(operation)
				recordEvidence(operation, "verify")
			}
			continue
		}
		switch operation.ToolName {
		case "write_file", "edit", "patch":
			if !operation.Response.IsError {
				for _, path := range workEditPaths(operation) {
					recordEvidence(pathEdits[path], "")
					pathEdits[path] = operation
				}
				change = operation
				verified.Operation = ""
				corrected.Operation = ""
				if reproduced.Operation != "" || !isCorrection {
					corrected.Operation = workOperationRef(operation)
					recordEvidence(operation, "correct")
				}
				clearCheckEvidence(result.evidence)
			}
		default:
			if IsWorkspaceMutation(operation.ToolName) {
				verified.Operation = ""
				clearCheckEvidence(result.evidence)
			}
		}
	}
	if !isCorrection {
		result.Criteria = result.Criteria[1:]
	}
	for i := range result.Criteria {
		if result.Criteria[i].Operation != "" {
			result.Criteria[i].Remaining = ""
		}
	}
	if s.Records != nil {
		plan, _, err := loadWorkPlan(ctx, s.Records, runID)
		if err != nil {
			return nil, err
		}
		result.appendUserCriteria(metadata.InitialPrompt, plan)
		result.applyRefinements(plan)
		result.Instructions = plan.Instructions
		for _, alternative := range plan.Alternatives {
			comparison, err := observeWorkReplacement(alternative, result, operations)
			if err != nil {
				return nil, err
			}
			result.CheckReplacements = append(result.CheckReplacements, comparison)
		}
	}
	return s.withWorkReview(ctx, runID, metadata, result)
}

var requestedOutcomeLine = regexp.MustCompile(`^\s*(?:[-*]\s+|\d+[.)]\s+)(\S.*)$`)

func requestedOutcomes(prompt string) []string {
	var objectives []string
	for _, line := range strings.Split(prompt, "\n") {
		if match := requestedOutcomeLine.FindStringSubmatch(line); len(match) == 2 {
			objectives = append(objectives, contextdata.RedactText(sanitizeBoardText(match[1])))
		}
	}
	return objectives
}

func (c *WorkCompletion) appendUserCriteria(prompt string, plan workPlan) {
	objectives := requestedOutcomes(prompt)
	for _, instruction := range plan.Instructions {
		objectives = append(objectives, requestedOutcomes(instruction.Text)...)
	}
	for i, text := range objectives {
		id := fmt.Sprintf("request-%d", i+1)
		criterion := WorkCriterion{ID: id, Objective: text, Remaining: "Verify this requested outcome on the current version and record its observed check."}
		if op := plan.UserEvidence[id]; op != "" && c.evidence[op] == "verify" {
			criterion.Operation = op
			criterion.Remaining = ""
		}
		c.Criteria = append(c.Criteria, criterion)
	}
}

func (s *Service) addWorkInstructions(ctx context.Context, runID string, result *WorkCompletion) error {
	if s.Records == nil {
		return nil
	}
	plan, _, err := loadWorkPlan(ctx, s.Records, runID)
	result.Instructions = plan.Instructions
	return err
}

func observedDiagnosis(runID string, ops []agent.OperationRecord) *WorkCompletion {
	work := &WorkCompletion{Contract: diagnosisContractV1, Criteria: []WorkCriterion{
		{ID: "observed_behavior", Remaining: "Observe the reported behavior with a relevant reproducing check."},
		{ID: "trace", Remaining: "Inspect the relevant implementation or contract to connect the observation to a cause."},
	}}
	for _, op := range ops {
		if op.RunID != runID || op.State != agent.OperationCompleted || op.Error != nil || op.Response == nil || op.ToolCallID == "" {
			continue
		}
		if _, exit, ok := observedTest(op); ok && exit == 1 {
			work.Criteria[0].Operation = op.ToolCallID
			work.Criteria[0].Remaining = ""
		}
		if op.ToolName == "read_file" && !op.Response.IsError {
			work.Criteria[1].Operation = op.ToolCallID
			work.Criteria[1].Remaining = ""
		}
	}
	return work
}

func (w *Work) acceptedWorkEdits(ctx context.Context, runID string) ([]agent.OperationRecord, error) {
	plan, err := w.GetDelegationPlan(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result []agent.OperationRecord
	for _, node := range plan.Nodes {
		if node.State != "accepted" || node.Owner != "child" || node.DeliveryContractVersion != observedDeliveryVersion || len(node.WriteScope) == 0 {
			continue
		}
		ops, err := w.Service.Store.Operations(ctx, node.ChildID)
		if err != nil {
			return nil, err
		}
		for _, op := range ops {
			if op.RunID == node.ChildID && IsWorkspaceMutation(op.ToolName) {
				result = append(result, op)
			}
		}
	}
	return result, nil
}

func workObservations(id string, operations []agent.OperationRecord) []WorkObservation {
	var observed []WorkObservation
	counts := operationCallCounts(operations)
	for _, op := range operations {
		if op.RunID != id || op.State != agent.OperationCompleted || op.Error != nil || op.Response == nil || op.Response.IsError || op.ToolCallID == "" {
			continue
		}
		reference := workOperationRef(op)
		if reference == "" {
			continue
		}
		observation := WorkObservation{Operation: reference, Tool: op.ToolName}
		if counts[op.ToolCallID] == 1 {
			observation.ToolCall = op.ToolCallID
		}
		switch op.ToolName {
		case "write_file", "edit", "patch":
			observed = append(observed, observation)
		case "bash":
			if _, exit, ok := observedTest(op); ok && exit == 0 {
				observed = append(observed, observation)
			}
		default:
			if alternativeSearchReadTool(op.ToolName) {
				observed = append(observed, observation)
			}
		}
	}
	slices.SortFunc(observed, func(a, b WorkObservation) int { return strings.Compare(a.Operation, b.Operation) })
	return observed
}

func operationCallCounts(operations []agent.OperationRecord) map[string]int {
	counts := make(map[string]int, len(operations))
	for _, op := range operations {
		counts[op.ToolCallID]++
	}
	return counts
}

func workOperationRef(op agent.OperationRecord) string {
	if op.IdempotencyKey != "" {
		return op.IdempotencyKey
	}
	return op.ToolCallID
}

func workRefMatches(op agent.OperationRecord, counts map[string]int, reference string) bool {
	return reference != "" && (op.IdempotencyKey == reference || op.ToolCallID == reference && counts[op.ToolCallID] == 1)
}

func clearCheckEvidence(evidence map[string]string) {
	for id, kind := range evidence {
		if kind == "verify" {
			delete(evidence, id)
		}
	}
}

func (c *WorkCompletion) applyRefinements(plan workPlan) {
	c.Revision = plan.Revision
	kinds := map[string]string{}
	for _, initial := range c.Criteria {
		kind := initial.ID
		if strings.HasPrefix(kind, "request-") {
			kind = "verify"
		}
		kinds[initial.ID] = kind
	}
	for _, refinement := range plan.Refinements {
		kind := kinds[refinement.Parent]
		kinds[refinement.ID] = kind
		criterion := WorkCriterion{ID: refinement.ID, Parent: refinement.Parent, Objective: refinement.Objective, Remaining: "Record observed evidence for this required slice."}
		if refinement.Evidence != "" && c.evidence[refinement.Evidence] == kind {
			criterion.Operation = refinement.Evidence
			criterion.Remaining = ""
		}
		c.Criteria = append(c.Criteria, criterion)
	}
	open := make(map[string]bool)
	for i := len(c.Criteria) - 1; i >= 0; i-- {
		criterion := &c.Criteria[i]
		if open[criterion.ID] && criterion.Remaining == "" {
			criterion.Remaining = "Resolve the required criteria derived from this obligation."
		}
		if criterion.Parent != "" && criterion.Remaining != "" {
			open[criterion.Parent] = true
		}
	}
}

func observedTest(operation agent.OperationRecord) (key [32]byte, exit int, ok bool) {
	if operation.ToolName != "bash" {
		return key, 0, false
	}
	details, ok := readWorkCommand(operation)
	if !ok || details.TimedOut {
		return key, 0, false
	}
	if !testInvocation(filepath.Base(details.Command), details.Args) || (*details.ExitCode == 0) == operation.Response.IsError {
		return key, 0, false
	}
	args := details.Args
	if filepath.Base(details.Command) == "go" {
		args = normalizeGoTestCheck(args)
	}
	identity, _ := json.Marshal([]any{details.Command, args, details.CWD})
	return sha256.Sum256(identity), *details.ExitCode, true
}

func normalizeGoTestCheck(args []string) []string {
	normalized := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-args" || args[i] == "--":
			return append(normalized, args[i:]...)
		case args[i] == "-count=1":
		case args[i] == "-count" && i+1 < len(args) && args[i+1] == "1":
			i++
		default:
			normalized = append(normalized, args[i])
		}
	}
	return normalized
}

func testInvocation(executable string, args []string) bool {
	if executable == "pytest" {
		return true
	}
	if len(args) == 0 {
		return false
	}
	switch executable {
	case "go", "cargo", "npm", "pnpm", "yarn", "dotnet":
		return args[0] == "test"
	case "python", "python3":
		return len(args) >= 2 && args[0] == "-m" && (args[1] == "pytest" || args[1] == "unittest")
	default:
		return false
	}
}

func (w *Work) workCompletion(ctx context.Context, id string) (*WorkCompletion, error) {
	if w.Service == nil || w.Service.Store == nil {
		return nil, nil
	}
	metadata, err := w.Service.Metadata(ctx, id)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return w.Service.workCompletion(ctx, id, metadata)
}

func (w *Work) beforeWorkComplete(ctx context.Context, a *agent.Agent, id string) (agent.CompletionDecision, error) {
	work, err := w.workCompletion(ctx, id)
	if err != nil || work == nil {
		return agent.CompletionAllow, err
	}
	if work.Contract == auditContractV1 {
		if err := w.Service.refreshAudit(ctx, id); err != nil {
			return agent.CompletionAllow, err
		}
		work, err = w.workCompletion(ctx, id)
		if err != nil {
			return agent.CompletionAllow, err
		}
	}
	if writableWorkContract(work.Contract) {
		if _, err := w.Service.refreshWorkArtifacts(ctx, id); err != nil {
			return agent.CompletionAllow, err
		}
		work, err = w.workCompletion(ctx, id)
		if err != nil {
			return agent.CompletionAllow, err
		}
	}
	remaining, progress := pendingWork(work)
	if len(remaining) == 0 {
		return agent.CompletionAllow, nil
	}
	if len(remaining) > 12 {
		remaining = append(remaining[:12:12], fmt.Sprintf("and %d further open criteria; consult the inventory", len(remaining)-12))
	}
	diagnostic, err := w.recordDelegationNoProgress(ctx, id, delegationCompletionKind, work.Contract, delegationCompletionThreshold, "resume_work", strings.Join(progress, "\n"))
	if err != nil {
		return agent.CompletionAllow, err
	}
	if diagnostic != nil {
		return agent.CompletionAllow, fmt.Errorf("%w: %s: %w", errWorkIncomplete, strings.Join(remaining, " "), agent.ErrRetry)
	}
	a.Steer(summarizer.TagMessageDetails(
		ai.Message{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Required work criteria remain open. " + strings.Join(remaining, " ")}}},
		summarizer.OriginEnvelope{Origin: summarizer.OriginRuntimeSteer, Version: 1, Kind: "work_completion"},
	))
	return agent.CompletionContinue, nil
}

func pendingWork(work *WorkCompletion) (remaining, progress []string) {
	if work == nil {
		return nil, nil
	}
	progress = append(progress, fmt.Sprint(work.Revision))
	for _, criterion := range work.Criteria {
		if criterion.Remaining != "" && !criterion.Partial {
			remaining = append(remaining, criterion.ID+": "+criterion.Remaining)
		}
		progress = append(progress, criterion.ID, criterion.Operation, criterion.Remaining)
	}
	return remaining, progress
}

type workProgressFloor struct{}

func withWorkProgressFloor(ctx context.Context, operations []agent.OperationRecord) context.Context {
	var floor time.Time
	for _, operation := range operations {
		if operation.CompletedAt.After(floor) {
			floor = operation.CompletedAt
		}
	}
	return context.WithValue(ctx, workProgressFloor{}, floor)
}

func (w *Work) checkWorkToolProgress(ctx context.Context, runID string) error {
	if w.Service == nil || w.Service.Store == nil {
		return nil
	}
	metadata, err := w.Service.Metadata(ctx, runID)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || metadata.WorkContract == "" {
		return err
	}
	ops, err := w.Service.Store.Operations(ctx, runID)
	if err != nil {
		return err
	}
	floor, _ := ctx.Value(workProgressFloor{}).(time.Time)
	ops = slices.DeleteFunc(ops, func(op agent.OperationRecord) bool {
		return !op.CompletedAt.IsZero() && !op.CompletedAt.After(floor)
	})
	if len(ops) < 6 || w.hasActiveDelegationProgress(ctx, runID) {
		return nil
	}
	slices.SortStableFunc(ops, func(a, b agent.OperationRecord) int { return a.CompletedAt.Compare(b.CompletedAt) })
	ops = ops[max(0, len(ops)-12):]
	var signatures [][32]byte
	for _, op := range ops {
		if op.State == agent.OperationPending || IsWorkspaceMutation(op.ToolName) && !IsWorkContractTool(op.ToolName) || op.ToolName == "subagent_wait" || op.ToolName == "user_question" {
			signatures = signatures[:0]
			continue
		}
		var response any
		if op.Response != nil {
			response = []any{op.Response.IsError, op.Response.Content, op.Response.Details}
		}
		raw, err := json.Marshal([]any{op.ToolName, op.ArgumentsHash, op.State, response})
		if err != nil {
			return err
		}
		signatures = append(signatures, sha256.Sum256(raw))
	}
	for width := 1; width <= 3; width++ {
		end := len(signatures)
		if end < 6 || end < 3*width {
			continue
		}
		a, b, c := signatures[end-width:end], signatures[end-2*width:end-width], signatures[end-3*width:end-2*width]
		if slices.Equal(a, b) && slices.Equal(b, c) {
			return fmt.Errorf("%w: repeated tool calls did not change the observed result; resume with a different approach: %w", errWorkIncomplete, agent.ErrRetry)
		}
	}
	return nil
}
