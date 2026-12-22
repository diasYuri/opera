package execution

import (
	"strings"

	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

const (
	// ContextWarningCodeTailReduced indicates the 20k conversation tail had to
	// be reduced to fit the effective input window after removing optional data.
	ContextWarningCodeTailReduced = "tail_reduced"
	// ContextWarningCodeEmergencyArchive indicates a massive completed exchange
	// was archived in full so the active request can fit without truncation.
	ContextWarningCodeEmergencyArchive = "emergency_archive"
	// ContextWarningCodeWindowBlocked indicates the mandatory request overhead
	// and active request cannot fit in the effective input window.
	ContextWarningCodeWindowBlocked = "window_blocked"
)

// MeasureHydratedInput configures final measurement and tail budget evaluation
// of a hydrated outgoing provider request.
type MeasureHydratedInput struct {
	Request            providers.StreamRequest
	Model              ai.Model
	ConfiguredLimit    int64
	Classification     summarizer.ClassificationContext
	Counter            summarizer.Counter
	Policy             summarizer.BudgetPolicy
	ProjectedOverhead  int64
	MinimumOverhead    int64
	Completed          bool
	AllowEmergencyMove bool
}

// HydratedMeasurement bundles the final hydrated window measurement, product
// ContextUsage telemetry, pure tail selection result, and optional structured
// warning when tail reduction, emergency archive, or blocking occurred.
type HydratedMeasurement struct {
	Window    summarizer.Window
	Usage     ContextUsage
	Selection summarizer.TailSelection
	Warning   *ContextWarning
}

// MeasureHydratedRequest measures a fully hydrated outgoing request once
// (accounting once for system prompt with resolved memory, tool schemas,
// transient hook resources/board notices, pinned request, and hydrated media)
// and computes the corresponding tail selection, ContextUsage, and structured
// ContextWarning.
func MeasureHydratedRequest(input MeasureHydratedInput) (HydratedMeasurement, error) {
	policy := input.Policy
	if policy == (summarizer.BudgetPolicy{}) {
		policy = summarizer.DefaultBudgetPolicy()
	}
	counter := input.Counter
	if counter == nil {
		counter = summarizer.NewLocalCounter(input.Model.ID, policy)
	}

	window := summarizer.MeasureHydrated(
		input.Request,
		input.Model,
		input.ConfiguredLimit,
		input.Classification,
		counter,
		policy,
	)

	// Compute fixed non-replaceable overhead (system prompt + resolved memory +
	// tools + transient hook resources/board notices) once so SelectTail does
	// not double-count replaceable synthetic Context Mode / legacy summary
	// blocks alongside ProjectedOverhead/MinimumOverhead.
	var transient []ai.Message
	for i, msg := range input.Request.Context.Messages {
		origin := summarizer.ClassifyMessage(i, msg, input.Classification)
		if origin == summarizer.OriginBoardNotice || origin == summarizer.OriginHookResource {
			transient = append(transient, msg)
		}
	}
	fixedOverhead := summarizer.MeasureOverhead(
		input.Request.Context.SystemPrompt,
		input.Request.Context.Tools,
		transient,
		counter,
	)

	selection, err := summarizer.SelectTail(summarizer.TailSelectionInput{
		Messages:           input.Request.Context.Messages,
		Classification:     input.Classification,
		Counter:            counter,
		Policy:             policy,
		ContextTokens:      window.OperationalContextTokens(),
		InputLimit:         window.InputLimit,
		FixedOverhead:      fixedOverhead,
		ProjectedOverhead:  input.ProjectedOverhead,
		MinimumOverhead:    input.MinimumOverhead,
		Completed:          input.Completed,
		AllowEmergencyMove: input.AllowEmergencyMove,
	})
	if err != nil {
		return HydratedMeasurement{}, err
	}

	return HydratedMeasurement{
		Window:    window,
		Usage:     ContextUsageFromWindow(window),
		Selection: selection,
		Warning:   ContextWarningFromSelection(selection, window.InputLimit),
	}, nil
}

// ContextUsageFromWindow converts a summarizer.Window into product ContextUsage
// telemetry, accurately declaring whether the count is estimated and recording
// the counter method/version identifier.
func ContextUsageFromWindow(window summarizer.Window) ContextUsage {
	spec := window.Counter
	version := formatCounterVersion(spec)
	return ContextUsage{
		InputTokens:              window.InputTokens,
		ContextTokens:            window.ContextTokens,
		OperationalContextTokens: window.OperationalContextTokens(),
		Estimated:                !spec.Exact || window.UnknownWindow,
		CounterVersion:           version,
	}
}

func formatCounterVersion(spec summarizer.CounterSpec) string {
	switch {
	case spec.Method != "" && spec.Version != "":
		return spec.Method + "/" + spec.Version
	case spec.Method != "":
		return spec.Method
	case spec.Version != "":
		return spec.Version
	default:
		return defaultContextCounterVersion
	}
}

// ContextWarningFromSelection converts a non-trivial tail selection outcome
// (reduced tail, emergency archive, or blocked window) into a structured
// ContextWarning. It returns nil when the request fits without reduction.
// Message stays concise because structured fields (code, target, retained,
// limit, reason, estimated, action) are rendered alongside it by UI/CLI.
func ContextWarningFromSelection(selection summarizer.TailSelection, inputLimit int64) *ContextWarning {
	var code, message, action string
	switch selection.Reason {
	case summarizer.CutWindowConstrained:
		code = ContextWarningCodeTailReduced
		message = "Context tail reduced to fit effective input window"
		action = "switch to a model with a larger context window, raise limits.context_tokens, or reduce fixed instructions/tools/attachments"
	case summarizer.CutEmergencyArchive:
		code = ContextWarningCodeEmergencyArchive
		message = "Completed exchange moved to archive in emergency mode to preserve the active request"
		action = "inspect archived output with session_context_read or switch to a larger context window"
	case summarizer.CutBlocked:
		code = ContextWarningCodeWindowBlocked
		message = "Request exceeds effective input window and cannot be safely compacted"
		if strings.Contains(selection.Warning, "pending tool call cannot be moved") {
			message += " (pending tool call cannot be moved)"
		}
		action = "switch to a model with a larger context window, increase limits.context_tokens, or shorten the active request/instructions/tools"
	default:
		if !selection.Reduced {
			return nil
		}
		code = ContextWarningCodeTailReduced
		message = "Context tail reduced to fit effective input window"
		action = "switch to a model with a larger context window or raise limits.context_tokens"
	}

	return &ContextWarning{
		Message:        message,
		Code:           code,
		TargetTokens:   selection.TargetTokens,
		RetainedTokens: selection.RetainedTokens,
		InputLimit:     inputLimit,
		Reason:         string(selection.Reason),
		Action:         action,
		Estimated:      !selection.Counter.Exact,
	}
}
