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

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

const auditFindingsTool = "task_audit_findings"

type AuditFinding struct {
	ID             string `json:"id"`
	Assignment     string `json:"assignment"`
	Claim          string `json:"claim"`
	Severity       string `json:"severity"`
	Classification string `json:"classification"`
	ReviewReason   string `json:"review_reason,omitempty"`
	ReviewRun      string `json:"review_run_id,omitempty"`
	Evidence       string `json:"operation_id,omitempty"`
}

type auditDisposition struct {
	ID             string `json:"id"`
	Classification string `json:"classification"`
	Reason         string `json:"reason"`
	Evidence       string `json:"operation_id"`
}

func (w *Work) registerAuditFindings(registry *tools.Registry) error {
	return registry.Add(tools.ToolDescriptor{
		Name:        auditFindingsTool,
		Description: "Declare a local audit finding, list findings, or classify an audit finding from an independent review using an observed source read.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["declare","list","classify"]},"id":{"type":"string"},"classification":{"type":"string","enum":["verified","hypothesis","documented_limitation"]},"reason":{"type":"string"},"operation_id":{"type":"string"},"severity":{"type":"string","enum":["normal","high"]},"claim":{"type":"string"},"offset":{"type":"integer","minimum":0}},"required":["action"],"additionalProperties":false}`),
	}, tools.ToolHandlerFunc(w.auditFindings))
}

func (w *Work) auditFindings(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
	root, err := w.auditOwner(ctx, req.RunID)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	if root != req.RunID {
		metadata, err := w.Service.Metadata(ctx, req.RunID)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		if metadata.WorkReviewMark == "" {
			return tools.ToolResponse{}, errors.New("only the independent reviewer can inspect other audit findings")
		}
	}
	var input struct {
		auditDisposition
		Action   string `json:"action"`
		Offset   int    `json:"offset"`
		Claim    string `json:"claim"`
		Severity string `json:"severity"`
	}
	if err := json.Unmarshal(req.Arguments, &input); err != nil {
		return tools.ToolResponse{}, err
	}
	findings, err := w.currentAuditFindings(ctx, root)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	if input.Action == "list" {
		if input.Offset < 0 {
			return tools.ToolResponse{}, errors.New("negative audit finding offset")
		}
		start := min(input.Offset, len(findings))
		end := min(start+4, len(findings))
		return jsonAuditFindingResponse(struct {
			Findings []AuditFinding `json:"findings"`
			Next     int            `json:"next_offset"`
			Total    int            `json:"total"`
		}{findings[start:end], end, len(findings)}, nil)
	}
	if input.Action == "declare" {
		if root != req.RunID || len(findings) >= 64 || strings.TrimSpace(input.Claim) == "" || len(input.Claim) > 1024 || !validDeliveryText(input.Claim) ||
			(input.Severity != "high" && input.Severity != "normal") {
			return tools.ToolResponse{}, errors.New("a local audit finding requires a claim, severity and room in the findings register")
		}
		file, err := w.rootAuditEvidence(ctx, root, input.Evidence)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		sum := sha256.Sum256([]byte(root + ":" + input.Evidence + ":" + input.Claim))
		finding := AuditFinding{ID: fmt.Sprintf("%x", sum[:12]), Assignment: file, Claim: contextdata.RedactText(sanitizeBoardText(input.Claim)),
			Severity: input.Severity, Classification: "hypothesis", Evidence: input.Evidence}
		return jsonAuditFindingResponse(finding, finding)
	}
	if input.Action != "classify" || root == req.RunID {
		return tools.ToolResponse{}, errors.New("only an independent audit child can classify a finding")
	}
	if !slices.ContainsFunc(findings, func(f AuditFinding) bool { return f.ID == input.ID }) ||
		!slices.Contains([]string{"verified", "hypothesis", "documented_limitation"}, input.Classification) ||
		strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 512 || !validDeliveryText(input.Reason) {
		return tools.ToolResponse{}, errors.New("classification requires a current finding ID and a supported reason and disposition")
	}
	ops, err := w.Service.Store.Operations(ctx, req.RunID)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	if !slices.ContainsFunc(workObservations(req.RunID, ops), func(observed WorkObservation) bool {
		return input.Evidence != "" && (observed.Operation == input.Evidence || observed.ToolCall == input.Evidence) && (observed.Tool == "read_file" || observed.Tool == auditReadTool || observed.Tool == "git_show")
	}) {
		return tools.ToolResponse{}, errors.New("classification requires an observed source or contract read from this review")
	}
	input.Reason = contextdata.RedactText(sanitizeBoardText(input.Reason))
	return jsonAuditFindingResponse(input.auditDisposition, input.auditDisposition)
}

func (w *Work) rootAuditEvidence(ctx context.Context, root, evidence string) (string, error) {
	inventory, err := w.Service.loadAudit(ctx, root)
	if err != nil {
		return "", err
	}
	ops, err := w.Service.Store.Operations(ctx, root)
	if err != nil {
		return "", err
	}
	counts := operationCallCounts(ops)
	for _, op := range ops {
		if op.RunID == root && workRefMatches(op, counts, evidence) {
			for path, chunks := range auditChunks([]agent.OperationRecord{op}) {
				if slices.ContainsFunc(inventory.Files, func(file AuditFile) bool {
					return !file.Blocked && file.Path == path && file.Digest == chunks[0].Digest
				}) {
					return path, nil
				}
			}
		}
	}
	return "", errors.New("local finding requires an observed audit read of the current file")
}

func jsonAuditFindingResponse(value, details any) (tools.ToolResponse, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	out := tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: string(raw)}}}
	if details != nil {
		out.Details, err = json.Marshal(details)
	}
	return out, err
}

func (w *Work) currentAuditFindings(ctx context.Context, root string) ([]AuditFinding, error) {
	plan, err := w.GetDelegationPlan(ctx, root)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var findings []AuditFinding
	ops, err := w.Service.Store.Operations(ctx, root)
	if err != nil {
		return nil, err
	}
	inventory, err := w.Service.loadAudit(ctx, root)
	if err != nil {
		return nil, err
	}
	current := map[string]string{}
	for _, file := range inventory.Files {
		if !file.Blocked {
			current[file.Path] = file.Digest
		}
	}
	seen := map[string]bool{}
	currentReads := map[string]bool{}
	counts := operationCallCounts(ops)
	for _, op := range ops {
		if op.RunID != root {
			continue
		}
		for path, chunks := range auditChunks([]agent.OperationRecord{op}) {
			if current[path] == chunks[0].Digest {
				currentReads[workOperationRef(op)] = true
				if counts[op.ToolCallID] == 1 {
					currentReads[op.ToolCallID] = true
				}
			}
		}
	}
	for _, op := range ops {
		if op.RunID != root || op.ToolName != auditFindingsTool || op.State != agent.OperationCompleted || op.Error != nil || op.Response == nil || op.Response.IsError {
			continue
		}
		var finding AuditFinding
		if json.Unmarshal(op.Response.Details, &finding) == nil && finding.Claim != "" && !seen[finding.ID] && currentReads[finding.Evidence] {
			seen[finding.ID] = true
			findings = append(findings, finding)
		}
	}
	for _, node := range plan.Nodes {
		if node.State != "accepted" || node.TaskID == independentReviewCriterion || node.Owner != "child" || node.DeliveryContractVersion != observedDeliveryVersion {
			continue
		}
		child, err := w.child(ctx, node.ChildID)
		if err != nil {
			return nil, err
		}
		delivery, diagnostic := validateStructuredDelivery(child.Outcome)
		if diagnostic != "" {
			return nil, fmt.Errorf("accepted audit finding source %q has no valid delivery", node.ID)
		}
		for index, claim := range delivery.Findings {
			label := strings.ToLower(strings.TrimLeft(strings.TrimSpace(claim), "["))
			severity := "normal"
			if slices.ContainsFunc([]string{"p0]", "p0:", "p1]", "p1:", "high]", "high:", "critical]", "critical:"}, func(prefix string) bool { return strings.HasPrefix(label, prefix) }) {
				severity = "high"
			}
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s", child.ID, index, claim)))
			findings = append(findings, AuditFinding{
				ID: fmt.Sprintf("%x", sum[:12]), Assignment: node.ID, Claim: contextdata.RedactText(sanitizeBoardText(claim)),
				Severity: severity, Classification: "hypothesis",
			})
		}
	}
	return findings, nil
}

func applyAuditDispositions(findings []AuditFinding, ops []agent.OperationRecord, reviewer string) {
	slices.SortStableFunc(ops, func(a, b agent.OperationRecord) int { return a.CompletedAt.Compare(b.CompletedAt) })
	for _, op := range ops {
		if op.RunID != reviewer || op.ToolName != auditFindingsTool || op.State != agent.OperationCompleted || op.Error != nil || op.Response == nil || op.Response.IsError {
			continue
		}
		var disposition auditDisposition
		if json.Unmarshal(op.Response.Details, &disposition) != nil || disposition.ID == "" {
			continue
		}
		for i := range findings {
			if findings[i].ID == disposition.ID {
				findings[i].Classification = disposition.Classification
				findings[i].ReviewReason = disposition.Reason
				findings[i].ReviewRun = reviewer
			}
		}
	}
}
