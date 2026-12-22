package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

const auditContractV1 = "audit.v1"
const auditReadTool = "task_audit_read"
const auditInventoryTool = "task_audit_inventory"
const workAuditBucket = "work_audit_inventory"

type AuditFile struct {
	Path    string `json:"path"`
	Digest  string `json:"digest,omitempty"`
	Size    int64  `json:"size"`
	Blocked bool   `json:"blocked,omitempty"`
}

type AuditChunk struct {
	Path          string `json:"path"`
	Digest        string `json:"digest"`
	Start         int64  `json:"start"`
	End           int64  `json:"end"`
	Size          int64  `json:"size"`
	ContentDigest string `json:"content_digest"`
	Text          string `json:"-"`
}

type auditInventory struct {
	Files    []AuditFile   `json:"files"`
	Blocked  bool          `json:"blocked,omitempty"`
	Revision uint64        `json:"revision"`
	Changes  []AuditChange `json:"changes,omitempty"`
}

type AuditChange struct {
	Revision uint64 `json:"revision"`
	Path     string `json:"path"`
	Kind     string `json:"kind"`
}

func auditContract(prompt string) string {
	words := strings.FieldsFunc(strings.ToLower(prompt), func(r rune) bool { return !unicode.IsLetter(r) })
	review := slices.ContainsFunc(words, func(word string) bool {
		return slices.Contains([]string{"audit", "auditoria", "audite", "auditar", "review", "analise", "analisar", "revise", "revisar"}, word)
	})
	total := slices.ContainsFunc(words, func(word string) bool {
		return slices.Contains([]string{"todo", "toda", "inteiro", "inteira", "whole", "entire", "all", "completa", "completo"}, word)
	})
	repository := slices.ContainsFunc(words, func(word string) bool {
		return slices.Contains([]string{"repositório", "repository", "repo", "codebase", "workspace"}, word)
	})
	if review && total && repository {
		return auditContractV1
	}
	return ""
}

func (s *Service) refreshAudit(ctx context.Context, runID string) error {
	prior, err := s.loadAudit(ctx, runID)
	if err != nil {
		return err
	}
	var files []AuditFile
	blocked := s.AuditInventory == nil
	if !blocked {
		files, err = s.AuditInventory(ctx, s.Workspace)
		blocked = err != nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if blocked {
		files = prior.Files
	}
	slices.SortFunc(files, func(a, b AuditFile) int { return strings.Compare(a.Path, b.Path) })
	if prior.Revision != 0 && blocked == prior.Blocked && slices.Equal(files, prior.Files) {
		return nil
	}
	next := auditInventory{Files: files, Blocked: blocked, Revision: prior.Revision + 1, Changes: prior.Changes}
	if !blocked && prior.Revision > 0 {
		next.Changes = append(next.Changes, auditChanges(prior.Files, next)...)
		next.Changes = next.Changes[max(0, len(next.Changes)-256):]
	}
	return s.Records.Put(ctx, workAuditBucket, runID, next)
}

func auditChanges(before []AuditFile, next auditInventory) []AuditChange {
	previous := make(map[string]AuditFile, len(before))
	for _, file := range before {
		previous[file.Path] = file
	}
	var changes []AuditChange
	for _, file := range next.Files {
		prior, found := previous[file.Path]
		delete(previous, file.Path)
		switch {
		case !found:
			changes = append(changes, AuditChange{next.Revision, file.Path, "added"})
		case prior != file:
			changes = append(changes, AuditChange{next.Revision, file.Path, "changed"})
		}
	}
	for path := range previous {
		changes = append(changes, AuditChange{next.Revision, path, "removed"})
	}
	slices.SortFunc(changes, func(a, b AuditChange) int { return strings.Compare(a.Path, b.Path) })
	return changes
}

func (s *Service) loadAudit(ctx context.Context, runID string) (auditInventory, error) {
	doc, err := s.Records.Get(ctx, workAuditBucket, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return auditInventory{Blocked: true}, nil
	}
	if err != nil {
		return auditInventory{}, err
	}
	var inventory auditInventory
	err = json.Unmarshal(doc.Data, &inventory)
	return inventory, err
}

func (w *Work) registerAuditTools(registry *tools.Registry) error {
	if err := w.registerAuditFindings(registry); err != nil {
		return err
	}
	if err := registry.Add(tools.ToolDescriptor{
		Name: auditInventoryTool, Description: "List a page of assigned audit files in the durable inventory. Read each file through task_audit_read.",
		Capabilities: []tools.Capability{tools.CapabilityFilesystemList},
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"offset":{"type":"integer","minimum":0}},"additionalProperties":false}`),
	}, tools.ToolHandlerFunc(w.auditList)); err != nil {
		return err
	}
	return registry.Add(tools.ToolDescriptor{
		Name: auditReadTool, Description: "Read a verified piece of an assigned audit file and return its next byte offset. Repeat at that offset until it equals size.",
		Capabilities: []tools.Capability{tools.CapabilityFilesystemRead},
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer","minimum":0}},"required":["path","offset"],"additionalProperties":false}`),
	}, tools.ToolHandlerFunc(w.auditRead))
}

func (w *Work) auditOwner(ctx context.Context, runID string) (string, error) {
	if w.Service == nil || w.Service.Store == nil {
		return "", errors.New("audit storage is unavailable")
	}
	metadata, err := w.Service.Metadata(ctx, runID)
	if err != nil {
		return "", err
	}
	if metadata.WorkContract == auditContractV1 {
		return runID, nil
	}
	if metadata.AuditRoot != "" && metadata.WorkContract == assignmentContractV1 {
		return metadata.AuditRoot, nil
	}
	return "", errors.New("no audit is active for this execution")
}

func (w *Work) authorizeAuditTool(ctx context.Context, runID, tool string) error {
	root, err := w.auditOwner(ctx, runID)
	if err != nil {
		return err
	}
	if tool != auditFindingsTool || root == runID {
		return nil
	}
	metadata, err := w.Service.Metadata(ctx, runID)
	if err != nil {
		return err
	}
	if metadata.WorkReviewMark == "" {
		return errors.New("only the independent reviewer can inspect other audit findings")
	}
	return nil
}

func (w *Work) auditList(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
	root, err := w.auditOwner(ctx, request.RunID)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	var input struct{ Offset int }
	if err := json.Unmarshal(request.Arguments, &input); err != nil {
		return tools.ToolResponse{}, err
	}
	if input.Offset < 0 {
		return tools.ToolResponse{}, errors.New("negative audit inventory offset")
	}
	inventory, err := w.Service.loadAudit(ctx, root)
	if err != nil || inventory.Blocked {
		return tools.ToolResponse{}, errors.Join(err, errors.New("audit inventory is unavailable"))
	}
	scope, err := w.delegationScopeForRun(ctx, request.RunID)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	files := make([]AuditFile, 0, len(inventory.Files))
	for _, file := range inventory.Files {
		if !scope.inherited || auditInNode(file.Path, scope.node) {
			files = append(files, file)
		}
	}
	start := min(input.Offset, len(files))
	end := min(start+4, len(files))
	raw, err := json.Marshal(struct {
		Files []AuditFile `json:"files"`
		Next  int         `json:"next_offset"`
		Total int         `json:"total"`
	}{files[start:end], end, len(files)})
	return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: string(raw)}}}, err
}

func (w *Work) auditRead(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
	root, err := w.auditOwner(ctx, request.RunID)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	var input struct {
		Path   string
		Offset int64
	}
	if err := json.Unmarshal(request.Arguments, &input); err != nil {
		return tools.ToolResponse{}, err
	}
	inventory, err := w.Service.loadAudit(ctx, root)
	if err != nil || inventory.Blocked {
		return tools.ToolResponse{}, errors.Join(err, errors.New("audit inventory is unavailable"))
	}
	scope, err := w.delegationScopeForRun(ctx, request.RunID)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	if scope.inherited && !auditInNode(input.Path, scope.node) {
		return tools.ToolResponse{}, errors.New("file is outside this audit assignment")
	}
	index := slices.IndexFunc(inventory.Files, func(f AuditFile) bool { return f.Path == input.Path && !f.Blocked })
	if index < 0 || w.Service.AuditRead == nil {
		return tools.ToolResponse{}, errors.New("file is unavailable in the audit inventory")
	}
	chunk, err := w.Service.AuditRead(ctx, w.Service.Workspace, input.Path, input.Offset, 512)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	chunk.ContentDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(chunk.Text)))
	raw, err := json.Marshal(chunk)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	text := fmt.Sprintf("Audit bytes %d–%d of %d (next offset %d)\n%s", chunk.Start, chunk.End, chunk.Size, chunk.End, chunk.Text)
	return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: text}}, Details: raw}, nil
}

func auditInNode(path string, node DelegationNode) bool {
	return slices.ContainsFunc(node.ReadScope, func(scope string) bool {
		return scope == "." || path == scope || strings.HasPrefix(path, scope+"/")
	})
}

func (w *Work) validateAuditPlan(ctx context.Context, plan DelegationPlan) error {
	if plan.Decision != "delegate" {
		return nil
	}
	if err := w.Service.refreshAudit(ctx, plan.ParentID); err != nil {
		return err
	}
	inventory, err := w.Service.loadAudit(ctx, plan.ParentID)
	if err != nil {
		return err
	}
	if inventory.Blocked {
		return errors.New("restore access to the audit inventory before assigning partitions")
	}
	for _, node := range plan.Nodes {
		if len(node.WriteScope) != 0 {
			return fmt.Errorf("audit assignment %q must be read-only", node.ID)
		}
		if node.TaskID != independentReviewCriterion && (node.Optional || len(node.ReadScope) == 0 || node.Owner == "child" && slices.Contains(node.ReadScope, ".")) {
			return fmt.Errorf("audit assignment %q requires a mandatory, bounded read scope", node.ID)
		}
	}
	current, err := w.GetDelegationPlan(ctx, plan.ParentID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	retained := map[string]bool{}
	var observed []agent.OperationRecord
	if w.Service.Store != nil {
		observed, err = w.Service.Store.Operations(ctx, plan.ParentID)
		if err != nil {
			return err
		}
	}
	for _, node := range current.Nodes {
		if node.State != "accepted" || node.TaskID == independentReviewCriterion {
			continue
		}
		retained[node.ID] = true
		if node.Owner == "child" && node.ChildID != "" {
			ops, err := w.Service.Store.Operations(ctx, node.ChildID)
			if err != nil {
				return err
			}
			observed = append(observed, ops...)
		}
	}
	chunks := auditChunks(observed)
	for _, file := range inventory.Files {
		count := 0
		for _, node := range plan.Nodes {
			if !retained[node.ID] && node.TaskID != independentReviewCriterion && auditInNode(file.Path, node) {
				count++
			}
		}
		if count > 1 || count == 0 && !auditCovered(file, chunks[file.Path]) {
			return fmt.Errorf("assign inventoried path %q to exactly one required coverage assignment or retain valid coverage; found %d assignments", file.Path, count)
		}
	}
	return nil
}

func (w *Work) checkAuditDelivery(ctx context.Context, root string, node DelegationNode, ops []agent.OperationRecord) error {
	if root == "" || node.TaskID == independentReviewCriterion {
		return nil
	}
	inventory, err := w.Service.loadAudit(ctx, root)
	if err != nil {
		return err
	}
	if inventory.Blocked {
		return errors.New("cannot verify coverage while the audit inventory is unavailable")
	}
	chunks := auditChunks(ops)
	for _, file := range inventory.Files {
		if auditInNode(file.Path, node) && !auditCovered(file, chunks[file.Path]) {
			return fmt.Errorf("audit assignment %q is missing observed coverage for %q", node.ID, file.Path)
		}
	}
	return nil
}

func auditChunks(ops []agent.OperationRecord) map[string][]AuditChunk {
	result := make(map[string][]AuditChunk)
	for _, op := range ops {
		if op.ToolName != auditReadTool || op.State != agent.OperationCompleted || op.Error != nil || op.Response == nil || op.Response.IsError {
			continue
		}
		var chunk AuditChunk
		if json.Unmarshal(op.Response.Details, &chunk) != nil || chunk.Digest == "" || chunk.Start < 0 || chunk.End < chunk.Start || chunk.End > chunk.Size || len(op.Response.Content) != 1 {
			continue
		}
		header := fmt.Sprintf("Audit bytes %d–%d of %d (next offset %d)\n", chunk.Start, chunk.End, chunk.Size, chunk.End)
		if content, ok := strings.CutPrefix(op.Response.Content[0].Text, header); !ok || int64(len(content)) != chunk.End-chunk.Start || fmt.Sprintf("%x", sha256.Sum256([]byte(content))) != chunk.ContentDigest {
			continue
		}
		result[chunk.Path] = append(result[chunk.Path], chunk)
	}
	return result
}

func auditCovered(file AuditFile, chunks []AuditChunk) bool {
	if file.Blocked || len(chunks) == 0 {
		return false
	}
	slices.SortFunc(chunks, func(a, b AuditChunk) int {
		if a.Start < b.Start {
			return -1
		}
		if a.Start > b.Start {
			return 1
		}
		return 0
	})
	var end int64
	for _, chunk := range chunks {
		if chunk.Digest == file.Digest && chunk.Size == file.Size && chunk.Start <= end {
			end = max(end, chunk.End)
			if end == file.Size {
				return true
			}
		}
	}
	return false
}

func (s *Service) auditCompletion(ctx context.Context, runID string, ops []agent.OperationRecord) (*WorkCompletion, error) {
	inventory, err := s.loadAudit(ctx, runID)
	if err != nil {
		return nil, err
	}
	out := &WorkCompletion{Contract: auditContractV1, Revision: inventory.Revision, AuditChanges: inventory.Changes}
	if inventory.Blocked {
		out.Criteria = []WorkCriterion{{ID: "inventory", Remaining: "The Git inventory is unavailable. Restore access and resume."}}
		return out, nil
	}
	plan, err := s.Work.GetDelegationPlan(ctx, runID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	out.Findings, err = s.Work.currentAuditFindings(ctx, runID)
	if err != nil {
		return nil, err
	}
	for _, node := range plan.Nodes {
		if node.Owner != "child" || node.State != "accepted" || len(node.WriteScope) != 0 {
			continue
		}
		childOps, err := s.Store.Operations(ctx, node.ChildID)
		if err != nil {
			return nil, err
		}
		ops = append(ops, childOps...)
	}
	chunks := auditChunks(ops)
	for _, file := range inventory.Files {
		criterion := WorkCriterion{ID: file.Path}
		if !auditCovered(file, chunks[file.Path]) {
			criterion.Remaining = "Read the remaining bytes of the current file."
			if file.Blocked {
				criterion.Remaining = "Restore access to the inventoried file."
			}
		}
		out.Criteria = append(out.Criteria, criterion)
	}
	return out, nil
}
