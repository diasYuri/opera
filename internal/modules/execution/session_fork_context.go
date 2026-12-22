package execution

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
)

const maxForkContextTokens int64 = 20_000

func (s *Service) ForkContextWithResult(ctx context.Context, id string) (ForkSummaryResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := s.register(id, cancel, ctx, "fork"); err != nil {
		return ForkSummaryResult{}, err
	}
	defer s.unregister(id, nil)
	if s.SessionMemory == nil {
		return ForkSummaryResult{}, errors.New("session context storage is unavailable")
	}
	view, err := s.checkpointForCompaction(ctx, id, false)
	if err != nil {
		return ForkSummaryResult{}, err
	}
	session := view.Metadata.SessionID
	var result ForkSummaryResult
	err = s.runOnCompactionLane(ctx, session, id, func(laneCtx context.Context) error {
		var forkErr error
		result, forkErr = s.forkContextInLane(laneCtx, id, session, view)
		return forkErr
	})
	return result, err
}

func (s *Service) forkContextInLane(ctx context.Context, id, session string, view sessionCheckpoint) (ForkSummaryResult, error) {
	raw := view.Snapshot.Agent.Transcript
	if len(raw) > 0 && !summarizer.Settled(raw) {
		return ForkSummaryResult{}, errors.New("fork requires settled tool calls")
	}
	parentContext, err := s.SessionMemory.Read(ctx, session)
	if err != nil {
		return ForkSummaryResult{}, err
	}
	contextInput := strings.TrimSpace(strings.Join([]string{parentContext.SeedMarkdown, parentContext.Markdown}, "\n\n"))
	input := make([]ai.Message, 0, len(raw)+1)
	if contextInput != "" {
		input = append(input, summarizer.SummaryMessage("Existing hidden session context:\n\n"+contextInput))
	}
	input = append(input, CloneMessages(raw)...)

	var summary string
	if len(input) > 0 {
		if s.Summarizer == nil {
			return ForkSummaryResult{}, errors.New("summarizer unavailable")
		}
		summary, err = s.summarize(ctx, id, session, "", input)
		if err != nil {
			return ForkSummaryResult{}, err
		}
	}

	child := rand.Text()
	state, metadata := branchCheckpoint(s.Workspace, id, child, view)
	state.Agent.Transcript = nil

	parentReference := fmt.Sprintf(
		"## Parent session reference\n\n- Run: `%s`\n- Session: `%s`\n- Checkpoint: `%d`",
		id, session, view.Snapshot.Version,
	)
	if summary != "" {
		summary = execSegmentRefPattern.ReplaceAllString(summary, "archived context reference")
		summary = strings.TrimSpace(summary) + "\n\n" + parentReference
	} else {
		summary = parentReference
	}

	modelID := s.ModelInfo.ID
	if modelID == "" {
		modelID = s.Model
	}
	contextTokens := summarizer.NewLocalCounter(modelID, summarizer.DefaultBudgetPolicy()).CountMessage(summarizer.SummaryMessage(summary))
	if contextTokens > maxForkContextTokens {
		return ForkSummaryResult{}, fmt.Errorf("fork context uses %d estimated tokens, above the %d-token limit", contextTokens, maxForkContextTokens)
	}
	var tasks any
	if s.Work != nil {
		tasks, err = s.Work.Tasks(ctx, id)
		if err != nil {
			return ForkSummaryResult{}, err
		}
	}

	if s.ContextArchive != nil && !s.ContextArchive.ReadOnly && session != "" && parentContext.SeedMarkdown == "" {
		srcScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: session}
		dstScope := summarizer.ContextScope{Workspace: s.Workspace, SessionID: child}
		if _, forkErr := s.ContextArchive.ForkArchive(ctx, srcScope, dstScope, len(raw)); forkErr != nil &&
			!errors.Is(forkErr, records.ErrNotFound) && !errors.Is(forkErr, sql.ErrNoRows) {
			return ForkSummaryResult{}, forkErr
		}
	}

	if err := s.SessionMemory.Commit(ctx, child, summarizer.Context{SeedMarkdown: summary, HeadRun: child}); err != nil {
		return ForkSummaryResult{}, err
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
	s.materializeContext(ctx, child)

	saved, err := s.Store.Load(ctx, child)
	if err != nil {
		return ForkSummaryResult{}, err
	}
	if err := s.index(ctx, child, metadata, Result{State: "branched", Checkpoint: saved.Version}); err != nil {
		return ForkSummaryResult{}, err
	}
	return ForkSummaryResult{
		RunID:           child,
		SourceRunID:     id,
		SourceSessionID: session,
		SessionID:       child,
		Summarized:      len(input) > 0,
		ContextTokens:   contextTokens,
		Message:         "Created a clean session with compact hidden context and a reference to its parent session.",
	}, nil
}
