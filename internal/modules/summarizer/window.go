package summarizer

import (
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

// Window measures the outgoing input, including instructions, tools, and media.
// InputTokens is estimated unless Counter.Exact is true.
type Window struct {
	InputTokens       int64
	ContextTokens     int64
	OperationalTokens int64
	InputLimit        int64
	OutputTokens      int64
	ThresholdTokens   int64
	TailTargetTokens  int64
	OverheadTokens    int64 // SystemPrompt + Tools + notices + pinned request
	Counter           CounterSpec
	Estimated         bool
	UnknownWindow     bool
}

// OperationalContextTokens returns the operational context window used for
// preventive compaction and dynamic tail sizing (min(configured, model window)
// when explicitly capped, or ContextTokens otherwise).
func (w Window) OperationalContextTokens() int64 {
	if w.OperationalTokens > 0 {
		return w.OperationalTokens
	}
	return w.ContextTokens
}

const legacyEstimateMethod = "y_providers_estimate"

// Measure preserves the legacy Y providers.EstimateTokens measurement contract
// for existing callers while populating Stage 02 metadata fields.
func Measure(request providers.StreamRequest, model ai.Model, configured int64) Window {
	output := request.Options.MaxTokens
	if model.MaxTokens > 0 {
		if output <= 0 {
			output = model.MaxTokens
		} else {
			output = min(output, model.MaxTokens)
		}
	}
	if output < 0 {
		output = 0
	}
	unknownWindow := model.ContextWindow <= 0
	window := model.ContextWindow
	limit := configured
	if window > 0 {
		// Keep an output allowance even for models with small windows.
		if output > 0 {
			output = min(output, max(1, window/4))
		}
		modelLimit := max(1, window-output)
		if limit > 0 {
			limit = min(limit, modelLimit)
		} else {
			limit = modelLimit
		}
	} else {
		window = configured
	}
	effectiveWindow := window
	if configured > 0 && window > 0 {
		effectiveWindow = min(configured, window)
	}
	overhead := providers.EstimateTokens(ai.Context{
		SystemPrompt: request.Context.SystemPrompt,
		Tools:        request.Context.Tools,
	})
	return Window{
		InputTokens:       providers.EstimateTokens(request.Context),
		ContextTokens:     window,
		OperationalTokens: effectiveWindow,
		InputLimit:        limit,
		OutputTokens:      output,
		ThresholdTokens:   (3*effectiveWindow + 4) / 5,
		TailTargetTokens:  DefaultBudgetPolicy().EffectiveTailTarget(effectiveWindow),
		OverheadTokens:    overhead,
		Counter: CounterSpec{
			Method:  legacyEstimateMethod,
			Version: "v1",
			ModelID: model.ID,
			Exact:   false,
		},
		Estimated:     true,
		UnknownWindow: unknownWindow,
	}
}

// MeasureWithPolicy measures request using the supplied versioned Counter and
// BudgetPolicy. It reserves output tokens, separates the input limit from the
// preventive trigger (60% of the smaller of configured and known model window)
// and from the dynamic tail target (max(20k, 10% of operational window)), and
// flags unknown model windows.
func MeasureWithPolicy(request providers.StreamRequest, model ai.Model, configured int64, counter Counter, policy BudgetPolicy) Window {
	return measureDetailed(request, model, configured, nil, counter, policy)
}

// MeasureHydrated measures a fully hydrated outgoing request once without
// double-counting SystemPrompt (including Memory), Tools, transient notices,
// hook resources, synthetic Context Mode layers, or hydrated images.
// OverheadTokens accounts for SystemPrompt, Tools, and all non-eligible
// messages (board notices, hook resources, Context Mode layers, legacy summaries).
func MeasureHydrated(request providers.StreamRequest, model ai.Model, configured int64, classCtx ClassificationContext, counter Counter, policy BudgetPolicy) Window {
	return measureDetailed(request, model, configured, &classCtx, counter, policy)
}

func measureDetailed(request providers.StreamRequest, model ai.Model, configured int64, classCtx *ClassificationContext, counter Counter, policy BudgetPolicy) Window {
	policy = policy.normalized()
	if counter == nil {
		counter = NewLocalCounter(model.ID, policy)
	}
	spec := counter.Spec()

	output := request.Options.MaxTokens
	if model.MaxTokens > 0 {
		if output <= 0 {
			output = model.MaxTokens
		} else {
			output = min(output, model.MaxTokens)
		}
	}
	if output < 0 {
		output = 0
	}

	unknownWindow := model.ContextWindow <= 0
	window := model.ContextWindow
	limit := configured
	if window > 0 {
		if output > 0 {
			output = min(output, max(1, window/4))
		}
		modelLimit := max(1, window-output)
		if limit > 0 {
			limit = min(limit, modelLimit)
		} else {
			limit = modelLimit
		}
	} else {
		window = configured
	}

	effectiveWindow := window
	if configured > 0 && window > 0 {
		effectiveWindow = min(configured, window)
	}
	var threshold int64
	if effectiveWindow > 0 {
		threshold = (policy.PreventiveNum*effectiveWindow + policy.PreventiveDen - 1) / policy.PreventiveDen
	}

	baseOverhead := counter.CountContext(ai.Context{
		SystemPrompt: request.Context.SystemPrompt,
		Tools:        request.Context.Tools,
	})
	var msgTokens int64
	overhead := baseOverhead
	for i, msg := range request.Context.Messages {
		toks := counter.CountMessage(msg)
		msgTokens += toks
		if classCtx != nil {
			origin := ClassifyMessage(i, msg, *classCtx)
			if !IsEligibleOrigin(origin) {
				overhead += toks
			}
		}
	}

	return Window{
		InputTokens:       baseOverhead + msgTokens,
		ContextTokens:     window,
		OperationalTokens: effectiveWindow,
		InputLimit:        limit,
		OutputTokens:      output,
		ThresholdTokens:   threshold,
		TailTargetTokens:  policy.EffectiveTailTarget(effectiveWindow),
		OverheadTokens:    overhead,
		Counter:           spec,
		Estimated:         !spec.Exact || unknownWindow,
		UnknownWindow:     unknownWindow,
	}
}

// MeasureOverhead counts fixed overhead (system prompt with resolved memory,
// tool schemas, and any extra non-conversation messages such as notices or a
// pinned request) exactly once using counter.
func MeasureOverhead(systemPrompt string, tools []ai.Tool, extraMessages []ai.Message, counter Counter) int64 {
	if counter == nil {
		counter = NewLocalCounter("", DefaultBudgetPolicy())
	}
	return counter.CountContext(ai.Context{
		SystemPrompt: systemPrompt,
		Tools:        tools,
		Messages:     extraMessages,
	})
}

func (w Window) ShouldCompact() bool {
	return w.ThresholdTokens > 0 && (w.InputTokens >= w.ThresholdTokens || w.InputTokens > w.InputLimit)
}

// ExceedsLimit reports whether the measured input exceeds the effective input
// limit (after output token reservation).
func (w Window) ExceedsLimit() bool {
	return w.InputLimit > 0 && w.InputTokens > w.InputLimit
}
