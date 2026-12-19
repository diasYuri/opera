package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/compaction"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

const (
	compactionArchiveBucket   = "compactions"
	compactionArchiveFormatV2 = 2
)

// CompactResult describes the outcome of a manual compaction command
// (/compact or opera compact <run-id>).
type CompactResult struct {
	RunID             string `json:"run_id"`
	SessionID         string `json:"session_id,omitempty"`
	Compacted         bool   `json:"compacted"`
	NoEligiblePrefix  bool   `json:"no_eligible_prefix,omitempty"`
	ReusedSummary     bool   `json:"reused_summary,omitempty"`
	ResumedJournal    bool   `json:"resumed_journal,omitempty"`
	Message           string `json:"message"`
	PrefixCount       int    `json:"prefix_count,omitempty"`
	TailStart         int    `json:"tail_start,omitempty"`
	TailTokens        int64  `json:"tail_tokens,omitempty"`
	Reduced           bool   `json:"reduced,omitempty"`
	Warning           string `json:"warning,omitempty"`
	CheckpointVersion uint64 `json:"checkpoint_version,omitempty"`
	ArchiveKey        string `json:"archive_key,omitempty"`
}

type compactionArchive struct {
	FormatVersion int `json:"format_version,omitempty"`
	Before        agent.Snapshot
	Compaction    compaction.Result
	State         string
	// The canonical commit and rewritten checkpoint each carry evidence of
	// their result, so a retry can resume across either write boundary.
	Session       string
	MemoryVersion uint64

	PrefixCount   int      `json:"prefix_count,omitempty"`
	PrefixDigest  string   `json:"prefix_digest,omitempty"`
	TailStart     int      `json:"tail_start,omitempty"`
	TailDigest    string   `json:"tail_digest,omitempty"`
	MarkerDigest  string   `json:"marker_digest,omitempty"`
	TailTokens    int64    `json:"tail_tokens,omitempty"`
	ReusedSummary bool     `json:"reused_summary,omitempty"`
	LegacyGap     bool     `json:"legacy_gap,omitempty"`
	SegmentIDs    []string `json:"segment_ids,omitempty"`
}

type preparedCompactionManifest struct {
	manifest      summarizer.Manifest
	newSegments   []summarizer.Segment
	payloads      map[string]string
	newIndexPages []summarizer.IndexPage
	notesConsumed uint64
}

// Compact performs manual compaction on a completed main conversation
// checkpoint while preserving the protected 20k-token tail.
// Returning nil when there is no eligible prefix is intentional (no-op).
func (s *Service) Compact(ctx context.Context, id string) error {
	_, err := s.CompactWithResult(ctx, id)
	return err
}

// CompactWithResult executes manual compaction through an explicit Backstage
// command job (when configured) and returns structured outcome details.
func (s *Service) CompactWithResult(ctx context.Context, id string) (CompactResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := s.register(id, cancel, ctx, "compaction"); err != nil {
		return CompactResult{}, err
	}
	defer s.unregister(id, nil)
	view, err := s.checkpointForCompaction(ctx, id, true)
	if err != nil {
		return CompactResult{}, err
	}
	session := view.Metadata.SessionID
	var res CompactResult
	err = s.runOnCompactionLane(ctx, session, id, func(ctx context.Context) error {
		raw := view.Snapshot.Agent.Transcript

		// 1. Resume/finalize a checkpoint already rewritten by either a legacy
		// single-message compaction or a V2 marker+tail compaction.
		if view.Snapshot.Version > 0 {
			prevKey := fmt.Sprintf("%s:%d", id, view.Snapshot.Version-1)
			prevArchive, prevVersion, readErr := s.readCompactionArchive(ctx, prevKey)
			if readErr != nil {
				return readErr
			}
			if prevArchive.Session == session && prevArchive.matchesRewrite(view.Snapshot) {
				alreadyCommitted := prevArchive.State == "committed"
				if err := s.finishCompactionArchive(ctx, prevKey, prevArchive, prevVersion); err != nil {
					return err
				}
				s.materializeContext(ctx, session)
				msg := "Resumed and committed pending compaction; the original prefix is archived."
				if alreadyCommitted {
					msg = "Compaction already committed; context mirror refreshed."
				}
				res = CompactResult{
					RunID:             id,
					SessionID:         session,
					Compacted:         true,
					ResumedJournal:    true,
					ReusedSummary:     prevArchive.ReusedSummary,
					PrefixCount:       prevArchive.PrefixCount,
					TailStart:         prevArchive.TailStart,
					TailTokens:        prevArchive.TailTokens,
					CheckpointVersion: view.Snapshot.Version,
					ArchiveKey:        prevKey,
					Message:           msg,
				}
				return nil
			}
		}

		key := fmt.Sprintf("%s:%d", id, view.Snapshot.Version)
		archive, version, err := s.readCompactionArchive(ctx, key)
		if err != nil {
			return err
		}
		memory, err := s.SessionMemory.Read(ctx, session)
		if err != nil {
			return err
		}

		// 2. Resume a published journal without re-running inference.
		if archive.State == "published" || memory.CommitID == key {
			if err := s.applyArchivedCompaction(ctx, key, archive, version); err != nil {
				return err
			}
			res = CompactResult{
				RunID:             id,
				SessionID:         session,
				Compacted:         true,
				ResumedJournal:    true,
				ReusedSummary:     archive.ReusedSummary,
				PrefixCount:       archive.PrefixCount,
				TailStart:         archive.TailStart,
				TailTokens:        archive.TailTokens,
				CheckpointVersion: archive.Before.Version + 1,
				ArchiveKey:        key,
				Message:           "Resumed and committed pending compaction; the original prefix is archived.",
			}
			return nil
		}

		if err := s.useCompletedHead(ctx, id, view.Metadata); err != nil {
			return err
		}
		memory, err = s.SessionMemory.Read(ctx, session)
		if err != nil {
			return err
		}
		if memory.HeadRun != id {
			return errContextLineage
		}
		if memory.CommitID == key {
			archive, version, err = s.readCompactionArchive(ctx, key)
			if err != nil {
				return err
			}
			if err := s.applyArchivedCompaction(ctx, key, archive, version); err != nil {
				return err
			}
			res = CompactResult{
				RunID:             id,
				SessionID:         session,
				Compacted:         true,
				ResumedJournal:    true,
				ReusedSummary:     archive.ReusedSummary,
				PrefixCount:       archive.PrefixCount,
				TailStart:         archive.TailStart,
				TailTokens:        archive.TailTokens,
				CheckpointVersion: archive.Before.Version + 1,
				ArchiveKey:        key,
				Message:           "Resumed and committed pending compaction; the original prefix is archived.",
			}
			return nil
		}

		// Complete any prior uncommitted journal referenced by memory before starting a new one.
		if err := s.completePriorCompaction(ctx, memory.CommitID); err != nil {
			return err
		}

		var pendingManifest *preparedCompactionManifest
		resumedPrepared := archive.Session == session && archive.MemoryVersion == memory.Version && archive.State == "prepared"
		if !resumedPrepared {
			prepared, prepErr := s.prepareManualCompaction(ctx, id, session, key, view, memory)
			if prepErr != nil {
				return prepErr
			}
			if prepared.noOp != nil {
				res = *prepared.noOp
				return nil
			}
			archive = prepared.archive
			pendingManifest = prepared.manifest
			if err := s.SessionMemory.Store.CAS(ctx, compactionArchiveBucket, key, version, archive); err != nil {
				return fmt.Errorf("prepare compaction archive: %w", err)
			}
			version++
		} else if s.ContextArchive != nil && archive.PrefixCount > 0 {
			// Reconstruct the manifest candidate deterministically without inference
			// so a retry after a crash between prepared and PublishRevision stays complete.
			var rebuildErr error
			pendingManifest, rebuildErr = s.rebuildManifestForPreparedArchive(ctx, key, archive, view)
			if rebuildErr != nil {
				return fmt.Errorf("rebuild compaction manifest: %w", rebuildErr)
			}
		}

		markdown, err := archive.markdown()
		if err != nil {
			return err
		}

		// Persist durable segments, index pages, and rewritten manifest BEFORE
		// committing SessionMemory or rewriting the Y checkpoint.
		if s.ContextArchive != nil && pendingManifest != nil {
			if err := s.publishPreparedCompactionManifest(ctx, session, id, archive.MarkerDigest, *pendingManifest); err != nil {
				return fmt.Errorf("publish context archive compaction: %w", err)
			}
		}

		memory.Markdown = markdown
		memory.CommitID = key
		if archive.PrefixCount > 0 && archive.PrefixDigest != "" {
			memory.Projection = summarizer.Projection{Count: archive.PrefixCount, Digest: archive.PrefixDigest}
		} else {
			memory.Projection = summarizer.Candidate(raw, true)
		}
		memory.Rewritten = summarizer.RewrittenPrefix(archive.Compaction.Messages[0])
		if err := s.SessionMemory.Commit(ctx, session, memory); err != nil {
			return fmt.Errorf("publish canonical compaction: %w", err)
		}
		if err := s.applyArchivedCompaction(ctx, key, archive, version); err != nil {
			return err
		}

		msg := "Compacted; the original prefix is archived while recent context is preserved."
		if resumedPrepared {
			msg = "Resumed and committed pending compaction; the original prefix is archived."
		} else if archive.ReusedSummary {
			msg = "Compacted using existing summary; the original prefix is archived while recent context is preserved."
		}
		res = CompactResult{
			RunID:             id,
			SessionID:         session,
			Compacted:         true,
			ReusedSummary:     archive.ReusedSummary,
			ResumedJournal:    resumedPrepared,
			PrefixCount:       archive.PrefixCount,
			TailStart:         archive.TailStart,
			TailTokens:        archive.TailTokens,
			CheckpointVersion: archive.Before.Version + 1,
			ArchiveKey:        key,
			Message:           msg,
		}
		return nil
	})
	return res, err
}

type preparedCompaction struct {
	noOp     *CompactResult
	archive  compactionArchive
	manifest *preparedCompactionManifest
}

func (s *Service) prepareManualCompaction(
	ctx context.Context,
	id, session, archiveKey string,
	view sessionCheckpoint,
	memory summarizer.Context,
) (preparedCompaction, error) {
	raw := view.Snapshot.Agent.Transcript
	policy := summarizer.DefaultBudgetPolicy()
	modelSpec := s.ModelInfo
	if modelSpec.ID == "" {
		modelSpec.ID = s.Model
	}
	counter := summarizer.NewLocalCounter(modelSpec.ID, policy)
	classCtx := s.buildClassificationContext(ctx, raw, false)

	obs := ContextObservation{
		RunID:             id,
		SessionID:         session,
		Model:             modelSpec,
		MaxTokens:         s.MaxTokens,
		DurableTranscript: raw,
	}
	compReq, summaryWindow := s.buildCompactionRequest(obs)
	fixedOverhead := summarizer.MeasureOverhead(compReq.Context.SystemPrompt, compReq.Context.Tools, nil, counter)

	if len(raw) > 0 && !summarizer.Settled(raw) {
		return preparedCompaction{}, errors.New("compaction requires settled tool calls")
	}

	sel, err := summarizer.SelectTail(summarizer.TailSelectionInput{
		Messages:       raw,
		Classification: classCtx,
		Counter:        counter,
		Policy:         policy,
		ContextTokens:  summaryWindow.OperationalContextTokens(),
		InputLimit:     summaryWindow.InputLimit,
		FixedOverhead:  fixedOverhead,
		Completed:      true,
	})
	if err != nil {
		return preparedCompaction{}, err
	}

	// No eligible prefix (conversation <= effective tail target or no settled prefix before tail):
	// return informative no-op with ZERO inference, ZERO archive, and unchanged version.
	if sel.PrefixCount == 0 {
		msg := fmt.Sprintf("Nothing to compact: conversation fits within the protected %s-token tail (estimated).", formatTokenCount(sel.TargetTokens))
		if sel.Warning != "" {
			msg = msg + " " + sel.Warning
		}
		return preparedCompaction{
			noOp: &CompactResult{
				RunID:             id,
				SessionID:         session,
				Compacted:         false,
				NoEligiblePrefix:  true,
				TailStart:         sel.TailStart,
				TailTokens:        sel.TailTokens,
				Reduced:           sel.Reduced,
				Warning:           sel.Warning,
				CheckpointVersion: view.Snapshot.Version,
				Message:           msg,
			},
		}, nil
	}

	if s.ContextArchive == nil {
		return s.prepareLegacyManualCompaction(ctx, id, session, view, memory, sel, counter, classCtx, policy)
	}

	rootScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: session}
	privateScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: session, PrivateRunID: id}

	rootManifest, rootEntries, err := s.loadManifestWithIndex(ctx, rootScope)
	if err != nil {
		return preparedCompaction{}, err
	}
	privManifest, _, err := s.loadManifestWithIndex(ctx, privateScope)
	if err != nil {
		return preparedCompaction{}, err
	}

	workSnap, supProj, err := LoadWorkContext(ctx, s.Work, id)
	if err != nil {
		return preparedCompaction{}, err
	}
	notesLedger, err := s.loadEffectiveNoteLedger(ctx, session)
	if err != nil {
		return preparedCompaction{}, err
	}

	// Reuse an existing valid automatic Context Mode summary covering the exact
	// same prefix boundary without paying for another model inference.
	var (
		reused       bool
		reusedHint   *reusableSummaryHint
		reusedFromID *summarizer.Manifest
	)
	if isExactReusableManifest(rootManifest, s.Workspace, session, raw, sel) {
		reused = true
		reusedFromID = rootManifest
	} else if isExactReusableManifest(privManifest, s.Workspace, session, raw, sel) {
		reused = true
		reusedHint = s.buildReusableSummaryHint(ctx, privateScope, privManifest)
	}

	if !reused && s.Summarizer == nil {
		return preparedCompaction{}, errors.New("summarizer unavailable")
	}

	var (
		summaryMarkdown string
		targetManifest  summarizer.Manifest
		newSegments     []summarizer.Segment
		payloads        map[string]string
		newIndexPages   []summarizer.IndexPage
		notesConsumed   uint64
		legacyGap       bool
	)

	if reusedFromID != nil {
		summaryMarkdown = strings.TrimSpace(reusedFromID.Summary.Content())
		targetManifest = *reusedFromID
		legacyGap = reusedFromID.Boundary.LegacyGap
		notesConsumed = reusedFromID.NotesConsumed
	} else {
		summaryCtx := ctx
		var cancel context.CancelFunc
		if s.SummaryTimeout > 0 {
			summaryCtx, cancel = context.WithTimeout(ctx, s.SummaryTimeout)
			defer cancel()
		}
		maxOut := min(summaryWindow.OutputTokens, int64(4096))
		if maxOut < 256 {
			maxOut = 256
		}
		compReq.Options.MaxTokens = maxOut

		var sumComp compaction.Summarizer
		if !reused {
			sumComp = limitedSummarizer{service: s, id: id, base: s.Summarizer}
		}

		// When the prior manifest was a legacy/rewritten manifest, keep its segment
		// history while organizing only the new eligible delta.
		var priorForOrg *summarizer.Manifest
		var priorEntriesForOrg []summarizer.IndexEntry
		if rootManifest != nil && isManifestCompatibleWithTranscript(rootManifest, s.Workspace, session, raw) {
			priorForOrg = rootManifest
			priorEntriesForOrg = rootEntries
			legacyGap = rootManifest.Boundary.LegacyGap
		}

		orgRes, orgErr := OrganizeContextRevision(summaryCtx, OrganizeInput{
			Scope:             rootScope,
			HeadRun:           id,
			Messages:          raw,
			Classification:    classCtx,
			Counter:           counter,
			Policy:            policy,
			ContextTokens:     summaryWindow.OperationalContextTokens(),
			InputLimit:        summaryWindow.InputLimit,
			FixedOverhead:     fixedOverhead,
			Completed:         true,
			PriorManifest:     priorForOrg,
			PriorIndexEntries: priorEntriesForOrg,
			Work:              workSnap,
			Supervision:       supProj,
			Notes:             notesLedger.Clone(),
			Summarizer:        sumComp,
			StreamRequest:     compReq,
			SummaryInputLimit: summaryWindow.InputLimit,
			MaxSummaryOutput:  maxOut,
			EnforceNetGain:    true,
		})
		if orgErr != nil {
			return preparedCompaction{}, orgErr
		}

		targetManifest = orgRes.Manifest
		newSegments = orgRes.NewSegments
		payloads = orgRes.Payloads
		newIndexPages = orgRes.NewIndexPages
		notesConsumed = orgRes.NotesConsumedUpTo

		if reused && reusedHint != nil {
			allowedIDs := make(map[string]bool, len(targetManifest.SegmentIDs))
			for _, segID := range targetManifest.SegmentIDs {
				allowedIDs[segID] = true
			}
			allSegs := slices.Clone(newSegments)
			if priorForOrg != nil {
				scopeKey := rootScope.ScopeKey()
				for _, segID := range priorForOrg.SegmentIDs {
					if seg, segErr := s.ContextArchive.Store.GetSegment(ctx, scopeKey, segID); segErr == nil {
						allSegs = append(allSegs, seg)
					}
				}
			}
			targetManifest.Summary = remapSummaryToScope(reusedHint.summary, reusedHint.sourceSegs, allSegs, allowedIDs)
			if reusedHint.notesConsumed > targetManifest.NotesConsumed {
				targetManifest.NotesConsumed = reusedHint.notesConsumed
				notesConsumed = reusedHint.notesConsumed
			}
			summaryMarkdown = strings.TrimSpace(targetManifest.Summary.Content())
		} else {
			summaryMarkdown = strings.TrimSpace(targetManifest.Summary.Content())
		}

		// Attach durable SourceCompactionArchive references where raw segment bytes
		// match the pre-rewrite snapshot verbatim.
		for i := range newSegments {
			seg := &newSegments[i]
			if seg.StartOrdinal >= 0 && seg.EndOrdinal <= len(raw) && seg.EndOrdinal > seg.StartOrdinal {
				rawText, _, _, _ := summarizer.FormatSegmentMessages(raw[seg.StartOrdinal:seg.EndOrdinal])
				if summarizer.SegmentDigest(rawText) == seg.Digest {
					seg.Source = summarizer.SourceRef{
						Kind:         summarizer.SourceCompactionArchive,
						Namespace:    compactionArchiveBucket,
						Key:          archiveKey,
						RunID:        id,
						StartOrdinal: seg.StartOrdinal,
						EndOrdinal:   seg.EndOrdinal,
						Digest:       seg.Digest,
					}
				}
			}
		}
	}

	if summaryMarkdown == "" {
		return preparedCompaction{}, errors.New("compaction produced an empty summary")
	}

	marker := summarizer.SummaryMessage(summaryMarkdown)
	markerProj := summarizer.RewrittenPrefix(marker)

	// Refuse any proposal that fails HasNetGain (comparing original prefix vs marker,
	// or full transcript vs marker + intact tail).
	markerTokens := counter.CountMessage(marker)
	if !reused && !summarizer.HasNetGain(sel.PrefixTokens, markerTokens) {
		return preparedCompaction{}, fmt.Errorf("%w: prefix=%d marker=%d", summarizer.ErrSummaryNoNetGain, sel.PrefixTokens, markerTokens)
	}

	tail := CloneMessages(raw[sel.TailStart:])
	rewritten := make([]ai.Message, 0, 1+len(tail))
	rewritten = append(rewritten, marker)
	rewritten = append(rewritten, tail...)

	tailDigest := summarizer.TailDigest(rewritten, 1)
	meta := buildCompactionMetadata(raw[:sel.PrefixCount], rewritten, sel.PrefixCount, compaction.ReasonManual)
	compacted := compaction.Result{
		Applied:          true,
		Messages:         rewritten,
		ArchivedMessages: raw[:sel.PrefixCount],
		Metadata:         meta,
	}

	// Update manifest boundary to represent the rewritten checkpoint:
	// PrefixCount=1 covers ONLY the summary marker; the preserved tail starts at index 1.
	targetManifest.HeadRun = id
	targetManifest.Boundary = summarizer.ManifestBoundary{
		PrefixCount:        1,
		TailStart:          1,
		PrefixDigest:       summarizer.PrefixDigest(rewritten, 1),
		TailDigest:         tailDigest,
		PinnedRequestIndex: -1,
		RewrittenMarker:    markerProj.Digest,
		LegacyGap:          legacyGap,
	}
	targetManifest.Summary.CoverageCount = sel.PrefixCount
	targetManifest.Summary.CoverageDigest = sel.PrefixDigest
	if targetManifest.PublishedAt.IsZero() {
		targetManifest.PublishedAt = time.Now().UTC()
	}

	archive := compactionArchive{
		FormatVersion: compactionArchiveFormatV2,
		Before:        view.Snapshot,
		Compaction:    compacted,
		State:         "prepared",
		Session:       session,
		MemoryVersion: memory.Version,
		PrefixCount:   sel.PrefixCount,
		PrefixDigest:  sel.PrefixDigest,
		TailStart:     sel.TailStart,
		TailDigest:    tailDigest,
		MarkerDigest:  markerProj.Digest,
		TailTokens:    sel.TailTokens,
		ReusedSummary: reused,
		LegacyGap:     legacyGap,
		SegmentIDs:    slices.Clone(targetManifest.SegmentIDs),
	}

	return preparedCompaction{
		archive: archive,
		manifest: &preparedCompactionManifest{
			manifest:      targetManifest,
			newSegments:   newSegments,
			payloads:      payloads,
			newIndexPages: newIndexPages,
			notesConsumed: notesConsumed,
		},
	}, nil
}

func (s *Service) prepareLegacyManualCompaction(
	ctx context.Context,
	id, session string,
	view sessionCheckpoint,
	memory summarizer.Context,
	sel summarizer.TailSelection,
	counter summarizer.Counter,
	classCtx summarizer.ClassificationContext,
	policy summarizer.BudgetPolicy,
) (preparedCompaction, error) {
	if s.Summarizer == nil {
		return preparedCompaction{}, errors.New("summarizer unavailable")
	}
	raw := view.Snapshot.Agent.Transcript
	prefix := raw[:sel.PrefixCount]
	offset := memory.Coverage(raw).Count
	if offset > sel.PrefixCount {
		offset = 0
	}
	markdown := memory.Markdown
	if offset == 0 && (memory.Projection.Count != 0 || memory.Rewritten.Count != 0) {
		markdown = ""
	}
	if offset < sel.PrefixCount {
		var err error
		markdown, err = s.summarize(ctx, id, session, markdown, raw[offset:sel.PrefixCount])
		if err != nil {
			return preparedCompaction{}, err
		}
	}
	marker := summarizer.SummaryMessage(markdown)
	markerTokens := counter.CountMessage(marker)
	if !summarizer.HasNetGain(sel.PrefixTokens, markerTokens) {
		return preparedCompaction{}, fmt.Errorf("%w: prefix=%d marker=%d", summarizer.ErrSummaryNoNetGain, sel.PrefixTokens, markerTokens)
	}
	tail := CloneMessages(raw[sel.TailStart:])
	rewritten := make([]ai.Message, 0, 1+len(tail))
	rewritten = append(rewritten, marker)
	rewritten = append(rewritten, tail...)
	_ = classCtx
	_ = policy

	markerProj := summarizer.RewrittenPrefix(marker)
	tailDigest := summarizer.TailDigest(rewritten, 1)
	meta := buildCompactionMetadata(prefix, rewritten, sel.PrefixCount, compaction.ReasonManual)
	compacted := compaction.Result{
		Applied:          true,
		Messages:         rewritten,
		ArchivedMessages: prefix,
		Metadata:         meta,
	}
	return preparedCompaction{
		archive: compactionArchive{
			FormatVersion: compactionArchiveFormatV2,
			Before:        view.Snapshot,
			Compaction:    compacted,
			State:         "prepared",
			Session:       session,
			MemoryVersion: memory.Version,
			PrefixCount:   sel.PrefixCount,
			PrefixDigest:  sel.PrefixDigest,
			TailStart:     sel.TailStart,
			TailDigest:    tailDigest,
			MarkerDigest:  markerProj.Digest,
			TailTokens:    sel.TailTokens,
		},
	}, nil
}

func (s *Service) rebuildManifestForPreparedArchive(ctx context.Context, archiveKey string, archive compactionArchive, view sessionCheckpoint) (*preparedCompactionManifest, error) {
	if s.ContextArchive == nil || len(archive.Compaction.Messages) == 0 {
		return nil, nil
	}
	markdown, ok := summarizer.SummaryMarkdown(archive.Compaction.Messages[0])
	if !ok {
		return nil, nil
	}
	rootScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: archive.Session}
	existing, existingEntries, err := s.loadManifestWithIndex(ctx, rootScope)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.Boundary.RewrittenMarker == archive.MarkerDigest && archive.MarkerDigest != "" {
		return nil, nil
	}
	raw := archive.Before.Agent.Transcript
	if len(raw) == 0 {
		raw = view.Snapshot.Agent.Transcript
	}
	policy := summarizer.DefaultBudgetPolicy()
	counter := summarizer.NewLocalCounter(s.ModelInfo.ID, policy)
	classCtx := s.buildClassificationContext(ctx, raw, false)
	groups, err := summarizer.GroupMessages(raw, classCtx, counter)
	if err != nil {
		return nil, err
	}
	var (
		newSegments     []summarizer.Segment
		payloads        = make(map[string]string)
		newIndexEntries []summarizer.IndexEntry
		segIDs          []string
		pageIDs         []string
		base            string
		version         uint64
		priorRules      []summarizer.RuleEntry
		priorTask       summarizer.TaskState
		notesConsumed   uint64
	)
	if existing != nil {
		base = existing.ContentDigest()
		version = existing.Version
		segIDs = slices.Clone(existing.SegmentIDs)
		pageIDs = slices.Clone(existing.IndexPageIDs)
		priorRules = slices.Clone(existing.Rules)
		priorTask = existing.Task
		notesConsumed = existing.NotesConsumed
	}
	seen := make(map[string]bool, len(segIDs))
	for _, id := range segIDs {
		seen[id] = true
	}
	now := time.Now().UTC()
	for _, g := range groups {
		if !g.Eligible || !g.Settled || g.End > archive.PrefixCount {
			continue
		}
		seg, text, segErr := summarizer.BuildSegment(summarizer.BuildSegmentInput{
			Scope: rootScope,
			Source: summarizer.SourceRef{
				Kind:         summarizer.SourceCompactionArchive,
				Namespace:    compactionArchiveBucket,
				Key:          archiveKey,
				RunID:        archive.Before.RunID,
				StartOrdinal: g.Start,
				EndOrdinal:   g.End,
			},
			Messages:     raw[g.Start:g.End],
			StartOrdinal: g.Start,
			EndOrdinal:   g.End,
			Counter:      counter,
			CreatedAt:    now,
		})
		if segErr != nil {
			return nil, segErr
		}
		if !seen[seg.ID] {
			seen[seg.ID] = true
			segIDs = append(segIDs, seg.ID)
			newSegments = append(newSegments, seg)
			payloads[seg.ID] = text
			newIndexEntries = append(newIndexEntries, summarizer.IndexEntryFromSegment(seg))
		}
	}
	nextRev := int64(version) + 1
	allKnownSegments := make([]summarizer.Segment, 0, len(existingEntries)+len(newSegments))
	for _, entry := range existingEntries {
		allKnownSegments = append(allKnownSegments, summarizer.Segment{
			ID:           entry.SegmentID,
			StartOrdinal: entry.StartOrdinal,
			EndOrdinal:   entry.EndOrdinal,
		})
	}
	allKnownSegments = append(allKnownSegments, newSegments...)
	rules := summarizer.ExtractRules(raw, classCtx, priorRules, nextRev)
	rules = summarizer.AttachRuleSegmentIDs(rules, allKnownSegments)
	workSnap, supProj, err := LoadWorkContext(ctx, s.Work, archive.Before.RunID)
	if err != nil {
		return nil, err
	}
	task := DeriveTaskState(workSnap, supProj, raw, classCtx, priorTask, nextRev)
	var newPages []summarizer.IndexPage
	if len(newIndexEntries) > 0 {
		page := summarizer.BuildIndexPage(rootScope.ScopeKey(), len(pageIDs)+1, version+1, newIndexEntries, now)
		newPages = append(newPages, page)
		pageIDs = append(pageIDs, page.ID)
	}
	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         rootScope,
		Base:          base,
		HeadRun:       archive.Before.RunID,
		Boundary: summarizer.ManifestBoundary{
			PrefixCount:        1,
			TailStart:          1,
			PrefixDigest:       summarizer.PrefixDigest(archive.Compaction.Messages, 1),
			TailDigest:         archive.TailDigest,
			PinnedRequestIndex: -1,
			RewrittenMarker:    archive.MarkerDigest,
			LegacyGap:          archive.LegacyGap,
		},
		Counter: counter.Spec(),
		Rules:   rules,
		Task:    task,
		Summary: summarizer.SummaryLayer{
			Markdown:        markdown,
			CoverageCount:   archive.PrefixCount,
			CoverageDigest:  archive.PrefixDigest,
			UpdatedRevision: nextRev,
			UpdatedAt:       now,
		},
		SegmentIDs:    segIDs,
		IndexPageIDs:  pageIDs,
		NotesConsumed: notesConsumed,
		Version:       version,
		PublishedAt:   now,
	}
	return &preparedCompactionManifest{
		manifest:      manifest,
		newSegments:   newSegments,
		payloads:      payloads,
		newIndexPages: newPages,
		notesConsumed: notesConsumed,
	}, nil
}

func (s *Service) publishPreparedCompactionManifest(ctx context.Context, session, runID, markerDigest string, prepared preparedCompactionManifest) error {
	rootScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: session}
	current, err := s.ContextArchive.GetManifest(ctx, rootScope)
	if err == nil {
		// Already published with this exact rewritten marker -> idempotent no-op.
		if markerDigest != "" && current.Boundary.RewrittenMarker == markerDigest {
			return nil
		}
		// Never overwrite a newer winning run's manifest during late recovery.
		if current.HeadRun != "" && current.HeadRun != runID {
			return nil
		}
		prepared.manifest.Version = current.Version
		prepared.manifest.Base = current.ContentDigest()
	} else if !errors.Is(err, records.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = s.ContextArchive.PublishRevision(ctx, rootScope, prepared.manifest, prepared.newSegments, prepared.payloads, prepared.newIndexPages)
	if err != nil {
		return err
	}
	if prepared.notesConsumed > 0 {
		_ = s.markNotesConsumed(ctx, session, prepared.notesConsumed)
	}
	return nil
}

func isExactReusableManifest(m *summarizer.Manifest, workspace, session string, raw []ai.Message, sel summarizer.TailSelection) bool {
	if m == nil || m.Boundary.RewrittenMarker != "" {
		return false
	}
	if !isManifestCompatibleWithTranscript(m, workspace, session, raw) {
		return false
	}
	if m.Boundary.PrefixCount != sel.PrefixCount || m.Boundary.PrefixDigest != sel.PrefixDigest {
		return false
	}
	return strings.TrimSpace(m.Summary.Content()) != ""
}

func buildCompactionMetadata(archived, rewritten []ai.Message, boundary int, reason compaction.Reason) compaction.Metadata {
	meta := compaction.Metadata{
		Reason:       reason,
		Boundary:     boundary,
		TokensBefore: providers.EstimateTokens(ai.Context{Messages: archived}),
		TokensAfter:  providers.EstimateTokens(ai.Context{Messages: rewritten[:1]}),
	}
	for _, message := range archived {
		if message.ID != "" {
			meta.ArchivedMessageIDs = append(meta.ArchivedMessageIDs, message.ID)
		}
		for _, call := range message.ToolCalls {
			meta.ToolCallIDs = append(meta.ToolCallIDs, call.ID)
		}
		if message.ToolResult != nil {
			meta.ToolResultCallIDs = append(meta.ToolResultCallIDs, message.ToolResult.ToolCallID)
		}
	}
	return meta
}

// Complete the operation identified by the canonical record before replacing
// its publication marker. This also repairs journals left by another process.
func (s *Service) completePriorCompaction(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	archive, version, err := s.readCompactionArchive(ctx, key)
	if err != nil || archive.State == "committed" || archive.State == "" {
		return err
	}
	return s.applyArchivedCompaction(ctx, key, archive, version)
}

func (s *Service) publishPreparedArchiveManifestIfNeeded(ctx context.Context, key string, archive compactionArchive) error {
	if s.ContextArchive == nil || archive.State != "prepared" || archive.PrefixCount <= 0 {
		return nil
	}
	rootScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: archive.Session}
	existing, _, err := s.loadManifestWithIndex(ctx, rootScope)
	if err != nil {
		return fmt.Errorf("load compaction manifest for journal %s: %w", key, err)
	}
	if existing != nil && existing.Boundary.RewrittenMarker == archive.MarkerDigest && archive.MarkerDigest != "" {
		return nil
	}
	view, readErr := s.readCheckpoint(ctx, archive.Before.RunID)
	if readErr != nil {
		return fmt.Errorf("read checkpoint for prepared journal %s: %w", key, readErr)
	}
	pending, rebuildErr := s.rebuildManifestForPreparedArchive(ctx, key, archive, view)
	if rebuildErr != nil {
		return fmt.Errorf("rebuild compaction manifest for journal %s: %w", key, rebuildErr)
	}
	if pending != nil {
		if pubErr := s.publishPreparedCompactionManifest(ctx, archive.Session, archive.Before.RunID, archive.MarkerDigest, *pending); pubErr != nil {
			return fmt.Errorf("publish compaction manifest for journal %s: %w", key, pubErr)
		}
	}
	return nil
}

func (s *Service) applyArchivedCompaction(ctx context.Context, key string, archive compactionArchive, version uint64) error {
	if _, err := archive.markdown(); err != nil {
		return err
	}
	if archive.State == "prepared" {
		if err := s.publishPreparedArchiveManifestIfNeeded(ctx, key, archive); err != nil {
			return err
		}
		archive.State = "published"
		if err := s.SessionMemory.Store.CAS(ctx, compactionArchiveBucket, key, version, archive); err != nil {
			return fmt.Errorf("canonical compaction published; retry journal update: %w", err)
		}
		version++
	}
	id := archive.Before.RunID
	state, err := s.Store.Load(ctx, id)
	if err != nil {
		return err
	}
	if !archive.matchesRewrite(state) {
		if state.Version != archive.Before.Version {
			return agent.ErrVersionConflict
		}
		state.Agent.Transcript = archive.Compaction.Messages
		if err := s.Store.Save(ctx, id, state.Version, state); err != nil {
			if !errors.Is(err, agent.ErrVersionConflict) {
				return fmt.Errorf("canonical compaction published; retry checkpoint rewrite: %w", err)
			}
			latest, loadErr := s.Store.Load(ctx, id)
			if loadErr != nil || !archive.matchesRewrite(latest) {
				return fmt.Errorf("resolve compacted checkpoint: %w", errors.Join(err, loadErr))
			}
		}
	}
	if err := s.finishCompactionArchive(ctx, key, archive, version); err != nil {
		return err
	}
	s.materializeContext(ctx, archive.Session)
	return nil
}

func (s *Service) readCompactionArchive(ctx context.Context, key string) (compactionArchive, uint64, error) {
	var archive compactionArchive
	doc, err := s.Records.Get(ctx, compactionArchiveBucket, key)
	if errors.Is(err, sql.ErrNoRows) {
		return archive, 0, nil
	}
	if err == nil {
		err = json.Unmarshal(doc.Data, &archive)
	}
	return archive, doc.Version, err
}

func (a compactionArchive) markdown() (string, error) {
	if len(a.Compaction.Messages) >= 1 {
		if markdown, ok := summarizer.SummaryMarkdown(a.Compaction.Messages[0]); ok {
			return markdown, nil
		}
	}
	return "", errors.New("compaction archive has no valid summary")
}

// matchesRewrite accepts both legacy single-message rewrites (FormatVersion 0/1)
// and V2 marker+tail rewrites, validating boundary, marker identity, and tail digest.
func (a compactionArchive) matchesRewrite(snapshot agent.Snapshot) bool {
	if snapshot.Version != a.Before.Version+1 {
		return false
	}
	if len(a.Compaction.Messages) == 0 || len(snapshot.Agent.Transcript) != len(a.Compaction.Messages) {
		return false
	}
	marker := summarizer.RewrittenPrefix(a.Compaction.Messages[0])
	if !marker.Matches(snapshot.Agent.Transcript) {
		return false
	}
	if a.MarkerDigest != "" && marker.Digest != a.MarkerDigest {
		return false
	}
	if len(a.Compaction.Messages) > 1 {
		expectedTail := summarizer.DigestMessages(a.Compaction.Messages[1:])
		actualTail := summarizer.DigestMessages(snapshot.Agent.Transcript[1:])
		if actualTail != expectedTail {
			return false
		}
		if a.TailDigest != "" && actualTail != a.TailDigest {
			return false
		}
	}
	return true
}

func (s *Service) finishCompactionArchive(ctx context.Context, key string, archive compactionArchive, version uint64) error {
	if archive.State == "committed" {
		return nil
	}
	archive.State = "committed"
	err := s.SessionMemory.Store.CAS(ctx, compactionArchiveBucket, key, version, archive)
	if errors.Is(err, records.ErrConflict) {
		current, _, readErr := s.readCompactionArchive(ctx, key)
		if readErr == nil && current.State == "committed" {
			return nil
		}
		err = errors.Join(err, readErr)
	}
	if err != nil {
		return fmt.Errorf("checkpoint compacted; retry archive finalization: %w", err)
	}
	return nil
}

func (s *Service) checkpointForCompaction(ctx context.Context, id string, requireSummarizer bool) (sessionCheckpoint, error) {
	view, err := s.readCheckpoint(ctx, id)
	if err != nil {
		return view, err
	}
	if err := s.ensureSessionIndexed(ctx, id, view); err != nil {
		return view, err
	}
	if view.Snapshot.Status != agent.RunCompleted || view.Metadata.ParentID != "" {
		return view, errors.New("compaction requires a completed main conversation checkpoint")
	}
	for _, op := range view.Operations {
		if op.State == agent.OperationPending {
			return view, agent.ErrOperationInDoubt
		}
	}
	if s.SessionMemory == nil && s.ContextArchive == nil {
		return view, errors.New("summarizer unavailable")
	}
	if requireSummarizer && s.Summarizer == nil {
		return view, errors.New("summarizer unavailable")
	}
	return view, nil
}

func (s *Service) runOnCompactionLane(ctx context.Context, session, run string, fn func(context.Context) error) error {
	key := backstageKey{session: session}
	if s.Backstage == nil || s.Backstage.inLane(ctx, key) {
		return fn(ctx)
	}
	handle, err := s.Backstage.SubmitCommand(ctx, key, run, BackstageCommand, PriorityCommand, fn)
	if err != nil {
		return err
	}
	return handle.Wait(ctx)
}

type limitedSummarizer struct {
	service *Service
	id      string
	base    compaction.Summarizer
}

func (p limitedSummarizer) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	request.Options.RunID = p.id
	request.Options.TurnID = "compaction"
	estimated := providers.EstimateTokens(request.Context)
	if estimated > int64(p.service.MaxTokens) {
		return nil, errors.New("compaction input exceeds context budget")
	}
	if p.service.Work != nil {
		if err := p.service.Work.Charge(ctx, p.id, estimated+request.Options.MaxTokens); err != nil {
			return nil, err
		}
	}
	return p.base.Stream(ctx, request)
}

func formatTokenCount(n int64) string {
	s := fmt.Sprintf("%d", n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i := 0; i < len(s); i++ {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
