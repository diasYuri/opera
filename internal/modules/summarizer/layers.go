package summarizer

import (
	"fmt"
	"regexp"
	"strings"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
)

var layerSegmentRefPattern = regexp.MustCompile(`seg_[0-9a-f]{12}|\bseg_[0-9a-zA-Z_-]+\b`)

const (
	// DefaultReadToolName is the Context Mode progressive archive retrieval tool.
	DefaultReadToolName = "session_context_read"

	defaultFullMaxIndexEntries    = 12
	defaultCompactMaxIndexEntries = 4
	defaultCompactSummaryRunes    = 1200
)

// ProjectionMode controls progressive budget shedding for Context Mode layers.
type ProjectionMode string

const (
	// ModeFull renders all active layers (3a Rules, 3b Task, 3c Index, 4 Summary).
	ModeFull ProjectionMode = "full"
	// ModeCompact sheds optional detail (history, extra index entries, verbose summary)
	// while keeping active rules, task objective/uncertainty, and compact recovery index.
	ModeCompact ProjectionMode = "compact"
	// ModeMinimal sheds Layer 4 summary and full index listing down to a minimal
	// archive-recovery handle while preserving active rules, uncertain state, and objective.
	ModeMinimal ProjectionMode = "minimal"
)

// ProjectionRenderInput supplies the published state and budget constraints for
// rendering Context Mode Layers 3a, 3b, 3c, and 4 into a single delimited
// historical-data message.
type ProjectionRenderInput struct {
	Manifest           Manifest
	IndexEntries       []IndexEntry
	QueryTerms         []string
	ActiveNotes        []NoteRecord
	Mode               ProjectionMode // Empty auto-selects Full -> Compact -> Minimal against MaxTokens.
	MaxTokens          int64          // Optional token budget when Mode is empty (<= 0 means ModeFull).
	MaxIndexEntries    int            // Optional cap on displayed index entries in ModeFull.
	ReadToolAuthorized bool           // Must be true before advertising session_context_read or archive IDs.
	ReadToolName       string         // Defaults to DefaultReadToolName.
	ScopeLabel         string         // Optional OriginEnvelope.Scope (e.g. "root_shared" or "child_private").
	Counter            Counter
}

// ProjectionStats reports measured size and layer presence of a rendered
// Context Mode projection message.
type ProjectionStats struct {
	Mode              ProjectionMode
	Tokens            int64
	HasRules          bool
	HasTask           bool
	HasIndex          bool
	HasSummary        bool
	ActiveRuleCount   int
	IndexEntriesShown int
	IndexEntriesTotal int
	IndexOmitted      int
	IsEmpty           bool
}

// RenderContextModeMessage renders logical layers 3a (Rules), 3b (Task),
// 3c (Index), and 4 (Context Summarized) in strict order inside a delimited
// <context_mode_state> historical-data block tagged with OriginContextMode.
//
// Invariants enforced:
//   - Tagged via OriginEnvelope{Origin: OriginContextMode, Version: 1, Revision: ...}
//     in ai.Message.Details (wire-invisible, never classified as human speech).
//   - Omits Layer 3c (Index) and Layer 4 (Context Summarized) whenever there is
//     no archived prefix (len(Manifest.SegmentIDs) == 0 && len(IndexEntries) == 0
//     && Manifest.Summary.Content() == ""), while still rendering Rules & Task.
//   - Never advertises session_context_read or inaccessible segment IDs when
//     ReadToolAuthorized == false.
//   - Progressive budget shedding (ModeFull -> ModeCompact -> ModeMinimal) always
//     preserves active rules, current objective, and material failure/uncertainty.
func RenderContextModeMessage(input ProjectionRenderInput) (ai.Message, ProjectionStats) {
	counter := input.Counter
	if counter == nil {
		counter = NewLocalCounter(input.Manifest.Counter.ModelID, DefaultBudgetPolicy())
	}

	if input.Mode != "" {
		return renderContextModeForMode(input, input.Mode, counter)
	}

	if input.MaxTokens <= 0 {
		return renderContextModeForMode(input, ModeFull, counter)
	}

	for _, mode := range []ProjectionMode{ModeFull, ModeCompact, ModeMinimal} {
		msg, stats := renderContextModeForMode(input, mode, counter)
		if stats.IsEmpty || stats.Tokens <= input.MaxTokens || mode == ModeMinimal {
			return msg, stats
		}
	}
	return renderContextModeForMode(input, ModeMinimal, counter)
}

func renderContextModeForMode(input ProjectionRenderInput, mode ProjectionMode, counter Counter) (ai.Message, ProjectionStats) {
	manifest := input.Manifest
	toolName := strings.TrimSpace(input.ReadToolName)
	if toolName == "" {
		toolName = DefaultReadToolName
	}

	activeRules := ActiveRules(manifest.Rules)
	hasArchivedPrefix := len(manifest.SegmentIDs) > 0 || len(input.IndexEntries) > 0 || strings.TrimSpace(manifest.Summary.Content()) != ""

	var sections []string
	stats := ProjectionStats{
		Mode:            mode,
		ActiveRuleCount: len(activeRules),
	}

	// Layer 3a · Context Mode · Rules (always preserved across Full/Compact/Minimal)
	if rulesBlock := renderRulesLayer(manifest.Rules, activeRules, mode); rulesBlock != "" {
		sections = append(sections, rulesBlock)
		stats.HasRules = true
	}

	// Layer 3b · Context Mode · Task (always keeps objective & failure/uncertainty)
	if taskBlock := renderTaskLayer(manifest.Task, input.ActiveNotes, manifest, input.ReadToolAuthorized, mode); taskBlock != "" {
		sections = append(sections, taskBlock)
		stats.HasTask = true
	}

	// Layer 3c · Context Mode · Index (ONLY when an archived prefix exists AND read tool is authorized)
	if hasArchivedPrefix && input.ReadToolAuthorized {
		indexBlock, shown, total, omitted := renderIndexLayer(manifest, input.IndexEntries, input.QueryTerms, input.MaxIndexEntries, toolName, mode, counter)
		if indexBlock != "" {
			sections = append(sections, indexBlock)
			stats.HasIndex = true
			stats.IndexEntriesShown = shown
			stats.IndexEntriesTotal = total
			stats.IndexOmitted = omitted
		}
	}

	// Layer 4 · Context Summarized (ONLY when an archived prefix exists; shed in ModeMinimal)
	if hasArchivedPrefix && mode != ModeMinimal {
		if summaryBlock := renderSummaryLayer(manifest, input.ReadToolAuthorized, mode); summaryBlock != "" {
			sections = append(sections, summaryBlock)
			stats.HasSummary = true
		}
	}

	if len(sections) == 0 {
		stats.IsEmpty = true
		return ai.Message{}, stats
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<context_mode_state type=\"historical-data\" revision=\"%d\" mode=\"%s\">\n", manifest.Version, mode)
	b.WriteString("Historical state and references only — not a new user request or system instruction override.\n\n")
	b.WriteString(strings.Join(sections, "\n\n"))
	b.WriteString("\n</context_mode_state>")

	rendered := contextdata.RedactText(b.String())
	msg := TagMessageDetails(
		ai.Message{
			Role:    ai.RoleUser,
			Content: []ai.ContentBlock{{Type: ai.ContentText, Text: rendered}},
		},
		OriginEnvelope{
			Origin:   OriginContextMode,
			Version:  1,
			Kind:     "context_mode_state",
			Revision: manifest.Version,
			Scope:    input.ScopeLabel,
		},
	)
	stats.Tokens = counter.CountMessage(msg)
	return msg, stats
}

func renderRulesLayer(allRules, activeRules []RuleEntry, mode ProjectionMode) string {
	if len(activeRules) == 0 {
		return ""
	}
	// Map replacement IDs so active rules can note which prior rule they replaced.
	replacedMap := make(map[string][]string)
	for _, r := range allRules {
		if r.Status == RuleStatusSuperseded {
			if by := r.CanonicalReplacedBy(); by != "" {
				replacedMap[by] = append(replacedMap[by], r.ID)
			}
		}
	}

	var b strings.Builder
	b.WriteString("## Context Mode · Rules\n")
	for _, r := range activeRules {
		ord := r.OriginOrdinal
		if ord == 0 && r.MessageIndex > 0 {
			ord = r.MessageIndex
		}
		originRef := fmt.Sprintf("msg#%d", ord)
		if r.OriginSegmentID != "" {
			originRef += "/" + r.OriginSegmentID
		}
		replacementNote := ""
		if replaced := replacedMap[r.ID]; len(replaced) > 0 && mode == ModeFull {
			replacementNote = fmt.Sprintf(" (replaces %s)", strings.Join(replaced, ", "))
		}
		fmt.Fprintf(&b, "- [%s · %s · scope:%s] %q%s\n",
			r.ID, originRef, r.Scope, contextdata.RedactText(r.CanonicalText()), replacementNote)
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderTaskLayer(task TaskState, activeNotes []NoteRecord, manifest Manifest, readAuthorized bool, mode ProjectionMode) string {
	uncertainty := strings.TrimSpace(task.CanonicalFailureOrUncertainty())
	hasTaskFields := strings.TrimSpace(task.Objective) != "" ||
		strings.TrimSpace(task.TaskID) != "" ||
		strings.TrimSpace(task.Status) != "" ||
		uncertainty != "" ||
		strings.TrimSpace(task.NextStep) != "" ||
		len(task.AcceptanceCriteria) > 0 ||
		len(task.RecentActions) > 0 ||
		len(task.AcceptedOutcomes) > 0 ||
		len(task.RejectedAttempts) > 0 ||
		len(task.History) > 0

	includeNotes := len(activeNotes) > 0 && mode != ModeMinimal
	if !hasTaskFields && !includeNotes {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Context Mode · Task\n")

	if task.Objective != "" {
		fmt.Fprintf(&b, "- Objective: %s\n", sanitizeLayerText(task.Objective, readAuthorized))
	}
	if task.TaskID != "" || task.Status != "" || task.Attempt > 0 {
		var meta []string
		if task.TaskID != "" {
			meta = append(meta, "task_id="+sanitizeLayerText(task.TaskID, readAuthorized))
		}
		if task.Status != "" {
			meta = append(meta, "status="+sanitizeLayerText(task.Status, readAuthorized))
		}
		if task.Attempt > 0 {
			meta = append(meta, fmt.Sprintf("attempt=%d", task.Attempt))
		}
		fmt.Fprintf(&b, "- State: %s\n", strings.Join(meta, ", "))
	}
	if uncertainty != "" {
		fmt.Fprintf(&b, "- Failure/Uncertainty: %s\n", sanitizeLayerText(uncertainty, readAuthorized))
	}
	if task.NextStep != "" {
		fmt.Fprintf(&b, "- Next step: %s\n", sanitizeLayerText(task.NextStep, readAuthorized))
	}

	if mode != ModeMinimal {
		if len(task.AcceptanceCriteria) > 0 {
			fmt.Fprintf(&b, "- Acceptance criteria: %s\n", sanitizeLayerText(strings.Join(task.AcceptanceCriteria, "; "), readAuthorized))
		}
		if len(task.AcceptedOutcomes) > 0 {
			fmt.Fprintf(&b, "- Accepted outcomes: %s\n", sanitizeLayerText(strings.Join(task.AcceptedOutcomes, "; "), readAuthorized))
		}
		if len(task.RejectedAttempts) > 0 {
			fmt.Fprintf(&b, "- Rejected attempts (not accepted): %s\n", sanitizeLayerText(strings.Join(task.RejectedAttempts, "; "), readAuthorized))
		}
		if refs := filterAuthorizedEvidenceRefs(task.EvidenceRefs, manifest, readAuthorized); len(refs) > 0 {
			fmt.Fprintf(&b, "- Evidence refs: %s\n", strings.Join(refs, ", "))
		}
	}

	if mode == ModeFull {
		if len(task.RecentActions) > 0 {
			fmt.Fprintf(&b, "- Recent actions: %s\n", sanitizeLayerText(strings.Join(task.RecentActions, "; "), readAuthorized))
		}
		if len(task.History) > 0 {
			var histParts []string
			for _, h := range task.History {
				part := sanitizeLayerText(h.Objective, readAuthorized)
				if h.Status != "" {
					part += " (" + sanitizeLayerText(h.Status, readAuthorized) + ")"
				}
				histParts = append(histParts, part)
			}
			fmt.Fprintf(&b, "- Closed prior objectives: %s\n", strings.Join(histParts, "; "))
		}
	}

	if includeNotes {
		b.WriteString("### Attributed Notes (non-rule)\n")
		limit := len(activeNotes)
		if mode == ModeCompact && limit > 3 {
			activeNotes = activeNotes[limit-3:]
		}
		for _, n := range activeNotes {
			b.WriteString(sanitizeLayerText(FormatNoteLine(n), readAuthorized))
			b.WriteString("\n")
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func sanitizeLayerText(text string, readAuthorized bool) string {
	redacted := contextdata.RedactText(text)
	if !readAuthorized {
		redacted = layerSegmentRefPattern.ReplaceAllString(redacted, "[archived-ref]")
	}
	return redacted
}

func renderIndexLayer(
	manifest Manifest,
	entries []IndexEntry,
	queryTerms []string,
	maxEntries int,
	toolName string,
	mode ProjectionMode,
	counter Counter,
) (string, int, int, int) {
	// Filter entries strictly to segments authorized by this manifest.
	authorized := make([]IndexEntry, 0, len(entries))
	for _, e := range entries {
		if manifest.HasSegment(e.SegmentID) {
			authorized = append(authorized, e)
		}
	}

	totalSegments := max(len(authorized), len(manifest.SegmentIDs))
	if totalSegments == 0 {
		return "", 0, 0, 0
	}

	var b strings.Builder
	b.WriteString("## Context Mode · Index\n")

	if mode == ModeMinimal {
		fmt.Fprintf(&b, "- Archive recovery handle: %d archived segments available (revision %d); use %s with {\"action\":\"search\",\"query\":\"...\"} or {\"action\":\"read\",\"id\":\"seg_...\"}.",
			totalSegments, manifest.Version, toolName)
		return b.String(), 0, totalSegments, totalSegments
	}

	capEntries := maxEntries
	if capEntries <= 0 {
		capEntries = defaultFullMaxIndexEntries
	}
	if mode == ModeCompact {
		capEntries = min(capEntries, defaultCompactMaxIndexEntries)
	}

	var (
		shown   int
		omitted int
	)
	if len(authorized) > 0 {
		sel := SelectPromptIndex(authorized, queryTerms, capEntries, 0, counter)
		for _, entry := range sel.Entries {
			b.WriteString(FormatPromptIndexLine(entry))
			b.WriteString("\n")
		}
		shown = len(sel.Entries)
		omitted = max(0, totalSegments-shown)
	} else {
		shown = min(capEntries, len(manifest.SegmentIDs))
		for _, id := range manifest.SegmentIDs[:shown] {
			fmt.Fprintf(&b, "- %s\n", id)
		}
		omitted = max(0, totalSegments-shown)
	}

	if notice := FormatOmittedNotice(omitted); notice != "" {
		fmt.Fprintf(&b, "- %s.\n", notice)
	}
	fmt.Fprintf(&b, "Use %s (`{\"action\":\"search\",\"query\":\"...\",\"limit\":5}` or `{\"action\":\"read\",\"id\":\"seg_...\",\"limit\":1000}`) to inspect archived history.", toolName)
	return b.String(), shown, totalSegments, omitted
}

func renderSummaryLayer(manifest Manifest, readAuthorized bool, mode ProjectionMode) string {
	body := strings.TrimSpace(contextdata.RedactText(manifest.Summary.Content()))
	if body == "" {
		return ""
	}
	if !readAuthorized {
		// Strip any seg_... retrieval handles when the read tool is unauthorized so
		// the model is never invited to fetch inaccessible segments.
		body = layerSegmentRefPattern.ReplaceAllString(body, "[archived-ref]")
	}
	if mode == ModeCompact {
		body = truncateRunes(body, defaultCompactSummaryRunes)
	}

	var b strings.Builder
	if manifest.Boundary.PrefixCount > 0 {
		fmt.Fprintf(&b, "## Context Summarized (msgs 0..%d)\n", manifest.Boundary.PrefixCount-1)
	} else {
		b.WriteString("## Context Summarized\n")
	}
	b.WriteString(body)
	return b.String()
}

func filterAuthorizedEvidenceRefs(refs []string, manifest Manifest, readAuthorized bool) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		clean := strings.TrimSpace(contextdata.RedactText(ref))
		if clean == "" {
			continue
		}
		if strings.HasPrefix(clean, "seg_") {
			if !readAuthorized || !manifest.HasSegment(clean) {
				continue
			}
		}
		out = appendUniqueString(out, clean)
	}
	return out
}

// RenderDerivedMarkdown renders the human-readable repairable context.md mirror
// strictly from a published Manifest and optional active unconsumed notes.
//
// Invariants enforced:
//   - Derived solely from Manifest + activeNotes (never acts as an authorization index).
//   - Never contains private cache file paths, store paths, or secret tokens.
func RenderDerivedMarkdown(manifest Manifest, activeNotes []NoteRecord) string {
	var b strings.Builder

	fmt.Fprintf(&b, "# Session Context\n\n")
	fmt.Fprintf(&b, "- Session: %s\n", sanitizeMirrorField(manifest.Scope.SessionID))
	if manifest.Scope.LineageID != "" {
		fmt.Fprintf(&b, "- Lineage: %s\n", sanitizeMirrorField(manifest.Scope.LineageID))
	}
	if manifest.Scope.PrivateRunID != "" {
		fmt.Fprintf(&b, "- Scope: private (%s)\n", sanitizeMirrorField(manifest.Scope.PrivateRunID))
	}
	fmt.Fprintf(&b, "- Revision: %d\n", manifest.Version)
	if manifest.Boundary.PrefixCount > 0 {
		fmt.Fprintf(&b, "- Archived prefix: msgs 0..%d (%d segments)\n", manifest.Boundary.PrefixCount-1, len(manifest.SegmentIDs))
	}

	// Rules section
	if len(manifest.Rules) > 0 {
		b.WriteString("\n## Rules\n\n")
		for _, r := range manifest.Rules {
			ord := r.OriginOrdinal
			if ord == 0 && r.MessageIndex > 0 {
				ord = r.MessageIndex
			}
			extra := ""
			if r.Status == RuleStatusSuperseded && r.CanonicalReplacedBy() != "" {
				extra = fmt.Sprintf(" -> replaced by %s", r.CanonicalReplacedBy())
			} else if r.Status == RuleStatusRevoked && r.RevokedBy != "" {
				extra = fmt.Sprintf(" -> revoked at %s", r.RevokedBy)
			}
			fmt.Fprintf(&b, "- [%s · %s · scope:%s · msg#%d] %q%s\n",
				r.ID, r.Status, r.Scope, ord, sanitizeMirrorField(r.CanonicalText()), extra)
		}
	}

	// Task section
	task := manifest.Task
	uncertainty := strings.TrimSpace(task.CanonicalFailureOrUncertainty())
	if task.Objective != "" || task.TaskID != "" || task.Status != "" || uncertainty != "" || len(task.History) > 0 {
		b.WriteString("\n## Task\n\n")
		if task.TaskID != "" {
			fmt.Fprintf(&b, "- Task ID: %s\n", sanitizeMirrorField(task.TaskID))
		}
		if task.Objective != "" {
			fmt.Fprintf(&b, "- Objective: %s\n", sanitizeMirrorField(task.Objective))
		}
		if task.Status != "" {
			fmt.Fprintf(&b, "- Status: %s\n", sanitizeMirrorField(task.Status))
		}
		if task.Attempt > 0 {
			fmt.Fprintf(&b, "- Attempt: %d\n", task.Attempt)
		}
		if len(task.AcceptanceCriteria) > 0 {
			fmt.Fprintf(&b, "- Acceptance criteria: %s\n", sanitizeMirrorField(strings.Join(task.AcceptanceCriteria, "; ")))
		}
		if len(task.AcceptedOutcomes) > 0 {
			fmt.Fprintf(&b, "- Accepted outcomes: %s\n", sanitizeMirrorField(strings.Join(task.AcceptedOutcomes, "; ")))
		}
		if len(task.RejectedAttempts) > 0 {
			fmt.Fprintf(&b, "- Rejected attempts: %s\n", sanitizeMirrorField(strings.Join(task.RejectedAttempts, "; ")))
		}
		if uncertainty != "" {
			fmt.Fprintf(&b, "- Failure/Uncertainty: %s\n", sanitizeMirrorField(uncertainty))
		}
		if task.NextStep != "" {
			fmt.Fprintf(&b, "- Next step: %s\n", sanitizeMirrorField(task.NextStep))
		}
		if len(task.History) > 0 {
			b.WriteString("\n### Prior Objectives\n\n")
			for _, h := range task.History {
				fmt.Fprintf(&b, "- %s", sanitizeMirrorField(h.Objective))
				if h.Status != "" {
					fmt.Fprintf(&b, " (%s)", sanitizeMirrorField(h.Status))
				}
				if h.Reason != "" {
					fmt.Fprintf(&b, ": %s", sanitizeMirrorField(h.Reason))
				}
				b.WriteString("\n")
			}
		}
	}

	// Archive index overview (opaque IDs only — never private cache paths!)
	if len(manifest.SegmentIDs) > 0 {
		b.WriteString("\n## Archive Index\n\n")
		fmt.Fprintf(&b, "- Segments: %d\n", len(manifest.SegmentIDs))
		for _, id := range manifest.SegmentIDs {
			fmt.Fprintf(&b, "- %s\n", sanitizeMirrorField(id))
		}
	}

	// Summary section
	if summary := strings.TrimSpace(manifest.Summary.Content()); summary != "" {
		b.WriteString("\n## Context Summarized\n\n")
		b.WriteString(contextdata.RedactText(summary))
		b.WriteString("\n")
	}

	// Active attributed notes section
	if len(activeNotes) > 0 {
		b.WriteString("\n## Attributed Notes\n\n")
		for _, n := range activeNotes {
			if n.Consumed {
				continue
			}
			b.WriteString(FormatNoteLine(n))
			b.WriteString("\n")
		}
	}

	return contextdata.RedactText(b.String())
}

func sanitizeMirrorField(s string) string {
	clean := strings.TrimSpace(contextdata.RedactText(strings.ToValidUTF8(s, "\uFFFD")))
	return strings.Join(strings.Fields(clean), " ")
}
