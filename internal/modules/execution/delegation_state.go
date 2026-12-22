package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/diasYuri/opera/internal/modules/records"
)

const delegationPlanCASRetries = 64

var ErrDelegationPlanConflict = errors.New("delegation plan changed concurrently")

var errDelegationPersistence = errors.New("delegation persistence failure")

func delegationPersistenceError(operation string, err error) error {
	if err == nil || errors.Is(err, errDelegationPersistence) || errors.Is(err, ErrDelegationPlanConflict) || errors.Is(err, records.ErrConflict) || errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return fmt.Errorf("%w: %s: %w", errDelegationPersistence, operation, err)
}

func (s *Service) delegationModeFor(metadata Metadata, mode RuntimeMode, profile AgentProfile) delegationAccess {
	if s.Work == nil {
		return delegationLegacy
	}
	if !mode.Tools.AllowDelegation || !profile.Tools.AllowDelegation {
		return delegationRestricted
	}
	if s.preDelegation(metadata.ToolGeneration) || (metadata.ToolGeneration != "" && s.LegacyToolGenerationSource != nil && metadata.ToolGeneration == s.LegacyToolGenerationSource()) {
		return delegationLegacy
	}
	if s.preSubagentSchemas(metadata.ToolGeneration) || s.preGitRead(metadata.ToolGeneration) || s.preOptionalPlan(metadata.ToolGeneration) || s.preAlternativeGroup(metadata.ToolGeneration) || s.preWorkCriteria(metadata.ToolGeneration) {
		return delegationPlanned
	}
	if s.preTakeover(metadata.ToolGeneration) || s.preContextRead(metadata.ToolGeneration) {
		return delegationPreTakeover
	}
	if s.preRetry(metadata.ToolGeneration) {
		return delegationPreRetry
	}
	if s.preClose(metadata.ToolGeneration) {
		return delegationPreClose
	}
	if metadata.ToolGeneration != s.toolGenerationFor(metadata.WorkContract) && metadata.ToolGeneration != s.toolGeneration() && !s.withoutContext(metadata.ToolGeneration) {
		return delegationRestricted
	}
	return delegationPlanned
}

func (s *Service) activeDelegationMode(ctx context.Context, runID string, metadata Metadata, mode RuntimeMode, profile AgentProfile) (delegationAccess, error) {
	delegationMode := s.delegationModeFor(metadata, mode, profile)
	if s.Work == nil || delegationMode == delegationRestricted || delegationMode == delegationLegacy {
		return delegationMode, nil
	}
	if s.Work.MaxDepth == 0 {
		return delegationRestricted, nil
	}
	if metadata.ParentID == "" {
		return delegationMode, nil
	}
	child, err := s.Work.child(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return delegationRestricted, nil
	}
	if err != nil {
		return delegationRestricted, fmt.Errorf("resolve delegation depth for child execution: %w", err)
	}
	if child.Depth >= s.Work.MaxDepth {
		return delegationBoardOnly, nil
	}
	return delegationMode, nil
}

func (w *Work) GetDelegationPlan(ctx context.Context, parent string) (DelegationPlan, error) {
	doc, err := w.Store.Get(ctx, delegationPlanKind, parent)
	if err != nil {
		return DelegationPlan{}, delegationPersistenceError("load delegation plan", err)
	}
	var plan DelegationPlan
	if err := json.Unmarshal(doc.Data, &plan); err != nil {
		return DelegationPlan{}, delegationPersistenceError("decode delegation plan", err)
	}
	return plan, nil
}

func (w *Work) skillActivationPrompt(ctx context.Context, parent, childID string) (string, error) {
	plan, err := w.GetDelegationPlan(ctx, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, node := range plan.Nodes {
		if node.Owner == "child" && node.ChildID == childID {
			return delegationSkillPrompt(node), nil
		}
	}
	return "", nil
}

// SubmitDelegationPlan validates the entire proposal, commits one revision by
// CAS, and only then dispatches ready assignments. Invalid batches never leave
// partially admitted children.
func (w *Work) SubmitDelegationPlan(ctx context.Context, parent string, proposed DelegationPlan) (DelegationPlan, error) {
	mode := w.delegationModeForRun(parent)
	if !mode.planned() {
		return DelegationPlan{}, errors.New("delegation planning is not enabled for this execution")
	}
	if w.Service == nil || w.Service.Workspace == "" {
		return DelegationPlan{}, errors.New("delegation planning requires an active execution workspace")
	}
	root, err := w.rootID(ctx, parent)
	if err != nil {
		return DelegationPlan{}, err
	}
	plan, err := normalizeDelegationPlan(proposed, w.Service.Workspace)
	if err != nil {
		return DelegationPlan{}, err
	}
	plan.RootID, plan.ParentID = root, parent
	if w.Service.Store != nil {
		metadata, err := w.Service.Metadata(ctx, parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, fs.ErrNotExist) {
			return DelegationPlan{}, err
		}
		if metadata.WorkContract != "" {
			completion, err := w.Service.workCompletion(ctx, parent, metadata)
			if err != nil {
				return DelegationPlan{}, err
			}
			for i := range plan.Nodes {
				if plan.Nodes[i].Owner == "child" {
					plan.Nodes[i].DeliveryContractVersion = observedDeliveryVersion
				}
				if criterion := workCriterionByID(completion, plan.Nodes[i].TaskID); criterion != nil {
					if plan.Nodes[i].Optional {
						return DelegationPlan{}, fmt.Errorf("work criterion %q is required", criterion.ID)
					}
					plan.Nodes[i].WorkCriterion = criterion.Objective
					if plan.Nodes[i].WorkCriterion == "" {
						plan.Nodes[i].WorkCriterion = criterion.ID
					}
				}
			}
		}
		if metadata.WorkContract == auditContractV1 {
			if err := w.validateAuditPlan(ctx, plan); err != nil {
				return DelegationPlan{}, err
			}
		}
	}
	if err := w.validateDelegationTaskIDs(ctx, parent, plan); err != nil {
		return DelegationPlan{}, err
	}
	if err := w.validateNestedDelegationScopes(ctx, parent, plan); err != nil {
		return DelegationPlan{}, err
	}
	for i := range plan.Nodes {
		if plan.Nodes[i].Owner == "parent" && len(plan.Nodes[i].DependsOn) == 0 {
			plan.Nodes[i].State = "running"
		}
	}
	stored, err := w.reviseDelegationPlan(ctx, plan)
	if err != nil {
		return DelegationPlan{}, err
	}
	if stored.Decision == "delegate" {
		return w.ScheduleDelegationPlan(ctx, parent)
	}
	return stored, nil
}

func (w *Work) validateDelegationTaskIDs(ctx context.Context, parent string, plan DelegationPlan) error {
	required := make(map[string]bool)
	for _, node := range plan.Nodes {
		if node.TaskID != "" && (node.WorkCriterion == "" || node.TaskID == independentReviewCriterion) {
			required[node.TaskID] = true
		}
	}
	if required[independentReviewCriterion] && w.Service != nil && w.Service.Store != nil {
		metadata, err := w.Service.Metadata(ctx, parent)
		if err != nil {
			return err
		}
		review, err := w.requiresWorkReview(ctx, parent, metadata)
		if err != nil {
			return err
		}
		if review {
			for _, node := range plan.Nodes {
				if node.TaskID == independentReviewCriterion && (node.Owner != "child" || node.Optional || len(node.WriteScope) > 0 || len(node.ReadScope) == 0) {
					return errors.New("independent review requires a mandatory child assignment with explicit read scope and no write scope")
				}
			}
			delete(required, independentReviewCriterion)
		}
	}
	if len(required) == 0 {
		return nil
	}
	tasks, err := w.Tasks(ctx, parent)
	if err != nil {
		return fmt.Errorf("load parent task plan for delegation: %w", err)
	}
	for _, task := range tasks.Tasks {
		delete(required, task.ID)
	}
	for _, node := range plan.Nodes {
		if required[node.TaskID] {
			return fmt.Errorf("delegation task %q does not belong to parent", node.TaskID)
		}
	}
	return nil
}

func (w *Work) rootID(ctx context.Context, id string) (string, error) {
	root := id
	for range w.MaxDepth + 1 {
		child, err := w.child(ctx, root)
		if errors.Is(err, sql.ErrNoRows) {
			return root, nil
		}
		if err != nil {
			return "", err
		}
		root = child.ParentID
	}
	return "", errors.New("delegation parent ancestry exceeds the configured depth limit")
}

func (w *Work) reviseDelegationPlan(ctx context.Context, proposed DelegationPlan) (DelegationPlan, error) {
	store, ok := w.Store.(batchVersionedRecords)
	if !ok {
		return DelegationPlan{}, errors.New("delegation plans require atomic batch CAS")
	}
	for range delegationPlanCASRetries {
		doc, err := w.Store.Get(ctx, delegationPlanKind, proposed.ParentID)
		version := uint64(0)
		var current DelegationPlan
		if err == nil {
			version = doc.Version
			if err := json.Unmarshal(doc.Data, &current); err != nil {
				return DelegationPlan{}, fmt.Errorf("decode existing delegation plan: %w", err)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return DelegationPlan{}, err
		}
		if proposed.Revision != 0 && proposed.Revision != current.Revision {
			return DelegationPlan{}, ErrDelegationPlanConflict
		}
		candidate := cloneDelegationPlanForEvents(proposed)
		candidate.RequireCompleteDelivery = current.Revision == 0 || current.RequireCompleteDelivery
		if current.Revision > 0 {
			if current.Workspace != candidate.Workspace || current.RootID != candidate.RootID || current.ParentID != candidate.ParentID {
				return DelegationPlan{}, errors.New("delegation plan identity is immutable")
			}
			if err := preserveDelegationNodeState(&candidate, current); err != nil {
				return DelegationPlan{}, err
			}
		}
		candidate.Revision = current.Revision + 1
		events := appendDelegationPlanDelta(current, &candidate)
		candidate.LifecycleEvents = nil
		if err := commitDelegationPlanWithEvents(ctx, w, store, version, current, candidate, events); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return DelegationPlan{}, err
		}
		return candidate, nil
	}
	return DelegationPlan{}, ErrDelegationPlanConflict
}

func preserveDelegationNodeState(proposed *DelegationPlan, current DelegationPlan) error {
	old := make(map[string]DelegationNode, len(current.Nodes))
	for _, node := range current.Nodes {
		old[node.ID] = node
	}
	proposed.RejectedHistory = append([]DelegationNode(nil), current.RejectedHistory...)
	proposed.LifecycleEvents = append(json.RawMessage(nil), current.LifecycleEvents...)
	replacements := make(map[string][]int)
	newNodes := make(map[string]bool, len(proposed.Nodes))
	for i := range proposed.Nodes {
		node := &proposed.Nodes[i]
		newNodes[node.ID] = true
		prior, exists := old[node.ID]
		if !exists {
			for _, retired := range current.RejectedHistory {
				if retired.ID == node.ID {
					return fmt.Errorf("delegation node %q was rejected; choose a fresh ID", node.ID)
				}
			}
			replacements[node.TaskID] = append(replacements[node.TaskID], i)
			continue
		}
		if committedDelegationState(prior.State) && !sameDelegationAssignment(prior, *node) {
			return fmt.Errorf("delegation node %q has recorded work; use a new node ID to change its assignment", node.ID)
		}
		if committedDelegationState(prior.State) {
			node.State = prior.State
			node.ChildID = prior.ChildID
			node.Attempt = prior.Attempt
			node.History = append([]DelegationAttempt(nil), prior.History...)
			node.Evidence = prior.Evidence
			node.Rejected = prior.Rejected
			node.DeliveryState = prior.DeliveryState
			node.DeliveryContractVersion = prior.DeliveryContractVersion
			node.AbandonedBy = prior.AbandonedBy
			node.AbandonReason = prior.AbandonReason
			node.AbandonRevision = prior.AbandonRevision
			node.CorrectionContext = prior.CorrectionContext
			node.SupersededBy = prior.SupersededBy
		}
	}
	rejectedByTask := make(map[string]int)
	for _, prior := range current.Nodes {
		if prior.State == "rejected" && !newNodes[prior.ID] {
			rejectedByTask[prior.TaskID]++
		}
	}
	for _, prior := range current.Nodes {
		if prior.State == "rejected" && !newNodes[prior.ID] {
			candidates := replacements[prior.TaskID]
			if rejectedByTask[prior.TaskID] != 1 || len(candidates) != 1 {
				if prior.TaskID == "" {
					return fmt.Errorf("rejected delegation node %q has an ambiguous replacement; the operation must contain exactly one removed rejection and one new node without a task ID", prior.ID)
				}
				return fmt.Errorf("rejected delegation node %q has an ambiguous replacement for task %q; keep exactly one rejected node and one new node for that task", prior.ID, prior.TaskID)
			}
			replacementID := proposed.Nodes[candidates[0]].ID
			prior.SupersededBy = replacementID
			for i := range proposed.RejectedHistory {
				if proposed.RejectedHistory[i].SupersededBy == prior.ID {
					proposed.RejectedHistory[i].SupersededBy = replacementID
				}
			}
			proposed.RejectedHistory = append(proposed.RejectedHistory, prior)
			continue
		}
		if committedDelegationState(prior.State) && !newNodes[prior.ID] {
			return fmt.Errorf("delegation node %q cannot be removed in state %s", prior.ID, prior.State)
		}
	}
	return nil
}

func committedDelegationState(state string) bool {
	switch state {
	case "queued", "running", "review", "accepted", "rejected", "abandoned", "superseded", "blocked", "blocked_approval":
		return true
	default:
		return false
	}
}

func (w *Work) currentDelegationAttempt(ctx context.Context, parent string, node DelegationNode) (uint64, error) {
	attempt := node.Attempt
	if node.Owner != "child" || node.ChildID == "" {
		return attempt, nil
	}
	child, err := w.child(ctx, node.ChildID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return attempt, nil
		}
		return 0, fmt.Errorf("load delegation child attempt: %w", err)
	}
	if child.ID != node.ChildID || child.ParentID != parent {
		return 0, ErrDelegationPlanConflict
	}
	return attempt, nil
}

func sameDelegationAssignment(left, right DelegationNode) bool {
	left.State, right.State = "", ""
	left.DeliveryState, right.DeliveryState = "", ""
	left.DeliveryContractVersion, right.DeliveryContractVersion = 0, 0
	left.ChildID, right.ChildID = "", ""
	left.Attempt, right.Attempt = 0, 0
	left.Evidence, right.Evidence = "", ""
	left.Rejected, right.Rejected = "", ""
	left.AbandonedBy, right.AbandonedBy = "", ""
	left.AbandonReason, right.AbandonReason = "", ""
	left.AbandonRevision, right.AbandonRevision = 0, 0
	left.CorrectionContext, right.CorrectionContext = "", ""
	left.SupersededBy, right.SupersededBy = "", ""
	left.History, right.History = nil, nil
	a, _ := json.Marshal(left)
	b, _ := json.Marshal(right)
	return string(a) == string(b)
}

func (w *Work) updateDelegationPlan(ctx context.Context, parent string, update func(*DelegationPlan) error) (DelegationPlan, error) {
	store, ok := w.Store.(batchVersionedRecords)
	if !ok {
		return DelegationPlan{}, errors.New("delegation plans require atomic batch CAS")
	}
	for range delegationPlanCASRetries {
		doc, err := w.Store.Get(ctx, delegationPlanKind, parent)
		if err != nil {
			return DelegationPlan{}, delegationPersistenceError("load delegation plan for update", err)
		}
		var plan DelegationPlan
		if err := json.Unmarshal(doc.Data, &plan); err != nil {
			return DelegationPlan{}, delegationPersistenceError("decode delegation plan for update", err)
		}
		before := cloneDelegationPlanForEvents(plan)
		if err := update(&plan); err != nil {
			return DelegationPlan{}, err
		}
		events := appendDelegationPlanDelta(before, &plan)
		plan.LifecycleEvents = nil
		if err := commitDelegationPlanWithEvents(ctx, w, store, doc.Version, before, plan, events); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return DelegationPlan{}, delegationPersistenceError("save delegation plan", err)
		}
		return plan, nil
	}
	return DelegationPlan{}, ErrDelegationPlanConflict
}
