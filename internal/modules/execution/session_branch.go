package execution

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	ycontext "github.com/diasYuri/y/pkg/context"
	"github.com/diasYuri/y/pkg/policy"
)

// ForkSummaryResult describes the outcome of creating a summarized branch session.
type ForkSummaryResult struct {
	RunID            string `json:"run_id"`
	SourceRunID      string `json:"source_run_id"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	SessionID        string `json:"session_id"`
	Summarized       bool   `json:"summarized"`
	ContextTokens    int64  `json:"context_tokens,omitempty"`
	NoEligiblePrefix bool   `json:"no_eligible_prefix,omitempty"`
	ReusedSummary    bool   `json:"reused_summary,omitempty"`
	PrefixCount      int    `json:"prefix_count,omitempty"`
	TailStart        int    `json:"tail_start,omitempty"`
	TailTokens       int64  `json:"tail_tokens,omitempty"`
	Reduced          bool   `json:"reduced,omitempty"`
	Warning          string `json:"warning,omitempty"`
	Message          string `json:"message"`
}

func (s *Service) Fork(ctx context.Context, id string, version uint64) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := s.register(id, cancel, ctx, "branch"); err != nil {
		return "", err
	}
	defer s.unregister(id, nil)
	view, err := s.readCheckpoint(ctx, id)
	if err != nil {
		return "", err
	}
	if err := s.ensureSessionIndexed(ctx, id, view); err != nil {
		return "", err
	}
	var tasks any
	if version != 0 && version != view.Snapshot.Version {
		doc, e := s.Records.Get(ctx, "boundaries", fmt.Sprintf("%s:%d", id, version))
		if e != nil {
			return "", errors.New("checkpoint version is unavailable")
		}
		var boundary Boundary
		if err := json.Unmarshal(doc.Data, &boundary); err != nil {
			return "", err
		}
		if boundary.Snapshot.RunID != id || boundary.Snapshot.Version != version {
			return "", errors.New("historical checkpoint is inconsistent")
		}
		view.Snapshot = boundary.Snapshot
		view.Metadata = boundary.Metadata
		tasks = boundary.Tasks
	} else if s.Work != nil {
		tasks, err = s.Work.Tasks(ctx, id)
		if err != nil {
			return "", err
		}
	}
	if view.Snapshot.Status != agent.RunCompleted {
		return "", errors.New("branch requires a completed checkpoint; resolve pending or uncertain operations first")
	}
	for _, op := range view.Operations {
		if op.State == agent.OperationPending {
			return "", agent.ErrOperationInDoubt
		}
	}
	child := rand.Text()
	state, m := branchCheckpoint(s.Workspace, id, child, view)
	if err := s.saveMetadata(ctx, child, m); err != nil {
		return "", err
	}
	if err := s.Store.Save(ctx, child, 0, state); err != nil {
		return "", err
	}
	if s.Work != nil {
		if err := s.Records.Put(ctx, "tasks", child, tasks); err != nil {
			return "", err
		}
	}
	// Fork the ContextArchive strictly up to the chosen checkpoint transcript
	// boundary so the branch never leaks future messages or accesses the parent scope.
	if s.ContextArchive != nil && !s.ContextArchive.ReadOnly && view.Metadata.SessionID != "" {
		srcScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: view.Metadata.SessionID}
		dstScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: child}
		maxOrdinal := len(view.Snapshot.Agent.Transcript)
		if _, forkErr := s.ContextArchive.ForkArchive(ctx, srcScope, dstScope, maxOrdinal); forkErr != nil &&
			!errors.Is(forkErr, records.ErrNotFound) && !errors.Is(forkErr, sql.ErrNoRows) {
			return "", forkErr
		}
	}
	state, err = s.Store.Load(ctx, child)
	if err != nil {
		return "", err
	}
	if s.SessionMemory != nil {
		s.materializeContext(ctx, child)
	}
	return child, s.index(ctx, child, m, Result{State: "branched", Checkpoint: state.Version})
}

// ForkSummary creates a new isolated session from a completed run, preserving
// the protected 20k-token tail. When no eligible prefix exists, it creates an
// isolated intact copy without model inference.
// The source checkpoint is left untouched.
func (s *Service) ForkSummary(ctx context.Context, id string) (string, error) {
	res, err := s.ForkSummaryWithResult(ctx, id)
	return res.RunID, err
}

// ForkSummaryWithResult executes summarized branch creation through an explicit
// Backstage command job (when configured) and returns structured details.
func (s *Service) ForkSummaryWithResult(ctx context.Context, id string) (ForkSummaryResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := s.register(id, cancel, ctx, "compaction"); err != nil {
		return ForkSummaryResult{}, err
	}
	defer s.unregister(id, nil)
	view, err := s.checkpointForCompaction(ctx, id, false)
	if err != nil {
		return ForkSummaryResult{}, err
	}
	session := view.Metadata.SessionID
	var res ForkSummaryResult
	err = s.runOnCompactionLane(ctx, session, id, func(laneCtx context.Context) error {
		var forkErr error
		res, forkErr = s.forkSummaryInLane(laneCtx, id, session, view)
		return forkErr
	})
	return res, err
}

func (s *Service) forkSummaryInLane(ctx context.Context, id, session string, view sessionCheckpoint) (ForkSummaryResult, error) {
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
		return ForkSummaryResult{}, errors.New("compaction requires settled tool calls")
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
		return ForkSummaryResult{}, err
	}

	child := rand.Text()
	state, metadata := branchCheckpoint(s.Workspace, id, child, view)

	var tasks any
	if s.Work != nil {
		tasks, err = s.Work.Tasks(ctx, id)
		if err != nil {
			return ForkSummaryResult{}, err
		}
	}

	// Case 1: No eligible prefix (history <= effective tail target).
	// Create an isolated intact copy with ZERO model inference and report no reduction.
	if sel.PrefixCount == 0 {
		if s.ContextArchive != nil && !s.ContextArchive.ReadOnly {
			srcScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: session}
			dstScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: child}
			if _, forkErr := s.ContextArchive.ForkArchive(ctx, srcScope, dstScope, len(raw)); forkErr != nil &&
				!errors.Is(forkErr, records.ErrNotFound) && !errors.Is(forkErr, sql.ErrNoRows) {
				return ForkSummaryResult{}, forkErr
			}
		}
		if err := s.saveMetadata(ctx, child, metadata); err != nil {
			return ForkSummaryResult{}, err
		}
		if err := s.Store.Save(ctx, child, 0, state); err != nil {
			return ForkSummaryResult{}, err
		}
		if s.Work != nil {
			if err := s.Records.Put(ctx, "tasks", child, tasks); err != nil {
				return ForkSummaryResult{}, err
			}
		}
		if s.SessionMemory != nil {
			if err := s.SessionMemory.Commit(ctx, child, summarizer.Context{HeadRun: child}); err != nil {
				return ForkSummaryResult{}, err
			}
			s.materializeContext(ctx, child)
		}
		saved, err := s.Store.Load(ctx, child)
		if err != nil {
			return ForkSummaryResult{}, err
		}
		if err := s.index(ctx, child, metadata, Result{State: "branched", Checkpoint: saved.Version}); err != nil {
			return ForkSummaryResult{}, err
		}
		msg := fmt.Sprintf("Created isolated intact copy of session; no reduction occurred because history fits within the protected %s-token tail (estimated).", formatTokenCount(sel.TargetTokens))
		if sel.Warning != "" {
			msg += " " + sel.Warning
		}
		return ForkSummaryResult{
			RunID:            child,
			SourceRunID:      id,
			SessionID:        child,
			Summarized:       false,
			NoEligiblePrefix: true,
			TailStart:        sel.TailStart,
			TailTokens:       sel.TailTokens,
			Reduced:          sel.Reduced,
			Warning:          sel.Warning,
			Message:          msg,
		}, nil
	}

	// Case 2: Eligible prefix exists -> preserve protected intact tail + summary marker
	// and isolate the branch archive strictly up to the chosen checkpoint boundary.
	var (
		reused          bool
		summaryMarkdown string
		dstManifest     summarizer.Manifest
		newSegments     []summarizer.Segment
		payloads        map[string]string
		newIndexPages   []summarizer.IndexPage
	)

	dstScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: child}
	if s.ContextArchive != nil {
		srcScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: session}
		privateScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: session, PrivateRunID: id}
		srcManifest, _, err := s.loadManifestWithIndex(ctx, srcScope)
		if err != nil {
			return ForkSummaryResult{}, err
		}
		privManifest, _, err := s.loadManifestWithIndex(ctx, privateScope)
		if err != nil {
			return ForkSummaryResult{}, err
		}
		var hint *reusableSummaryHint
		if isExactReusableManifest(srcManifest, s.Workspace, session, raw, sel) {
			reused = true
			hint = s.buildReusableSummaryHint(ctx, srcScope, srcManifest)
		} else if isExactReusableManifest(privManifest, s.Workspace, session, raw, sel) {
			reused = true
			hint = s.buildReusableSummaryHint(ctx, privateScope, privManifest)
		}

		if !reused && s.Summarizer == nil {
			return ForkSummaryResult{}, errors.New("summarizer unavailable")
		}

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

		workSnap, supProj, err := LoadWorkContext(ctx, s.Work, id)
		if err != nil {
			return ForkSummaryResult{}, err
		}
		notesLedger, err := s.loadEffectiveNoteLedger(ctx, session)
		if err != nil {
			return ForkSummaryResult{}, err
		}

		orgInput := OrganizeInput{
			Scope:             dstScope,
			HeadRun:           child,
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
			EnforceNetGain:    true,
		}
		if !reused {
			orgInput.Summarizer = limitedSummarizer{service: s, id: id, base: s.Summarizer}
		}

		orgRes, orgErr := OrganizeContextRevision(summaryCtx, orgInput)
		if orgErr != nil {
			return ForkSummaryResult{}, orgErr
		}
		dstManifest = orgRes.Manifest
		newSegments = orgRes.NewSegments
		payloads = orgRes.Payloads
		newIndexPages = orgRes.NewIndexPages

		if reused && hint != nil {
			allowedIDs := make(map[string]bool, len(dstManifest.SegmentIDs))
			for _, segID := range dstManifest.SegmentIDs {
				allowedIDs[segID] = true
			}
			dstManifest.Summary = remapSummaryToScope(hint.summary, hint.sourceSegs, newSegments, allowedIDs)
		}
		summaryMarkdown = strings.TrimSpace(dstManifest.Summary.Content())
	} else {
		if s.Summarizer == nil {
			return ForkSummaryResult{}, errors.New("summarizer unavailable")
		}
		var sumErr error
		summaryMarkdown, sumErr = s.summarize(ctx, id, session, "", raw[:sel.PrefixCount])
		if sumErr != nil {
			return ForkSummaryResult{}, sumErr
		}
	}

	if summaryMarkdown == "" {
		return ForkSummaryResult{}, errors.New("session could not be summarized")
	}

	marker := summarizer.SummaryMessage(summaryMarkdown)
	markerTokens := counter.CountMessage(marker)
	if !reused && !summarizer.HasNetGain(sel.PrefixTokens, markerTokens) {
		return ForkSummaryResult{}, fmt.Errorf("%w: prefix=%d marker=%d", summarizer.ErrSummaryNoNetGain, sel.PrefixTokens, markerTokens)
	}

	tail := CloneMessages(raw[sel.TailStart:])
	rewritten := make([]ai.Message, 0, 1+len(tail))
	rewritten = append(rewritten, marker)
	rewritten = append(rewritten, tail...)
	state.Agent.Transcript = rewritten

	// Publish Context Mode archive/manifest BEFORE saving the child checkpoint so
	// a failure never leaves a rewritten child checkpoint without its archive.
	if s.ContextArchive != nil && !s.ContextArchive.ReadOnly {
		markerProj := summarizer.RewrittenPrefix(marker)
		dstManifest.HeadRun = child
		dstManifest.Boundary = summarizer.ManifestBoundary{
			PrefixCount:        1,
			TailStart:          1,
			PrefixDigest:       summarizer.PrefixDigest(rewritten, 1),
			TailDigest:         summarizer.TailDigest(rewritten, 1),
			PinnedRequestIndex: -1,
			RewrittenMarker:    markerProj.Digest,
		}
		dstManifest.Summary.CoverageCount = sel.PrefixCount
		dstManifest.Summary.CoverageDigest = sel.PrefixDigest
		if dstManifest.PublishedAt.IsZero() {
			dstManifest.PublishedAt = time.Now().UTC()
		}
		if _, err := s.ContextArchive.PublishRevision(ctx, dstScope, dstManifest, newSegments, payloads, newIndexPages); err != nil {
			return ForkSummaryResult{}, err
		}
	}

	if err := s.saveMetadata(ctx, child, metadata); err != nil {
		return ForkSummaryResult{}, err
	}
	if err := s.Store.Save(ctx, child, 0, state); err != nil {
		return ForkSummaryResult{}, err
	}
	if s.Work != nil {
		if err := s.Records.Put(ctx, "tasks", child, tasks); err != nil {
			return ForkSummaryResult{}, err
		}
	}

	if s.SessionMemory != nil {
		childMemory := summarizer.Context{
			Markdown:   summaryMarkdown,
			HeadRun:    child,
			Projection: summarizer.Projection{Count: sel.PrefixCount, Digest: sel.PrefixDigest},
			Rewritten:  summarizer.RewrittenPrefix(marker),
		}
		if err := s.SessionMemory.Commit(ctx, child, childMemory); err != nil {
			return ForkSummaryResult{}, err
		}
		s.materializeContext(ctx, child)
	}

	saved, err := s.Store.Load(ctx, child)
	if err != nil {
		return ForkSummaryResult{}, err
	}
	if err := s.index(ctx, child, metadata, Result{State: "branched", Checkpoint: saved.Version}); err != nil {
		return ForkSummaryResult{}, err
	}

	msg := "Created isolated summarized session; archived prefix is isolated to this branch and recent context is preserved."
	if reused {
		msg = "Created isolated summarized session reusing existing summary; archived prefix is isolated to this branch and recent context is preserved."
	}
	if sel.Warning != "" {
		msg += " " + sel.Warning
	}
	return ForkSummaryResult{
		RunID:         child,
		SourceRunID:   id,
		SessionID:     child,
		Summarized:    true,
		ReusedSummary: reused,
		PrefixCount:   sel.PrefixCount,
		TailStart:     sel.TailStart,
		TailTokens:    sel.TailTokens,
		Reduced:       sel.Reduced,
		Warning:       sel.Warning,
		Message:       msg,
	}, nil
}

func branchCheckpoint(workspace, id, child string, view sessionCheckpoint) (agent.Snapshot, Metadata) {
	state := agent.NewSnapshot(child, view.Snapshot.Agent)
	state.SessionID = child
	state.WorkspaceID = workspace
	state.Status = agent.RunRecoverable
	state.Agent.RunID = child
	state.Agent.SessionID = child
	state.Agent.ContextRequest = ycontext.Request{}
	state.Agent.RunNonce = ""
	state.Agent.RuntimeViewInstanceID = ""
	state.Agent.State = agent.StateIdle
	state.Agent.PendingApproval = nil
	state.Agent.FollowUpQueue = nil
	state.Agent.PendingSteering = nil
	state.Agent.IdempotencyKey = ""
	state.Agent.PolicyIdentity = policy.Identity{}
	state.Agent.AuthorizationExpiresAt = time.Time{}
	state.Agent.PolicyVersion = ""
	state.Agent.RecoverableErrMsg = ""
	state.IdempotencyKey = ""
	m := view.Metadata
	m.SessionID = child
	m.ParentID = ""
	m.Origin = id
	m.OriginVersion = view.Snapshot.Version
	m.ContinuedFrom = ""
	m.Pending = nil
	return state, m
}
