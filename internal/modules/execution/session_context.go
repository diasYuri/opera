package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/tools"
)

const SessionContextNote = "session_context_note"

const defaultContextCounterVersion = "y-estimate-v1"

func (s *Service) contextOwner(ctx context.Context, metadata Metadata) (Metadata, error) {
	if metadata.Workspace != s.Workspace {
		return Metadata{}, errors.New("session context belongs to another workspace")
	}
	for depth := 0; metadata.ParentID != ""; depth++ {
		if depth >= 64 {
			return Metadata{}, errors.New("session context ancestry exceeds limit")
		}
		parent, err := s.Metadata(ctx, metadata.ParentID)
		if err != nil {
			return Metadata{}, err
		}
		if parent.Workspace != s.Workspace {
			return Metadata{}, errors.New("session context belongs to another workspace")
		}
		metadata = parent
	}
	if metadata.SessionID == "" {
		return Metadata{}, errors.New("session context requires a session identity")
	}
	return metadata, nil
}

func (s *Service) RegisterContextTools(registry *tools.Registry) error {
	if s.SessionMemory == nil && s.ContextArchive == nil {
		return nil
	}
	return registry.Add(tools.ToolDescriptor{
		Name:        SessionContextNote,
		Description: "Append an important handoff fact to this conversation's shared context.md. Notes are visible to the main agent and its descendants. Omit secrets and keep the note concise.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"note":{"type":"string"}},"required":["note"],"additionalProperties":false}`),
	}, tools.ToolHandlerFunc(func(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
		var input struct{ Note string }
		if err := json.Unmarshal(req.Arguments, &input); err != nil {
			return tools.ToolResponse{}, err
		}
		metadata, err := s.Metadata(ctx, req.RunID)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		owner, err := s.contextOwner(ctx, metadata)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		author := "root"
		scope := "session"
		if metadata.ParentID != "" {
			author = "child:" + req.RunID
			scope = "child"
		}
		if _, _, err := s.appendNoteLedger(ctx, owner.SessionID, author, scope, input.Note); err != nil {
			return tools.ToolResponse{}, err
		}
		if s.SessionMemory != nil {
			if err := s.SessionMemory.Note(ctx, owner.SessionID, input.Note); err != nil {
				return tools.ToolResponse{}, err
			}
		}
		s.scheduleMaterialize(ctx, owner.SessionID)
		return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "Session context note saved."}}}, nil
	}))
}

// ContextUsage is a local input estimate for the foreground conversation.
// It is transient and independent of provider billing.
type ContextUsage struct {
	InputTokens              int64  `json:"input_tokens"`
	ContextTokens            int64  `json:"context_tokens"`
	OperationalContextTokens int64  `json:"-"`
	Estimated                bool   `json:"estimated"`
	CounterVersion           string `json:"counter_version,omitempty"`
}

// CheckpointUsage estimates the projected transcript while no live request
// exists. Instructions, tools and hydrated media are measured on the next turn.
func (s *Service) CheckpointUsage(ctx context.Context, id string, metadata Metadata, raw []ai.Message) ContextUsage {
	policy := summarizer.DefaultBudgetPolicy()
	counter := summarizer.NewLocalCounter(s.ModelInfo.ID, policy)
	request := providers.StreamRequest{Model: s.ModelInfo}
	operationalContextTokens := summarizer.Measure(request, s.ModelInfo, s.effectiveConfiguredLimit(s.ModelInfo)).OperationalContextTokens()

	if s.ContextArchive != nil && metadata.SessionID != "" {
		owner, err := s.contextOwner(ctx, metadata)
		if err == nil {
			manifest, entries, scopeLabel, lineageCompatible, sharedMem, resolveErr := s.resolveRequestManifest(ctx, id, metadata, owner, raw)
			if resolveErr == nil && manifest != nil {
				seedMarkdown := ""
				if sharedMem.SeedMarkdown != "" && (lineageCompatible || metadata.ParentID != "") {
					seedMarkdown = sharedMem.SeedMarkdown
				}
				readAllowed := s.Guard == nil || s.Guard.IsContextReadAllowed(id)
				ledger, _ := s.loadEffectiveNoteLedger(ctx, owner.SessionID)
				var activeNotes []summarizer.NoteRecord
				if ledger != nil {
					activeNotes = ledger.ActiveNotes(0, 0, counter)
				}
				applyCut := readAllowed && manifest.Boundary.PrefixCount > 0
				projected, _ := assembleProjectedMessages(
					raw, nil, manifest, entries, activeNotes, nil,
					summarizer.ModeFull, applyCut, readAllowed, scopeLabel, counter, seedMarkdown,
				)
				var total int64
				for _, msg := range projected {
					total += counter.CountMessage(msg)
				}
				return ContextUsage{
					InputTokens:              total,
					OperationalContextTokens: operationalContextTokens,
					Estimated:                !counter.Spec().Exact,
					CounterVersion:           formatCounterVersion(counter.Spec()),
				}
			}
			if resolveErr == nil && isLegacyCompactedTranscript(raw, sharedMem) {
				raw = contextMessages(raw, sharedMem)
			}
		}
	}

	if s.SessionMemory != nil {
		key := backstageKey{session: metadata.SessionID}
		if metadata.ParentID != "" {
			key.child = id
		}
		memory, extra, err := s.requestContext(ctx, id, key, metadata, raw)
		if err != nil {
			return ContextUsage{}
		}
		raw = withSharedContext(contextMessages(raw, memory), extra)
	}
	return ContextUsage{
		InputTokens:              providers.EstimateTokens(ai.Context{Messages: raw}),
		OperationalContextTokens: operationalContextTokens,
		Estimated:                true,
		CounterVersion:           defaultContextCounterVersion,
	}
}

type usageObserverKey struct{}

// WithContextUsage observes prepared requests and completed checkpoints.
// The observer may be called by Backstage and must not block execution.
func WithContextUsage(ctx context.Context, observe func(ContextUsage)) context.Context {
	return context.WithValue(ctx, usageObserverKey{}, observe)
}

func reportContextUsage(ctx context.Context, window summarizer.Window) {
	reportContextUsageValue(ctx, ContextUsageFromWindow(window))
}

func reportContextUsageValue(ctx context.Context, usage ContextUsage) {
	if observe, _ := ctx.Value(usageObserverKey{}).(func(ContextUsage)); observe != nil {
		observe(usage)
	}
}

type contextObservationKey struct{}

type contextObservation struct {
	request         providers.StreamRequest
	hydrate         func(context.Context, []ai.Message) ([]ai.Message, error)
	readToolAllowed bool
}

func (o contextObservation) clone() contextObservation {
	cp := o
	cp.request.Model = cloneModel(o.request.Model)
	cp.request.Context.Tools = CloneTools(o.request.Context.Tools)
	cp.request.Context.Messages = nil
	return cp
}

func (o contextObservation) measure(ctx context.Context, messages []ai.Message, model ai.Model, limit int64) (providers.StreamRequest, summarizer.Window, error) {
	request := o.request
	outgoing, err := o.hydrate(ctx, messages)
	if err != nil {
		return request, summarizer.Window{}, err
	}
	request.Context.Messages = outgoing
	return request, summarizer.Measure(request, model, limit), nil
}

func (o contextObservation) measureHydrated(
	ctx context.Context,
	messages []ai.Message,
	classCtx summarizer.ClassificationContext,
	model ai.Model,
	limit int64,
	counter summarizer.Counter,
	policy summarizer.BudgetPolicy,
	projectedOverhead int64,
	minimumOverhead int64,
	completed bool,
	allowEmergency bool,
) (providers.StreamRequest, HydratedMeasurement, error) {
	request := o.request
	outgoing, err := o.hydrate(ctx, messages)
	if err != nil {
		return request, HydratedMeasurement{}, err
	}
	request.Context.Messages = outgoing
	outClassCtx := classCtx
	outClassCtx.DurableTranscript = 0
	measurement, err := MeasureHydratedRequest(MeasureHydratedInput{
		Request:            request,
		Model:              model,
		ConfiguredLimit:    limit,
		Classification:     outClassCtx,
		Counter:            counter,
		Policy:             policy,
		ProjectedOverhead:  projectedOverhead,
		MinimumOverhead:    minimumOverhead,
		Completed:          completed,
		AllowEmergencyMove: allowEmergency,
	})
	if err != nil {
		return request, HydratedMeasurement{}, err
	}
	return request, measurement, nil
}

// PrepareContext uses the same observation for both the live request and the
// completed checkpoint. Media is resolved after selecting the covered prefix.
func (s *Service) PrepareContext(ctx context.Context, request *providers.StreamRequest, hydrate func(context.Context, []ai.Message) ([]ai.Message, error)) (err error) {
	defer func() {
		var limit contextWindowLimit
		if errors.Is(err, errWorkerBudget) || errors.As(err, &limit) {
			metadata, metadataErr := s.Metadata(ctx, request.Options.RunID)
			if metadataErr == nil && metadata.WorkContract != "" {
				err = fmt.Errorf("%w: %w: %w", errWorkIncomplete, err, agent.ErrRetry)
			}
		}
	}()
	raw := request.Context.Messages
	if s.ContextArchive == nil && s.SessionMemory == nil {
		messages, err := hydrate(ctx, raw)
		if err != nil {
			return err
		}
		request.Context.Messages = messages
		window := summarizer.Measure(*request, s.ModelInfo, s.effectiveConfiguredLimit(s.ModelInfo))
		reportContextUsage(ctx, window)
		s.setRunHeadroom(request.Options.RunID, max(0, window.InputLimit-window.InputTokens))
		return s.reserveContext(ctx, request, window)
	}
	if s.ContextArchive == nil {
		return s.prepareLegacyContext(ctx, request, hydrate)
	}
	return s.prepareContextMode(ctx, request, hydrate)
}

func (s *Service) prepareContextMode(ctx context.Context, request *providers.StreamRequest, hydrate func(context.Context, []ai.Message) ([]ai.Message, error)) error {
	raw := request.Context.Messages
	run := request.Options.RunID
	metadata, err := s.Metadata(ctx, run)
	if err != nil {
		return err
	}
	owner, err := s.contextOwner(ctx, metadata)
	if err != nil {
		return err
	}
	isChild := metadata.ParentID != ""
	key := backstageKey{session: owner.SessionID}
	if isChild {
		key.child = run
	}

	durable, hookResources := splitDurableAndHookMessages(ctx, raw, isChild)
	boardNotices := BoardNoticesFromContext(ctx)
	classCtx := s.buildClassificationContext(ctx, durable, isChild)
	readToolAllowed := s.isContextReadAllowed(run, metadata, request.Context.Tools)

	observation := contextObservation{
		request:         *request,
		hydrate:         hydrate,
		readToolAllowed: readToolAllowed,
	}.clone()
	observation.request.Context.SystemPrompt = applyRuntimeSessionContextGuidance(
		observation.request.Context.SystemPrompt,
		hasAdvertisedTool(request.Context.Tools, SessionContextNote),
		readToolAllowed && hasAdvertisedTool(request.Context.Tools, SessionContextReadToolName),
	)
	if recorded, ok := ctx.Value(contextObservationKey{}).(*contextObservation); ok {
		*recorded = observation
	}

	policy := summarizer.DefaultBudgetPolicy()
	modelSpec := s.ModelInfo
	if modelSpec.ID == "" {
		modelSpec = request.Model
	}
	configuredLimit := s.effectiveConfiguredLimit(modelSpec)
	counter := summarizer.NewLocalCounter(modelSpec.ID, policy)

	notesLedger, err := s.loadEffectiveNoteLedger(ctx, owner.SessionID)
	if err != nil {
		return err
	}
	activeNotes := notesLedger.ActiveNotes(0, 0, counter)
	queryTerms := extractQueryTerms(durable, classCtx)
	privateScope := summarizer.ContextScope{
		Workspace:    s.Workspace,
		SessionID:    owner.SessionID,
		PrivateRunID: run,
	}

	var pendingWarning *ContextWarning

	for urgentAttempts := 0; ; urgentAttempts++ {
		manifest, entries, scopeLabel, lineageCompatible, sharedMem, err := s.resolveRequestManifest(ctx, run, metadata, owner, durable)
		if err != nil {
			return err
		}
		seedMarkdown := ""
		if sharedMem.SeedMarkdown != "" && (lineageCompatible || metadata.ParentID != "") {
			seedMarkdown = sharedMem.SeedMarkdown
		}

		// Dual-read legacy fallback when no Context Mode manifest exists yet
		// (e.g. legacy manual compaction or pre-Context-Mode session memory).
		if manifest == nil && s.SessionMemory != nil && !isChild {
			if isLegacyCompactedTranscript(durable, sharedMem) || (canPublishContext(sharedMem.HeadRun, run, metadata.ContinuedFrom) && sharedMem.Coverage(durable).Count > 0) {
				legacyMsgs := append(contextMessages(durable, sharedMem), hookResources...)
				outgoing, meas, measErr := observation.measureHydrated(
					ctx, legacyMsgs, classCtx, modelSpec, configuredLimit, counter, policy, 0, 0, false, false,
				)
				if measErr != nil {
					return measErr
				}
				if meas.Window.InputTokens <= meas.Window.InputLimit {
					*request = outgoing
					reportContextUsageValue(ctx, meas.Usage)
					s.setRunHeadroom(run, max(0, meas.Window.InputLimit-meas.Window.InputTokens))
					return s.reserveContext(ctx, request, meas.Window)
				}
			}
		}

		// Gate prefix omission strictly on readToolAllowed (never apply an omitting
		// view requiring session_context_read when the tool is unauthorized/absent).
		applyPrefixCut := readToolAllowed && manifest != nil && manifest.Boundary.PrefixCount > 0
		currentPrefixCount := 0
		actualTailStart := 0
		actualPinnedIdx := -1
		if applyPrefixCut {
			currentPrefixCount = manifest.Boundary.PrefixCount
			actualTailStart = max(manifest.Boundary.TailStart, currentPrefixCount)
			if actualTailStart > len(durable) {
				actualTailStart = len(durable)
			}
			actualPinnedIdx = manifest.Boundary.PinnedRequestIndex
		}

		// Assemble and measure with ModeFull first.
		projected, stats := assembleProjectedMessages(
			durable, hookResources, manifest, entries, activeNotes, queryTerms,
			summarizer.ModeFull, applyPrefixCut, readToolAllowed, scopeLabel, counter, seedMarkdown,
		)
		outgoing, meas, err := observation.measureHydrated(
			ctx, projected, classCtx, modelSpec, configuredLimit, counter, policy, stats.Tokens, 0, false, false,
		)
		if err != nil {
			return err
		}

		fixedOverhead := computeFixedOverhead(outgoing, durable, classCtx, counter)
		_, minStats := assembleProjectedMessages(
			durable, hookResources, manifest, entries, activeNotes, queryTerms,
			summarizer.ModeMinimal, applyPrefixCut, readToolAllowed, scopeLabel, counter, seedMarkdown,
		)
		minOverhead := minStats.Tokens

		// Compute ideal tail cut against the current window and counter.
		// If the window expanded so the published manifest omits MORE than
		// needed to keep the protected intact tail, drop the stale reduced cut and
		// reconstruct the wider intact tail directly from durable transcript!
		idealSel, selErr := summarizer.SelectTail(summarizer.TailSelectionInput{
			Messages:           durable,
			Classification:     classCtx,
			Counter:            counter,
			Policy:             policy,
			ContextTokens:      meas.Window.OperationalContextTokens(),
			InputLimit:         meas.Window.InputLimit,
			FixedOverhead:      fixedOverhead,
			ProjectedOverhead:  stats.Tokens,
			MinimumOverhead:    minOverhead,
			Completed:          false,
			AllowEmergencyMove: false,
		})
		if selErr != nil {
			return selErr
		}

		if applyPrefixCut && manifest.Boundary.RewrittenMarker == "" && manifest.Boundary.PrefixCount > idealSel.PrefixCount && idealSel.Reason != summarizer.CutBlocked && !idealSel.Reduced {
			widerProjected, widerStats := assembleProjectedMessages(
				durable, hookResources, manifest, entries, activeNotes, queryTerms,
				summarizer.ModeFull, false, readToolAllowed, scopeLabel, counter, seedMarkdown,
			)
			widerOutgoing, widerMeas, widerErr := observation.measureHydrated(
				ctx, widerProjected, classCtx, modelSpec, configuredLimit, counter, policy, widerStats.Tokens, minOverhead, false, false,
			)
			if widerErr != nil {
				return widerErr
			}
			if widerMeas.Window.InputTokens <= widerMeas.Window.InputLimit {
				applyPrefixCut = false
				currentPrefixCount = 0
				actualTailStart = 0
				actualPinnedIdx = -1
				stats, outgoing, meas = widerStats, widerOutgoing, widerMeas
				fixedOverhead = computeFixedOverhead(outgoing, durable, classCtx, counter)
			} else if idealSel.PrefixCount > 0 {
				// Window expanded enough to restore part of the archived tail even if
				// full durable history still exceeds InputLimit: reconstruct durable
				// messages from idealSel.TailStart onward while advertising only
				// segments within [0, idealSel.PrefixCount).
				trimmedManifest := *manifest
				trimmedManifest.Boundary.PrefixCount = idealSel.PrefixCount
				trimmedManifest.Boundary.TailStart = idealSel.TailStart
				trimmedManifest.Boundary.PinnedRequestIndex = idealSel.PinnedRequestIndex
				trimmedManifest.Summary = summarizer.SummaryLayer{}
				var trimmedEntries []summarizer.IndexEntry
				var trimmedSegIDs []string
				for _, entry := range entries {
					if entry.EndOrdinal <= idealSel.PrefixCount {
						trimmedEntries = append(trimmedEntries, entry)
						trimmedSegIDs = append(trimmedSegIDs, entry.SegmentID)
					}
				}
				trimmedManifest.SegmentIDs = trimmedSegIDs
				partialProjected, partialStats := assembleProjectedMessages(
					durable, hookResources, &trimmedManifest, trimmedEntries, activeNotes, queryTerms,
					summarizer.ModeFull, true, readToolAllowed, scopeLabel, counter, seedMarkdown,
				)
				partialOutgoing, partialMeas, partialErr := observation.measureHydrated(
					ctx, partialProjected, classCtx, modelSpec, configuredLimit, counter, policy, partialStats.Tokens, minOverhead, false, false,
				)
				if partialErr != nil {
					return partialErr
				}
				if partialMeas.Window.InputTokens <= partialMeas.Window.InputLimit {
					currentPrefixCount = idealSel.PrefixCount
					actualTailStart = max(idealSel.TailStart, currentPrefixCount)
					if actualTailStart > len(durable) {
						actualTailStart = len(durable)
					}
					actualPinnedIdx = idealSel.PinnedRequestIndex
					stats, outgoing, meas = partialStats, partialOutgoing, partialMeas
					fixedOverhead = computeFixedOverhead(outgoing, durable, classCtx, counter)
				}
			}
		}

		// Progressive budget shedding (ModeFull -> ModeCompact -> ModeMinimal)
		// before ever touching the protected intact tail or triggering urgent work.
		if meas.Window.InputTokens > meas.Window.InputLimit && !stats.IsEmpty {
			for _, shedMode := range []summarizer.ProjectionMode{summarizer.ModeCompact, summarizer.ModeMinimal} {
				shedProjected, shedStats := assembleProjectedMessages(
					durable, hookResources, manifest, entries, activeNotes, queryTerms,
					shedMode, applyPrefixCut, readToolAllowed, scopeLabel, counter, seedMarkdown,
				)
				shedOutgoing, shedMeas, shedErr := observation.measureHydrated(
					ctx, shedProjected, classCtx, modelSpec, configuredLimit, counter, policy, shedStats.Tokens, minOverhead, false, false,
				)
				if shedErr != nil {
					return shedErr
				}
				stats, outgoing, meas = shedStats, shedOutgoing, shedMeas
				if meas.Window.InputTokens <= meas.Window.InputLimit {
					break
				}
			}
		}

		// Fast path / post-shedding / post-urgent success: request fits InputLimit.
		if meas.Window.InputTokens <= meas.Window.InputLimit {
			if pendingWarning != nil {
				s.emitRunContextWarning(ctx, run, isChild, *pendingWarning, currentPrefixCount)
			} else if applyPrefixCut {
				if warn := actualProjectionWarning(
					durable, classCtx, counter, meas.Window.TailTargetTokens,
					currentPrefixCount, actualTailStart, actualPinnedIdx, meas.Window.InputLimit,
				); warn != nil {
					s.emitRunContextWarning(ctx, run, isChild, *warn, currentPrefixCount)
				} else {
					s.clearRunContextWarning(run)
				}
			} else {
				s.clearRunContextWarning(run)
			}
			*request = outgoing
			if !isChild {
				reportContextUsageValue(ctx, meas.Usage)
			}
			s.setRunHeadroom(run, max(0, meas.Window.InputLimit-meas.Window.InputTokens))
			if err := s.reserveContext(ctx, request, meas.Window); err != nil {
				return err
			}
			if urgentAttempts == 0 && s.Backstage != nil {
				s.scheduleBackgroundObservation(
					ctx, key, run, owner.SessionID, isChild,
					observation, modelSpec, durable, hookResources, boardNotices,
					classCtx, notesLedger.Revision, manifest, idealSel,
					meas.Window, fixedOverhead, stats.Tokens, minOverhead,
					currentPrefixCount, readToolAllowed,
				)
			}
			return nil
		}

		// Request still exceeds InputLimit: evaluate urgent compaction / window limits.
		urgentSel, uErr := summarizer.SelectTail(summarizer.TailSelectionInput{
			Messages:           durable,
			Classification:     classCtx,
			Counter:            counter,
			Policy:             policy,
			ContextTokens:      meas.Window.OperationalContextTokens(),
			InputLimit:         meas.Window.InputLimit,
			FixedOverhead:      fixedOverhead,
			ProjectedOverhead:  minOverhead,
			MinimumOverhead:    minOverhead,
			Completed:          false,
			AllowEmergencyMove: true,
		})
		if uErr != nil {
			return uErr
		}

		if urgentSel.Reason == summarizer.CutBlocked {
			if warn := ContextWarningFromSelection(urgentSel, meas.Window.InputLimit); warn != nil {
				s.emitRunContextWarning(ctx, run, isChild, *warn, currentPrefixCount)
			}
			return contextWindowError(meas.Window)
		}

		if !readToolAllowed {
			s.emitRunContextWarning(ctx, run, isChild, ContextWarning{
				Message:    "Request exceeds effective input window and session_context_read is unavailable for this run.",
				Key:        "run_id",
				ID:         run,
				Code:       ContextWarningCodeWindowBlocked,
				InputLimit: meas.Window.InputLimit,
				Reason:     "session_context_read_unavailable",
				Action:     "switch to a model with a larger context window, raise limits.context_tokens, or enable session_context_read",
				Estimated:  !counter.Spec().Exact,
			}, currentPrefixCount)
			return contextWindowError(meas.Window)
		}

		if urgentAttempts >= 2 || s.Backstage == nil || urgentSel.PrefixCount == 0 || (applyPrefixCut && urgentSel.PrefixCount == currentPrefixCount) {
			if warn := ContextWarningFromSelection(urgentSel, meas.Window.InputLimit); warn != nil {
				s.emitRunContextWarning(ctx, run, isChild, *warn, currentPrefixCount)
			}
			return contextWindowError(meas.Window)
		}

		pendingWarning = ContextWarningFromSelection(urgentSel, meas.Window.InputLimit)
		obs := NewContextObservation(ContextObservation{
			RunID:             run,
			SessionID:         owner.SessionID,
			ChildRunID:        key.child,
			Model:             modelSpec,
			MaxTokens:         s.MaxTokens,
			SystemPrompt:      observation.request.Context.SystemPrompt,
			Tools:             observation.request.Context.Tools,
			DurableTranscript: durable,
			HookResources:     hookResources,
			BoardNotices:      boardNotices,
			NotesVersion:      notesLedger.Revision,
		})
		workDigest := s.workSupervisionDigest(ctx, run)
		dedupKey := fmt.Sprintf("urgent:%s:%d:%s:%d:%s:%d:%d:%s:%s",
			run, urgentSel.PrefixCount, urgentSel.PrefixDigest, notesLedger.Revision,
			modelSpec.ID, meas.Window.InputLimit, meas.Window.TailTargetTokens,
			formatCounterVersion(counter.Spec()), workDigest,
		)
		handle := s.Backstage.SubmitObservation(ctx, key, run, BackstageObserve, PriorityUrgent, dedupKey, func(jobCtx context.Context) error {
			published, changed, orgErr := s.organizeAndPublishContext(jobCtx, organizeScopeParams{
				obs:               obs,
				targetScope:       privateScope,
				headRun:           run,
				classCtx:          classCtx,
				contextTokens:     meas.Window.OperationalContextTokens(),
				inputLimit:        meas.Window.InputLimit,
				fixedOverhead:     fixedOverhead,
				projectedOverhead: minOverhead,
				minimumOverhead:   minOverhead,
				completed:         false,
				allowEmergency:    true,
				allowPrefixCut:    true,
				allowSummary:      s.Summarizer != nil,
				enforceNetGain:    true,
			})
			if orgErr != nil {
				return orgErr
			}
			if changed && published != nil && isChild && s.SessionMemory != nil && published.Boundary.PrefixCount > 0 {
				s.mirrorPrivateSessionMemory(jobCtx, run, *published, obs.DurableTranscript)
			}
			return nil
		})
		if handle == nil {
			return contextWindowError(meas.Window)
		}
		if waitErr := handle.Wait(ctx); waitErr != nil && !errors.Is(waitErr, records.ErrConflict) {
			s.emitRunContextWarning(ctx, run, isChild, ContextWarning{
				Message:    "Urgent context consolidation failed; preserving intact tail without corrupting published manifest.",
				Key:        "run_id",
				ID:         run,
				Code:       "summarizer_failed",
				InputLimit: meas.Window.InputLimit,
				Reason:     sanitizeWarningReason(waitErr),
				Action:     "retry with a healthy summarizer provider or a larger context window",
				Estimated:  !counter.Spec().Exact,
			}, currentPrefixCount)
			return fmt.Errorf("compact over-budget context: %w", waitErr)
		}
	}
}

// actualProjectionWarning reports a ContextWarning only when the active
// outgoing projection genuinely omitted prefix messages AND kept fewer
// eligible tail tokens than min(totalEligible, target).
func actualProjectionWarning(
	durable []ai.Message,
	classCtx summarizer.ClassificationContext,
	counter summarizer.Counter,
	target int64,
	prefixCount int,
	tailStart int,
	pinnedIdx int,
	inputLimit int64,
) *ContextWarning {
	if prefixCount <= 0 || target <= 0 {
		return nil
	}
	if tailStart < prefixCount {
		tailStart = prefixCount
	}
	if tailStart > len(durable) {
		tailStart = len(durable)
	}
	var totalEligible, retainedEligible int64
	for i, msg := range durable {
		origin := summarizer.ClassifyMessage(i, msg, classCtx)
		if !summarizer.IsEligibleOrigin(origin) {
			continue
		}
		toks := counter.CountMessage(msg)
		totalEligible += toks
		if i >= tailStart {
			retainedEligible += toks
		}
	}
	if retainedEligible >= min(totalEligible, target) {
		return nil
	}
	reason := summarizer.CutWindowConstrained
	if retainedEligible == 0 && pinnedIdx >= 0 {
		reason = summarizer.CutEmergencyArchive
	}
	return ContextWarningFromSelection(summarizer.TailSelection{
		PrefixCount:        prefixCount,
		TailStart:          tailStart,
		PinnedRequestIndex: pinnedIdx,
		TailTokens:         retainedEligible,
		TargetTokens:       target,
		RetainedTokens:     retainedEligible,
		Reason:             reason,
		Reduced:            true,
		Counter:            counter.Spec(),
	}, inputLimit)
}

func (s *Service) scheduleBackgroundObservation(
	ctx context.Context,
	key backstageKey,
	run string,
	sessionID string,
	isChild bool,
	observation contextObservation,
	modelSpec ai.Model,
	durable []ai.Message,
	hookResources []ai.Message,
	boardNotices []ai.Message,
	classCtx summarizer.ClassificationContext,
	notesRevision uint64,
	priorManifest *summarizer.Manifest,
	idealSel summarizer.TailSelection,
	window summarizer.Window,
	fixedOverhead int64,
	projectedOverhead int64,
	minimumOverhead int64,
	currentPrefixCount int,
	readToolAllowed bool,
) {
	if s.Backstage == nil || len(durable) == 0 {
		return
	}
	shouldConsolidate := window.ShouldCompact() &&
		readToolAllowed &&
		idealSel.PrefixCount > currentPrefixCount &&
		s.Summarizer != nil
	if shouldConsolidate {
		priorText := ""
		if priorManifest != nil {
			priorText = priorManifest.Summary.Content()
		}
		optionalCost := s.estimateCompactionCost(durable[currentPrefixCount:idealSel.PrefixCount], priorText)
		if !s.canRunOptionalBackground(ctx, run, window.InputTokens+window.OutputTokens, optionalCost) {
			shouldConsolidate = false
		}
	}

	// Below 60% without consolidation, avoid redundant background work if the
	// current manifest already covers the same durable transcript digest and notes.
	transcriptDigest := summarizer.PrefixDigest(durable, len(durable))
	privateScope := summarizer.ContextScope{
		Workspace:    s.Workspace,
		SessionID:    sessionID,
		PrivateRunID: run,
	}
	obs := NewContextObservation(ContextObservation{
		RunID:             run,
		SessionID:         sessionID,
		ChildRunID:        key.child,
		Model:             modelSpec,
		MaxTokens:         s.MaxTokens,
		SystemPrompt:      observation.request.Context.SystemPrompt,
		Tools:             observation.request.Context.Tools,
		DurableTranscript: durable,
		HookResources:     hookResources,
		BoardNotices:      boardNotices,
		NotesVersion:      notesRevision,
	})
	counter := summarizer.NewLocalCounter(modelSpec.ID, summarizer.DefaultBudgetPolicy())
	workDigest := s.workSupervisionDigest(ctx, run)
	dedupKey := fmt.Sprintf("observe:%s:%d:%s:%d:%t:%d:%s:%d:%d:%s:%s",
		run, len(durable), transcriptDigest, notesRevision, shouldConsolidate, idealSel.PrefixCount,
		modelSpec.ID, window.InputLimit, window.TailTargetTokens,
		formatCounterVersion(counter.Spec()), workDigest,
	)
	s.Backstage.SubmitObservation(ctx, key, run, BackstageObserve, PriorityBackground, dedupKey, func(jobCtx context.Context) error {
		published, changed, err := s.organizeAndPublishContext(jobCtx, organizeScopeParams{
			obs:               obs,
			targetScope:       privateScope,
			headRun:           run,
			classCtx:          classCtx,
			contextTokens:     window.OperationalContextTokens(),
			inputLimit:        window.InputLimit,
			fixedOverhead:     fixedOverhead,
			projectedOverhead: projectedOverhead,
			minimumOverhead:   minimumOverhead,
			completed:         false,
			allowEmergency:    false,
			allowPrefixCut:    shouldConsolidate,
			allowSummary:      shouldConsolidate,
			enforceNetGain:    true,
		})
		if err != nil {
			if errors.Is(err, summarizer.ErrSummaryNoNetGain) || errors.Is(err, records.ErrConflict) {
				return nil
			}
			return err
		}
		if changed && published != nil && isChild && s.SessionMemory != nil && published.Boundary.PrefixCount > 0 {
			s.mirrorPrivateSessionMemory(jobCtx, run, *published, obs.DurableTranscript)
		}
		return nil
	})
}

func (s *Service) mirrorPrivateSessionMemory(ctx context.Context, run string, manifest summarizer.Manifest, _ []ai.Message) {
	if s.SessionMemory == nil {
		return
	}
	for range 4 {
		priv, err := s.SessionMemory.ReadPrivate(ctx, run)
		if err != nil {
			return
		}
		priv.Markdown = manifest.Summary.Content()
		priv.Projection = summarizer.Projection{
			Count:  manifest.Boundary.PrefixCount,
			Digest: manifest.Boundary.PrefixDigest,
		}
		priv.Rewritten = summarizer.Projection{}
		if err := s.SessionMemory.CommitPrivate(ctx, run, priv); !errors.Is(err, records.ErrConflict) {
			return
		}
	}
}

func (s *Service) prepareLegacyContext(ctx context.Context, request *providers.StreamRequest, hydrate func(context.Context, []ai.Message) ([]ai.Message, error)) error {
	raw := request.Context.Messages
	run := request.Options.RunID
	metadata, err := s.Metadata(ctx, run)
	if err != nil {
		return err
	}
	owner, err := s.contextOwner(ctx, metadata)
	if err != nil {
		return err
	}
	key := backstageKey{session: owner.SessionID}
	if metadata.ParentID != "" {
		key.child = run
	}
	observation := contextObservation{request: *request, hydrate: hydrate}.clone()
	observation.request.Context.SystemPrompt = applyRuntimeSessionContextGuidance(
		observation.request.Context.SystemPrompt,
		hasAdvertisedTool(request.Context.Tools, SessionContextNote),
		false,
	)
	if recorded, ok := ctx.Value(contextObservationKey{}).(*contextObservation); ok {
		*recorded = observation
	}
	for attempts := 0; ; attempts++ {
		memory, extra, err := s.requestContext(ctx, run, key, metadata, raw)
		if err != nil {
			return err
		}
		messages := withSharedContext(contextMessages(raw, memory), extra)
		outgoing, window, err := observation.measure(ctx, messages, s.ModelInfo, s.effectiveConfiguredLimit(s.ModelInfo))
		if err != nil {
			return err
		}
		if window.InputTokens <= window.InputLimit {
			*request = outgoing
			if metadata.ParentID == "" {
				reportContextUsage(ctx, window)
			}
			s.setRunHeadroom(run, max(0, window.InputLimit-window.InputTokens))
			if err := s.reserveContext(ctx, request, window); err != nil {
				return err
			}
			if window.ShouldCompact() && attempts < 2 {
				s.scheduleProjection(ctx, key, run, memory, raw, window, false)
			}
			return nil
		}
		if attempts == 2 {
			return contextWindowError(window)
		}
		handle := s.scheduleProjection(ctx, key, run, memory, raw, window, true)
		if handle == nil {
			return contextWindowError(window)
		}
		if err := handle.Wait(ctx); err != nil && !errors.Is(err, records.ErrConflict) {
			return fmt.Errorf("compact over-budget context: %w", err)
		}
	}
}

type contextWindowLimit summarizer.Window

func (window contextWindowLimit) Error() string {
	return fmt.Sprintf("estimated input uses %d tokens with %d available in the context window", window.InputTokens, window.InputLimit)
}

func contextWindowError(window summarizer.Window) error {
	return contextWindowLimit(window)
}

func (s *Service) reserveContext(ctx context.Context, request *providers.StreamRequest, window summarizer.Window) error {
	if window.InputTokens > window.InputLimit {
		return contextWindowError(window)
	}
	request.Options.MaxTokens = window.OutputTokens
	if s.Work != nil {
		return s.Work.Charge(ctx, request.Options.RunID, window.InputTokens+window.OutputTokens)
	}
	return nil
}

func (w *Work) remainingBudget(ctx context.Context, id string) (remaining int64, bounded bool, err error) {
	if w == nil || w.MaxBudget <= 0 {
		return 0, false, nil
	}
	root := id
	for i := 0; i <= w.MaxDepth; i++ {
		child, err := w.child(ctx, root)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return 0, true, err
		}
		root = child.ParentID
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	used, ok := w.budget[root]
	if !ok {
		doc, err := w.Store.Get(ctx, "budgets", root)
		if err == nil {
			if err := json.Unmarshal(doc.Data, &used); err != nil {
				return 0, true, err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return 0, true, err
		}
	}
	return max(0, w.MaxBudget-used), true, nil
}

func (s *Service) canRunOptionalBackground(ctx context.Context, run string, foregroundReserve, optionalEstimate int64) bool {
	if s.Work == nil || s.Work.MaxBudget <= 0 {
		return true
	}
	remaining, bounded, err := s.Work.remainingBudget(ctx, run)
	if err != nil || !bounded {
		return err == nil
	}
	return remaining >= foregroundReserve+optionalEstimate
}

func (s *Service) estimateCompactionCost(messages []ai.Message, prior string) int64 {
	estimated := providers.EstimateTokens(ai.Context{SystemPrompt: prior, Messages: messages})
	return estimated + 1400
}

func (s *Service) requestContext(ctx context.Context, run string, key backstageKey, metadata Metadata, raw []ai.Message) (summarizer.Context, string, error) {
	shared, err := s.SessionMemory.Read(ctx, key.session)
	if err != nil {
		return shared, "", err
	}
	local, err := s.SessionMemory.ReadPrivate(ctx, run)
	if err != nil {
		return local, "", err
	}
	if key.child != "" {
		local.SeedMarkdown = shared.SeedMarkdown
		return local, shared.Markdown, nil
	}
	if !canPublishContext(shared.HeadRun, run, metadata.ContinuedFrom) {
		return local, "", nil
	}
	local.SeedMarkdown = shared.SeedMarkdown
	if local.Coverage(raw).Count > 0 {
		if local.Base != shared.ContentID() {
			return local, shared.Markdown, nil
		}
		return local, "", nil
	}
	// Shared coverage can be inherited by a continuation. The private record
	// keeps its own CAS version and can advance without changing session memory.
	return summarizer.Context{
		Markdown: shared.Markdown, SeedMarkdown: shared.SeedMarkdown,
		Projection: shared.Projection, Rewritten: shared.Rewritten,
		Version: local.Version, Base: shared.ContentID(),
	}, "", nil
}

func contextMessages(outgoing []ai.Message, memory summarizer.Context) []ai.Message {
	if memory.Markdown != "" {
		if coverage := memory.Coverage(outgoing); coverage.Count > 0 {
			outgoing = coverage.Apply(outgoing, memory.Markdown)
		} else if memory.Projection.Count == 0 && memory.Rewritten.Count == 0 {
			if len(outgoing) > 0 {
				previous, ok := summarizer.SummaryMarkdown(outgoing[0])
				if ok && strings.HasPrefix(memory.Markdown, previous) {
					outgoing = outgoing[1:]
				}
			}
			outgoing = withSharedContext(outgoing, memory.Markdown)
		}
	}
	return withSharedContext(outgoing, memory.SeedMarkdown)
}

func withSharedContext(messages []ai.Message, markdown string) []ai.Message {
	if markdown == "" {
		return messages
	}
	return append([]ai.Message{summarizer.SummaryMessage(markdown)}, messages...)
}

func (s *Service) scheduleProjection(ctx context.Context, key backstageKey, run string, memory summarizer.Context, raw []ai.Message, window summarizer.Window, urgent bool) *BackstageHandle {
	if s.Backstage == nil || s.Summarizer == nil {
		return nil
	}
	candidate := summarizer.Candidate(raw, false)
	if urgent || candidate.Count == 0 {
		candidate = summarizer.ActiveCandidate(raw)
	}
	priorCount := memory.Coverage(raw).Count
	if candidate.Count <= priorCount {
		return nil
	}
	priority := PriorityBackground
	if urgent {
		priority = PriorityUrgent
	} else {
		optionalCost := s.estimateCompactionCost(raw[priorCount:candidate.Count], memory.Markdown)
		if !s.canRunOptionalBackground(ctx, run, window.InputTokens+window.OutputTokens, optionalCost) {
			return nil
		}
	}
	snapshotRaw := CloneMessages(raw)
	dedupKey := fmt.Sprintf("observe:%s:%d:%s:%s", run, candidate.Count, candidate.Digest, memory.ContentID())
	return s.Backstage.SubmitObservation(ctx, key, run, BackstageObserve, priority, dedupKey, func(jobCtx context.Context) error {
		value, err := s.consolidateProjection(jobCtx, run, key, memory, candidate, snapshotRaw)
		if err != nil {
			return err
		}
		return s.SessionMemory.CommitPrivate(jobCtx, run, value)
	})
}

func (s *Service) consolidateProjection(ctx context.Context, run string, key backstageKey, memory summarizer.Context, candidate summarizer.Projection, raw []ai.Message) (summarizer.Context, error) {
	priorCount := memory.Coverage(raw).Count
	prior := memory.Markdown
	if priorCount == 0 && (memory.Projection.Count != 0 || memory.Rewritten.Count != 0) {
		prior = ""
	}
	thread := key.session
	if key.child != "" {
		thread += "\x00" + key.child
	}
	markdown, err := s.summarize(ctx, run, thread, prior, raw[priorCount:candidate.Count])
	if err != nil {
		return memory, err
	}
	before := providers.EstimateTokens(ai.Context{Messages: contextMessages(raw, memory)})
	after := providers.EstimateTokens(ai.Context{Messages: candidate.Apply(raw, markdown)})
	if after >= before {
		return memory, errors.New("summary did not reduce the input window")
	}
	memory.Markdown = markdown
	memory.Projection = candidate
	memory.Rewritten = summarizer.Projection{}
	return memory, nil
}

func (s *Service) workSupervisionDigest(ctx context.Context, run string) string {
	if s == nil || s.Work == nil || strings.TrimSpace(run) == "" {
		return ""
	}
	workSnap, supProj, err := LoadWorkContext(ctx, s.Work, run)
	if err != nil {
		return "err"
	}
	payload := struct {
		Rev      uint64
		Tasks    int
		TaskList any
		Plan     *DelegationPlan
		Sup      SupervisionSnapshot
	}{
		Rev:      workSnap.Revision,
		Tasks:    len(workSnap.Tasks.Tasks),
		TaskList: workSnap.Tasks.Tasks,
		Plan:     workSnap.Plan,
		Sup:      supProj.Snapshot,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum[:8])
}

func (s *Service) finishContext(ctx context.Context, run string, metadata Metadata, raw []ai.Message, observation contextObservation) {
	// Never promote a child's private projection into the shared root session.
	if s.Backstage == nil || metadata.ParentID != "" || observation.hydrate == nil {
		return
	}
	key := backstageKey{session: metadata.SessionID}
	snapshotRaw := CloneMessages(raw)
	snapshotObs := observation.clone()
	policy := summarizer.DefaultBudgetPolicy()
	modelSpec := s.ModelInfo
	if modelSpec.ID == "" {
		modelSpec = snapshotObs.request.Model
	}
	counter := summarizer.NewLocalCounter(modelSpec.ID, policy)
	window := summarizer.MeasureWithPolicy(snapshotObs.request, modelSpec, s.effectiveConfiguredLimit(modelSpec), counter, policy)
	var notesRev uint64
	if ledger, err := s.loadEffectiveNoteLedger(ctx, metadata.SessionID); err == nil && ledger != nil {
		notesRev = ledger.Revision
	}
	workDigest := s.workSupervisionDigest(ctx, run)
	dedupKey := fmt.Sprintf("settled:%s:%d:%s:%s:%d:%d:%s:%d:%s",
		run, len(snapshotRaw), summarizer.PrefixDigest(snapshotRaw, len(snapshotRaw)),
		modelSpec.ID, window.InputLimit, window.TailTargetTokens,
		formatCounterVersion(counter.Spec()), notesRev, workDigest,
	)
	handle := s.Backstage.SubmitObservation(ctx, key, run, BackstageSettled, PriorityBackground, dedupKey, func(jobCtx context.Context) error {
		if s.ContextArchive != nil {
			return s.settleContextMode(jobCtx, key, run, snapshotRaw, snapshotObs)
		}
		return s.settleLegacyContext(jobCtx, key, run, snapshotRaw, snapshotObs)
	})
	if s.WaitForContext && handle != nil {
		_ = handle.Wait(ctx)
	}
}

func (s *Service) settleContextMode(ctx context.Context, key backstageKey, run string, raw []ai.Message, observation contextObservation) error {
	session := key.session
	var seedMarkdown string
	if s.SessionMemory != nil {
		shared, err := s.SessionMemory.Read(ctx, session)
		if err != nil || shared.HeadRun != run {
			return err
		}
		seedMarkdown = shared.SeedMarkdown
	}

	rootScope := summarizer.ContextScope{
		Workspace: s.Workspace,
		SessionID: session,
	}
	privateScope := summarizer.ContextScope{
		Workspace:    s.Workspace,
		SessionID:    session,
		PrivateRunID: run,
	}

	policy := summarizer.DefaultBudgetPolicy()
	modelSpec := s.ModelInfo
	if modelSpec.ID == "" {
		modelSpec = observation.request.Model
	}
	counter := summarizer.NewLocalCounter(modelSpec.ID, policy)
	classCtx := s.buildClassificationContext(ctx, raw, false)

	privManifest, privEntries, err := s.loadManifestWithIndex(ctx, privateScope)
	if err != nil {
		return err
	}
	rootManifest, rootEntries, err := s.loadManifestWithIndex(ctx, rootScope)
	if err != nil {
		return err
	}

	// Choose the best compatible manifest to measure the completed checkpoint.
	activeManifest := rootManifest
	activeEntries := rootEntries
	scopeLabel := "root_shared"
	if isManifestCompatibleWithTranscript(privManifest, s.Workspace, session, raw) &&
		(activeManifest == nil || !isManifestCompatibleWithTranscript(activeManifest, s.Workspace, session, raw) ||
			privManifest.Boundary.PrefixCount >= activeManifest.Boundary.PrefixCount) {
		activeManifest = privManifest
		activeEntries = privEntries
		scopeLabel = "root_private"
	} else if !isManifestCompatibleWithTranscript(activeManifest, s.Workspace, session, raw) {
		activeManifest = nil
		activeEntries = nil
	}

	notesLedger, err := s.loadEffectiveNoteLedger(ctx, session)
	if err != nil {
		return err
	}
	activeNotes := notesLedger.ActiveNotes(0, 0, counter)

	configuredLimit := s.effectiveConfiguredLimit(modelSpec)
	applyCut := observation.readToolAllowed && activeManifest != nil && activeManifest.Boundary.PrefixCount > 0
	projected, stats := assembleProjectedMessages(
		raw, nil, activeManifest, activeEntries, activeNotes, nil,
		summarizer.ModeFull, applyCut, observation.readToolAllowed, scopeLabel, counter, seedMarkdown,
	)
	outgoing, meas, err := observation.measureHydrated(
		ctx, projected, classCtx, modelSpec, configuredLimit, counter, policy, stats.Tokens, 0, true, false,
	)
	if err != nil {
		return err
	}
	reportContextUsageValue(ctx, meas.Usage)

	fixedOverhead := computeFixedOverhead(outgoing, raw, classCtx, counter)
	shouldCompact := meas.Window.ShouldCompact()
	allowEmergency := meas.Window.InputTokens > meas.Window.InputLimit

	sel, err := summarizer.SelectTail(summarizer.TailSelectionInput{
		Messages:           raw,
		Classification:     classCtx,
		Counter:            counter,
		Policy:             policy,
		ContextTokens:      meas.Window.OperationalContextTokens(),
		InputLimit:         meas.Window.InputLimit,
		FixedOverhead:      fixedOverhead,
		ProjectedOverhead:  stats.Tokens,
		MinimumOverhead:    0,
		Completed:          true,
		AllowEmergencyMove: allowEmergency,
	})
	if err != nil {
		return err
	}

	var reusable *reusableSummaryHint
	if isManifestCompatibleWithTranscript(privManifest, s.Workspace, session, raw) {
		reusable = s.buildReusableSummaryHint(ctx, privateScope, privManifest)
	}

	allowPrefixCut := observation.readToolAllowed && sel.PrefixCount > 0 && (shouldCompact || (reusable != nil && reusable.prefixCount == sel.PrefixCount))
	allowSummary := allowPrefixCut && shouldCompact && s.Summarizer != nil
	if allowSummary {
		priorPrefix := 0
		priorText := ""
		if rootManifest != nil && isManifestCompatibleWithTranscript(rootManifest, s.Workspace, session, raw) {
			priorPrefix = rootManifest.Boundary.PrefixCount
			priorText = rootManifest.Summary.Content()
		}
		if sel.PrefixCount > priorPrefix {
			optionalCost := s.estimateCompactionCost(raw[priorPrefix:sel.PrefixCount], priorText)
			if !s.canRunOptionalBackground(ctx, run, meas.Window.InputTokens+meas.Window.OutputTokens, optionalCost) {
				allowSummary = false
				allowPrefixCut = reusable != nil && reusable.prefixCount == sel.PrefixCount
			}
		}
	}

	obs := NewContextObservation(ContextObservation{
		RunID:             run,
		SessionID:         session,
		Model:             modelSpec,
		MaxTokens:         s.MaxTokens,
		SystemPrompt:      observation.request.Context.SystemPrompt,
		Tools:             observation.request.Context.Tools,
		DurableTranscript: raw,
		NotesVersion:      notesLedger.Revision,
	})

	published, changed, orgErr := s.organizeAndPublishContext(ctx, organizeScopeParams{
		obs:               obs,
		targetScope:       rootScope,
		headRun:           run,
		classCtx:          classCtx,
		contextTokens:     meas.Window.OperationalContextTokens(),
		inputLimit:        meas.Window.InputLimit,
		fixedOverhead:     fixedOverhead,
		projectedOverhead: stats.Tokens,
		minimumOverhead:   0,
		completed:         true,
		allowEmergency:    allowEmergency,
		allowPrefixCut:    allowPrefixCut,
		allowSummary:      allowSummary,
		enforceNetGain:    true,
		reusable:          reusable,
	})
	if orgErr != nil && !errors.Is(orgErr, summarizer.ErrSummaryNoNetGain) {
		return orgErr
	}
	if !changed || published == nil {
		return nil
	}

	// Keep SessionMemory compatibility mirror synchronized with the published
	// root Manifest without racing a newer winning HeadRun.
	if s.SessionMemory != nil {
		updatedNotes, _ := s.loadEffectiveNoteLedger(ctx, session)
		var remaining []summarizer.NoteRecord
		if updatedNotes != nil {
			remaining = updatedNotes.ActiveNotes(0, 0, counter)
		}
		derived := summarizer.RenderDerivedMarkdown(*published, remaining)
		for range 4 {
			shared, readErr := s.SessionMemory.Read(ctx, session)
			if readErr != nil || shared.HeadRun != run {
				break
			}
			shared.Markdown = derived
			if published.Boundary.PrefixCount > 0 {
				shared.Projection = summarizer.Projection{
					Count:  published.Boundary.PrefixCount,
					Digest: published.Boundary.PrefixDigest,
				}
				shared.Rewritten = summarizer.Projection{}
			}
			if commitErr := s.SessionMemory.Commit(ctx, session, shared); !errors.Is(commitErr, records.ErrConflict) {
				break
			}
		}
	}

	s.materializeContextDirect(ctx, session)

	if shouldCompact && published.Boundary.PrefixCount > 0 && ctx.Value(usageObserverKey{}) != nil {
		_, pubEntries, _ := s.loadManifestWithIndex(ctx, rootScope)
		updatedNotes, _ := s.loadEffectiveNoteLedger(ctx, session)
		var remaining []summarizer.NoteRecord
		if updatedNotes != nil {
			remaining = updatedNotes.ActiveNotes(0, 0, counter)
		}
		compactedMsgs, compactedStats := assembleProjectedMessages(
			raw, nil, published, pubEntries, remaining, nil,
			summarizer.ModeFull, observation.readToolAllowed, observation.readToolAllowed, "root_shared", counter, seedMarkdown,
		)
		if _, compactedMeas, measErr := observation.measureHydrated(
			ctx, compactedMsgs, classCtx, modelSpec, configuredLimit, counter, policy, compactedStats.Tokens, 0, true, false,
		); measErr == nil {
			reportContextUsageValue(ctx, compactedMeas.Usage)
		}
	}
	return nil
}

func (s *Service) settleLegacyContext(ctx context.Context, key backstageKey, run string, raw []ai.Message, observation contextObservation) error {
	session := key.session
	shared, err := s.SessionMemory.Read(ctx, session)
	if err != nil || shared.HeadRun != run {
		return err
	}
	local, err := s.SessionMemory.ReadPrivate(ctx, run)
	if err != nil {
		return err
	}
	effective := shared
	if local.Base == shared.ContentID() && local.Coverage(raw).Count > shared.Coverage(raw).Count {
		effective.Markdown, effective.Projection, effective.Rewritten = local.Markdown, local.Projection, local.Rewritten
	}
	configuredLimit := s.effectiveConfiguredLimit(s.ModelInfo)
	_, window, err := observation.measure(ctx, contextMessages(raw, effective), s.ModelInfo, configuredLimit)
	if err != nil {
		return err
	}
	reportContextUsage(ctx, window)
	candidate := summarizer.Candidate(raw, true)
	var summaryErr error
	priorCount := effective.Coverage(raw).Count
	if window.ShouldCompact() && candidate.Count > priorCount {
		optionalCost := s.estimateCompactionCost(raw[priorCount:candidate.Count], effective.Markdown)
		if s.canRunOptionalBackground(ctx, run, window.InputTokens+window.OutputTokens, optionalCost) {
			effective, summaryErr = s.consolidateProjection(ctx, run, key, effective, candidate, raw)
		}
	}
	if effective.ContentID() == shared.ContentID() {
		return summaryErr
	}
	if err := s.SessionMemory.Commit(ctx, session, effective); err != nil {
		return errors.Join(summaryErr, err)
	}
	s.materializeContextDirect(ctx, session)
	if summaryErr == nil && window.ShouldCompact() && ctx.Value(usageObserverKey{}) != nil {
		if _, compacted, err := observation.measure(ctx, contextMessages(raw, effective), s.ModelInfo, configuredLimit); err == nil {
			reportContextUsage(ctx, compacted)
		}
	}
	return summaryErr
}

// materializeContext schedules context.md mirror publication/repair onto
// Backstage when available (off the execution hot path), executing directly
// when already running inside that session's Backstage lane or when Backstage
// is not configured.
func (s *Service) materializeContext(ctx context.Context, session string) {
	s.scheduleMaterialize(ctx, session)
}

func (s *Service) scheduleMaterialize(ctx context.Context, session string) *BackstageHandle {
	if (s.SessionMemory == nil && s.ContextArchive == nil) || session == "" {
		return nil
	}
	key := backstageKey{session: session}
	if s.Backstage == nil || s.Backstage.inLane(ctx, key) {
		s.materializeContextDirect(ctx, session)
		return nil
	}
	return s.Backstage.SubmitObservation(ctx, key, "", BackstageMaterialize, PriorityBackground, "", func(jobCtx context.Context) error {
		s.materializeContextDirect(jobCtx, session)
		return nil
	})
}

func (s *Service) materializeContextDirect(ctx context.Context, session string) {
	if s.SessionMemory == nil || s.SessionMemory.File == nil {
		return
	}
	if s.ContextArchive != nil {
		rootScope := summarizer.ContextScope{
			Workspace: s.Workspace,
			SessionID: session,
		}
		manifest, err := s.ContextArchive.GetManifest(ctx, rootScope)
		if err == nil {
			// Preserve legacy manual Compact() output until Stage 08 migrates Compact().
			shared, _ := s.SessionMemory.Read(ctx, session)
			if shared.CommitID == "" || manifest.Boundary.PrefixCount > 0 {
				ledger, _ := s.loadEffectiveNoteLedger(ctx, session)
				var activeNotes []summarizer.NoteRecord
				if ledger != nil {
					activeNotes = ledger.ActiveNotes(0, 0, summarizer.NewLocalCounter(s.ModelInfo.ID, summarizer.DefaultBudgetPolicy()))
				}
				derived := summarizer.RenderDerivedMarkdown(manifest, activeNotes)
				if writeErr := s.SessionMemory.File.WriteContext(ctx, session, derived); writeErr != nil && !errors.Is(writeErr, context.Canceled) {
					emitContextWarning(ctx, ContextWarning{
						Message: "publish context.md from canonical manifest",
						Key:     "session_id",
						ID:      session,
						Code:    "mirror_failed",
						Reason:  writeErr.Error(),
					})
				}
				return
			}
		}
	}
	if err := s.SessionMemory.Materialize(ctx, session); err != nil && !errors.Is(err, context.Canceled) {
		emitContextWarning(ctx, ContextWarning{
			Message: "publish context.md from canonical memory",
			Key:     "session_id",
			ID:      session,
			Code:    "mirror_failed",
			Reason:  err.Error(),
		})
	}
}

func (s *Service) summarize(ctx context.Context, run, session, prior string, messages []ai.Message) (string, error) {
	if s.SummaryTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.SummaryTimeout)
		defer cancel()
	}
	spec := s.ModelInfo
	model := ai.Model{ID: s.Model, Provider: ai.ProviderID(s.Provider), ContextWindow: spec.ContextWindow, MaxTokens: spec.MaxTokens}
	request := providers.StreamRequest{Model: model, Options: providers.StreamOptions{
		RunID: run, SessionID: fmt.Sprintf("compaction-%x", sha256.Sum256([]byte(s.Workspace+"\x00"+session))), TurnID: "compaction", MaxTokens: 4096,
	}}
	window := summarizer.Measure(request, spec, s.effectiveConfiguredLimit(spec))
	request.Options.MaxTokens = min(window.OutputTokens, 1400, max(64, window.InputLimit/4))
	return summarizer.Consolidate(ctx, limitedSummarizer{service: s, id: run, base: s.Summarizer}, request, window.InputLimit, strings.TrimSpace(prior), messages)
}
