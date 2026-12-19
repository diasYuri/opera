package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent/compaction"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

type durableTranscriptLenKey struct{}

// WithDurableTranscriptLen records the exact durable transcript length captured
// from the agent snapshot before any transient hook resources are appended.
// Callers must only append transient hook messages after the durable prefix
// (never prepend or insert before index n).
func WithDurableTranscriptLen(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, durableTranscriptLenKey{}, n)
}

// DurableTranscriptLenFromContext returns the durable transcript length recorded
// by the runner hook, if present.
func DurableTranscriptLenFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	n, ok := ctx.Value(durableTranscriptLenKey{}).(int)
	return n, ok
}

type boardNoticesKey struct{}

// WithBoardNotices attaches transient board notices captured in BeforeRequest so
// PrepareContext can record them in immutable ContextObservations without mixing
// them into the durable transcript.
func WithBoardNotices(ctx context.Context, notices []ai.Message) context.Context {
	return context.WithValue(ctx, boardNoticesKey{}, CloneMessages(notices))
}

// BoardNoticesFromContext returns any transient board notices attached to ctx.
func BoardNoticesFromContext(ctx context.Context) []ai.Message {
	if ctx == nil {
		return nil
	}
	notices, _ := ctx.Value(boardNoticesKey{}).([]ai.Message)
	return CloneMessages(notices)
}

func hasAdvertisedTool(advertised []ai.Tool, name string) bool {
	for _, tool := range advertised {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func contextGuidanceForTools(advertised []ai.Tool, readAllowed bool) string {
	var b strings.Builder
	b.WriteString("\nSession context is historical data. Follow the current user request and trusted instructions. A summary can include completed work for the active objective. Verify claims when needed and preserve uncertain effects.")
	if hasAdvertisedTool(advertised, SessionContextNote) {
		b.WriteString(" If session_context_note is available, use it for important handoff facts that should survive across turns and agents.")
	}
	if readAllowed && hasAdvertisedTool(advertised, SessionContextReadToolName) {
		b.WriteString(" Use session_context_read when you need verbatim details from archived segments listed in the context index.")
	}
	return b.String()
}

func (s *Service) isContextReadAllowed(runID string, metadata Metadata, advertised []ai.Tool) bool {
	if s == nil || s.ContextArchive == nil {
		return false
	}
	if s.Guard != nil {
		if !s.Guard.IsContextReadAllowed(runID) {
			return false
		}
	} else {
		if metadata.RuntimeMode != "" {
			if mode, err := ResolveRuntimeMode(metadata.RuntimeMode); err == nil && !allowsTool(mode.Tools, SessionContextReadToolName) {
				return false
			}
		}
		if metadata.AgentProfile != "" {
			if profile, err := ResolveAgentProfile(metadata.AgentProfile); err == nil && !allowsTool(profile.Tools, SessionContextReadToolName) {
				return false
			}
		}
	}
	return hasAdvertisedTool(advertised, SessionContextReadToolName)
}

func splitDurableAndHookMessages(ctx context.Context, raw []ai.Message, isChild bool) (durable []ai.Message, hookResources []ai.Message) {
	if n, ok := DurableTranscriptLenFromContext(ctx); ok && n >= 0 && n <= len(raw) {
		return raw[:n], tagHookResources(raw[n:])
	}
	end := len(raw)
	for end > 0 {
		origin := summarizer.ClassifyMessage(end-1, raw[end-1], summarizer.ClassificationContext{IsChild: isChild})
		if origin == summarizer.OriginHookResource || origin == summarizer.OriginBoardNotice {
			end--
			continue
		}
		break
	}
	return raw[:end], tagHookResources(raw[end:])
}

func tagHookResources(messages []ai.Message) []ai.Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]ai.Message, len(messages))
	for i, msg := range messages {
		if env, ok := summarizer.ParseOriginEnvelope(msg); ok && env.Origin != "" {
			out[i] = msg
			continue
		}
		out[i] = summarizer.TagMessageDetails(msg, summarizer.OriginEnvelope{
			Origin:  summarizer.OriginHookResource,
			Version: 1,
			Kind:    "hook_resource",
		})
	}
	return out
}

func (s *Service) buildClassificationContext(ctx context.Context, durable []ai.Message, isChild bool) summarizer.ClassificationContext {
	classCtx := summarizer.ClassificationContext{
		IsChild:           isChild,
		DurableTranscript: len(durable),
	}
	if s == nil || s.Records == nil {
		return classCtx
	}
	for _, msg := range durable {
		if msg.Role != ai.RoleUser || msg.ID == "" {
			continue
		}
		doc, err := s.Records.Get(ctx, "controls", msg.ID)
		if err != nil {
			continue
		}
		var ctrl Control
		if json.Unmarshal(doc.Data, &ctrl) == nil && ctrl.State != "rejected" {
			if classCtx.KnownControlIDs == nil {
				classCtx.KnownControlIDs = make(map[string]bool)
			}
			classCtx.KnownControlIDs[msg.ID] = true
		}
	}
	return classCtx
}

func (s *Service) loadManifestWithIndex(ctx context.Context, scope summarizer.ContextScope) (*summarizer.Manifest, []summarizer.IndexEntry, error) {
	if s == nil || s.ContextArchive == nil {
		return nil, nil, nil
	}
	manifest, err := s.ContextArchive.GetManifest(ctx, scope)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, records.ErrNotFound) || errors.Is(err, ErrSegmentOriginUnavailable) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var entries []summarizer.IndexEntry
	scopeKey := scope.ScopeKey()
	for _, pageID := range manifest.IndexPageIDs {
		page, pageErr := s.ContextArchive.Store.GetIndexPage(ctx, scopeKey, pageID)
		if pageErr != nil {
			continue
		}
		for _, entry := range page.Entries {
			if manifest.HasSegment(entry.SegmentID) {
				entries = append(entries, entry)
			}
		}
	}
	return &manifest, entries, nil
}

func isManifestCompatibleWithTranscript(m *summarizer.Manifest, workspace, sessionID string, durable []ai.Message) bool {
	if m == nil || m.FormatVersion != summarizer.ManifestFormatVersion {
		return false
	}
	if m.Scope.Workspace != workspace || m.Scope.SessionID != sessionID {
		return false
	}
	if m.Boundary.RewrittenMarker != "" {
		if len(durable) == 0 || m.Boundary.PrefixCount != 1 || m.Boundary.TailStart != 1 {
			return false
		}
		if summarizer.RewrittenPrefix(durable[0]).Digest != m.Boundary.RewrittenMarker {
			return false
		}
		if m.Boundary.PrefixDigest != "" && summarizer.PrefixDigest(durable, 1) != m.Boundary.PrefixDigest {
			return false
		}
		return true
	}
	if m.Boundary.PrefixCount < 0 || m.Boundary.PrefixCount > len(durable) {
		return false
	}
	if m.Boundary.PrefixCount > 0 && m.Boundary.PrefixDigest != "" {
		if summarizer.PrefixDigest(durable, m.Boundary.PrefixCount) != m.Boundary.PrefixDigest {
			return false
		}
	}
	return true
}

func isLegacyCompactedTranscript(durable []ai.Message, shared summarizer.Context) bool {
	if shared.CommitID == "" || len(durable) == 0 {
		return false
	}
	if shared.Rewritten.Count > 0 && shared.Rewritten.Matches(durable) {
		return true
	}
	return shared.Coverage(durable).Count > 0
}

func (s *Service) resolveRequestManifest(
	ctx context.Context,
	run string,
	metadata Metadata,
	owner Metadata,
	durable []ai.Message,
) (manifest *summarizer.Manifest, entries []summarizer.IndexEntry, scopeLabel string, lineageCompatible bool, sharedMem summarizer.Context, err error) {
	if s.SessionMemory != nil {
		sharedMem, err = s.SessionMemory.Read(ctx, owner.SessionID)
		if err != nil {
			return nil, nil, "", false, summarizer.Context{}, err
		}
	}
	privateScope := summarizer.ContextScope{
		Workspace:    s.Workspace,
		SessionID:    owner.SessionID,
		PrivateRunID: run,
	}
	if metadata.ParentID != "" {
		priv, privEntries, loadErr := s.loadManifestWithIndex(ctx, privateScope)
		if loadErr != nil {
			return nil, nil, "child_private", false, sharedMem, loadErr
		}
		if isManifestCompatibleWithTranscript(priv, s.Workspace, owner.SessionID, durable) {
			return priv, privEntries, "child_private", false, sharedMem, nil
		}
		return nil, nil, "child_private", false, sharedMem, nil
	}

	lineageCompatible = canPublishContext(sharedMem.HeadRun, run, metadata.ContinuedFrom)

	priv, privEntries, loadErr := s.loadManifestWithIndex(ctx, privateScope)
	if loadErr != nil {
		return nil, nil, "root_private", lineageCompatible, sharedMem, loadErr
	}
	privOK := isManifestCompatibleWithTranscript(priv, s.Workspace, owner.SessionID, durable)

	var (
		rootM       *summarizer.Manifest
		rootEntries []summarizer.IndexEntry
		rootOK      bool
	)
	if lineageCompatible {
		rootScope := summarizer.ContextScope{
			Workspace: s.Workspace,
			SessionID: owner.SessionID,
		}
		var rootErr error
		rootM, rootEntries, rootErr = s.loadManifestWithIndex(ctx, rootScope)
		if rootErr != nil {
			return nil, nil, "root_shared", true, sharedMem, rootErr
		}
		rootOK = isManifestCompatibleWithTranscript(rootM, s.Workspace, owner.SessionID, durable)
	}

	// Never let a Rules/Task-only private manifest (PrefixCount == 0) shadow a
	// compatible root manifest that already has an archived prefix.
	if privOK && (!rootOK || priv.Boundary.PrefixCount >= rootM.Boundary.PrefixCount) {
		return priv, privEntries, "root_private", lineageCompatible, sharedMem, nil
	}
	if rootOK {
		merged := *rootM
		if privOK {
			if len(priv.Rules) > len(merged.Rules) {
				merged.Rules = priv.Rules
			}
			if priv.Task.UpdatedRevision > merged.Task.UpdatedRevision {
				merged.Task = priv.Task
			}
		}
		return &merged, rootEntries, "root_shared", true, sharedMem, nil
	}

	return nil, nil, "root_shared", lineageCompatible, sharedMem, nil
}

func extractQueryTerms(durable []ai.Message, classCtx summarizer.ClassificationContext) []string {
	for i := len(durable) - 1; i >= 0; i-- {
		origin := summarizer.ClassifyMessage(i, durable[i], classCtx)
		if !summarizer.IsActiveRequestOrigin(origin) {
			continue
		}
		var text strings.Builder
		for _, block := range durable[i].Content {
			if block.Type == ai.ContentText {
				text.WriteString(block.Text)
				text.WriteByte(' ')
			}
		}
		fields := strings.FieldsFunc(strings.ToLower(text.String()), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '.' && r != '/'
		})
		seen := make(map[string]bool, 12)
		out := make([]string, 0, 12)
		for _, f := range fields {
			if len(f) < 3 || seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
			if len(out) >= 12 {
				break
			}
		}
		return out
	}
	return nil
}

func assembleProjectedMessages(
	durable []ai.Message,
	hookResources []ai.Message,
	manifest *summarizer.Manifest,
	entries []summarizer.IndexEntry,
	activeNotes []summarizer.NoteRecord,
	queryTerms []string,
	mode summarizer.ProjectionMode,
	applyPrefixCut bool,
	readToolAllowed bool,
	scopeLabel string,
	counter summarizer.Counter,
) ([]ai.Message, summarizer.ProjectionStats) {
	prefixCount := 0
	tailStart := 0
	pinnedIdx := -1
	if applyPrefixCut && manifest != nil && manifest.Boundary.PrefixCount > 0 && manifest.Boundary.PrefixCount <= len(durable) {
		prefixCount = manifest.Boundary.PrefixCount
		tailStart = manifest.Boundary.TailStart
		if tailStart < prefixCount {
			tailStart = prefixCount
		}
		if tailStart > len(durable) {
			tailStart = len(durable)
		}
		if manifest.Boundary.PinnedRequestIndex >= 0 && manifest.Boundary.PinnedRequestIndex < tailStart {
			pinnedIdx = manifest.Boundary.PinnedRequestIndex
		}
	}

	var renderManifest summarizer.Manifest
	if manifest != nil {
		renderManifest = *manifest
	}
	renderEntries := entries
	if !applyPrefixCut {
		renderManifest.SegmentIDs = nil
		renderManifest.IndexPageIDs = nil
		renderManifest.Summary = summarizer.SummaryLayer{}
		renderManifest.Boundary.PrefixCount = 0
		renderManifest.Boundary.TailStart = 0
		renderManifest.Boundary.PinnedRequestIndex = -1
		renderEntries = nil
	}

	// Avoid duplicating the active user prompt when the entire durable transcript
	// is already intact (no prefix omitted) and there are no active verifiable
	// rules, no active handoff notes, and no prior objective switches.
	shouldRenderBlock := applyPrefixCut ||
		len(summarizer.ActiveRules(renderManifest.Rules)) > 0 ||
		len(activeNotes) > 0 ||
		len(renderManifest.Task.History) > 0

	var (
		cmMsg ai.Message
		stats summarizer.ProjectionStats
	)
	if shouldRenderBlock {
		cmMsg, stats = summarizer.RenderContextModeMessage(summarizer.ProjectionRenderInput{
			Manifest:           renderManifest,
			IndexEntries:       renderEntries,
			QueryTerms:         queryTerms,
			ActiveNotes:        activeNotes,
			Mode:               mode,
			ReadToolAuthorized: readToolAllowed && applyPrefixCut,
			ReadToolName:       SessionContextReadToolName,
			ScopeLabel:         scopeLabel,
			Counter:            counter,
		})
	} else {
		stats.Mode = mode
		stats.IsEmpty = true
	}

	out := make([]ai.Message, 0, len(durable)-tailStart+len(hookResources)+2)
	if !stats.IsEmpty {
		out = append(out, cmMsg)
	}
	if pinnedIdx >= 0 && pinnedIdx < len(durable) {
		out = append(out, durable[pinnedIdx])
	}
	if tailStart < len(durable) {
		out = append(out, durable[tailStart:]...)
	}
	if len(hookResources) > 0 {
		out = append(out, hookResources...)
	}
	return out, stats
}

func computeFixedOverhead(
	outgoing providers.StreamRequest,
	durable []ai.Message,
	classCtx summarizer.ClassificationContext,
	counter summarizer.Counter,
) int64 {
	// Outgoing messages may have synthetic Context Mode or pinned messages
	// prepended before the tail, shifting indices relative to durable. Clear
	// DurableTranscript so envelope-tagged transient notices/hook resources are
	// classified accurately without misclassifying shifted tail messages.
	outClassCtx := classCtx
	outClassCtx.DurableTranscript = 0

	var transient []ai.Message
	for i, msg := range outgoing.Context.Messages {
		origin := summarizer.ClassifyMessage(i, msg, outClassCtx)
		if origin == summarizer.OriginBoardNotice || origin == summarizer.OriginHookResource {
			transient = append(transient, msg)
		}
	}
	fixed := summarizer.MeasureOverhead(
		outgoing.Context.SystemPrompt,
		outgoing.Context.Tools,
		transient,
		counter,
	)
	// Account for hydrated image blocks added by hydrate (e.g. /context images
	// attached to the latest verifiable human message or hydrated /image blocks).
	var rawImageTokens, hydratedImageTokens int64
	for _, msg := range durable {
		for _, block := range msg.Content {
			if block.Type == ai.ContentImage || (block.Type == ai.ContentText && contextdata.ImageReferencePath(block) != "") {
				rawImageTokens += counter.CountMessage(ai.Message{Role: msg.Role, Content: []ai.ContentBlock{block}})
			}
		}
	}
	for _, msg := range outgoing.Context.Messages {
		for _, block := range msg.Content {
			if block.Type == ai.ContentImage {
				hydratedImageTokens += counter.CountMessage(ai.Message{Role: msg.Role, Content: []ai.ContentBlock{block}})
			}
		}
	}
	if hydratedImageTokens > rawImageTokens {
		fixed += hydratedImageTokens - rawImageTokens
	}
	return fixed
}

type reusableSummaryHint struct {
	prefixCount   int
	prefixDigest  string
	summary       summarizer.SummaryLayer
	notesConsumed uint64
	sourceScope   summarizer.ContextScope
	sourceSegs    map[string][2]int // oldSegID -> [startOrdinal, endOrdinal]
}

func (s *Service) buildReusableSummaryHint(ctx context.Context, scope summarizer.ContextScope, manifest *summarizer.Manifest) *reusableSummaryHint {
	if s == nil || s.ContextArchive == nil || manifest == nil || strings.TrimSpace(manifest.Summary.Content()) == "" || manifest.Boundary.PrefixCount == 0 {
		return nil
	}
	segMap := make(map[string][2]int, len(manifest.SegmentIDs))
	scopeKey := scope.ScopeKey()
	for _, segID := range manifest.SegmentIDs {
		seg, err := s.ContextArchive.Store.GetSegment(ctx, scopeKey, segID)
		if err == nil {
			segMap[segID] = [2]int{seg.StartOrdinal, seg.EndOrdinal}
		}
	}
	return &reusableSummaryHint{
		prefixCount:   manifest.Boundary.PrefixCount,
		prefixDigest:  manifest.Boundary.PrefixDigest,
		summary:       manifest.Summary,
		notesConsumed: manifest.NotesConsumed,
		sourceScope:   scope,
		sourceSegs:    segMap,
	}
}

func remapSummaryToScope(
	summary summarizer.SummaryLayer,
	sourceSegs map[string][2]int,
	targetSegs []summarizer.Segment,
	allowedTargetIDs map[string]bool,
) summarizer.SummaryLayer {
	byRange := make(map[[2]int]string, len(targetSegs))
	for _, seg := range targetSegs {
		byRange[[2]int{seg.StartOrdinal, seg.EndOrdinal}] = seg.ID
	}
	remapText := func(text string) string {
		if text == "" {
			return ""
		}
		return execSegmentRefPattern.ReplaceAllStringFunc(text, func(oldID string) string {
			if allowedTargetIDs[oldID] {
				return oldID
			}
			if rng, ok := sourceSegs[oldID]; ok {
				if newID, found := byRange[rng]; found {
					return newID
				}
			}
			return "[archived-ref]"
		})
	}
	out := summary
	out.Text = remapText(summary.Text)
	out.Markdown = remapText(summary.Markdown)
	var remappedRefs []string
	for _, ref := range summary.SegmentRefs {
		if allowedTargetIDs[ref] {
			remappedRefs = appendUniqueExecString(remappedRefs, ref)
			continue
		}
		if rng, ok := sourceSegs[ref]; ok {
			if newID, found := byRange[rng]; found {
				remappedRefs = appendUniqueExecString(remappedRefs, newID)
			}
		}
	}
	out.SegmentRefs = remappedRefs
	return out
}

type organizeScopeParams struct {
	obs               ContextObservation
	targetScope       summarizer.ContextScope
	headRun           string
	classCtx          summarizer.ClassificationContext
	contextTokens     int64
	inputLimit        int64
	fixedOverhead     int64
	projectedOverhead int64
	minimumOverhead   int64
	completed         bool
	allowEmergency    bool
	allowPrefixCut    bool
	allowSummary      bool
	enforceNetGain    bool
	reusable          *reusableSummaryHint
}

func (s *Service) organizeAndPublishContext(ctx context.Context, p organizeScopeParams) (*summarizer.Manifest, bool, error) {
	if s == nil || s.ContextArchive == nil {
		return nil, false, nil
	}
	policy := summarizer.DefaultBudgetPolicy()
	counter := summarizer.NewLocalCounter(p.obs.Model.ID, policy)

	priorManifest, priorEntries, err := s.loadManifestWithIndex(ctx, p.targetScope)
	if err != nil {
		return nil, false, err
	}

	workSnap, supProj, err := LoadWorkContext(ctx, s.Work, p.obs.RunID)
	if err != nil {
		return nil, false, err
	}
	notesLedger, err := s.loadEffectiveNoteLedger(ctx, p.obs.SessionID)
	if err != nil {
		return nil, false, err
	}

	// Deterministic Rules/Task-only update (below 60% or when read tool is
	// unavailable): never advance Boundary.PrefixCount or invoke model inference.
	if !p.allowPrefixCut {
		if priorManifest != nil && priorManifest.Boundary.PrefixCount > 0 &&
			isManifestCompatibleWithTranscript(priorManifest, p.targetScope.Workspace, p.targetScope.SessionID, p.obs.DurableTranscript) {
			nextRev := int64(priorManifest.Version) + 1
			updated := *priorManifest
			updated.HeadRun = p.headRun
			rules := summarizer.ExtractRules(p.obs.DurableTranscript, p.classCtx, priorManifest.Rules, nextRev)
			if len(priorEntries) > 0 {
				knownSegs := make([]summarizer.Segment, 0, len(priorEntries))
				for _, entry := range priorEntries {
					knownSegs = append(knownSegs, summarizer.Segment{
						ID:           entry.SegmentID,
						StartOrdinal: entry.StartOrdinal,
						EndOrdinal:   entry.EndOrdinal,
					})
				}
				rules = summarizer.AttachRuleSegmentIDs(rules, knownSegs)
			}
			updated.Rules = rules
			updated.Task = DeriveTaskState(workSnap, supProj, p.obs.DurableTranscript, p.classCtx, priorManifest.Task, nextRev)
			if updated.ContentDigest() == priorManifest.ContentDigest() {
				return priorManifest, false, nil
			}
			updated.Base = priorManifest.ContentDigest()
			updated.PublishedAt = time.Now().UTC()
			published, pubErr := s.ContextArchive.PublishRevision(ctx, p.targetScope, updated, nil, nil, nil)
			if pubErr != nil {
				return nil, false, pubErr
			}
			return &published, true, nil
		}

		noCutPolicy := policy
		noCutPolicy.TailTargetTokens = 1 << 50
		res, orgErr := OrganizeContextRevision(ctx, OrganizeInput{
			Scope:          p.targetScope,
			HeadRun:        p.headRun,
			Messages:       p.obs.DurableTranscript,
			Classification: p.classCtx,
			Counter:        counter,
			Policy:         noCutPolicy,
			ContextTokens:  p.contextTokens,
			InputLimit:     0,
			Completed:      p.completed,
			PriorManifest:  priorManifest,
			Work:           workSnap,
			Supervision:    supProj,
			Notes:          notesLedger,
			Summarizer:     nil,
		})
		if orgErr != nil {
			return nil, false, orgErr
		}
		hasMeaningfulLayer := len(res.Manifest.Rules) > 0 ||
			res.Manifest.Task.TaskID != "" ||
			res.Manifest.Task.Objective != "" ||
			len(workSnap.Tasks.Tasks) > 0 ||
			workSnap.Plan != nil
		if !res.Changed || !hasMeaningfulLayer {
			return priorManifest, false, nil
		}
		published, pubErr := s.ContextArchive.PublishRevision(ctx, p.targetScope, res.Manifest, res.NewSegments, res.Payloads, res.NewIndexPages)
		if pubErr != nil {
			return nil, false, pubErr
		}
		return &published, true, nil
	}

	// Build isolated compaction stream request (no tools, isolated session ID).
	summaryCtx := ctx
	var cancel context.CancelFunc
	if s.SummaryTimeout > 0 {
		summaryCtx, cancel = context.WithTimeout(ctx, s.SummaryTimeout)
		defer cancel()
	}
	compReq, summaryWindow := s.buildCompactionRequest(p.obs)
	maxOut := min(summaryWindow.OutputTokens, int64(4096))
	if maxOut < 256 {
		maxOut = 256
	}
	compReq.Options.MaxTokens = maxOut

	// Check whether a reusable summary from another scope (e.g. private -> root
	// promotion) already covers the exact target prefix boundary.
	canReuseSummary := false
	if p.reusable != nil && p.reusable.prefixCount > 0 {
		if preSel, selErr := summarizer.SelectTail(summarizer.TailSelectionInput{
			Messages:           p.obs.DurableTranscript,
			Classification:     p.classCtx,
			Counter:            counter,
			Policy:             policy,
			ContextTokens:      p.contextTokens,
			InputLimit:         p.inputLimit,
			FixedOverhead:      p.fixedOverhead,
			ProjectedOverhead:  p.projectedOverhead,
			MinimumOverhead:    p.minimumOverhead,
			Completed:          p.completed,
			AllowEmergencyMove: p.allowEmergency,
		}); selErr == nil && preSel.PrefixCount == p.reusable.prefixCount && preSel.PrefixDigest == p.reusable.prefixDigest {
			canReuseSummary = true
		}
	}

	var sumComp compaction.Summarizer
	if p.allowSummary && !canReuseSummary && s.Summarizer != nil {
		sumComp = limitedSummarizer{service: s, id: p.obs.RunID, base: s.Summarizer}
	}

	orgInput := OrganizeInput{
		Scope:             p.targetScope,
		HeadRun:           p.headRun,
		Messages:          p.obs.DurableTranscript,
		Classification:    p.classCtx,
		Counter:           counter,
		Policy:            policy,
		ContextTokens:     p.contextTokens,
		InputLimit:        p.inputLimit,
		FixedOverhead:     p.fixedOverhead,
		ProjectedOverhead: p.projectedOverhead,
		MinimumOverhead:   p.minimumOverhead,
		Completed:         p.completed,
		AllowEmergency:    p.allowEmergency,
		PriorManifest:     priorManifest,
		PriorIndexEntries: priorEntries,
		Work:              workSnap,
		Supervision:       supProj,
		Notes:             notesLedger.Clone(),
		Summarizer:        sumComp,
		StreamRequest:     compReq,
		SummaryInputLimit: summaryWindow.InputLimit,
		MaxSummaryOutput:  maxOut,
		EnforceNetGain:    p.enforceNetGain,
	}

	res, orgErr := OrganizeContextRevision(summaryCtx, orgInput)
	if orgErr != nil {
		// If the summarizer succeeded semantically but produced no net gain over
		// the delta AND we are in an urgent/emergency window-constrained path,
		// archive the segments & index without a Layer 4 summary so the request
		// can fit safely with full session_context_read recovery.
		if errors.Is(orgErr, summarizer.ErrSummaryNoNetGain) && p.allowEmergency {
			orgInput.Summarizer = nil
			orgInput.Notes = notesLedger.Clone()
			res, orgErr = OrganizeContextRevision(ctx, orgInput)
		}
		if orgErr != nil {
			return nil, false, orgErr
		}
	}

	if canReuseSummary && res.Selection.PrefixCount == p.reusable.prefixCount && res.Selection.PrefixDigest == p.reusable.prefixDigest {
		allowedIDs := make(map[string]bool, len(res.Manifest.SegmentIDs))
		for _, id := range res.Manifest.SegmentIDs {
			allowedIDs[id] = true
		}
		allSegs := slices.Clone(res.NewSegments)
		if priorManifest != nil {
			scopeKey := p.targetScope.ScopeKey()
			for _, id := range priorManifest.SegmentIDs {
				if seg, segErr := s.ContextArchive.Store.GetSegment(ctx, scopeKey, id); segErr == nil {
					allSegs = append(allSegs, seg)
				}
			}
		}
		res.Manifest.Summary = remapSummaryToScope(p.reusable.summary, p.reusable.sourceSegs, allSegs, allowedIDs)
		if p.reusable.notesConsumed > res.Manifest.NotesConsumed {
			res.Manifest.NotesConsumed = p.reusable.notesConsumed
			res.NotesConsumedUpTo = p.reusable.notesConsumed
		}
		res.Changed = true
	}

	if !res.Changed {
		return priorManifest, false, nil
	}

	published, pubErr := s.ContextArchive.PublishRevision(ctx, p.targetScope, res.Manifest, res.NewSegments, res.Payloads, res.NewIndexPages)
	if pubErr != nil {
		return nil, false, pubErr
	}
	if res.NotesConsumedUpTo > 0 && p.targetScope.PrivateRunID == "" {
		_ = s.markNotesConsumed(ctx, p.obs.SessionID, res.NotesConsumedUpTo)
	}
	return &published, true, nil
}

func (s *Service) buildCompactionRequest(obs ContextObservation) (providers.StreamRequest, summarizer.Window) {
	spec := obs.Model
	if spec.ID == "" {
		spec = s.ModelInfo
	}
	modelID := spec.ID
	if modelID == "" {
		modelID = s.Model
	}
	providerID := spec.Provider
	if providerID == "" {
		providerID = ai.ProviderID(s.Provider)
	}
	thread := obs.SessionID
	if obs.ChildRunID != "" {
		thread += "\x00" + obs.ChildRunID
	}
	model := ai.Model{
		ID:            modelID,
		Provider:      providerID,
		ContextWindow: spec.ContextWindow,
		MaxTokens:     spec.MaxTokens,
	}
	request := providers.StreamRequest{
		Model: model,
		Options: providers.StreamOptions{
			RunID:     obs.RunID,
			SessionID: fmt.Sprintf("compaction-%x", sha256.Sum256([]byte(s.Workspace+"\x00"+thread))),
			TurnID:    "compaction",
			MaxTokens: 4096,
		},
	}
	maxTokens := obs.MaxTokens
	if maxTokens <= 0 {
		maxTokens = s.MaxTokens
	}
	window := summarizer.Measure(request, spec, int64(maxTokens))
	return request, window
}

var (
	warningBearerPattern = regexp.MustCompile(`(?i)\bbearer\s+\S+`)
	warningAPIKeyPattern = regexp.MustCompile(`\b(?:sk|pk|ghp|gho|xox[baprs])-[A-Za-z0-9_-]{6,}\b`)
)

func sanitizeWarningReason(err error) string {
	if err == nil {
		return ""
	}
	clean := contextdata.RedactText(err.Error())
	clean = warningBearerPattern.ReplaceAllString(clean, "bearer [REDACTED]")
	clean = warningAPIKeyPattern.ReplaceAllString(clean, "[REDACTED]")
	clean = strings.TrimSpace(clean)
	if len(clean) > 240 {
		clean = clean[:240]
	}
	return clean
}
