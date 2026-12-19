package execution

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
)

var errContextLineage = errors.New("checkpoint is outside the current session history; create a branch to work from it")

// initializeSessionHead adopts the latest completed run from the existing
// session index for sessions created before Backstage tracked lineage.
func (s *Service) initializeSessionHead(ctx context.Context, session string) (string, error) {
	for range 4 {
		memory, err := s.SessionMemory.Read(ctx, session)
		if err != nil || memory.HeadRun != "" {
			return memory.HeadRun, err
		}
		documents, err := s.Records.List(ctx, "sessions")
		if err != nil {
			return "", err
		}
		var latest string
		var completedAt time.Time
		for _, document := range documents {
			var entry SessionEntry
			if err := json.Unmarshal(document.Data, &entry); err != nil {
				return "", err
			}
			if entry.SessionID != session || entry.Parent != "" || entry.State != "completed" {
				continue
			}
			// Replaying a run touches its session index timestamp. Use the
			// committed SDK checkpoint to distinguish historical replays.
			checkpoint, err := s.Store.Load(ctx, entry.ID)
			if errors.Is(err, agent.ErrStateNotFound) {
				continue
			}
			if err != nil {
				return "", err
			}
			if checkpoint.Status == agent.RunCompleted && checkpoint.UpdatedAt.After(completedAt) {
				latest, completedAt = entry.ID, checkpoint.UpdatedAt
			}
		}
		if latest == "" {
			return "", nil
		}
		memory.HeadRun = latest
		if err := s.SessionMemory.Commit(ctx, session, memory); !errors.Is(err, records.ErrConflict) {
			return memory.HeadRun, err
		}
	}
	return "", records.ErrConflict
}

// useCompletedHead repairs a crash between indexing a completed run and
// advancing its head. The caller has already verified the Y checkpoint.
func (s *Service) useCompletedHead(ctx context.Context, run string, metadata Metadata) error {
	head, err := s.initializeSessionHead(ctx, metadata.SessionID)
	if err != nil || head == run {
		return err
	}
	if !canPublishContext(head, run, metadata.ContinuedFrom) {
		return errContextLineage
	}
	return s.advanceSessionHead(ctx, metadata.SessionID, run, metadata.ContinuedFrom)
}

func canPublishContext(head, run, predecessor string) bool {
	return head == "" || head == run || head == predecessor
}

func (s *Service) advanceSessionHead(ctx context.Context, session, run, predecessor string) error {
	for range 4 {
		memory, err := s.SessionMemory.Read(ctx, session)
		if err != nil || memory.HeadRun == run {
			return err
		}
		if !canPublishContext(memory.HeadRun, run, predecessor) {
			return errContextLineage
		}
		memory.HeadRun = run
		if err := s.SessionMemory.Commit(ctx, session, memory); !errors.Is(err, records.ErrConflict) {
			return err
		}
	}
	return records.ErrConflict
}

// RecoverPendingCompactionJournals completes any pending legacy or V2
// compaction journals belonging strictly to session before adopting/converting
// legacy state into Context Mode manifest format.
func (s *Service) RecoverPendingCompactionJournals(ctx context.Context, session string) error {
	if s == nil || s.Records == nil || s.SessionMemory == nil || session == "" {
		return nil
	}
	memory, err := s.SessionMemory.Read(ctx, session)
	if err != nil {
		return err
	}
	if memory.CommitID != "" {
		if arch, _, readErr := s.readCompactionArchive(ctx, memory.CommitID); readErr == nil && arch.Session == session {
			if err := s.completePriorCompaction(ctx, memory.CommitID); err != nil {
				return err
			}
		}
	}
	docs, err := s.Records.List(ctx, compactionArchiveBucket)
	if err != nil {
		return err
	}
	for _, doc := range docs {
		var archive compactionArchive
		if json.Unmarshal(doc.Data, &archive) != nil {
			continue
		}
		// Strict session lineage isolation: never touch another session's journal.
		if archive.Session != session {
			continue
		}
		if archive.State == "published" || (archive.State == "prepared" && memory.CommitID == doc.Key) {
			if err := s.applyArchivedCompaction(ctx, doc.Key, archive, doc.Version); err != nil {
				return err
			}
		}
	}
	return nil
}

// AdoptLegacySessionContext non-destructively reads legacy SessionMemory,
// pending legacy journals, and durable compaction archive chains for session
// and publishes a Context Mode Manifest preserving the 20k-token tail invariant.
//
// Invariants enforced:
//   - Strict workspace and session lineage isolation (rejects cross-session runs).
//   - Pending legacy journals are recovered BEFORE conversion.
//   - Old full-coverage automatic compactions reconstruct the >=20k tail from
//     the durable original Y transcript and narrow coverage to the eligible prefix.
//   - Old manual compaction chains recover original segments from durable
//     compaction archives; if only a legacy summary exists without durable
//     original bytes, LegacyGap=true is recorded explicitly without fabricating details.
//   - Legacy records are never deleted or destructively overwritten.
func (s *Service) AdoptLegacySessionContext(ctx context.Context, session, runID string) (*summarizer.Manifest, error) {
	if s == nil || s.ContextArchive == nil || s.SessionMemory == nil {
		return nil, errors.New("context archive unavailable for legacy adoption")
	}
	metadata, err := s.Metadata(ctx, runID)
	if err != nil {
		return nil, err
	}
	if metadata.Workspace != s.Workspace || metadata.SessionID != session {
		return nil, errContextLineage
	}

	// 1. Recover any pending legacy journals before converting/adopting.
	if err := s.RecoverPendingCompactionJournals(ctx, session); err != nil {
		return nil, err
	}

	view, err := s.readCheckpoint(ctx, runID)
	if err != nil {
		return nil, err
	}
	if view.Metadata.SessionID != session || view.Metadata.Workspace != s.Workspace {
		return nil, errContextLineage
	}

	rootScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: session}
	raw := view.Snapshot.Agent.Transcript

	// If a compatible Context Mode manifest already exists, return it unchanged.
	if existing, err := s.ContextArchive.GetManifest(ctx, rootScope); err == nil {
		if isManifestCompatibleWithTranscript(&existing, s.Workspace, session, raw) {
			return &existing, nil
		}
	}

	memory, err := s.SessionMemory.Read(ctx, session)
	if err != nil {
		return nil, err
	}
	// Never mix a different session lineage's memory into this run.
	if memory.HeadRun != "" && memory.HeadRun != runID {
		return nil, errContextLineage
	}

	policy := summarizer.DefaultBudgetPolicy()
	modelSpec := s.ModelInfo
	if modelSpec.ID == "" {
		modelSpec.ID = s.Model
	}
	counter := summarizer.NewLocalCounter(modelSpec.ID, policy)
	classCtx := s.buildClassificationContext(ctx, raw, false)

	// Case A: Legacy manual rewritten checkpoint (starts with OriginLegacySummary).
	if len(raw) > 0 && summarizer.ClassifyMessage(0, raw[0], classCtx) == summarizer.OriginLegacySummary {
		return s.adoptLegacyManualCheckpoint(ctx, rootScope, runID, session, raw, counter, classCtx)
	}

	// Case B: Legacy automatic compaction covering full or oversized prefix of
	// durable original Y transcript -> reconstruct >=20k tail and narrow coverage.
	if memory.Projection.Count > 0 && memory.Projection.Matches(raw) {
		return s.adoptLegacyAutoCompaction(ctx, rootScope, runID, session, raw, memory, counter, classCtx, policy, modelSpec)
	}

	return nil, nil
}

func (s *Service) adoptLegacyAutoCompaction(
	ctx context.Context,
	rootScope summarizer.ContextScope,
	runID, session string,
	raw []ai.Message,
	memory summarizer.Context,
	counter summarizer.Counter,
	classCtx summarizer.ClassificationContext,
	policy summarizer.BudgetPolicy,
	modelSpec ai.Model,
) (*summarizer.Manifest, error) {
	obs := ContextObservation{
		RunID:             runID,
		SessionID:         session,
		Model:             modelSpec,
		MaxTokens:         s.MaxTokens,
		DurableTranscript: raw,
	}
	compReq, summaryWindow := s.buildCompactionRequest(obs)
	fixedOverhead := summarizer.MeasureOverhead(compReq.Context.SystemPrompt, compReq.Context.Tools, nil, counter)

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
		return nil, err
	}

	workSnap, supProj, err := LoadWorkContext(ctx, s.Work, runID)
	if err != nil {
		return nil, err
	}
	notesLedger, err := s.loadEffectiveNoteLedger(ctx, session)
	if err != nil {
		return nil, err
	}

	// Only regenerate the summary if there is an eligible prefix AND a summarizer;
	// never reuse an old full-coverage summary as if it only covered the narrower prefix.
	maxOut := min(summaryWindow.OutputTokens, int64(4096))
	if maxOut < 256 {
		maxOut = 256
	}
	compReq.Options.MaxTokens = maxOut

	orgInput := OrganizeInput{
		Scope:             rootScope,
		HeadRun:           runID,
		Messages:          raw,
		Classification:    classCtx,
		Counter:           counter,
		Policy:            policy,
		ContextTokens:     summaryWindow.OperationalContextTokens(),
		InputLimit:        summaryWindow.InputLimit,
		FixedOverhead:     fixedOverhead,
		Completed:         true,
		Work:              workSnap,
		Supervision:       supProj,
		Notes:             notesLedger.Clone(),
		StreamRequest:     compReq,
		SummaryInputLimit: summaryWindow.InputLimit,
		MaxSummaryOutput:  maxOut,
		EnforceNetGain:    false,
	}
	if sel.PrefixCount > 0 && s.Summarizer != nil {
		orgInput.Summarizer = limitedSummarizer{service: s, id: runID, base: s.Summarizer}
	}

	orgRes, err := OrganizeContextRevision(ctx, orgInput)
	if err != nil {
		return nil, err
	}

	// If the old automatic compaction covered the entire transcript and now fits
	// inside the 20k tail (PrefixCount==0), publish a tail-only manifest with NO
	// misleading full-coverage summary and preserve the legacy record untouched.
	if sel.PrefixCount == 0 {
		orgRes.Manifest.Summary = summarizer.SummaryLayer{}
		orgRes.Manifest.Boundary.PrefixCount = 0
		orgRes.Manifest.Boundary.TailStart = sel.TailStart
		orgRes.Manifest.Boundary.LegacyGap = false
	} else if s.Summarizer == nil && memory.Projection.Count == sel.PrefixCount {
		// Exact prefix match: safe to carry forward existing summary without inference.
		orgRes.Manifest.Summary = summarizer.SummaryLayer{
			Markdown:       memory.Markdown,
			CoverageCount:  sel.PrefixCount,
			CoverageDigest: sel.PrefixDigest,
		}
	}

	var existingVersion uint64
	if existing, err := s.ContextArchive.GetManifest(ctx, rootScope); err == nil {
		existingVersion = existing.Version
		orgRes.Manifest.Base = existing.ContentDigest()
	}
	orgRes.Manifest.Version = existingVersion

	published, err := s.ContextArchive.PublishRevision(ctx, rootScope, orgRes.Manifest, orgRes.NewSegments, orgRes.Payloads, orgRes.NewIndexPages)
	if err != nil {
		return nil, err
	}
	return &published, nil
}

type legacyChainLink struct {
	key     string
	archive compactionArchive
}

func (s *Service) adoptLegacyManualCheckpoint(
	ctx context.Context,
	rootScope summarizer.ContextScope,
	runID, session string,
	raw []ai.Message,
	counter summarizer.Counter,
	classCtx summarizer.ClassificationContext,
) (*summarizer.Manifest, error) {
	markerMarkdown, ok := summarizer.SummaryMarkdown(raw[0])
	if !ok {
		return nil, errors.New("legacy marker message is malformed")
	}
	markerProj := summarizer.RewrittenPrefix(raw[0])

	chain, legacyGap, err := s.collectLegacyCompactionChain(ctx, session, raw[0])
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	scopeKey := rootScope.ScopeKey()
	var (
		newSegments []summarizer.Segment
		payloads    = make(map[string]string)
		entries     []summarizer.IndexEntry
		segIDs      []string
		seenSegs    = make(map[string]bool)
		ordinal     = 0
	)

	// Walk oldest-to-newest so recovered segment ordinals follow historical order.
	for i := len(chain) - 1; i >= 0; i-- {
		link := chain[i]
		orig := link.archive.Before.Agent.Transcript
		origClassCtx := s.buildClassificationContext(ctx, orig, false)
		groups, groupErr := summarizer.GroupMessages(orig, origClassCtx, counter)
		if groupErr != nil {
			legacyGap = true
			continue
		}
		for _, g := range groups {
			if !g.Eligible || !g.Settled {
				continue
			}
			// Do not exceed prefix boundary recorded on V2 archives.
			if link.archive.PrefixCount > 0 && g.End > link.archive.PrefixCount {
				continue
			}
			seg, text, buildErr := summarizer.BuildSegment(summarizer.BuildSegmentInput{
				Scope: rootScope,
				Source: summarizer.SourceRef{
					Kind:         summarizer.SourceCompactionArchive,
					Namespace:    compactionArchiveBucket,
					Key:          link.key,
					RunID:        link.archive.Before.RunID,
					StartOrdinal: g.Start,
					EndOrdinal:   g.End,
				},
				Messages:     orig[g.Start:g.End],
				StartOrdinal: ordinal,
				EndOrdinal:   ordinal + (g.End - g.Start),
				Counter:      counter,
				CreatedAt:    now,
			})
			ordinal += g.End - g.Start
			if buildErr != nil {
				legacyGap = true
				continue
			}
			if !seenSegs[seg.ID] {
				seenSegs[seg.ID] = true
				segIDs = append(segIDs, seg.ID)
				newSegments = append(newSegments, seg)
				payloads[seg.ID] = text
				entries = append(entries, summarizer.IndexEntryFromSegment(seg))
			}
		}
	}

	var (
		newPages []summarizer.IndexPage
		pageIDs  []string
	)
	if len(entries) > 0 {
		page := summarizer.BuildIndexPage(scopeKey, 1, 1, entries, now)
		newPages = append(newPages, page)
		pageIDs = append(pageIDs, page.ID)
	}

	// Build verifiable rules & task strictly from current verifiable messages (excluding synthetic markers).
	rules := summarizer.ExtractRules(raw, classCtx, nil, 1)
	workSnap, supProj, _ := LoadWorkContext(ctx, s.Work, runID)
	task := DeriveTaskState(workSnap, supProj, raw, classCtx, summarizer.TaskState{}, 1)

	var tailDigest string
	if len(raw) > 1 {
		tailDigest = summarizer.TailDigest(raw, 1)
	}
	var existingVersion uint64
	var base string
	if existing, err := s.ContextArchive.GetManifest(ctx, rootScope); err == nil {
		existingVersion = existing.Version
		base = existing.ContentDigest()
	}

	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         rootScope,
		Base:          base,
		HeadRun:       runID,
		Boundary: summarizer.ManifestBoundary{
			PrefixCount:        1,
			TailStart:          1,
			PrefixDigest:       summarizer.PrefixDigest(raw, 1),
			TailDigest:         tailDigest,
			PinnedRequestIndex: -1,
			RewrittenMarker:    markerProj.Digest,
			LegacyGap:          legacyGap,
		},
		Counter: counter.Spec(),
		Rules:   rules,
		Task:    task,
		Summary: summarizer.SummaryLayer{
			Markdown:        strings.TrimSpace(markerMarkdown),
			CoverageCount:   1,
			CoverageDigest:  markerProj.Digest,
			UpdatedRevision: int64(existingVersion) + 1,
			UpdatedAt:       now,
		},
		SegmentIDs:   segIDs,
		IndexPageIDs: pageIDs,
		Version:      existingVersion,
		PublishedAt:  now,
	}

	published, err := s.ContextArchive.PublishRevision(ctx, rootScope, manifest, newSegments, payloads, newPages)
	if err != nil {
		return nil, err
	}
	return &published, nil
}

// collectLegacyCompactionChain walks backwards through durable compaction
// archives matching session and marker digests, detecting cycles and flagging
// LegacyGap when any marker lacks a durable original archive.
func (s *Service) collectLegacyCompactionChain(ctx context.Context, session string, marker ai.Message) ([]legacyChainLink, bool, error) {
	docs, err := s.Records.List(ctx, compactionArchiveBucket)
	if err != nil {
		return nil, true, err
	}
	byMarker := make(map[string]legacyChainLink)
	for _, doc := range docs {
		var archive compactionArchive
		if json.Unmarshal(doc.Data, &archive) != nil {
			continue
		}
		// Strict session lineage isolation: NEVER cross sessions, and ignore
		// uncommitted prepared archives that were never published.
		if archive.Session != session || archive.State == "prepared" || len(archive.Compaction.Messages) == 0 {
			continue
		}
		mDigest := summarizer.RewrittenPrefix(archive.Compaction.Messages[0]).Digest
		if mDigest == "" {
			continue
		}
		byMarker[mDigest] = legacyChainLink{key: doc.Key, archive: archive}
	}

	var chain []legacyChainLink
	visited := make(map[string]bool)
	current := marker
	legacyGap := false

	for depth := 0; depth < 64; depth++ {
		digest := summarizer.RewrittenPrefix(current).Digest
		if digest == "" || visited[digest] {
			break
		}
		visited[digest] = true
		link, found := byMarker[digest]
		if !found || len(link.archive.Before.Agent.Transcript) == 0 {
			legacyGap = true
			break
		}
		chain = append(chain, link)
		first := link.archive.Before.Agent.Transcript[0]
		if _, isLegacyMarker := summarizer.SummaryMarkdown(first); !isLegacyMarker {
			break
		}
		current = first
	}
	return chain, legacyGap, nil
}
