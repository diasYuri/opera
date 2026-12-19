package summarizer

import (
	"fmt"

	"github.com/diasYuri/y/pkg/ai"
)

// TailCutReason classifies the outcome of pure tail selection.
type TailCutReason string

const (
	CutNone              TailCutReason = "none"               // history <= target or no eligible prefix
	CutTargetSatisfied   TailCutReason = "target_satisfied"   // eligible prefix omitted, intact tail >= target preserved
	CutWindowConstrained TailCutReason = "window_constrained" // tail reduced with explicit warning to fit InputLimit
	CutEmergencyArchive  TailCutReason = "emergency_archive"  // massive completed exchange archived to fit active request
	CutBlocked           TailCutReason = "blocked"            // even minimum mandatory overhead + active request cannot fit
)

// TailSelectionInput configures pure dynamic tail selection (default:
// max(20,000 tokens, 10% of ContextTokens)).
type TailSelectionInput struct {
	Messages           []ai.Message
	Classification     ClassificationContext
	Counter            Counter
	Policy             BudgetPolicy
	ContextTokens      int64 // operational context window used for EffectiveTailTarget
	InputLimit         int64 // effective input limit (after output reservation); <= 0 means unconstrained
	FixedOverhead      int64 // SystemPrompt (w/ Memory) + Tools + transient notices + /context images
	ProjectedOverhead  int64 // desired cost of layers 3 + 4
	MinimumOverhead    int64 // minimum representation of layers 3 + 4 required to recover archive
	Completed          bool  // true in settle/manual/ForkSummary; false during an active turn
	AllowEmergencyMove bool  // true only when emergency archive of a completed massive exchange is allowed
}

// TailSelection describes the exact boundary, pinning, digests, token budget,
// and diagnostic warning produced by SelectTail.
type TailSelection struct {
	PrefixCount        int // messages [0:PrefixCount] covered by omitted prefix
	TailStart          int // starting index of intact tail
	PinnedRequestIndex int // -1 if not pinned; >= 0 index in Messages[:PrefixCount]
	PrefixTokens       int64
	TailTokens         int64
	TargetTokens       int64
	RetainedTokens     int64
	PrefixDigest       string
	TailDigest         string
	Reason             TailCutReason
	Reduced            bool   // true only if RetainedTokens < min(TotalEligible, TargetTokens)
	Warning            string // non-empty when Reduced || Reason == CutEmergencyArchive || Reason == CutBlocked
	Counter            CounterSpec
}

// HasNetGain reports whether a projected compaction achieves a genuine net
// reduction in input tokens after accounting for all injected layers.
func HasNetGain(beforeTokens, afterTokens int64) bool {
	return beforeTokens > 0 && afterTokens >= 0 && afterTokens < beforeTokens
}

// SelectTail computes a single coherent prefix/tail cut over atomic history
// groups, preserving at least Policy.EffectiveTailTarget(ContextTokens) in
// intact original messages whenever history and InputLimit allow.
func SelectTail(input TailSelectionInput) (TailSelection, error) {
	policy := input.Policy.normalized()
	target := policy.EffectiveTailTarget(input.ContextTokens)
	counter := input.Counter
	if counter == nil {
		counter = NewLocalCounter("", policy)
	}
	spec := counter.Spec()

	groups, err := GroupMessages(input.Messages, input.Classification, counter)
	if err != nil {
		return TailSelection{}, err
	}

	fixed := max(int64(0), input.FixedOverhead)
	minOverhead := max(int64(0), input.MinimumOverhead)
	desiredOverhead := max(max(int64(0), input.ProjectedOverhead), minOverhead)

	eligible := make([]HistoryGroup, 0, len(groups))
	var totalEligible int64
	for _, g := range groups {
		if g.Eligible {
			eligible = append(eligible, g)
			totalEligible += g.Tokens
		}
	}

	if len(eligible) == 0 {
		sel := TailSelection{
			PrefixCount:        0,
			TailStart:          len(input.Messages),
			PinnedRequestIndex: -1,
			TargetTokens:       target,
			Reason:             CutNone,
			Counter:            spec,
		}
		if input.InputLimit > 0 && fixed > input.InputLimit {
			sel.Reason = CutBlocked
			sel.Warning = formatBlockedWarning(target, 0, input.InputLimit, fixed, false, spec.Exact)
		}
		return sel, nil
	}

	firstEligibleStart := eligible[0].Start
	lastEligibleEnd := eligible[len(eligible)-1].End

	// Locate the earliest unsettled group; no cut may cross or omit an unsettled group.
	firstUnsettled := len(eligible)
	for i, g := range eligible {
		if !g.Settled {
			firstUnsettled = i
			break
		}
	}

	// Prefix sum of eligible group tokens for O(1) prefix/tail queries.
	prefixSum := make([]int64, len(eligible)+1)
	for i, g := range eligible {
		prefixSum[i+1] = prefixSum[i] + g.Tokens
	}
	tailTokensFor := func(cutPos int) int64 {
		return totalEligible - prefixSum[cutPos]
	}

	// Identify the active request when the turn is still in progress.
	activeReqMsgIdx := -1
	activeReqGroupPos := -1
	var activeReqTokens int64
	if !input.Completed {
		for gi := len(eligible) - 1; gi >= 0; gi-- {
			ids := eligible[gi].Identities
			for ii := len(ids) - 1; ii >= 0; ii-- {
				if IsActiveRequestOrigin(ids[ii].Origin) {
					activeReqMsgIdx = ids[ii].Ordinal
					activeReqGroupPos = gi
					activeReqTokens = counter.CountMessage(input.Messages[activeReqMsgIdx])
					break
				}
			}
			if activeReqMsgIdx >= 0 {
				break
			}
		}
	}

	pinnedFor := func(cutPos int) (int, int64) {
		if activeReqMsgIdx >= 0 && activeReqGroupPos < cutPos {
			return activeReqMsgIdx, activeReqTokens
		}
		return -1, 0
	}

	totalCostFor := func(cutPos int, overhead int64) int64 {
		if cutPos == 0 {
			return fixed + totalEligible
		}
		_, pinnedToks := pinnedFor(cutPos)
		return fixed + overhead + pinnedToks + tailTokensFor(cutPos)
	}

	buildSelection := func(cutPos int, reason TailCutReason, warning string) TailSelection {
		prefixCount := 0
		tailStart := firstEligibleStart
		if cutPos > 0 {
			prefixCount = eligible[cutPos-1].End
			tailStart = prefixCount
		}
		pinnedIdx, _ := pinnedFor(cutPos)
		prefToks := prefixSum[cutPos]
		tailToks := tailTokensFor(cutPos)
		retained := tailToks
		reduced := retained < min(totalEligible, target)

		var prefDigest string
		if prefixCount > 0 {
			prefDigest = DigestMessages(input.Messages[:prefixCount])
		}
		var tailDigest string
		if tailStart < lastEligibleEnd {
			tailDigest = DigestMessages(input.Messages[tailStart:lastEligibleEnd])
		}

		return TailSelection{
			PrefixCount:        prefixCount,
			TailStart:          tailStart,
			PinnedRequestIndex: pinnedIdx,
			PrefixTokens:       prefToks,
			TailTokens:         tailToks,
			TargetTokens:       target,
			RetainedTokens:     retained,
			PrefixDigest:       prefDigest,
			TailDigest:         tailDigest,
			Reason:             reason,
			Reduced:            reduced,
			Warning:            warning,
			Counter:            spec,
		}
	}

	// Walk eligible groups from end to start until retained >= target or history
	// is exhausted. The whole group crossing the boundary is included.
	naturalCutPos := 0
	var acc int64
	for i := len(eligible) - 1; i >= 0; i-- {
		acc += eligible[i].Tokens
		if acc >= target {
			naturalCutPos = i
			break
		}
	}
	idealCutPos := min(naturalCutPos, firstUnsettled)
	uncompactedTotal := fixed + totalEligible

	// Unconstrained or fits without reducing the target tail.
	if idealCutPos == 0 {
		if input.InputLimit <= 0 || uncompactedTotal <= input.InputLimit {
			return buildSelection(0, CutNone, ""), nil
		}
	} else {
		if input.InputLimit <= 0 || totalCostFor(idealCutPos, desiredOverhead) <= input.InputLimit {
			return buildSelection(idealCutPos, CutTargetSatisfied, ""), nil
		}
		// Reduce optional projection overhead before touching the 20k tail.
		if totalCostFor(idealCutPos, minOverhead) <= input.InputLimit {
			return buildSelection(idealCutPos, CutTargetSatisfied, ""), nil
		}
	}

	// Mandatory overhead + full target tail exceed InputLimit.
	// Select the largest intact non-empty suffix that fits without crossing any
	// unsettled tool-call group.
	startCut := max(1, idealCutPos+1)
	maxNonEmptyCut := min(firstUnsettled, len(eligible)-1)
	for cutPos := startCut; cutPos <= maxNonEmptyCut; cutPos++ {
		if totalCostFor(cutPos, minOverhead) <= input.InputLimit {
			retained := tailTokensFor(cutPos)
			warn := formatWindowConstrainedWarning(target, retained, input.InputLimit, spec.Exact)
			return buildSelection(cutPos, CutWindowConstrained, warn), nil
		}
	}

	// Even the smallest non-empty suffix did not fit. If allowed and all groups
	// are settled, archive a massive completed exchange as a whole while keeping
	// the active request pinned integrally.
	if input.AllowEmergencyMove && firstUnsettled == len(eligible) {
		hasCompletedExchange := input.Completed ||
			activeReqMsgIdx < 0 ||
			len(eligible) > 1 ||
			eligible[activeReqGroupPos].End-eligible[activeReqGroupPos].Start > 1
		emergencyCost := totalCostFor(len(eligible), minOverhead)
		if hasCompletedExchange && emergencyCost <= input.InputLimit && emergencyCost < uncompactedTotal {
			warn := formatEmergencyArchiveWarning(target, 0, input.InputLimit, spec.Exact)
			return buildSelection(len(eligible), CutEmergencyArchive, warn), nil
		}
	}

	// Blocked: neither a reduced suffix nor a safe emergency archive can make
	// mandatory overhead + active request fit without truncating or moving a
	// pending operation.
	hasPending := firstUnsettled < len(eligible)
	required := fixed + minOverhead + activeReqTokens
	if hasPending {
		required = totalCostFor(firstUnsettled, minOverhead)
	}
	blocked := buildSelection(0, CutBlocked, formatBlockedWarning(target, totalEligible, input.InputLimit, required, hasPending, spec.Exact))
	blocked.Reduced = false
	return blocked, nil
}

func tokenUnitLabel(exact bool) string {
	if exact {
		return "tokens"
	}
	return "estimated tokens"
}

func formatWindowConstrainedWarning(target, retained, limit int64, exact bool) string {
	unit := tokenUnitLabel(exact)
	return fmt.Sprintf(
		"Context tail reduced to fit effective input window: target=%d %s, retained=%d %s, limit=%d, reason=%s. Action: switch to a model with a larger context window, raise limits.context_tokens, or reduce fixed instructions/tools/attachments.",
		target, unit, retained, unit, limit, CutWindowConstrained,
	)
}

func formatEmergencyArchiveWarning(target, retained, limit int64, exact bool) string {
	unit := tokenUnitLabel(exact)
	return fmt.Sprintf(
		"Completed exchange moved to archive in emergency mode to preserve the active request: target=%d %s, retained=%d %s, limit=%d, reason=%s. Action: inspect archived output with session_context_read or switch to a larger context window.",
		target, unit, retained, unit, limit, CutEmergencyArchive,
	)
}

func formatBlockedWarning(target, retained, limit, required int64, hasPending, exact bool) string {
	unit := tokenUnitLabel(exact)
	pendingDetail := ""
	if hasPending {
		pendingDetail = " (pending tool call cannot be moved)"
	}
	return fmt.Sprintf(
		"Request exceeds effective input window and cannot be safely compacted%s: target=%d %s, retained=%d %s, required=%d %s, limit=%d, reason=%s. Action: switch to a model with a larger context window, increase limits.context_tokens, or shorten the active request/instructions/tools.",
		pendingDetail, target, unit, retained, unit, required, unit, limit, CutBlocked,
	)
}
