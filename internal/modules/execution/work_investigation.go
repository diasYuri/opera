package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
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
const broadInvestigationContractV1 = "investigation.coverage.v1"
const pointInvestigationContractV1 = "investigation.point.v1"
const investigationTask = "investigate"
const investigationTarget = "located_target"
const investigationSnapshotLimit = 16 * 1024 * 1024

const investigationGuidance = `This run investigates a target in the workspace without changing it. Start with task_list and task_criteria. Run root git_status first, then inspect both staged and unstaged diffs when changes are present; the workspace_changes criterion is computed automatically from these observations and cannot be recorded with task_criteria. If it remains open, repeat both diffs after the latest status, and check for truncated output. Untracked files are not in diffs, so read relevant untracked files directly. Check the current working tree before treating history as evidence.
When delegation is available and requested, use distinct strategies: local changes, names or aliases rather than spelling variants alone, and relevant code paths or documentation. Link independent assignments to the investigation task using task_id, not the child assignment ID. Give children scoped tasks and concrete next checks. Keep the authoritative whole-workspace Git checks and confirmation of the source with the root. If a search yields only false positives, change the hypothesis, tool or source. Review failures and retry with a different strategy.
Confirm a candidate with a fresh read_file at its exact identifying line (start_line and end_line equal). List task_criteria, then record located_target with the current revision and that read's observation_id. When useful, put the exact source text in fragment and an explanation in reason. Verify the candidate answers the request, cite path and line, and complete the investigate task. If the source is unavailable or no candidate is confirmed, report the result as inconclusive with search limits and the next available check. A negative keyword search cannot close this contract.`

const pointInvestigationGuidance = `This run is a point lookup in the workspace. Search only as much as needed to find a candidate, then confirm it with a fresh read_file of the exact identifying line (start_line and end_line equal). List task_criteria and record located_target using the read's observation_id. The direct read is the positive evidence; fragment is optional source text and reason is optional explanation. Do not perform workspace-wide Git checks or delegate alternate searches after the target is confirmed. Cite the confirmed path and line. If no candidate is confirmed, report the search limits and the next useful check; a keyword miss is not proof of absence.`

type investigationHit struct {
	Path       string `json:"path"`
	Line       int    `json:"line"`
	Operation  string `json:"operation_id"`
	Digest     string `json:"source_digest,omitempty"`
	FileDigest string `json:"file_digest,omitempty"`
}

func investigationContract(prompt string) string {
	words := strings.FieldsFunc(strings.ToLower(prompt), func(r rune) bool { return !unicode.IsLetter(r) })
	has := func(values ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return slices.Contains(values, word) })
	}
	intent := strings.ToLower(prompt)
	seek := has("encontre", "encontrar", "ache", "achar", "localize", "localizar", "procure", "procurar", "busque", "buscar", "pesquise", "pesquisar", "find", "locate", "search", "grep") || strings.Contains(intent, "onde está") || strings.Contains(intent, "onde fica") || strings.Contains(intent, "where is") || strings.Contains(intent, "where's")
	repo := has("codebase", "repositório", "repositorio", "repository", "repo", "workspace", "código", "codigo")
	if seek && repo {
		if hasInvestigationMutationIntent(words) {
			return ""
		}
		if has("investigue", "investigar", "investigate", "auditoria", "auditar", "audit", "todos", "todas", "cada", "all", "every", "everywhere", "throughout", "across", "entire", "used", "uses", "usage", "usages", "usado", "usada", "usam", "usos", "utilizado", "utilizada", "referenciado", "referenciada", "exhaustivo", "exhaustive", "abrangente", "completo", "completa", "bugs", "errors", "erros", "falhas", "problemas", "vulnerabilidades", "vulnerabilities", "defects", "defeitos", "findings", "ocorrencias", "ocorrências", "references", "referencias", "referências", "inventory", "inventario", "inventário", "catalog", "catalogue", "catalogo", "catálogo", "survey", "varra", "mapeie", "mapear", "list", "liste", "listar") {
			return broadInvestigationContractV1
		}
		if strings.Contains(intent, "onde está") || strings.Contains(intent, "onde fica") || strings.Contains(intent, "where is") || strings.Contains(intent, "where's") ||
			has("the", "a", "an", "this", "that", "one", "o", "um", "uma", "este", "esta", "esse", "essa", "meu", "minha", "meus", "minhas") {
			return pointInvestigationContractV1
		}
		return investigationContractV1
	}
	return ""
}

func hasInvestigationMutationIntent(words []string) bool {
	for i, word := range words {
		if word == "update" && i > 0 && slices.Contains([]string{"and", "to", "then", "please"}, words[i-1]) {
			return true
		}
	}
	return slices.ContainsFunc(words, func(word string) bool {
		return slices.Contains([]string{
			"add", "change", "clean", "cleanup", "create", "deprecate", "delete", "edit", "fix", "implement", "migrate", "modify", "move", "prune", "purge", "refactor", "repair", "remove", "rename", "replace", "write",
			"adicione", "adicionar", "altere", "alterar", "apague", "apagar", "crie", "criar", "corrija", "corrigir", "desative", "desativar", "descontinue", "descontinuar", "deprecie", "depreciar", "edite", "editar", "implemente", "implementar", "limpa", "limpar", "limpe", "migre", "migrar", "modifique", "modificar", "mova", "mover", "purgue", "purgar", "refatore", "refatorar", "repare", "reparar", "remova", "remover", "renomeie", "renomear", "retire", "retirar", "substitua", "substituir", "atualize", "atualizar", "escreva", "escrever",
		}, word)
	})
}

func isInvestigationContract(contract string) bool {
	return contract == investigationContractV1 || contract == broadInvestigationContractV1 || contract == pointInvestigationContractV1
}

func investigationCompletion(ctx context.Context, workspace, runID, contract string, plan workPlan, ops []agent.OperationRecord, readCurrent func(context.Context, string, string, int64, int) (AuditChunk, error), inventories ...func(context.Context, string) ([]string, error)) *WorkCompletion {
	criteria := []WorkCriterion{{ID: investigationTarget, Remaining: "Confirm the target by a direct read of its identifying source line and record that evidence. If searches missed, expand to different hypotheses and sources."}}
	if contract == investigationContractV1 || contract == broadInvestigationContractV1 {
		criteria = append([]WorkCriterion{{ID: "workspace_changes", Remaining: "Inspect root git_status and the whole-workspace staged and unstaged diffs when Git reports local changes. Check relevant untracked files separately."}}, criteria...)
	}
	out := &WorkCompletion{Contract: contract, Revision: plan.Revision, Instructions: plan.Instructions,
		Observed: investigationObservations(workspace, runID, ops), Criteria: criteria,
	}
	if contract == broadInvestigationContractV1 {
		criterion := WorkCriterion{ID: "workspace_coverage", Remaining: "Read every tracked and non-ignored untracked file in full and report excluded or inaccessible sources. A single located target cannot establish broad coverage."}
		if len(inventories) > 1 && inventories[1] != nil {
			files, err := inventories[1](ctx, workspace)
			var missing []string
			if err == nil && ctx.Err() == nil {
				missing = incompleteInvestigationUntracked(ctx, workspace, runID, agent.OperationRecord{}, files, ops, readCurrent)
			}
			if len(missing) > 0 {
				criterion.Remaining += fmt.Sprintf(" Unverified paths (first %d): %q.", min(len(missing), 16), missing[:min(len(missing), 16)])
			}
			if err == nil && ctx.Err() == nil && len(files) > 0 && len(missing) == 0 {
				current, err := inventories[1](ctx, workspace)
				if err == nil && ctx.Err() == nil && slices.Equal(files, current) && len(incompleteInvestigationUntracked(ctx, workspace, runID, agent.OperationRecord{}, current, ops, readCurrent)) == 0 {
					criterion.Remaining = ""
				}
			}
		}
		out.Criteria = append(out.Criteria, criterion)
	}
	if contract == pointInvestigationContractV1 {
		return completeLocatedTarget(ctx, workspace, runID, plan, ops, out, readCurrent)
	}
	var inventory func(context.Context, string) ([]string, error)
	if len(inventories) > 0 {
		inventory = inventories[0]
	}
	return completeWorkspaceInvestigation(ctx, workspace, runID, plan, ops, out, readCurrent, inventory)
}

func completeWorkspaceInvestigation(ctx context.Context, workspace, runID string, plan workPlan, ops []agent.OperationRecord, out *WorkCompletion, readCurrent func(context.Context, string, string, int64, int) (AuditChunk, error), inventory func(context.Context, string) ([]string, error)) *WorkCompletion {
	var status, staged, unstaged agent.OperationRecord
	var clean, validStatus bool
	var statusTruncation, stagedTruncation, unstagedTruncation string
	for _, op := range ops {
		if !successfulInvestigationOperation(runID, op) {
			continue
		}
		var git struct {
			CWD         string
			Args        []string
			Truncated   bool  `json:"stdout_truncated"`
			StdoutBytes int64 `json:"stdout_bytes"`
		}
		switch op.ToolName {
		case "git_status", "git_diff":
			if json.Unmarshal(op.Response.Details, &git) != nil || filepath.Clean(git.CWD) != filepath.Clean(workspace) {
				continue
			}
		}
		if op.ToolName == "git_status" && (status.ToolCallID == "" || !op.CompletedAt.Before(status.CompletedAt)) {
			status = op
			statusTruncation = investigationTruncationCause(op.Response, git.Truncated)
			statusTruncation = investigationTruncationBytes(statusTruncation, git.StdoutBytes)
			clean, validStatus = cleanInvestigationStatus(investigationText(op))
			clean = statusTruncation == "" && clean
		}
		if op.ToolName == "git_diff" && slices.Equal(git.Args, []string{"diff", "--no-ext-diff", "--cached"}) && (staged.ToolCallID == "" || !op.CompletedAt.Before(staged.CompletedAt)) {
			staged = op
			stagedTruncation = investigationTruncationCause(op.Response, git.Truncated)
			stagedTruncation = investigationTruncationBytes(stagedTruncation, git.StdoutBytes)
		}
		if op.ToolName == "git_diff" && slices.Equal(git.Args, []string{"diff", "--no-ext-diff"}) && (unstaged.ToolCallID == "" || !op.CompletedAt.Before(unstaged.CompletedAt)) {
			unstaged = op
			unstagedTruncation = investigationTruncationCause(op.Response, git.Truncated)
			unstagedTruncation = investigationTruncationBytes(unstagedTruncation, git.StdoutBytes)
		}
	}
	if status.ToolCallID != "" && statusTruncation == "" && clean {
		out.Criteria[0].Remaining = ""
		out.Criteria[0].Operation = workOperationRef(status)
	} else if status.ToolCallID == "" {
		out.Criteria[0].Remaining = "No complete root git_status observation is available. Run git_status at the workspace root, then inspect both full diffs if it reports local changes."
	} else if statusTruncation != "" {
		out.Criteria[0].Remaining = "The latest root git_status output was truncated by " + statusTruncation + ". Rerun git_status with enough output budget before deciding whether diffs are required."
	} else if !validStatus {
		out.Criteria[0].Remaining = "The latest root git_status output does not contain a complete branch status. Rerun git_status at the workspace root and inspect its result before deciding whether diffs are required."
	} else if staged.ToolCallID != "" && unstaged.ToolCallID != "" &&
		!staged.CompletedAt.Before(status.CompletedAt) && !unstaged.CompletedAt.Before(status.CompletedAt) && stagedTruncation == "" && unstagedTruncation == "" {
		out.Criteria[0].Remaining = ""
		out.Criteria[0].Operation = workOperationRef(status)
	} else {
		out.Criteria[0].Remaining = incompleteInvestigationDiffs(status, staged, unstaged, stagedTruncation, unstagedTruncation)
	}
	if out.Criteria[0].Remaining == "" {
		if untracked := investigationUntrackedPaths(investigationText(status)); len(untracked) > 0 {
			if inventory != nil {
				files, err := inventory(ctx, workspace)
				if err != nil || !investigationInventoryMatchesStatus(untracked, files) {
					out.Criteria[0].Remaining = "The untracked file inventory is unavailable or differs from the latest git_status. Rerun git_status and inspect the current files."
					out.Criteria[0].Operation = ""
					return completeLocatedTarget(ctx, workspace, runID, plan, ops, out, readCurrent)
				}
				untracked = files
			}
			if missing := incompleteInvestigationUntracked(ctx, workspace, runID, status, untracked, ops, readCurrent); len(missing) > 0 {
				missing = slices.DeleteFunc(missing, func(name string) bool {
					return slices.ContainsFunc(out.CoverageExclusions, func(ex InvestigationExclusion) bool { return ex.Path == name })
				})
				if len(missing) == 0 {
					return completeLocatedTarget(ctx, workspace, runID, plan, ops, out, readCurrent)
				}
				out.Criteria[0].Remaining = "The latest root git_status includes untracked files that have not been fully read and confirmed unchanged after that status: " + strings.Join(missing, ", ") + ". Read each file with read_file at the workspace root, then rerun git_status if any file changes."
				if slices.ContainsFunc(missing, func(name string) bool { return strings.HasSuffix(name, "/") }) {
					out.Criteria[0].Remaining = "Git status collapsed an untracked directory: " + strings.Join(missing, ", ") + ". The current status tool does not provide a complete file inventory for this directory; workspace coverage remains unverified."
				}
				out.Criteria[0].Operation = ""
			}
		}
	}
	return completeLocatedTarget(ctx, workspace, runID, plan, ops, out, readCurrent)
}

func (s *Service) applyPartialInvestigation(ctx context.Context, runID string, plan workPlan, ops []agent.OperationRecord, out *WorkCompletion) {
	if s.InvestigationInventory == nil || s.InvestigationExclusion == nil || s.AuditRead == nil || len(out.Criteria) < 3 || out.Criteria[2].Remaining == "" {
		return
	}
	files, err := s.InvestigationInventory(ctx, s.Workspace)
	if err != nil || len(files) == 0 {
		return
	}
	missing := incompleteInvestigationUntracked(ctx, s.Workspace, runID, agent.OperationRecord{}, files, ops, s.AuditRead)
	if len(missing) == 0 {
		return
	}
	var exclusions []InvestigationExclusion
	for _, path := range missing {
		reason, err := s.InvestigationExclusion(ctx, s.Workspace, path)
		if err != nil || reason == "" || ctx.Err() != nil {
			return
		}
		exclusions = append(exclusions, InvestigationExclusion{Path: path, Reason: reason})
	}
	current, err := s.InvestigationInventory(ctx, s.Workspace)
	if err != nil || !slices.Equal(files, current) {
		return
	}
	for _, ex := range exclusions {
		reason, err := s.InvestigationExclusion(ctx, s.Workspace, ex.Path)
		if err != nil || reason != ex.Reason || ctx.Err() != nil {
			return
		}
	}
	missingAgain := incompleteInvestigationUntracked(ctx, s.Workspace, runID, agent.OperationRecord{}, files, ops, s.AuditRead)
	if !slices.Equal(missing, missingAgain) {
		return
	}
	out.CoverageExclusions = exclusions
	out.Criteria[2].Partial = true
	out.Criteria[2].Remaining = "Partial coverage: excluded paths and reasons are listed in coverage_exclusions. Do not claim complete coverage."
	completeWorkspaceInvestigation(ctx, s.Workspace, runID, plan, ops, out, s.AuditRead, s.UntrackedInventory)
}

func investigationInventoryMatchesStatus(entries, files []string) bool {
	matches := func(entry, file string) bool {
		return entry == file || strings.HasSuffix(entry, "/") && strings.HasPrefix(file, entry)
	}
	for _, entry := range entries {
		if !slices.ContainsFunc(files, func(file string) bool { return matches(entry, file) }) {
			return false
		}
	}
	for _, file := range files {
		if !slices.ContainsFunc(entries, func(entry string) bool { return matches(entry, file) }) {
			return false
		}
	}
	return true
}

func investigationGitCurrent(ctx context.Context, workspace, runID string, ops []agent.OperationRecord, readGit func(context.Context, string, []string) (string, error)) bool {
	if readGit == nil {
		return false
	}
	sets := [][]string{{"status", "--short", "--branch"}, {"diff", "--no-ext-diff", "--cached"}, {"diff", "--no-ext-diff"}}
	var selected [3]agent.OperationRecord
	for _, op := range ops {
		if !successfulInvestigationOperation(runID, op) {
			continue
		}
		var details struct {
			CWD         string
			Args        []string
			StderrBytes int64 `json:"stderr_bytes"`
		}
		if json.Unmarshal(op.Response.Details, &details) != nil || filepath.Clean(details.CWD) != filepath.Clean(workspace) || details.StderrBytes != 0 || investigationTruncated(op.Response) {
			continue
		}
		for i, args := range sets {
			if slices.Equal(details.Args, args) && (selected[i].ToolCallID == "" || !op.CompletedAt.Before(selected[i].CompletedAt)) {
				selected[i] = op
			}
		}
	}
	if selected[0].ToolCallID == "" {
		return false
	}
	clean, valid := cleanInvestigationStatus(investigationText(selected[0]))
	if !valid {
		return false
	}
	count := 3
	if clean {
		count = 1
	}
	for i := 0; i < count; i++ {
		if selected[i].ToolCallID == "" {
			return false
		}
		observed := investigationText(selected[i])
		if observed == "(no output)" {
			observed = ""
		} else {
			observed = strings.TrimPrefix(observed, "stdout:\n")
		}
		current, err := readGit(ctx, workspace, sets[i])
		if err != nil || ctx.Err() != nil || current != observed {
			return false
		}
	}
	return true
}

func incompleteInvestigationDiffs(status, staged, unstaged agent.OperationRecord, stagedTruncation, unstagedTruncation string) string {
	var problems []string
	if staged.ToolCallID == "" || staged.CompletedAt.Before(status.CompletedAt) {
		problems = append(problems, "staged diff is missing or predates the latest status")
	} else if stagedTruncation != "" {
		problems = append(problems, "staged diff was truncated by "+stagedTruncation)
	}
	if unstaged.ToolCallID == "" || unstaged.CompletedAt.Before(status.CompletedAt) {
		problems = append(problems, "unstaged diff is missing or predates the latest status")
	} else if unstagedTruncation != "" {
		problems = append(problems, "unstaged diff was truncated by "+unstagedTruncation)
	}
	return "The latest root git_status reports local changes, but the Git evidence is incomplete: " + strings.Join(problems, "; ") + ". Rerun each truncated git_diff with a larger max_output_bytes value, then repeat both full diffs after the latest status. If the configured output budget still truncates a full diff, report that blocker and leave workspace coverage open. Truncated output cannot establish workspace coverage."
}

func completeLocatedTarget(ctx context.Context, workspace, runID string, plan workPlan, ops []agent.OperationRecord, out *WorkCompletion, readCurrent func(context.Context, string, string, int64, int) (AuditChunk, error)) *WorkCompletion {
	counts := operationCallCounts(ops)
	if plan.Located != nil {
		for _, op := range ops {
			if workRefMatches(op, counts, plan.Located.Operation) {
				if hit, ok := readInvestigationHit(workspace, runID, op, ""); ok && hit.Path == plan.Located.Path && hit.Line == plan.Located.Line && hit.Operation == plan.Located.Operation && hit.Digest == plan.Located.Digest && hit.FileDigest == plan.Located.FileDigest && investigationSourceIsCurrent(ctx, workspace, hit, readCurrent) {
					criterion := slices.IndexFunc(out.Criteria, func(c WorkCriterion) bool { return c.ID == investigationTarget })
					out.Criteria[criterion].Remaining = ""
					out.Criteria[criterion].Operation = hit.Operation
					hit.Digest = ""
					out.Located = &hit
				} else {
					criterion := slices.IndexFunc(out.Criteria, func(c WorkCriterion) bool { return c.ID == investigationTarget })
					if criterion >= 0 {
						out.Criteria[criterion].Remaining = "The recorded source observation is unavailable or the file changed after it was read. Repeat read_file on the identifying line, list task_criteria, and record the new observation."
					}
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

func cleanInvestigationStatus(text string) (bool, bool) {
	branch, more, split := strings.Cut(strings.TrimSpace(strings.TrimPrefix(text, "stdout:\n")), "\n")
	valid := strings.HasPrefix(branch, "## ")
	return valid && (!split || strings.TrimSpace(more) == ""), valid
}

func investigationTruncated(response *tools.ToolResponse) bool {
	var metadata struct {
		Truncated bool
	}
	_ = json.Unmarshal(response.Metadata, &metadata)
	var details struct {
		StdoutTruncated bool `json:"stdout_truncated"`
	}
	_ = json.Unmarshal(response.Details, &details)
	return metadata.Truncated || details.StdoutTruncated
}

func investigationTruncationCause(response *tools.ToolResponse, stdoutTruncated bool) string {
	var details struct {
		StdoutTruncated bool `json:"stdout_truncated"`
	}
	if response != nil {
		_ = json.Unmarshal(response.Details, &details)
	}
	if stdoutTruncated || details.StdoutTruncated {
		return "the Git tool's stdout limit"
	}
	if response != nil && investigationTruncated(response) {
		return "the configured tool output budget"
	}
	return ""
}

func investigationTruncationBytes(cause string, total int64) string {
	if cause != "" && total > 0 {
		return fmt.Sprintf("%s after %d stdout bytes", cause, total)
	}
	return cause
}

type investigationRead struct {
	Path       string `json:"investigation_path"`
	Start      int    `json:"start_line"`
	End        int    `json:"end_line"`
	Full       bool   `json:"full_read"`
	FileDigest string `json:"file_digest,omitempty"`
}

func investigationReadResponse(ctx context.Context, workspace string, request tools.ToolRequest, response tools.ToolResponse, readCurrent func(context.Context, string, string, int64, int) (AuditChunk, error)) tools.ToolResponse {
	var input struct {
		Path  string
		Start int `json:"start_line"`
		End   int `json:"end_line"`
	}
	if json.Unmarshal(request.Arguments, &input) != nil {
		return response
	}
	name, err := workspaceRelativePath(workspace, input.Path)
	if err != nil || name == "." || investigationTruncated(&response) {
		return response
	}
	fields := map[string]json.RawMessage{}
	if len(response.Metadata) != 0 && json.Unmarshal(response.Metadata, &fields) != nil {
		return response
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	read := investigationRead{Path: name, Start: input.Start, End: input.End, Full: input.Start <= 0 && input.End <= 0}
	if readCurrent == nil {
		return response
	}
	current, err := readCurrent(ctx, workspace, name, 0, investigationSnapshotLimit)
	if err != nil || !investigationSnapshotComplete(current) {
		return response
	}
	if read.Full && investigationText(agent.OperationRecord{Response: &response}) != current.Text {
		return response
	}
	if input.Start > 0 && input.Start == input.End && investigationLine(current.Text, input.Start) != strings.TrimSpace(investigationText(agent.OperationRecord{Response: &response})) {
		return response
	}
	read.FileDigest = current.Digest
	fields["investigation_read"], _ = json.Marshal(read)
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
		strings.Contains(text, "\n") || text == "" || len(fragment) > 256 || fragment != "" && !strings.Contains(text, fragment) {
		return investigationHit{}, false
	}
	if metadata.Read.FileDigest == "" {
		return investigationHit{}, false
	}
	return investigationHit{Path: name, Line: lines.Start, Operation: workOperationRef(op), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(text))), FileDigest: metadata.Read.FileDigest}, true
}

func investigationObservations(workspace, runID string, ops []agent.OperationRecord) []WorkObservation {
	observed := workObservations(runID, ops)
	observed = assignInvestigationObservationIDs(observed, sha256.Sum256)
	counts := operationCallCounts(ops)
	byRef := make(map[string]agent.OperationRecord, len(ops))
	for _, op := range ops {
		for _, ref := range []string{op.IdempotencyKey, op.ToolCallID} {
			if ref == "" || ref == op.ToolCallID && ref != op.IdempotencyKey && counts[ref] != 1 {
				continue
			}
			if _, exists := byRef[ref]; !exists {
				byRef[ref] = op
			}
		}
	}
	for i := range observed {
		if op, ok := byRef[observed[i].Operation]; ok && op.ToolName == "read_file" {
			if hit, ok := readInvestigationHit(workspace, runID, op, ""); ok {
				observed[i].Path = hit.Path
				observed[i].Line = hit.Line
			}
		}
	}
	return observed
}

func assignInvestigationObservationIDs(observed []WorkObservation, digest func([]byte) [32]byte) []WorkObservation {
	result := slices.Clone(observed)
	identities := make([]string, len(result))
	shortIDs := make([]string, len(result))
	counts := make(map[string]int, len(result))
	for i := range result {
		identities[i] = investigationObservationIdentity(result[i])
		sum := digest([]byte(identities[i]))
		shortIDs[i] = "obs_" + hex.EncodeToString(sum[:8])
		counts[shortIDs[i]]++
	}
	for i := range result {
		result[i].ObservationID = shortIDs[i]
		if counts[shortIDs[i]] > 1 {
			result[i].ObservationID += "_" + hex.EncodeToString([]byte(identities[i]))
		}
	}
	return result
}

func investigationObservationIdentity(observation WorkObservation) string {
	return observation.Tool + "\x00" + observation.Operation + "\x00" + observation.ToolCall
}

func investigationSourceIsCurrent(ctx context.Context, workspace string, hit investigationHit, readCurrent func(context.Context, string, string, int64, int) (AuditChunk, error)) bool {
	if readCurrent == nil || hit.FileDigest == "" {
		return false
	}
	current, err := readCurrent(ctx, workspace, hit.Path, 0, 1)
	return err == nil && current.Digest == hit.FileDigest
}

func investigationSnapshotComplete(snapshot AuditChunk) bool {
	return snapshot.Start == 0 && snapshot.End == snapshot.Size && snapshot.End == int64(len(snapshot.Text)) && snapshot.Digest != ""
}

func investigationLine(text string, line int) string {
	if line <= 0 {
		return ""
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if line > len(lines) {
		return ""
	}
	return strings.TrimSpace(strings.TrimSuffix(lines[line-1], "\r"))
}

func investigationUntrackedPaths(text string) []string {
	text = strings.TrimSuffix(strings.TrimPrefix(text, "stdout:\n"), "\n")
	lines := strings.Split(text, "\n")
	var paths []string
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "?? ") {
			name := strings.TrimPrefix(line, "?? ")
			if strings.HasPrefix(name, "\"") {
				if decoded, err := strconv.Unquote(name); err == nil {
					name = decoded
				}
			}
			if name != "" {
				paths = append(paths, filepath.ToSlash(name))
			}
		}
	}
	return slices.Compact(paths)
}

func incompleteInvestigationUntracked(ctx context.Context, workspace, runID string, status agent.OperationRecord, paths []string, ops []agent.OperationRecord, readCurrent func(context.Context, string, string, int64, int) (AuditChunk, error)) []string {
	digests := make(map[string]map[string]bool)
	for _, op := range ops {
		if op.CompletedAt.Before(status.CompletedAt) || op.ToolName != "read_file" || !successfulInvestigationOperation(runID, op) || investigationTruncated(op.Response) {
			continue
		}
		var metadata struct {
			Read investigationRead `json:"investigation_read"`
		}
		if json.Unmarshal(op.Response.Metadata, &metadata) != nil || !metadata.Read.Full || metadata.Read.FileDigest == "" {
			continue
		}
		if digests[metadata.Read.Path] == nil {
			digests[metadata.Read.Path] = make(map[string]bool)
		}
		digests[metadata.Read.Path][metadata.Read.FileDigest] = true
	}
	var missing []string
	for _, name := range paths {
		if len(digests[name]) == 0 || readCurrent == nil {
			missing = append(missing, name)
			continue
		}
		current, err := readCurrent(ctx, workspace, name, 0, 1)
		if err != nil || !digests[name][current.Digest] {
			missing = append(missing, name)
		}
	}
	return missing
}

func investigationOperationForObservation(workspace, runID string, ops []agent.OperationRecord, observation string) string {
	for _, observed := range investigationObservations(workspace, runID, ops) {
		if observed.ObservationID == observation && observed.Tool == "read_file" {
			return observed.Operation
		}
	}
	return ""
}

func (w *Work) recordInvestigationHit(ctx context.Context, runID string, plan *workPlan, criterion, operation, observation, fragment, reason string) error {
	if criterion != investigationTarget {
		return errors.New("only located_target accepts a recorded source observation; workspace coverage is computed from Git observations when required")
	}
	ops, err := w.Service.Store.Operations(ctx, runID)
	if err != nil {
		return err
	}
	if observation != "" {
		observedOperation := investigationOperationForObservation(w.Service.Workspace, runID, ops, observation)
		if observedOperation == "" || operation != "" && operation != observedOperation {
			return errors.New("observation_id must identify a successful read_file observation from this execution")
		}
		operation = observedOperation
	}
	if operation == "" {
		return errors.New("record located_target with a read_file observation_id")
	}
	if observation == "" && strings.TrimSpace(fragment) == "" {
		fragment = strings.TrimSpace(reason)
	}
	counts := operationCallCounts(ops)
	for _, op := range ops {
		if !workRefMatches(op, counts, operation) {
			continue
		}
		if hit, ok := readInvestigationHit(w.Service.Workspace, runID, op, strings.TrimSpace(fragment)); ok {
			plan.Located = &hit
			return nil
		}
		break
	}
	return fmt.Errorf("record %s using a successful, untruncated single-line read_file observation; when supplied, fragment must occur in the observed line", investigationTarget)
}
