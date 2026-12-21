package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/diasYuri/y/pkg/agent"
	taskmanager "github.com/diasYuri/y/pkg/extensions/task-manager"
	"github.com/diasYuri/y/pkg/tools"
)

func (w *Work) ensureInvestigationTask(ctx context.Context, id, prompt string) error {
	return w.ensureInitialTask(ctx, id, taskmanager.Task{ID: investigationTask, Name: "Confirm the requested investigation target", Description: prompt})
}

const investigationContractV1 = "investigation.v1"
const investigationTask = "investigate"
const investigationTarget = "located_target"

const investigationGuidance = `This run investigates a target in the workspace without changing it. Start with task_list and task_criteria. Check root git_status and inspect both staged and unstaged diffs when changes are present; untracked files are not in diffs, so read relevant untracked files directly. Check the current working tree before treating history as evidence.
When delegation is available and requested, use distinct strategies: local changes, names or aliases rather than spelling variants alone, and relevant code paths or documentation. Link independent assignments to the investigation task using task_id, not the child assignment ID. Give children scoped tasks and concrete next checks. Keep the authoritative whole-workspace Git checks and confirmation of the source with the root. If a search yields only false positives, change the hypothesis, tool or source. Review failures and retry with a different strategy.
Confirm a candidate with a fresh read_file at its exact identifying line (start_line and end_line equal). List task_criteria for the observed operation ID, then record criterion located_target with the current revision, that operation_id, and the exact source fragment in reason. Verify the candidate answers the request, cite path and line, and complete the investigate task. If the source is unavailable or no candidate is confirmed, report the result as inconclusive with search limits and the next available check. A negative keyword search cannot close this contract.`

type investigationHit struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Operation string `json:"operation_id"`
	Digest    string `json:"source_digest,omitempty"`
}

func investigationContract(prompt string) string {
	words := strings.FieldsFunc(strings.ToLower(prompt), func(r rune) bool { return !unicode.IsLetter(r) })
	has := func(values ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return slices.Contains(values, word) })
	}
	intent := strings.ToLower(prompt)
	seek := has("encontre", "encontrar", "ache", "achar", "localize", "localizar", "procure", "procurar", "busque", "buscar", "find", "locate") || strings.Contains(intent, "onde está") || strings.Contains(intent, "where is")
	repo := has("codebase", "repositório", "repositorio", "repository", "repo", "workspace", "código", "codigo")
	if seek && repo {
		return investigationContractV1
	}
	return ""
}

func investigationCompletion(workspace, runID string, plan workPlan, ops []agent.OperationRecord) *WorkCompletion {
	out := &WorkCompletion{Contract: investigationContractV1, Revision: plan.Revision, Instructions: plan.Instructions,
		Observed: workObservations(runID, ops), Criteria: []WorkCriterion{
			{ID: "workspace_changes", Remaining: "Inspect root git_status and the whole-workspace staged and unstaged diffs when Git reports local changes. Check relevant untracked files separately."},
			{ID: investigationTarget, Remaining: "Confirm the target by a direct read of its identifying source line and record that evidence. If searches missed, expand to different hypotheses and sources."},
		},
	}
	counts := operationCallCounts(ops)
	var status, staged, unstaged agent.OperationRecord
	var clean bool
	for _, op := range ops {
		if !successfulInvestigationOperation(runID, op) {
			continue
		}
		var git struct {
			CWD       string
			Args      []string
			Truncated bool `json:"stdout_truncated"`
		}
		switch op.ToolName {
		case "git_status", "git_diff":
			if json.Unmarshal(op.Response.Details, &git) != nil || filepath.Clean(git.CWD) != filepath.Clean(workspace) || git.Truncated || investigationTruncated(op.Response) {
				continue
			}
		}
		if op.ToolName == "git_status" && (status.ToolCallID == "" || !op.CompletedAt.Before(status.CompletedAt)) {
			status = op
			clean = cleanInvestigationStatus(investigationText(op))
		}
		if op.ToolName == "git_diff" && slices.Equal(git.Args, []string{"diff", "--no-ext-diff", "--cached"}) && (staged.ToolCallID == "" || !op.CompletedAt.Before(staged.CompletedAt)) {
			staged = op
		}
		if op.ToolName == "git_diff" && slices.Equal(git.Args, []string{"diff", "--no-ext-diff"}) && (unstaged.ToolCallID == "" || !op.CompletedAt.Before(unstaged.CompletedAt)) {
			unstaged = op
		}
	}
	if status.ToolCallID != "" && (clean || staged.ToolCallID != "" && unstaged.ToolCallID != "" &&
		!staged.CompletedAt.Before(status.CompletedAt) && !unstaged.CompletedAt.Before(status.CompletedAt)) {
		out.Criteria[0].Remaining = ""
		out.Criteria[0].Operation = workOperationRef(status)
	}
	if plan.Located != nil {
		for _, op := range ops {
			if workRefMatches(op, counts, plan.Located.Operation) {
				if hit, ok := readInvestigationHit(workspace, runID, op, ""); ok && hit == *plan.Located {
					out.Criteria[1].Remaining = ""
					out.Criteria[1].Operation = hit.Operation
					hit.Digest = ""
					out.Located = &hit
				}
				break
			}
		}
	}
	return out
}

func successfulInvestigationOperation(runID string, op agent.OperationRecord) bool {
	return op.RunID == runID && op.ToolCallID != "" && op.State == agent.OperationCompleted &&
		op.Error == nil && op.Response != nil && !op.Response.IsError
}

func investigationText(op agent.OperationRecord) string {
	var result strings.Builder
	for _, part := range op.Response.Content {
		if part.Type == tools.ContentText {
			result.WriteString(part.Text)
		}
	}
	return result.String()
}

func cleanInvestigationStatus(text string) bool {
	branch, more, split := strings.Cut(strings.TrimSpace(strings.TrimPrefix(text, "stdout:\n")), "\n")
	return strings.HasPrefix(branch, "## ") && (!split || strings.TrimSpace(more) == "")
}

func investigationTruncated(response *tools.ToolResponse) bool {
	var metadata struct {
		Truncated bool
	}
	_ = json.Unmarshal(response.Metadata, &metadata)
	return metadata.Truncated
}

type investigationRead struct {
	Path  string `json:"investigation_path"`
	Start int    `json:"start_line"`
	End   int    `json:"end_line"`
}

func investigationReadResponse(workspace string, request tools.ToolRequest, response tools.ToolResponse) tools.ToolResponse {
	var input struct {
		Path  string
		Start int `json:"start_line"`
		End   int `json:"end_line"`
	}
	if json.Unmarshal(request.Arguments, &input) != nil || input.Start <= 0 || input.Start != input.End {
		return response
	}
	name, err := workspaceRelativePath(workspace, input.Path)
	if err != nil || name == "." {
		return response
	}
	fields := map[string]json.RawMessage{}
	if len(response.Metadata) != 0 && json.Unmarshal(response.Metadata, &fields) != nil {
		return response
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	fields["investigation_read"], _ = json.Marshal(investigationRead{Path: name, Start: input.Start, End: input.End})
	response.Metadata, _ = json.Marshal(fields)
	return response
}

func readInvestigationHit(workspace, runID string, op agent.OperationRecord, fragment string) (investigationHit, bool) {
	var metadata struct {
		Read investigationRead `json:"investigation_read"`
	}
	var lines investigationRead
	if op.ToolName != "read_file" || !successfulInvestigationOperation(runID, op) ||
		json.Unmarshal(op.Response.Metadata, &metadata) != nil || json.Unmarshal(op.Response.Details, &lines) != nil ||
		lines.Start <= 0 || lines.Start != lines.End || metadata.Read.Start != lines.Start || metadata.Read.End != lines.End {
		return investigationHit{}, false
	}
	name, err := workspaceRelativePath(workspace, metadata.Read.Path)
	text := strings.TrimSpace(investigationText(op))
	if err != nil || name == "." || metadata.Read.Path == "" || investigationTruncated(op.Response) ||
		strings.Contains(text, "\n") || text == "" || fragment != "" && (len(fragment) < 3 || len(fragment) > 256 || !strings.Contains(text, fragment)) {
		return investigationHit{}, false
	}
	return investigationHit{Path: name, Line: lines.Start, Operation: workOperationRef(op), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(text)))}, true
}

func (w *Work) recordInvestigationHit(ctx context.Context, runID string, plan *workPlan, criterion, operation, reason string) error {
	if criterion != investigationTarget {
		return errors.New("only located_target accepts a recorded source observation")
	}
	if strings.TrimSpace(reason) == "" {
		return errors.New("reason must contain the identifying source fragment")
	}
	ops, err := w.Service.Store.Operations(ctx, runID)
	if err != nil {
		return err
	}
	counts := operationCallCounts(ops)
	for _, op := range ops {
		if !workRefMatches(op, counts, operation) {
			continue
		}
		if hit, ok := readInvestigationHit(w.Service.Workspace, runID, op, strings.TrimSpace(reason)); ok {
			plan.Located = &hit
			return nil
		}
		break
	}
	return fmt.Errorf("record %s using a successful single-line read_file of the identifying source and its exact source fragment in reason", investigationTarget)
}
