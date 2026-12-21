package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

func (w *Work) setChildWorkContract(ctx context.Context, parent, taskID string, version uint8, source Metadata, target *Metadata) error {
	if source.WorkContract == "" {
		return nil
	}
	target.WorkContract = ""
	target.AuditRoot = ""
	target.InvestigationRoot = ""
	target.IndependentReview = false
	target.WorkReviewMark = ""
	if version == observedDeliveryVersion {
		target.WorkContract = assignmentContractV1
		target.AuditRoot = source.AuditRoot
		target.InvestigationRoot = source.InvestigationRoot
		if source.WorkContract == auditContractV1 {
			target.AuditRoot = parent
		}
		if source.WorkContract == investigationContractV1 {
			target.InvestigationRoot = parent
		}
		if taskID == independentReviewCriterion {
			if writableWorkContract(source.WorkContract) {
				if _, err := w.Service.refreshWorkArtifacts(ctx, parent); err != nil {
					return err
				}
			}
			mark, err := w.Service.workReviewMark(ctx, parent, source)
			if err != nil {
				return err
			}
			target.WorkReviewMark = mark
		}
	}
	target.ToolGeneration = w.Service.toolGenerationFor(target.WorkContract)
	return nil
}

func (s *Service) workEditResponse(ctx context.Context, request tools.ToolRequest, response tools.ToolResponse) tools.ToolResponse {
	paths, recognized, err := scopedPaths(s.Workspace, request.Name, request.Arguments)
	if err != nil || !recognized {
		return response
	}
	var relative []string
	versions := map[string]string{}
	for _, item := range paths {
		if name, err := workspaceRelativePath(s.Workspace, item); err == nil {
			relative = append(relative, name)
			if s.AuditRead != nil {
				if chunk, err := s.AuditRead(ctx, s.Workspace, name, 0, 1); err == nil {
					versions[name] = chunk.Digest
				}
			}
		}
	}
	if len(relative) == 0 {
		return response
	}
	fields := map[string]json.RawMessage{}
	if len(response.Metadata) != 0 && json.Unmarshal(response.Metadata, &fields) != nil {
		return response
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	fields["work_paths"], _ = json.Marshal(relative)
	fields["work_path_versions"], _ = json.Marshal(versions)
	response.Metadata, _ = json.Marshal(fields)
	return response
}

func (s *Service) isCurrentWorkEdit(ctx context.Context, op agent.OperationRecord) bool {
	var observed struct {
		Versions map[string]string `json:"work_path_versions"`
	}
	if op.Response == nil || s.AuditRead == nil || json.Unmarshal(op.Response.Metadata, &observed) != nil || len(observed.Versions) == 0 {
		return false
	}
	paths := workEditPaths(op)
	if len(paths) == 0 || len(paths) != len(observed.Versions) {
		return false
	}
	for _, name := range paths {
		expected := observed.Versions[name]
		got, err := s.AuditRead(ctx, s.Workspace, name, 0, 1)
		if err != nil || expected == "" || got.Digest != expected {
			return false
		}
	}
	return true
}

func workEditPaths(op agent.OperationRecord) []string {
	if op.State != agent.OperationCompleted || op.Error != nil || op.Response == nil || op.Response.IsError {
		return nil
	}
	var observed struct {
		Paths []string `json:"work_paths"`
	}
	if json.Unmarshal(op.Response.Metadata, &observed) != nil {
		return nil
	}
	return observed.Paths
}

func reviewSensitivePath(value string) bool {
	value = strings.ToLower(value)
	base := path.Base(value)
	if base == "openapi.yaml" || base == "openapi.json" || strings.HasSuffix(base, ".proto") || strings.HasSuffix(base, ".sql") {
		return true
	}
	return slices.ContainsFunc(strings.Split(value, "/"), func(segment string) bool {
		return slices.Contains([]string{"persistence", "migrations", "migration", "schema", "api", "durable", "database", "storage"}, segment)
	})
}

func (w *Work) requiresWorkReview(ctx context.Context, id string, metadata Metadata) (bool, error) {
	if metadata.IndependentReview {
		return true, nil
	}
	if !writableWorkContract(metadata.WorkContract) {
		return false, nil
	}
	ops, err := w.Service.Store.Operations(ctx, id)
	if err != nil {
		return false, err
	}
	childOps, err := w.acceptedWorkEdits(ctx, id)
	if err != nil {
		return false, err
	}
	for _, op := range append(ops, childOps...) {
		if slices.ContainsFunc(workEditPaths(op), reviewSensitivePath) {
			return true, nil
		}
	}
	return false, nil
}

func requiresIndependentWorkReview(prompt string) bool {
	prompt = strings.ToLower(prompt)
	for _, term := range []string{"public contract", "contrato público", "persistence", "persistência", "efeitos duráveis", "durable effects", "schema migration", "migração do schema"} {
		if strings.Contains(prompt, term) {
			return true
		}
	}
	return false
}

func (s *Service) workReviewMark(ctx context.Context, runID string, metadata Metadata) (string, error) {
	var inventory auditInventory
	var findings []AuditFinding
	var artifacts workArtifacts
	if metadata.WorkContract == auditContractV1 {
		var err error
		inventory, err = s.loadAudit(ctx, runID)
		if err != nil {
			return "", err
		}
		findings, err = s.Work.currentAuditFindings(ctx, runID)
		if err != nil {
			return "", err
		}
	}
	if writableWorkContract(metadata.WorkContract) {
		var err error
		artifacts, err = s.workArtifacts(ctx, runID)
		if err != nil {
			return "", err
		}
	}
	ids := []string{runID}
	for i := 0; i < len(ids); i++ {
		children, err := s.Work.Children(ctx, ids[i])
		if err != nil {
			return "", err
		}
		for _, child := range children {
			if !slices.Contains(ids, child.ID) {
				ids = append(ids, child.ID)
			}
		}
	}
	var edits []string
	for _, id := range ids {
		ops, err := s.Store.Operations(ctx, id)
		if err != nil {
			return "", err
		}
		for _, op := range ops {
			if !IsWorkspaceMutation(op.ToolName) {
				continue
			}
			if op.ToolName == "bash" && op.Response != nil {
				if _, _, check := observedTest(op); check {
					continue
				}
			}
			edits = append(edits, id+":"+op.IdempotencyKey+":"+string(op.State))
		}
	}
	slices.Sort(edits)
	raw, err := json.Marshal([]any{metadata.WorkContract, inventory, edits, findings, artifacts})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

func (s *Service) withWorkReview(ctx context.Context, runID string, metadata Metadata, result *WorkCompletion) (*WorkCompletion, error) {
	if s.Work == nil {
		return result, nil
	}
	required, err := s.Work.requiresWorkReview(ctx, runID, metadata)
	if err != nil || !required {
		return result, err
	}
	criterion := WorkCriterion{ID: independentReviewCriterion, Remaining: "Obtain an accepted, independent review of the current integrated result."}
	plan, err := s.Work.GetDelegationPlan(ctx, runID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	for _, node := range plan.Nodes {
		if node.TaskID != independentReviewCriterion || node.State != "accepted" || node.Owner != "child" || node.ChildID == "" || node.Optional || len(node.WriteScope) != 0 {
			continue
		}
		childMetadata, err := s.Metadata(ctx, node.ChildID)
		if err != nil {
			return nil, err
		}
		current, err := s.workReviewMark(ctx, runID, metadata)
		if err != nil {
			return nil, err
		}
		if childMetadata.WorkReviewMark == current {
			if metadata.WorkContract == auditContractV1 {
				ops, err := s.Store.Operations(ctx, node.ChildID)
				if err != nil {
					return nil, err
				}
				applyAuditDispositions(result.Findings, ops, node.ChildID)
			}
			criterion.Operation = node.ChildID
			criterion.Remaining = ""
			break
		}
		criterion.Remaining = "The integrated result changed after its review. Request a new independent review."
	}
	result.Criteria = append(result.Criteria, criterion)
	return result, nil
}

func (w *Work) checkReviewVersion(ctx context.Context, parent, child string, metadata Metadata) error {
	observed, err := w.Service.Metadata(ctx, child)
	if err != nil {
		return err
	}
	if writableWorkContract(metadata.WorkContract) {
		if _, err := w.Service.refreshWorkArtifacts(ctx, parent); err != nil {
			return err
		}
	}
	current, err := w.Service.workReviewMark(ctx, parent, metadata)
	if err != nil {
		return err
	}
	if observed.WorkReviewMark != current {
		return errors.New("independent review observed an older integrated result; reject and request a fresh review")
	}
	if metadata.WorkContract == auditContractV1 {
		findings, err := w.currentAuditFindings(ctx, parent)
		if err != nil {
			return err
		}
		ops, err := w.Service.Store.Operations(ctx, child)
		if err != nil {
			return err
		}
		applyAuditDispositions(findings, ops, child)
		for _, finding := range findings {
			if finding.Severity == "high" && finding.ReviewRun == "" {
				return fmt.Errorf("independent review has not classified high-severity audit finding %q", finding.ID)
			}
		}
	}
	return nil
}
