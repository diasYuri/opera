package execution

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/tools"
)

const workCriteriaTool = "task_criteria"
const workCriteriaBucket = "work_criteria"
const independentReviewCriterion = "independent_review"
const workCriteriaDescription = "Inspect required criteria, subdivide an open criterion, record observed evidence for a slice, or compare an unavailable check with an observed alternative. Mutating actions require the current revision."
const preInvestigationWorkCriteriaSchema = `{"type":"object","properties":{"action":{"type":"string","enum":["list","refine","record","compare_checks"]},"revision":{"type":"integer","minimum":0},"parent":{"type":"string"},"criterion":{"type":"string"},"operation_id":{"type":"string"},"original":{"type":"string"},"alternative":{"type":"string"},"reason":{"type":"string"},"slices":{"type":"array","minItems":2,"maxItems":16,"items":{"type":"object","properties":{"id":{"type":"string"},"objective":{"type":"string"}},"required":["id","objective"],"additionalProperties":false}}},"required":["action"],"additionalProperties":false}`
const workCriteriaSchema = `{"type":"object","properties":{"action":{"type":"string","enum":["list","refine","record","compare_checks"]},"revision":{"type":"integer","minimum":0},"parent":{"type":"string"},"criterion":{"type":"string"},"operation_id":{"type":"string","description":"Legacy operation reference. For investigations, prefer observation_id from the current criteria."},"observation_id":{"type":"string","description":"Short ID of a successful read_file observation listed by task_criteria."},"fragment":{"type":"string","description":"Optional exact source fragment, separate from an explanatory reason."},"original":{"type":"string"},"alternative":{"type":"string"},"reason":{"type":"string","description":"Optional explanation when using observation_id. With legacy operation_id, this remains the exact source fragment; prefer fragment for new calls."},"slices":{"type":"array","minItems":2,"maxItems":16,"items":{"type":"object","properties":{"id":{"type":"string"},"objective":{"type":"string"}},"required":["id","objective"],"additionalProperties":false}}},"required":["action"],"additionalProperties":false}`

func IsWorkContractTool(name string) bool {
	return name == workCriteriaTool || name == auditReadTool || name == auditInventoryTool || name == auditFindingsTool
}

func IsAuditTool(name string) bool {
	return name == auditReadTool || name == auditInventoryTool || name == auditFindingsTool
}

func RestorePreWorkCriteriaDescriptors(descriptors []tools.ToolDescriptor) ([]tools.ToolDescriptor, bool) {
	historical := slices.Clone(descriptors)
	changed := false
	for i := range historical {
		if historical[i].Name != workCriteriaTool || historical[i].Description != workCriteriaDescription || !bytes.Equal(historical[i].InputSchema, []byte(workCriteriaSchema)) {
			continue
		}
		historical[i].InputSchema = json.RawMessage(preInvestigationWorkCriteriaSchema)
		changed = true
	}
	return historical, changed
}

type workRefinement struct {
	ID        string `json:"id"`
	Parent    string `json:"parent"`
	Objective string `json:"objective"`
	Evidence  string `json:"evidence,omitempty"`
}

type workPlan struct {
	Revision     uint64                 `json:"revision"`
	Refinements  []workRefinement       `json:"refinements,omitempty"`
	Instructions []WorkInstruction      `json:"instructions,omitempty"`
	Alternatives []workCheckAlternative `json:"check_alternatives,omitempty"`
	UserEvidence map[string]string      `json:"user_evidence,omitempty"`
	Located      *investigationHit      `json:"located,omitempty"`
}

type WorkInstruction struct {
	Revision   uint64 `json:"revision"`
	Checkpoint uint64 `json:"checkpoint"`
	Text       string `json:"text"`
}

func (w *Work) recordWorkInstruction(ctx context.Context, runID string, checkpoint uint64, prompt string) error {
	store, ok := w.Store.(versionedRecords)
	if !ok {
		return errors.New("work instructions require versioned records")
	}
	text := contextdata.RedactText(sanitizeBoardText(strings.TrimSpace(prompt)))
	if text == "" {
		return nil
	}
	for range 8 {
		plan, version, err := loadWorkPlan(ctx, w.Store, runID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(plan.Instructions, func(i WorkInstruction) bool { return i.Checkpoint == checkpoint && i.Text == text }) {
			return nil
		}
		plan.Revision++
		plan.Instructions = append(plan.Instructions, WorkInstruction{Revision: plan.Revision, Checkpoint: checkpoint, Text: text})
		err = store.CAS(ctx, workCriteriaBucket, runID, version, plan)
		if errors.Is(err, records.ErrConflict) {
			continue
		}
		return err
	}
	return records.ErrConflict
}

func loadWorkPlan(ctx context.Context, store Records, runID string) (workPlan, uint64, error) {
	doc, err := store.Get(ctx, workCriteriaBucket, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return workPlan{}, 0, nil
	}
	if err != nil {
		return workPlan{}, 0, err
	}
	var plan workPlan
	err = json.Unmarshal(doc.Data, &plan)
	return plan, doc.Version, err
}

func (w *Work) registerWorkCriteria(registry *tools.Registry) error {
	return registry.Add(tools.ToolDescriptor{
		Name:        workCriteriaTool,
		Description: workCriteriaDescription,
		InputSchema: json.RawMessage(workCriteriaSchema),
	}, tools.ToolHandlerFunc(func(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
		var input struct {
			Action      string
			Revision    *uint64
			Parent      string
			Criterion   string
			Operation   string `json:"operation_id"`
			Observation string `json:"observation_id"`
			Fragment    string `json:"fragment"`
			Slices      []workRefinement
			workCheckAlternative
		}
		d := json.NewDecoder(strings.NewReader(string(req.Arguments)))
		d.DisallowUnknownFields()
		if err := d.Decode(&input); err != nil {
			return tools.ToolResponse{}, err
		}
		completion, err := w.workCompletion(ctx, req.RunID)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		if completion == nil {
			return tools.ToolResponse{}, errors.New("no work criteria are active for this execution")
		}
		switch input.Action {
		case "list":
		case "refine", "record", "compare_checks":
			if !writableWorkContract(completion.Contract) && (!isInvestigationContract(completion.Contract) || input.Action != "record") {
				return tools.ToolResponse{}, errors.New("use the assigned audit partitions or delegated delivery to record this work")
			}
			if input.Revision == nil {
				return tools.ToolResponse{}, errors.New("changing work criteria requires the current revision")
			}
			err := w.reviseWork(ctx, req.RunID, *input.Revision, completion, func(plan *workPlan) error {
				if input.Action == "record" {
					if isInvestigationContract(completion.Contract) {
						return w.recordInvestigationHit(ctx, req.RunID, plan, input.Criterion, input.Operation, input.Observation, input.Fragment, input.Reason)
					}
					return recordWorkEvidence(plan, completion, input.Criterion, input.Operation)
				}
				if input.Action == "compare_checks" {
					return w.compareChecks(ctx, req.RunID, plan, completion, input.workCheckAlternative)
				}
				return refineWork(plan, completion, input.Parent, input.Slices)
			})
			if err != nil {
				return tools.ToolResponse{}, err
			}
			completion, err = w.workCompletion(ctx, req.RunID)
			if err != nil {
				return tools.ToolResponse{}, err
			}
		default:
			return tools.ToolResponse{}, errors.New("action must be list, refine, record or compare_checks")
		}
		raw, err := json.Marshal(completion)
		return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: string(raw)}}}, err
	}))
}

func (w *Work) compareChecks(ctx context.Context, runID string, plan *workPlan, completion *WorkCompletion, input workCheckAlternative) error {
	ops, err := w.Service.Store.Operations(ctx, runID)
	if err != nil {
		return err
	}
	observed, err := observeWorkReplacement(input, completion, ops)
	if err != nil {
		return err
	}
	if len(plan.Alternatives) >= 32 {
		return errors.New("check comparison limit reached")
	}
	if slices.ContainsFunc(plan.Alternatives, func(a workCheckAlternative) bool {
		return a.Original == input.Original && a.Alternative == input.Alternative
	}) {
		return errors.New("the two checks have already been compared")
	}
	input.Reason = observed.Reason
	plan.Alternatives = append(plan.Alternatives, input)
	return nil
}

func (w *Work) reviseWork(ctx context.Context, runID string, revision uint64, completion *WorkCompletion, apply func(*workPlan) error) error {
	store, ok := w.Store.(versionedRecords)
	if !ok {
		return errors.New("work criteria require versioned records")
	}
	plan, version, err := loadWorkPlan(ctx, w.Store, runID)
	if err != nil {
		return err
	}
	if revision != plan.Revision || revision != completion.Revision {
		return errors.New("work criteria changed; list the current revision")
	}
	if err := apply(&plan); err != nil {
		return err
	}
	plan.Revision++
	if err := store.CAS(ctx, workCriteriaBucket, runID, version, plan); errors.Is(err, records.ErrConflict) {
		return fmt.Errorf("work criteria changed; list the current revision: %w", err)
	} else {
		return err
	}
}

func refineWork(plan *workPlan, completion *WorkCompletion, parent string, refinements []workRefinement) error {
	if len(refinements) < 2 || len(refinements) > 16 || len(plan.Refinements)+len(refinements) > 64 {
		return errors.New("refine with 2 to 16 slices and at most 64 across the plan")
	}
	parentCriterion := slices.IndexFunc(completion.Criteria, func(c WorkCriterion) bool { return c.ID == parent })
	if parentCriterion < 0 || completion.Criteria[parentCriterion].Remaining == "" {
		return errors.New("refinement requires an open parent criterion")
	}
	ids := make(map[string]bool, len(completion.Criteria)+len(refinements))
	for _, criterion := range completion.Criteria {
		ids[criterion.ID] = true
	}
	for _, item := range refinements {
		if !validDelegationID(item.ID) || ids[item.ID] || item.Parent != "" || item.Evidence != "" || strings.TrimSpace(item.Objective) == "" || !validDeliveryText(item.Objective) {
			return errors.New("each required slice needs a unique ID and objective")
		}
		ids[item.ID] = true
		item.Parent = parent
		plan.Refinements = append(plan.Refinements, item)
	}
	return nil
}

func recordWorkEvidence(plan *workPlan, completion *WorkCompletion, criterion, operation string) error {
	if ref := completion.evidenceRefs[operation]; ref != "" {
		operation = ref
	}
	index := slices.IndexFunc(plan.Refinements, func(item workRefinement) bool { return item.ID == criterion })
	if index < 0 && strings.HasPrefix(criterion, "request-") {
		if operation == "" || completion.evidence[operation] != "verify" || !slices.ContainsFunc(completion.Criteria, func(item WorkCriterion) bool { return item.ID == criterion }) {
			return errors.New("the requested outcome needs a successful current verification operation")
		}
		for id, recorded := range plan.UserEvidence {
			if id != criterion && operation == recorded {
				return errors.New("the check already supports another requested outcome; provide evidence specific to this one")
			}
		}
		if slices.ContainsFunc(plan.Refinements, func(item workRefinement) bool { return item.Evidence == operation }) {
			return errors.New("the check already supports a derived criterion")
		}
		if plan.UserEvidence == nil {
			plan.UserEvidence = map[string]string{}
		}
		plan.UserEvidence[criterion] = operation
		return nil
	}
	if index < 0 || operation == "" {
		return errors.New("record requires a derived criterion and an observed operation")
	}
	if slices.ContainsFunc(plan.Refinements, func(item workRefinement) bool { return item.ID != criterion && item.Evidence == operation }) {
		return errors.New("the operation already supports another required slice")
	}
	for _, recorded := range plan.UserEvidence {
		if recorded == operation {
			return errors.New("the operation already supports another requested outcome")
		}
	}
	kind := criterion
	for range len(plan.Refinements) + 1 {
		parent := slices.IndexFunc(plan.Refinements, func(item workRefinement) bool { return item.ID == kind })
		if parent < 0 {
			break
		}
		kind = plan.Refinements[parent].Parent
	}
	if strings.HasPrefix(kind, "request-") {
		kind = "verify"
	}
	if completion.evidence[operation] != kind {
		return errors.New("operation is missing, stale or does not match the type of work criterion")
	}
	plan.Refinements[index].Evidence = operation
	return nil
}
