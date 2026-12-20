package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent/compaction"
	"github.com/diasYuri/y/pkg/ai"
	taskmanager "github.com/diasYuri/y/pkg/extensions/task-manager"
	"github.com/diasYuri/y/pkg/providers"
)

const (
	maxRecentTaskActions = 5
	maxTaskHistoryItems  = 10
	maxObjectiveRunes    = 240
)

var (
	execSegmentRefPattern = regexp.MustCompile(`\bseg_[0-9a-zA-Z_-]+\b`)
	transportRetryPattern = regexp.MustCompile(`(?i)\b(http\s*(429|500|502|503|504)|rate\s*limit|too\s*many\s*requests|connection\s*reset|econnreset|tls\s*handshake|transport\s*retry|provider\s*retry|transient\s*network|request\s*timed?\s*out|retry_scheduled)\b`)
)

// WorkSnapshot is a read-only view of a run's persisted task plan, delegation
// plan, and child execution records used for deterministic Layer 3b derivation.
type WorkSnapshot struct {
	RunID    string
	Tasks    taskmanager.Snapshot
	Plan     *DelegationPlan
	Children []Child
	Revision uint64
}

// SupervisionProjection combines a run's presentation-safe SupervisionSnapshot
// with the persisted DelegationPlan (including RejectedHistory) so Layer 3b
// cleanly distinguishes execution, review, accepted, and rejected outcomes.
type SupervisionProjection struct {
	Snapshot SupervisionSnapshot
	Plan     *DelegationPlan
}

// LoadWorkContext reads Work.Tasks, Work.GetDelegationPlan, Work.Supervision,
// and Work.Children without mutating state, reconciling, or activating providers.
func LoadWorkContext(ctx context.Context, work *Work, runID string) (WorkSnapshot, SupervisionProjection, error) {
	ws := WorkSnapshot{RunID: runID}
	sup := SupervisionProjection{}
	if work == nil || work.Store == nil || strings.TrimSpace(runID) == "" {
		return ws, sup, nil
	}

	tasks, err := work.Tasks(ctx, runID)
	if err != nil {
		return ws, sup, err
	}
	ws.Tasks = tasks

	plan, planErr := work.GetDelegationPlan(ctx, runID)
	if planErr != nil && !errors.Is(planErr, sql.ErrNoRows) {
		return ws, sup, planErr
	}
	if planErr == nil {
		planCopy := plan
		ws.Plan = &planCopy
		ws.Revision = plan.Revision
		sup.Plan = &planCopy
	}

	children, err := work.Children(ctx, runID)
	if err != nil {
		return ws, sup, err
	}
	ws.Children = children

	snap, err := work.Supervision(ctx, runID)
	if err != nil {
		return ws, sup, err
	}
	sup.Snapshot = snap
	return ws, sup, nil
}

// DeriveTaskState deterministically derives Layer 3b TaskState from Work.Tasks,
// SupervisionProjection, transcript messages, and prior TaskState.
//
// Guarantees:
//   - Authoritative task IDs, attempt counts, and execution/review/accepted/rejected
//     states come from Work.Tasks and Supervision/DelegationPlan.
//   - Rejected attempts (DelegationPlan.RejectedHistory or rejected nodes) are
//     NEVER placed in ConfirmedDecisions or AcceptedOutcomes; they are recorded
//     under RejectedAttempts, FailureOrUncertainty, and History.
//   - Without a formal plan, derives observable objective from the latest human
//     request and omits unknown attempt count (Attempt == 0).
//   - Provider/transport retries NEVER increment TaskState.Attempt.
//   - Switching goals closes the prior objective into History and clears stale
//     failure/attempt state from the old goal.
func DeriveTaskState(
	work WorkSnapshot,
	supervision SupervisionProjection,
	messages []ai.Message,
	classCtx summarizer.ClassificationContext,
	prior summarizer.TaskState,
	revision int64,
) summarizer.TaskState {
	now := time.Now().UTC()
	plan := supervision.Plan
	if plan == nil {
		plan = work.Plan
	}

	state := summarizer.TaskState{
		History:                 slices.Clone(prior.History),
		ObservedRejectedHistory: slices.Clone(prior.ObservedRejectedHistory),
		WorkRevision:            work.Revision,
		UpdatedRevision:         revision,
		UpdatedAt:               now,
	}
	if plan != nil && plan.Revision > state.WorkRevision {
		state.WorkRevision = plan.Revision
	}

	hasFormalTasks := len(work.Tasks.Tasks) > 0
	hasFormalPlan := plan != nil && (len(plan.Nodes) > 0 || len(plan.RejectedHistory) > 0)
	hasSupervisionAssignments := len(supervision.Snapshot.Assignments) > 0

	latestHumanIdx, latestHumanObjective := findLatestHumanObjective(messages, classCtx)

	if hasFormalTasks || hasFormalPlan || hasSupervisionAssignments {
		deriveFromWorkAndSupervision(&state, work, plan, supervision.Snapshot, prior, latestHumanObjective)
	} else {
		// No formal plan: derive observable objective from latest human request
		// and omit unknown attempt count (Attempt == 0).
		state.Objective = latestHumanObjective
		state.Attempt = 0
		if state.Objective != "" {
			state.Status = "in_progress"
		}
	}

	// Detect goal/objective switch before folding prior continuity or message-level
	// actions so stale failures/attempts from the previous goal are cleanly closed.
	goalSwitched := isGoalSwitch(prior, state, latestHumanObjective)
	if goalSwitched {
		state.History = appendClosedTaskHistory(state.History, summarizer.TaskHistoryEntry{
			TaskID:    prior.TaskID,
			Objective: prior.Objective,
			Status:    closedStatusForPrior(prior),
			Outcome:   strings.Join(prior.AcceptedOutcomes, "; "),
			Reason:    "superseded_by_new_objective",
			Attempt:   prior.Attempt,
			ClosedAt:  now,
			Revision:  revision,
		})
	}

	// Extract recent operational actions & message-level failures ONLY from
	// messages relevant to the active objective (after latestHumanIdx on switch
	// or across the current turn).
	scanStart := 0
	if latestHumanIdx >= 0 && (goalSwitched || !hasFormalTasks) {
		scanStart = latestHumanIdx
	}
	actions, msgFailure, msgEvidence := extractObservableMessageSignals(messages, scanStart, classCtx)
	if len(actions) > 0 {
		state.RecentActions = actions
	}
	for _, ref := range msgEvidence {
		state.EvidenceRefs = appendUniqueExecString(state.EvidenceRefs, ref)
	}
	if state.FailureOrUncertainty == "" && msgFailure != "" && state.Status != "completed" && state.Status != "accepted" {
		state.FailureOrUncertainty = msgFailure
		state.Uncertainty = msgFailure
	}

	// Keep Uncertainty and FailureOrUncertainty synchronized for Stage 04/06/07 callers.
	if state.FailureOrUncertainty != "" {
		state.Uncertainty = state.FailureOrUncertainty
	} else if state.Uncertainty != "" {
		state.FailureOrUncertainty = state.Uncertainty
	}

	// If no formal plan and no new human objective was found in messages, keep
	// prior objective cleanly without losing history.
	if state.Objective == "" && !goalSwitched && prior.Objective != "" {
		state.Objective = prior.Objective
		if state.Status == "" {
			state.Status = prior.Status
		}
	}

	return state
}

func deriveFromWorkAndSupervision(
	state *summarizer.TaskState,
	work WorkSnapshot,
	plan *DelegationPlan,
	sup SupervisionSnapshot,
	prior summarizer.TaskState,
	fallbackObjective string,
) {
	// 1. Pick authoritative active task from Work.Tasks.
	var activeTask *taskmanager.Task
	if len(work.Tasks.Tasks) > 0 {
		activeTask = selectActiveWorkTask(work.Tasks.Tasks)
	}
	if activeTask != nil {
		state.TaskID = activeTask.ID
		state.Objective = formatWorkTaskObjective(*activeTask)
		state.Status = string(activeTask.Status)
		if desc := strings.TrimSpace(contextdata.RedactText(activeTask.Description)); desc != "" && desc != state.Objective {
			state.AcceptanceCriteria = appendUniqueExecString(state.AcceptanceCriteria, truncateExecRunes(desc, maxObjectiveRunes))
		}
	}

	// Index children by ID for inspecting in_doubt / outcome evidence.
	childByID := make(map[string]Child, len(work.Children))
	for _, ch := range work.Children {
		childByID[ch.ID] = ch
	}

	// Index supervision assignments by NodeID and RunID.
	assignByNode := make(map[string]SupervisionAssignment, len(sup.Assignments))
	for _, a := range sup.Assignments {
		if a.NodeID != "" {
			assignByNode[a.NodeID] = a
		}
	}

	var (
		maxAttempt       int
		rejectedForTask  int
		failures         []string
		hasReviewPending bool
		hasRunning       bool
		hasBlocked       bool
		allAccepted      = plan != nil && len(plan.Nodes) > 0
	)
	type rejectedAttemptRecord struct {
		index  int
		reason string
	}
	rejectedAttemptRecords := make(map[rejectedEntryKey]rejectedAttemptRecord)
	legacyEntrySummaries := make(map[rejectedEntryKey]legacyEntrySummary)
	var rejectedSummaryIdentities []rejectedSummaryIdentity
	appendRejectedSummary := func(text string, id rejectedSummaryIdentity) {
		before := len(state.RejectedAttempts)
		state.RejectedAttempts = appendUniqueExecString(state.RejectedAttempts, text)
		if len(state.RejectedAttempts) > before {
			rejectedSummaryIdentities = append(rejectedSummaryIdentities, id)
		}
	}
	var rejectedTaskHistory []summarizer.TaskHistoryEntry
	recordRejectedAttempt := func(rejected DelegationNode) {
		if int(rejected.Attempt) > maxAttempt {
			maxAttempt = int(rejected.Attempt)
		}
		rejectedObj := truncateExecRunes(contextdata.RedactText(rejected.Objective), maxObjectiveRunes)
		rejectedReason := truncateExecRunes(contextdata.RedactText(rejected.Rejected), maxObjectiveRunes)
		identity := makeRejectedEntryKey(rejected.ID, int(rejected.Attempt), rejectedObj, rejectedReason)
		reason := strings.TrimSpace(contextdata.RedactText(rejected.Rejected))
		summary := formatRejectedAttempt(rejected)
		baseNode := rejected
		baseNode.SupersededBy = ""
		meta := legacyEntrySummary{
			full:          summary,
			base:          formatRejectedAttempt(baseNode),
			hasSuperseded: rejected.SupersededBy != "",
		}
		if record, ok := rejectedAttemptRecords[identity]; ok {
			if record.reason == "" && reason != "" {
				state.RejectedAttempts[record.index] = summary
				record.reason = reason
				rejectedAttemptRecords[identity] = record
				legacyEntrySummaries[identity] = meta
			}
		} else {
			rejectedAttemptRecords[identity] = rejectedAttemptRecord{index: len(state.RejectedAttempts), reason: reason}
			legacyEntrySummaries[identity] = meta
			state.RejectedAttempts = append(state.RejectedAttempts, summary)
			rejectedSummaryIdentities = append(rejectedSummaryIdentities, rejectedSummaryIdentity{
				key:         identity,
				hasIdentity: rejected.ID != "" || rejectedObj != "" || rejectedReason != "",
			})
		}
		if rejected.ID != "" {
			state.EvidenceRefs = appendUniqueExecString(state.EvidenceRefs, "node:"+rejected.ID)
		}
		if rejected.ChildID != "" {
			state.EvidenceRefs = appendUniqueExecString(state.EvidenceRefs, "child:"+rejected.ChildID)
		}
		rejectedTaskHistory = append(rejectedTaskHistory, summarizer.TaskHistoryEntry{
			TaskID:    rejected.TaskID,
			NodeID:    rejected.ID,
			Objective: truncateExecRunes(contextdata.RedactText(rejected.Objective), maxObjectiveRunes),
			Status:    "rejected",
			Reason:    truncateExecRunes(contextdata.RedactText(rejected.Rejected), maxObjectiveRunes),
			Attempt:   int(rejected.Attempt),
		})
	}
	recordRejectedHistory := func(node DelegationNode) {
		for _, prior := range node.History {
			if prior.State != "rejected" {
				continue
			}
			rejected := node
			rejected.Attempt = prior.Attempt
			rejected.ChildID = prior.ChildID
			rejected.Rejected = prior.Rejected
			recordRejectedAttempt(rejected)
		}
	}

	// 2. Process rejected history first: rejected attempts MUST NEVER enter
	// ConfirmedDecisions or AcceptedOutcomes!
	if plan != nil {
		if state.TaskID == "" {
			for _, node := range plan.Nodes {
				if node.TaskID != "" {
					state.TaskID = node.TaskID
					break
				}
			}
		}
		for _, rej := range plan.RejectedHistory {
			if state.TaskID != "" && rej.TaskID != "" && rej.TaskID != state.TaskID {
				continue
			}
			recordRejectedHistory(rej)
			rejectedForTask++
			recordRejectedAttempt(rej)
		}

		// 3. Process current delegation plan nodes, distinguishing execution,
		// review, accepted, rejected, and uncertain/blocked states.
		for _, node := range plan.Nodes {
			if state.TaskID != "" && node.TaskID != "" && node.TaskID != state.TaskID {
				continue
			}
			if state.Objective == "" && strings.TrimSpace(node.Objective) != "" {
				state.Objective = truncateExecRunes(contextdata.RedactText(node.Objective), maxObjectiveRunes)
			}
			if state.TaskID == "" && node.TaskID != "" {
				state.TaskID = node.TaskID
			}
			recordRejectedHistory(node)
			if deliv := strings.TrimSpace(contextdata.RedactText(node.Deliverable)); deliv != "" {
				state.AcceptanceCriteria = appendUniqueExecString(state.AcceptanceCriteria, truncateExecRunes(deliv, maxObjectiveRunes))
			}

			assign, hasAssign := assignByNode[node.ID]
			nodeState := node.State
			if hasAssign && assign.State != "" {
				nodeState = assign.State
			}

			// Authoritative task attempt count (NEVER incremented by transport retries).
			nodeAttempt := int(node.Attempt)
			if hasAssign && int(assign.Attempt) > nodeAttempt && !isPureTransportRetry(assign) {
				nodeAttempt = int(assign.Attempt)
			}
			if nodeAttempt > maxAttempt {
				maxAttempt = nodeAttempt
			}

			if node.ID != "" {
				state.EvidenceRefs = appendUniqueExecString(state.EvidenceRefs, "node:"+node.ID)
			}
			if node.ChildID != "" {
				state.EvidenceRefs = appendUniqueExecString(state.EvidenceRefs, "child:"+node.ChildID)
			}
			if hasAssign && assign.Evidence.Available && assign.Evidence.Checkpoint > 0 {
				state.EvidenceRefs = appendUniqueExecString(state.EvidenceRefs, fmt.Sprintf("checkpoint:%d", assign.Evidence.Checkpoint))
			}

			switch nodeState {
			case "accepted":
				outcome := fmt.Sprintf("%s: %s", node.ID, truncateExecRunes(contextdata.RedactText(node.Deliverable), 140))
				if ev := strings.TrimSpace(contextdata.RedactText(node.Evidence)); ev != "" {
					outcome += " (" + truncateExecRunes(ev, 120) + ")"
				}
				state.AcceptedOutcomes = appendUniqueExecString(state.AcceptedOutcomes, outcome)
				state.ConfirmedDecisions = appendUniqueExecString(state.ConfirmedDecisions, outcome)

			case "rejected":
				allAccepted = false
				hasBlocked = true
				summary := formatRejectedAttempt(node)
				appendRejectedSummary(summary, rejectedSummaryIdentity{
					key:         makeRejectedEntryKey(node.ID, int(node.Attempt), truncateExecRunes(contextdata.RedactText(node.Objective), maxObjectiveRunes), truncateExecRunes(contextdata.RedactText(node.Rejected), maxObjectiveRunes)),
					hasIdentity: node.ID != "",
				})
				failures = appendUniqueExecString(failures, summary)

			case "review":
				allAccepted = false
				hasReviewPending = true

			case "running", "queued", "pending":
				allAccepted = false
				hasRunning = true

			case "blocked", "blocked_approval", "interrupted", "canceled":
				allAccepted = false
				hasBlocked = true
				detail := fmt.Sprintf("node %s %s", node.ID, nodeState)
				if hasAssign && assign.Reason != "" {
					detail += " (" + assign.Reason + ")"
				}
				failures = appendUniqueExecString(failures, detail)

			default:
				allAccepted = false
			}

			// Check child outcome for uncertain effects (in_doubt / recovery_blocked).
			if ch, ok := childByID[node.ChildID]; ok {
				switch ch.Outcome.State {
				case "in_doubt":
					hasBlocked = true
					allAccepted = false
					failures = appendUniqueExecString(failures, fmt.Sprintf("uncertain effect (in_doubt) on child %s checkpoint %d", ch.ID, ch.Outcome.Checkpoint))
				case "recovery_blocked":
					hasBlocked = true
					allAccepted = false
					failures = appendUniqueExecString(failures, fmt.Sprintf("recovery blocked on child %s", ch.ID))
				}
			}
		}

		if rejectedForTask > 0 && maxAttempt == 0 {
			maxAttempt = rejectedForTask
		}
	} else if len(sup.Assignments) > 0 {
		// Supervision snapshot without full DelegationPlan (e.g. legacy children).
		for _, a := range sup.Assignments {
			if int(a.Attempt) > maxAttempt && !isPureTransportRetry(a) {
				maxAttempt = int(a.Attempt)
			}
			if a.RunID != "" {
				state.EvidenceRefs = appendUniqueExecString(state.EvidenceRefs, "child:"+a.RunID)
			}
			if a.Evidence.Available && a.Evidence.Checkpoint > 0 {
				state.EvidenceRefs = appendUniqueExecString(state.EvidenceRefs, fmt.Sprintf("checkpoint:%d", a.Evidence.Checkpoint))
			}
			switch a.State {
			case "review":
				hasReviewPending = true
			case "running", "queued", "pending":
				hasRunning = true
			case "rejected":
				hasBlocked = true
				rejText := fmt.Sprintf("assignment %s rejected (%s)", nonEmptyID(a.NodeID, a.RunID), a.Reason)
				appendRejectedSummary(rejText, rejectedSummaryIdentity{})
				failures = appendUniqueExecString(failures, rejText)
			case "blocked", "blocked_approval", "interrupted", "canceled":
				hasBlocked = true
				failures = appendUniqueExecString(failures, fmt.Sprintf("assignment %s %s (%s)", nonEmptyID(a.NodeID, a.RunID), a.State, a.Reason))
			}
			if a.Reason == "uncertain_effect" {
				hasBlocked = true
				failures = appendUniqueExecString(failures, fmt.Sprintf("uncertain effect on %s — reconcile before continuing", nonEmptyID(a.NodeID, a.RunID)))
			}
		}
	}

	priorObservedOrder := extractObservedRejectedOrder(prior, state.TaskID)
	var legacyObservedKeys map[rejectedEntryKey]struct{}
	if len(prior.ObservedRejectedHistory) == 0 && len(prior.History) >= maxTaskHistoryItems && matchesObservedTask(prior.TaskID, state.TaskID) && len(prior.RejectedAttempts) > 0 {
		legacyObservedKeys = resolveUniqueLegacyObservedKeys(prior.RejectedAttempts, legacyEntrySummaries)
	}
	state.History = appendRejectedTaskHistory(state.History, rejectedTaskHistory, priorObservedOrder, legacyObservedKeys)
	activeObservedOrder := buildFinalRejectedHistoryOrder(priorObservedOrder, rejectedTaskHistory, state.History, state.TaskID)
	state.ObservedRejectedHistory = mergeInactiveObservedRejectedHistory(prior.ObservedRejectedHistory, state.TaskID, activeObservedOrder)
	state.RejectedAttempts = orderRejectedAttemptSummaries(state.RejectedAttempts, rejectedSummaryIdentities, activeObservedOrder)
	if rejectedForTask > 0 && len(state.RejectedAttempts) > 0 && len(failures) == 0 && !allAccepted {
		latestRej := state.RejectedAttempts[len(state.RejectedAttempts)-1]
		failures = appendUniqueExecString(failures, "prior attempt rejected: "+latestRej)
	}
	state.Attempt = maxAttempt

	// 4. Derive authoritative status and next step distinguishing execution,
	// review, blocked/uncertain, and accepted states.
	switch {
	case hasBlocked:
		state.Status = "blocked"
	case hasReviewPending:
		state.Status = "review"
	case allAccepted && (activeTask == nil || activeTask.Status == taskmanager.StatusCompleted):
		state.Status = "accepted"
	case hasRunning:
		state.Status = "in_progress"
	case state.Status == "" && sup.Plan != nil && sup.Plan.State != "":
		state.Status = sup.Plan.State
	}

	if sup.Plan != nil && sup.Plan.NextAction != "" {
		state.NextStep = sup.Plan.NextAction
	} else if hasReviewPending {
		state.NextStep = "inspect_evidence_and_review"
	} else if hasBlocked {
		state.NextStep = "review_or_replan"
	}

	if len(failures) > 0 {
		joined := strings.Join(failures, "; ")
		state.FailureOrUncertainty = joined
		state.Uncertainty = joined
	}

	if state.Objective == "" {
		state.Objective = fallbackObjective
	}
}

func isPureTransportRetry(a SupervisionAssignment) bool {
	// A scheduled retry backoff with attempt == 1 reflects transport/process retry
	// of the same attempt, not a new task attempt.
	return a.Reason == "retry_scheduled" && a.Attempt <= 1
}

func selectActiveWorkTask(tasks []taskmanager.Task) *taskmanager.Task {
	for i := range tasks {
		if tasks[i].Status == taskmanager.StatusInProgress {
			return &tasks[i]
		}
	}
	for i := range tasks {
		if tasks[i].Status == taskmanager.StatusPending {
			return &tasks[i]
		}
	}
	if len(tasks) > 0 {
		return &tasks[len(tasks)-1]
	}
	return nil
}

func formatWorkTaskObjective(task taskmanager.Task) string {
	name := strings.TrimSpace(contextdata.RedactText(task.Name))
	desc := strings.TrimSpace(contextdata.RedactText(task.Description))
	if name == "" {
		return truncateExecRunes(desc, maxObjectiveRunes)
	}
	// Replace generic bootstrap task title with the concrete description when available.
	if strings.EqualFold(name, "Complete the requested coding task") && desc != "" {
		return truncateExecRunes(desc, maxObjectiveRunes)
	}
	return truncateExecRunes(name, maxObjectiveRunes)
}

func formatRejectedAttempt(node DelegationNode) string {
	label := nonEmptyID(node.ID, node.ChildID)
	if label == "" {
		label = "attempt"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s", label)
	if node.Attempt > 0 {
		fmt.Fprintf(&b, " (attempt %d)", node.Attempt)
	}
	if reason := strings.TrimSpace(contextdata.RedactText(node.Rejected)); reason != "" {
		fmt.Fprintf(&b, ": %s", truncateExecRunes(reason, 160))
	} else {
		b.WriteString(": rejected in review")
	}
	if node.SupersededBy != "" {
		fmt.Fprintf(&b, " [archived; superseded by %s]", node.SupersededBy)
	}
	return b.String()
}

func findLatestHumanObjective(messages []ai.Message, classCtx summarizer.ClassificationContext) (int, string) {
	for i := len(messages) - 1; i >= 0; i-- {
		origin := summarizer.ClassifyMessage(i, messages[i], classCtx)
		if !summarizer.IsActiveRequestOrigin(origin) {
			continue
		}
		text := firstMeaningfulMessageText(messages[i])
		if text != "" {
			return i, truncateExecRunes(text, maxObjectiveRunes)
		}
	}
	return -1, ""
}

func firstMeaningfulMessageText(msg ai.Message) string {
	var parts []string
	for _, block := range msg.Content {
		if block.Type != ai.ContentText {
			continue
		}
		if contextdata.ImageReferencePath(block) != "" {
			continue
		}
		clean := strings.TrimSpace(contextdata.RedactText(block.Text))
		if clean != "" {
			parts = append(parts, clean)
		}
	}
	joined := strings.Join(parts, " ")
	return strings.Join(strings.Fields(joined), " ")
}

func isGoalSwitch(prior, current summarizer.TaskState, latestHuman string) bool {
	if strings.TrimSpace(prior.Objective) == "" || strings.TrimSpace(current.Objective) == "" {
		return false
	}
	// Formal TaskID switch.
	if prior.TaskID != "" && current.TaskID != "" && prior.TaskID != current.TaskID {
		return true
	}

	priorNorm := normalizeGoalText(prior.Objective)
	currNorm := normalizeGoalText(current.Objective)
	if priorNorm == currNorm {
		return false
	}

	// Explicit goal-switch phrasing in the latest human message.
	lowerHuman := strings.ToLower(latestHuman)
	switchCues := []string{
		"esqueça isso", "esqueca isso", "mude de assunto", "novo objetivo", "nova tarefa",
		"agora vamos", "deixe isso de lado", "pare com isso", "troque de tarefa",
		"forget that", "forget about that", "switch to", "new goal", "new task",
		"different task", "instead let's", "instead, let's", "drop that and", "move on to",
	}
	for _, cue := range switchCues {
		if strings.Contains(lowerHuman, cue) {
			return true
		}
	}

	// Distinct objective keywords with near-zero overlap indicates a goal switch.
	priorTerms := significantGoalTerms(priorNorm)
	currTerms := significantGoalTerms(currNorm)
	if len(priorTerms) == 0 || len(currTerms) == 0 {
		return false
	}
	overlap := 0
	for t := range currTerms {
		if _, ok := priorTerms[t]; ok {
			overlap++
		}
	}
	return overlap == 0
}

func normalizeGoalText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
}

func significantGoalTerms(lower string) map[string]struct{} {
	stop := map[string]struct{}{
		"the": {}, "and": {}, "for": {}, "with": {}, "this": {}, "that": {}, "from": {},
		"now": {}, "let": {}, "lets": {}, "please": {}, "can": {}, "you": {}, "fix": {},
		"update": {}, "check": {}, "para": {}, "com": {}, "isso": {}, "agora": {},
		"por": {}, "favor": {}, "uma": {}, "nos": {}, "das": {}, "dos": {},
	}
	out := make(map[string]struct{})
	for _, tok := range summarizer.ExtractSearchTerms(lower) {
		if len(tok) < 3 {
			continue
		}
		if _, skip := stop[tok]; skip {
			continue
		}
		out[tok] = struct{}{}
	}
	return out
}

func closedStatusForPrior(prior summarizer.TaskState) string {
	if prior.Status != "" {
		return prior.Status
	}
	return "closed"
}

func appendClosedTaskHistory(history []summarizer.TaskHistoryEntry, entry summarizer.TaskHistoryEntry) []summarizer.TaskHistoryEntry {
	if strings.TrimSpace(entry.Objective) == "" {
		return history
	}
	for i := range history {
		existing := &history[i]
		sameNodeAttempt := entry.NodeID != "" && existing.NodeID == entry.NodeID && existing.Attempt == entry.Attempt && existing.Status == entry.Status && (existing.TaskID == "" || entry.TaskID == "" || existing.TaskID == entry.TaskID)
		sameClosedObjective := entry.NodeID == "" && existing.NodeID == "" &&
			existing.TaskID == entry.TaskID &&
			normalizeGoalText(existing.Objective) == normalizeGoalText(entry.Objective) &&
			existing.Status == entry.Status &&
			existing.Attempt == entry.Attempt &&
			(entry.Status != "rejected" || strings.TrimSpace(existing.Reason) == strings.TrimSpace(entry.Reason))
		if sameNodeAttempt || sameClosedObjective {
			if strings.TrimSpace(existing.Reason) == "" && strings.TrimSpace(entry.Reason) != "" {
				existing.Reason = entry.Reason
			}
			return history
		}
	}
	history = append(history, entry)
	if len(history) > maxTaskHistoryItems {
		history = history[len(history)-maxTaskHistoryItems:]
	}
	return history
}

func appendRejectedTaskHistory(history, incoming []summarizer.TaskHistoryEntry, priorRejected []observedRejectedRecord, legacyObservedKeys map[rejectedEntryKey]struct{}) []summarizer.TaskHistoryEntry {
	type taskAttempt struct {
		taskID  string
		attempt int
	}
	unique := make([]summarizer.TaskHistoryEntry, 0, len(incoming))
	uniqueByIdentity := make(map[rejectedEntryKey]int)
	for _, entry := range incoming {
		if entry.NodeID == "" && strings.TrimSpace(entry.Objective) == "" && strings.TrimSpace(entry.Reason) == "" {
			unique = append(unique, entry)
			continue
		}
		identity := makeRejectedEntryKey(entry.NodeID, entry.Attempt, entry.Objective, entry.Reason)
		if index, ok := uniqueByIdentity[identity]; ok {
			if strings.TrimSpace(unique[index].Reason) == "" && strings.TrimSpace(entry.Reason) != "" {
				unique[index].Reason = entry.Reason
			}
			continue
		}
		uniqueByIdentity[identity] = len(unique)
		unique = append(unique, entry)
	}

	pending := make([]summarizer.TaskHistoryEntry, 0, len(unique))
	uniqueToPending := make([]int, len(unique))
	for i := range uniqueToPending {
		uniqueToPending[i] = -1
	}
	for uniqueIndex, entry := range unique {
		matched := false
		entryKey := makeRejectedEntryKey(entry.NodeID, entry.Attempt, entry.Objective, entry.Reason)
		if entry.NodeID != "" || entryKey.objective != "" || entryKey.reason != "" {
			for i := range history {
				if history[i].Status != "rejected" || (history[i].TaskID != "" && entry.TaskID != "" && history[i].TaskID != entry.TaskID) {
					continue
				}
				if entry.NodeID != "" {
					if history[i].NodeID == entry.NodeID && history[i].Attempt == entry.Attempt {
						if strings.TrimSpace(history[i].Reason) == "" && strings.TrimSpace(entry.Reason) != "" {
							history[i].Reason = entry.Reason
						}
						matched = true
						break
					}
					continue
				}
				if history[i].NodeID == "" && makeRejectedEntryKey("", history[i].Attempt, history[i].Objective, history[i].Reason) == entryKey {
					matched = true
					break
				}
			}
		}
		if !matched {
			uniqueToPending[uniqueIndex] = len(pending)
			pending = append(pending, entry)
		}
	}

	legacyByTaskAttempt := make(map[taskAttempt][]int)
	for i := range history {
		entry := history[i]
		if entry.NodeID == "" && entry.Status == "rejected" {
			key := taskAttempt{taskID: entry.TaskID, attempt: entry.Attempt}
			legacyByTaskAttempt[key] = append(legacyByTaskAttempt[key], i)
		}
	}
	incomingByTaskAttempt := make(map[taskAttempt][]int)
	for i := range unique {
		entry := unique[i]
		if entry.NodeID != "" && entry.Status == "rejected" {
			key := taskAttempt{taskID: entry.TaskID, attempt: entry.Attempt}
			incomingByTaskAttempt[key] = append(incomingByTaskAttempt[key], i)
		}
	}
	legacyMatches := make(map[int]int)
	legacyMatchCounts := make(map[int]int)
	incomingMatchCounts := make(map[int]int)
	for key, legacyIndices := range legacyByTaskAttempt {
		incomingIndices := incomingByTaskAttempt[key]
		for _, legacyIndex := range legacyIndices {
			legacyReason := strings.TrimSpace(history[legacyIndex].Reason)
			for _, incomingIndex := range incomingIndices {
				incomingReason := strings.TrimSpace(unique[incomingIndex].Reason)
				if legacyReason != "" && incomingReason != "" && legacyReason != incomingReason {
					continue
				}
				legacyMatches[legacyIndex] = incomingIndex
				legacyMatchCounts[legacyIndex]++
				incomingMatchCounts[incomingIndex]++
			}
		}
	}
	matchedPending := make([]bool, len(pending))
	for legacyIndex, incomingIndex := range legacyMatches {
		pendingIndex := uniqueToPending[incomingIndex]
		if legacyMatchCounts[legacyIndex] != 1 || incomingMatchCounts[incomingIndex] != 1 || pendingIndex < 0 {
			continue
		}
		entry := unique[incomingIndex]
		history[legacyIndex].NodeID = entry.NodeID
		if strings.TrimSpace(history[legacyIndex].Reason) == "" && strings.TrimSpace(entry.Reason) != "" {
			history[legacyIndex].Reason = entry.Reason
		}
		matchedPending[pendingIndex] = true
	}
	priorRejectedSet := make(map[rejectedEntryKey]struct{}, len(priorRejected))
	for _, rec := range priorRejected {
		priorRejectedSet[rec.key()] = struct{}{}
	}
	historyAtCap := len(history) >= maxTaskHistoryItems
	for i, entry := range pending {
		if matchedPending[i] {
			continue
		}
		if historyAtCap {
			entryKey := makeRejectedEntryKey(entry.NodeID, entry.Attempt, entry.Objective, entry.Reason)
			if _, seen := priorRejectedSet[entryKey]; seen {
				continue
			}
			if _, seenLegacy := legacyObservedKeys[entryKey]; seenLegacy {
				continue
			}
		}
		history = appendClosedTaskHistory(history, entry)
	}
	return history
}

type rejectedEntryKey struct {
	nodeID    string
	attempt   int
	objective string
	reason    string
}

func makeRejectedEntryKey(nodeID string, attempt int, objective, reason string) rejectedEntryKey {
	if nodeID != "" {
		return rejectedEntryKey{nodeID: nodeID, attempt: attempt}
	}
	return rejectedEntryKey{
		attempt:   attempt,
		objective: normalizeGoalText(objective),
		reason:    strings.TrimSpace(reason),
	}
}

type rejectedSummaryIdentity struct {
	key         rejectedEntryKey
	hasIdentity bool
}

type observedRejectedRecord struct {
	taskID    string
	nodeID    string
	attempt   int
	objective string
	reason    string
}

func (r observedRejectedRecord) key() rejectedEntryKey {
	return makeRejectedEntryKey(r.nodeID, r.attempt, r.objective, r.reason)
}

func (r observedRejectedRecord) valid() bool {
	return r.nodeID != "" || normalizeGoalText(r.objective) != "" || strings.TrimSpace(r.reason) != ""
}

type legacyEntrySummary struct {
	full          string
	base          string
	hasSuperseded bool
}

func matchesSupersededSummarySuffix(summary, base string) bool {
	prefix := base + " [archived; superseded by "
	if !strings.HasPrefix(summary, prefix) || !strings.HasSuffix(summary, "]") {
		return false
	}
	inner := summary[len(prefix) : len(summary)-1]
	return inner != "" && !strings.ContainsRune(inner, ']')
}

func resolveUniqueLegacyObservedKeys(priorSummaries []string, entrySummaries map[rejectedEntryKey]legacyEntrySummary) map[rejectedEntryKey]struct{} {
	fullCounts := make(map[string]int, len(entrySummaries))
	byFull := make(map[string]rejectedEntryKey, len(entrySummaries))
	for key, meta := range entrySummaries {
		fullCounts[meta.full]++
		byFull[meta.full] = key
	}
	var resolved map[rejectedEntryKey]struct{}
	mark := func(key rejectedEntryKey) {
		if resolved == nil {
			resolved = make(map[rejectedEntryKey]struct{})
		}
		resolved[key] = struct{}{}
	}
	for _, summary := range priorSummaries {
		if fullCounts[summary] == 1 {
			mark(byFull[summary])
			continue
		}
		if fullCounts[summary] > 1 {
			continue
		}
		suffixCount := 0
		var suffixKey rejectedEntryKey
		bareCount := 0
		var bareKey rejectedEntryKey
		for key, meta := range entrySummaries {
			if !meta.hasSuperseded {
				continue
			}
			if matchesSupersededSummarySuffix(summary, meta.base) {
				suffixCount++
				suffixKey = key
			} else if summary == meta.base {
				bareCount++
				bareKey = key
			}
		}
		if suffixCount == 1 {
			mark(suffixKey)
		} else if suffixCount == 0 && bareCount == 1 {
			mark(bareKey)
		}
	}
	return resolved
}

func matchesObservedTask(entryTaskID, activeTaskID string) bool {
	return activeTaskID == "" || entryTaskID == "" || entryTaskID == activeTaskID
}

func extractObservedRejectedOrder(prior summarizer.TaskState, taskID string) []observedRejectedRecord {
	seen := make(map[rejectedEntryKey]struct{})
	var order []observedRejectedRecord
	add := func(rec observedRejectedRecord) {
		if !rec.valid() || !matchesObservedTask(rec.taskID, taskID) {
			return
		}
		key := rec.key()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		order = append(order, rec)
	}
	for _, rec := range prior.ObservedRejectedHistory {
		add(observedRejectedRecord{
			taskID:    rec.TaskID,
			nodeID:    rec.NodeID,
			attempt:   rec.Attempt,
			objective: rec.Objective,
			reason:    rec.Reason,
		})
	}
	for _, entry := range prior.History {
		if entry.Status == "rejected" {
			add(observedRejectedRecord{
				taskID:    entry.TaskID,
				nodeID:    entry.NodeID,
				attempt:   entry.Attempt,
				objective: entry.Objective,
				reason:    entry.Reason,
			})
		}
	}
	return order
}

func buildFinalRejectedHistoryOrder(priorOrder []observedRejectedRecord, incoming, history []summarizer.TaskHistoryEntry, taskID string) []observedRejectedRecord {
	inHistory := make(map[rejectedEntryKey]struct{}, len(history))
	for _, entry := range history {
		if entry.Status == "rejected" && matchesObservedTask(entry.TaskID, taskID) {
			rec := observedRejectedRecord{
				taskID:    entry.TaskID,
				nodeID:    entry.NodeID,
				attempt:   entry.Attempt,
				objective: entry.Objective,
				reason:    entry.Reason,
			}
			if rec.valid() {
				inHistory[rec.key()] = struct{}{}
			}
		}
	}
	seen := make(map[rejectedEntryKey]struct{}, len(priorOrder)+len(incoming)+len(history))
	var order []observedRejectedRecord
	add := func(rec observedRejectedRecord) {
		if !rec.valid() || !matchesObservedTask(rec.taskID, taskID) {
			return
		}
		key := rec.key()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		order = append(order, rec)
	}
	for _, rec := range priorOrder {
		if _, ok := inHistory[rec.key()]; !ok {
			add(rec)
		}
	}
	for _, entry := range incoming {
		if entry.Status == "rejected" {
			rec := observedRejectedRecord{
				taskID:    entry.TaskID,
				nodeID:    entry.NodeID,
				attempt:   entry.Attempt,
				objective: entry.Objective,
				reason:    entry.Reason,
			}
			if rec.valid() {
				if _, ok := inHistory[rec.key()]; !ok {
					add(rec)
				}
			}
		}
	}
	for _, entry := range history {
		if entry.Status == "rejected" {
			add(observedRejectedRecord{
				taskID:    entry.TaskID,
				nodeID:    entry.NodeID,
				attempt:   entry.Attempt,
				objective: entry.Objective,
				reason:    entry.Reason,
			})
		}
	}
	return order
}

func mergeInactiveObservedRejectedHistory(prior []summarizer.RejectedAttemptIdentity, activeTaskID string, activeOrder []observedRejectedRecord) []summarizer.RejectedAttemptIdentity {
	var out []summarizer.RejectedAttemptIdentity
	if activeTaskID != "" {
		for _, rec := range prior {
			if rec.TaskID != "" && rec.TaskID != activeTaskID {
				out = append(out, rec)
			}
		}
	}
	for _, rec := range activeOrder {
		outRec := summarizer.RejectedAttemptIdentity{
			TaskID:  rec.taskID,
			NodeID:  rec.nodeID,
			Attempt: rec.attempt,
		}
		if rec.nodeID == "" {
			outRec.Objective = rec.objective
			outRec.Reason = rec.reason
		}
		out = append(out, outRec)
	}
	return out
}

func orderRejectedAttemptSummaries(summaries []string, identities []rejectedSummaryIdentity, order []observedRejectedRecord) []string {
	if len(summaries) <= 1 || len(order) == 0 || len(identities) != len(summaries) {
		return summaries
	}
	ranks := make(map[rejectedEntryKey]int, len(order))
	for i, rec := range order {
		ranks[rec.key()] = i
	}
	type indexedSummary struct {
		summary string
		ordered bool
		rank    int
	}
	items := make([]indexedSummary, len(summaries))
	for i, summary := range summaries {
		item := indexedSummary{summary: summary}
		id := identities[i]
		if id.hasIdentity {
			if rank, ok := ranks[id.key]; ok {
				item.ordered = true
				item.rank = rank
			}
		}
		items[i] = item
	}
	ordered := make([]string, 0, len(summaries))
	for i := range order {
		for _, item := range items {
			if item.ordered && item.rank == i {
				ordered = append(ordered, item.summary)
			}
		}
	}
	for _, item := range items {
		if !item.ordered {
			ordered = append(ordered, item.summary)
		}
	}
	return ordered
}

func extractObservableMessageSignals(messages []ai.Message, startIdx int, classCtx summarizer.ClassificationContext) (actions []string, failure string, evidenceRefs []string) {
	if startIdx < 0 {
		startIdx = 0
	}
	for i := startIdx; i < len(messages); i++ {
		msg := messages[i]
		origin := summarizer.ClassifyMessage(i, msg, classCtx)
		if !summarizer.IsEligibleOrigin(origin) {
			continue
		}
		if res := msg.ToolResult; res != nil {
			action := fmt.Sprintf("tool %s", res.ToolName)
			if res.IsError {
				action += " (error)"
			}
			actions = append(actions, action)
			if res.ToolCallID != "" {
				evidenceRefs = appendUniqueExecString(evidenceRefs, "op:"+res.ToolCallID)
			}

			// Extract text from tool result to detect unresolved failure or uncertainty,
			// while NEVER misclassifying transient transport retries as task attempts.
			text := extractToolResultText(res)
			if res.IsError && text != "" && !transportRetryPattern.MatchString(text) {
				failure = fmt.Sprintf("%s failed: %s", res.ToolName, truncateExecRunes(text, 180))
			} else if strings.Contains(strings.ToLower(text), "in_doubt") || strings.Contains(strings.ToLower(text), "uncertain") {
				failure = fmt.Sprintf("uncertain tool outcome (%s): %s", res.ToolName, truncateExecRunes(text, 180))
			}
			continue
		}
		if msg.Role == ai.RoleAssistant {
			text := firstMeaningfulMessageText(msg)
			lower := strings.ToLower(text)
			if strings.Contains(lower, "in_doubt") ||
				strings.Contains(lower, "uncertain whether") ||
				strings.Contains(lower, "could not verify") ||
				strings.Contains(lower, "não foi possível confirmar") ||
				strings.Contains(lower, "nao foi possivel confirmar") ||
				strings.Contains(lower, "resultado incerto") {
				failure = truncateExecRunes(text, 200)
			}
		}
	}
	if len(actions) > maxRecentTaskActions {
		actions = actions[len(actions)-maxRecentTaskActions:]
	}
	return actions, failure, evidenceRefs
}

func extractToolResultText(res *ai.ToolResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, b := range res.Content {
		if b.Type == ai.ContentText && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, strings.TrimSpace(contextdata.RedactText(b.Text)))
		}
	}
	return strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
}

// OrganizeInput configures a complete Backstage Context Mode revision pass.
type OrganizeInput struct {
	Scope             summarizer.ContextScope
	HeadRun           string
	Messages          []ai.Message
	Classification    summarizer.ClassificationContext
	Counter           summarizer.Counter
	Policy            summarizer.BudgetPolicy
	ContextTokens     int64
	InputLimit        int64
	FixedOverhead     int64
	ProjectedOverhead int64
	MinimumOverhead   int64
	Completed         bool
	AllowEmergency    bool

	PriorManifest     *summarizer.Manifest
	PriorIndexEntries []summarizer.IndexEntry
	Work              WorkSnapshot
	Supervision       SupervisionProjection
	Notes             *summarizer.NoteLedger

	// Optional summarizer inference configuration (only invoked when new prefix
	// delta or unconsumed notes require consolidation).
	Summarizer        compaction.Summarizer
	StreamRequest     providers.StreamRequest
	SummaryInputLimit int64
	MaxSummaryOutput  int64
	MaxSummaryRunes   int
	ForceSummary      bool
	EnforceNetGain    bool
	OnSummaryAttempt  func(summarizer.ConsolidationAttempt)

	Now time.Time
}

// OrganizeResult contains all immutable artifacts produced by
// OrganizeContextRevision ready for atomic ContextArchive.PublishRevision.
type OrganizeResult struct {
	Selection         summarizer.TailSelection
	Manifest          summarizer.Manifest
	NewSegments       []summarizer.Segment
	Payloads          map[string]string
	NewIndexPages     []summarizer.IndexPage
	AllIndexEntries   []summarizer.IndexEntry
	LinkedSegmentRefs []string // Existing segment IDs referenced by session_context_read outputs instead of recursively re-indexed.
	SummaryResult     *summarizer.ConsolidationResult
	NotesConsumedUpTo uint64
	DerivedMarkdown   string
	Changed           bool
}

// OrganizeContextRevision is the composable Backstage revision organizer.
// It computes the dynamic protected tail cut (max(20k, 10% window) by default),
// builds immutable segments for the newly eligible prefix (linking
// session_context_read outputs to their original segment IDs without
// recursively re-indexing copies), extracts verifiable human rules, derives
// TaskState from Work and Supervision, consolidates unconsumed notes by
// revision, runs incremental ConsolidateContextMode when justified, builds new
// immutable IndexPages, and assembles a validated candidate Manifest.
//
// If summary inference fails or truncates, OrganizeContextRevision returns the
// error with an empty Manifest so no partial revision can ever be published.
func OrganizeContextRevision(ctx context.Context, input OrganizeInput) (OrganizeResult, error) {
	var result OrganizeResult
	if err := input.Scope.Validate(); err != nil {
		return result, err
	}
	now := input.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	policy := input.Policy
	counter := input.Counter
	if counter == nil {
		counter = summarizer.NewLocalCounter(input.StreamRequest.Model.ID, policy)
	}

	sel, err := summarizer.SelectTail(summarizer.TailSelectionInput{
		Messages:           input.Messages,
		Classification:     input.Classification,
		Counter:            counter,
		Policy:             policy,
		ContextTokens:      input.ContextTokens,
		InputLimit:         input.InputLimit,
		FixedOverhead:      input.FixedOverhead,
		ProjectedOverhead:  input.ProjectedOverhead,
		MinimumOverhead:    input.MinimumOverhead,
		Completed:          input.Completed,
		AllowEmergencyMove: input.AllowEmergency,
	})
	if err != nil {
		return result, err
	}
	result.Selection = sel

	groups, err := summarizer.GroupMessages(input.Messages, input.Classification, counter)
	if err != nil {
		return result, err
	}

	// Determine compatible prior revision state.
	var (
		priorPrefixCount   int
		priorVersion       uint64
		priorBase          string
		priorSegmentIDs    []string
		priorPageIDs       []string
		priorRules         []summarizer.RuleEntry
		priorTask          summarizer.TaskState
		priorSummary       summarizer.SummaryLayer
		priorNotesConsumed uint64
	)
	if input.PriorManifest != nil {
		pm := input.PriorManifest
		priorVersion = pm.Version
		priorBase = pm.ContentDigest()
		priorRules = pm.Rules
		priorTask = pm.Task
		priorNotesConsumed = pm.NotesConsumed

		compatiblePrefix := pm.Boundary.PrefixCount <= sel.PrefixCount &&
			(pm.Boundary.PrefixCount == 0 ||
				pm.Boundary.PrefixDigest == "" ||
				pm.Boundary.PrefixDigest == summarizer.PrefixDigest(input.Messages, pm.Boundary.PrefixCount))
		if compatiblePrefix {
			priorPrefixCount = pm.Boundary.PrefixCount
			priorSegmentIDs = slices.Clone(pm.SegmentIDs)
			priorPageIDs = slices.Clone(pm.IndexPageIDs)
			priorSummary = pm.Summary
		}
	}

	nextRevision := int64(priorVersion) + 1
	scopeKey := input.Scope.ScopeKey()

	allowedSegIDs := make(map[string]bool, len(priorSegmentIDs)+len(groups))
	for _, id := range priorSegmentIDs {
		allowedSegIDs[id] = true
	}

	// Build immutable segments for the newly eligible settled prefix [priorPrefixCount, sel.PrefixCount).
	payloads := make(map[string]string)
	var (
		newSegments       []summarizer.Segment
		newIndexEntries   []summarizer.IndexEntry
		linkedSegmentRefs []string
		deltaMessages     []ai.Message
		deltaStartOrdinal = -1
		deltaRawTokens    int64
	)
	allSegmentIDs := slices.Clone(priorSegmentIDs)

	for _, g := range groups {
		if !g.Eligible || !g.Settled {
			continue
		}
		if g.End <= priorPrefixCount || g.Start >= sel.PrefixCount {
			continue
		}
		if g.Start < priorPrefixCount || g.End > sel.PrefixCount {
			continue
		}

		groupMsgs := input.Messages[g.Start:g.End]
		if deltaStartOrdinal < 0 {
			deltaStartOrdinal = g.Start
		}
		deltaRawTokens += g.Tokens

		// Stage 05 coordination: recognize session_context_read outputs and link
		// original segment IDs without recursively re-indexing copied archive text.
		pureContextRead, referencedSegs := inspectContextReadGroup(groupMsgs, allowedSegIDs)
		for _, ref := range referencedSegs {
			linkedSegmentRefs = appendUniqueExecString(linkedSegmentRefs, ref)
		}
		if pureContextRead {
			// Do not create a duplicate segment or re-index the copied payload.
			// Pass only compact reference stubs into deltaMessages if summary runs.
			deltaMessages = append(deltaMessages, summarizer.SanitizeDeltaMessagesForSummary(groupMsgs, SessionContextReadToolName, func(m ai.Message) []string {
				refs, _ := extractAuthorizedSegmentRefsFromMessage(m, allowedSegIDs)
				return refs
			})...)
			continue
		}

		// For mixed groups containing both session_context_read and other tools,
		// replace only the session_context_read payload with compact refs before archiving.
		archiveMsgs := groupMsgs
		if len(referencedSegs) > 0 {
			archiveMsgs = summarizer.SanitizeDeltaMessagesForSummary(groupMsgs, SessionContextReadToolName, func(m ai.Message) []string {
				refs, _ := extractAuthorizedSegmentRefsFromMessage(m, allowedSegIDs)
				return refs
			})
		}

		seg, text, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
			Scope:        input.Scope,
			Source:       summarizer.SourceRef{Kind: summarizer.SourceSegmentStore, RunID: input.HeadRun, StartOrdinal: g.Start, EndOrdinal: g.End},
			Messages:     archiveMsgs,
			StartOrdinal: g.Start,
			EndOrdinal:   g.End,
			Counter:      counter,
			CreatedAt:    now,
		})
		if err != nil {
			return result, err
		}
		if !allowedSegIDs[seg.ID] {
			allowedSegIDs[seg.ID] = true
			allSegmentIDs = append(allSegmentIDs, seg.ID)
			newSegments = append(newSegments, seg)
			payloads[seg.ID] = text
			newIndexEntries = append(newIndexEntries, summarizer.IndexEntryFromSegment(seg))
		}
		deltaMessages = append(deltaMessages, archiveMsgs...)
	}

	// Extract verifiable human rules and link archived segment IDs (including
	// segments archived in prior revisions).
	rules := summarizer.ExtractRules(input.Messages, input.Classification, priorRules, nextRevision)
	allKnownSegments := make([]summarizer.Segment, 0, len(input.PriorIndexEntries)+len(newSegments))
	for _, entry := range input.PriorIndexEntries {
		allKnownSegments = append(allKnownSegments, summarizer.Segment{
			ID:           entry.SegmentID,
			StartOrdinal: entry.StartOrdinal,
			EndOrdinal:   entry.EndOrdinal,
		})
	}
	allKnownSegments = append(allKnownSegments, newSegments...)
	rules = summarizer.AttachRuleSegmentIDs(rules, allKnownSegments)

	// Derive authoritative TaskState from Work & Supervision.
	task := DeriveTaskState(input.Work, input.Supervision, input.Messages, input.Classification, priorTask, nextRevision)
	for _, ref := range linkedSegmentRefs {
		task.EvidenceRefs = appendUniqueExecString(task.EvidenceRefs, ref)
	}
	task.EvidenceRefs = filterValidTaskRefs(task.EvidenceRefs, allowedSegIDs)

	// Collect unconsumed notes by revision (never re-concatenating consumed notes).
	var (
		unconsumedNotes []summarizer.NoteRecord
		maxNoteRev      uint64
	)
	if input.Notes != nil {
		unconsumedNotes = input.Notes.UnconsumedAfter(priorNotesConsumed)
		for _, n := range unconsumedNotes {
			if n.Revision > maxNoteRev {
				maxNoteRev = n.Revision
			}
		}
	}

	// Incremental Layer 4 summary consolidation when justified.
	summary := priorSummary
	notesConsumed := priorNotesConsumed
	needsSummary := input.Summarizer != nil &&
		(len(deltaMessages) > 0 || (len(unconsumedNotes) > 0 && (sel.PrefixCount > 0 || input.ForceSummary))) &&
		(sel.PrefixCount > priorPrefixCount || input.ForceSummary)

	if needsSummary {
		beforeTokens := deltaRawTokens
		if priorText := priorSummary.Content(); priorText != "" {
			beforeTokens += counter.CountText(priorText)
		}
		for _, n := range unconsumedNotes {
			beforeTokens += counter.CountText(summarizer.FormatNoteLine(n))
		}
		if deltaStartOrdinal < 0 {
			deltaStartOrdinal = priorPrefixCount
		}

		sumRes, sumErr := summarizer.ConsolidateContextMode(ctx, input.Summarizer, input.StreamRequest, summarizer.ConsolidationInput{
			InputLimit:        input.SummaryInputLimit,
			MaxOutputTokens:   input.MaxSummaryOutput,
			MaxOutputRunes:    input.MaxSummaryRunes,
			Prior:             priorSummary,
			DeltaMessages:     deltaMessages,
			DeltaSegments:     newSegments,
			DeltaStartOrdinal: deltaStartOrdinal,
			Classification:    input.Classification,
			UnconsumedNotes:   unconsumedNotes,
			AllowedSegmentIDs: allowedSegIDs,
			Counter:           counter,
			BeforeTokens:      beforeTokens,
			EnforceNetGain:    input.EnforceNetGain,
			OnAttempt:         input.OnSummaryAttempt,
			Now:               now,
		})
		result.SummaryResult = &sumRes
		if sumErr != nil {
			// NEVER return a publishable Manifest on inference failure/truncation.
			result.Manifest = summarizer.Manifest{}
			return result, sumErr
		}
		summary = sumRes.Summary
		summary.CoverageCount = sel.PrefixCount
		summary.CoverageDigest = sel.PrefixDigest
		summary.UpdatedRevision = nextRevision
		summary.UpdatedAt = now
		if maxNoteRev > notesConsumed {
			notesConsumed = maxNoteRev
		}
	}

	// Build immutable IndexPage for newly archived entries.
	var newIndexPages []summarizer.IndexPage
	allPageIDs := slices.Clone(priorPageIDs)
	allIndexEntries := make([]summarizer.IndexEntry, 0, len(input.PriorIndexEntries)+len(newIndexEntries))
	for _, entry := range input.PriorIndexEntries {
		if allowedSegIDs[entry.SegmentID] {
			allIndexEntries = append(allIndexEntries, entry)
		}
	}
	if len(newIndexEntries) > 0 {
		pageNum := len(allPageIDs) + 1
		page := summarizer.BuildIndexPage(scopeKey, pageNum, uint64(nextRevision), newIndexEntries, now)
		newIndexPages = append(newIndexPages, page)
		allPageIDs = append(allPageIDs, page.ID)
		allIndexEntries = append(allIndexEntries, newIndexEntries...)
	}

	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         input.Scope,
		Base:          priorBase,
		HeadRun:       input.HeadRun,
		Boundary: summarizer.ManifestBoundary{
			PrefixCount:        sel.PrefixCount,
			TailStart:          sel.TailStart,
			PrefixDigest:       sel.PrefixDigest,
			TailDigest:         sel.TailDigest,
			PinnedRequestIndex: sel.PinnedRequestIndex,
		},
		Counter:       counter.Spec(),
		Rules:         rules,
		Task:          task,
		Summary:       summary,
		SegmentIDs:    allSegmentIDs,
		IndexPageIDs:  allPageIDs,
		NotesConsumed: notesConsumed,
		Version:       priorVersion,
		PublishedAt:   now,
	}
	if err := manifest.Validate(); err != nil {
		return result, err
	}

	var remainingActiveNotes []summarizer.NoteRecord
	if input.Notes != nil {
		notesCopy := input.Notes.Clone()
		if notesConsumed > 0 {
			notesCopy.MarkConsumed(notesConsumed)
		}
		remainingActiveNotes = notesCopy.ActiveNotes(0, 0, counter)
	}

	changed := input.PriorManifest == nil ||
		len(newSegments) > 0 ||
		len(newIndexPages) > 0 ||
		result.SummaryResult != nil ||
		manifest.ContentDigest() != priorBase

	result.Manifest = manifest
	result.NewSegments = newSegments
	result.Payloads = payloads
	result.NewIndexPages = newIndexPages
	result.AllIndexEntries = allIndexEntries
	result.LinkedSegmentRefs = linkedSegmentRefs
	result.NotesConsumedUpTo = notesConsumed
	result.DerivedMarkdown = summarizer.RenderDerivedMarkdown(manifest, remainingActiveNotes)
	result.Changed = changed
	return result, nil
}

// inspectContextReadGroup checks whether a HistoryGroup is a pure
// session_context_read exchange (assistant calling only session_context_read +
// corresponding tool results) and extracts all authorized original segment IDs
// referenced in the group.
func inspectContextReadGroup(groupMsgs []ai.Message, allowedSegIDs map[string]bool) (pureContextRead bool, refs []string) {
	if len(groupMsgs) == 0 {
		return false, nil
	}
	hasContextReadCall := false
	hasNoReindex := false
	hasOtherToolOrContent := false

	for _, msg := range groupMsgs {
		for _, call := range msg.ToolCalls {
			if call.Name == SessionContextReadToolName {
				hasContextReadCall = true
				for _, ref := range extractAuthorizedSegmentRefsFromBytes(call.Arguments, allowedSegIDs) {
					refs = appendUniqueExecString(refs, ref)
				}
			} else {
				hasOtherToolOrContent = true
			}
		}
		if res := msg.ToolResult; res != nil {
			if res.ToolName == SessionContextReadToolName {
				hasContextReadCall = true
				msgRefs, msgNoReindex := extractAuthorizedSegmentRefsFromMessage(msg, allowedSegIDs)
				if msgNoReindex {
					hasNoReindex = true
				}
				for _, ref := range msgRefs {
					refs = appendUniqueExecString(refs, ref)
				}
			} else {
				hasOtherToolOrContent = true
			}
			continue
		}
		if msg.Role != ai.RoleAssistant || len(msg.ToolCalls) == 0 {
			hasOtherToolOrContent = true
		}
	}

	return hasContextReadCall && !hasOtherToolOrContent && (hasNoReindex || len(refs) > 0), refs
}

func extractAuthorizedSegmentRefsFromMessage(msg ai.Message, allowedSegIDs map[string]bool) ([]string, bool) {
	var refs []string
	noReindex := hasNoReindexFlag(msg.Details)
	for _, ref := range extractAuthorizedSegmentRefsFromBytes(msg.Details, allowedSegIDs) {
		refs = appendUniqueExecString(refs, ref)
	}
	if msg.ToolResult != nil {
		if hasNoReindexFlag(msg.ToolResult.Details) || hasNoReindexFlag(msg.ToolResult.Metadata) {
			noReindex = true
		}
		for _, ref := range extractAuthorizedSegmentRefsFromBytes(msg.ToolResult.Details, allowedSegIDs) {
			refs = appendUniqueExecString(refs, ref)
		}
		for _, ref := range extractAuthorizedSegmentRefsFromBytes(msg.ToolResult.Metadata, allowedSegIDs) {
			refs = appendUniqueExecString(refs, ref)
		}
		for _, block := range msg.ToolResult.Content {
			if hasNoReindexFlag(block.Details) {
				noReindex = true
			}
			for _, ref := range extractAuthorizedSegmentRefsFromBytes([]byte(block.Text), allowedSegIDs) {
				refs = appendUniqueExecString(refs, ref)
			}
			for _, ref := range extractAuthorizedSegmentRefsFromBytes(block.Details, allowedSegIDs) {
				refs = appendUniqueExecString(refs, ref)
			}
		}
	}
	return refs, noReindex
}

func hasNoReindexFlag(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var parsed struct {
		OperaNoReindex bool `json:"opera_no_reindex"`
	}
	return json.Unmarshal(raw, &parsed) == nil && parsed.OperaNoReindex
}

func extractAuthorizedSegmentRefsFromBytes(raw []byte, allowedSegIDs map[string]bool) []string {
	if len(raw) == 0 {
		return nil
	}
	var refs []string
	// First check structured JSON tags (including Stage 05 ContextReadSourceSegmentsKey
	// "opera_source_segments" as well as standard segment ID fields).
	var meta struct {
		ID                  string   `json:"id"`
		SegmentID           string   `json:"segment_id"`
		SourceSegmentID     string   `json:"source_segment_id"`
		SegmentIDs          []string `json:"segment_ids"`
		SourceSegments      []string `json:"source_segments"`
		OperaSourceSegments []string `json:"opera_source_segments"`
	}
	if json.Unmarshal(raw, &meta) == nil {
		candidates := append([]string{meta.ID, meta.SegmentID, meta.SourceSegmentID}, meta.SegmentIDs...)
		candidates = append(candidates, meta.SourceSegments...)
		candidates = append(candidates, meta.OperaSourceSegments...)
		for _, c := range candidates {
			if allowedSegIDs[c] {
				refs = appendUniqueExecString(refs, c)
			}
		}
	}
	// Also scan text for seg_... references authorized in allowedSegIDs.
	for _, match := range execSegmentRefPattern.FindAllString(string(raw), -1) {
		if allowedSegIDs[match] {
			refs = appendUniqueExecString(refs, match)
		}
	}
	return refs
}

func filterValidTaskRefs(refs []string, allowedSegIDs map[string]bool) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if strings.HasPrefix(ref, "seg_") && !allowedSegIDs[ref] {
			continue
		}
		out = appendUniqueExecString(out, ref)
	}
	return out
}

func nonEmptyID(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func appendUniqueExecString(slice []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" || slices.Contains(slice, val) {
		return slice
	}
	return append(slice, val)
}

func truncateExecRunes(s string, limit int) string {
	runes := []rune(strings.TrimSpace(s))
	if limit <= 0 || len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit-1]) + "…"
}
