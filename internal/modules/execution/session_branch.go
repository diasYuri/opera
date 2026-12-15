package execution

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	ycontext "github.com/diasYuri/y/pkg/context"
	"github.com/diasYuri/y/pkg/policy"
)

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
	state, err = s.Store.Load(ctx, child)
	if err != nil {
		return "", err
	}
	if s.SessionMemory != nil {
		s.materializeContext(ctx, child)
	}
	return child, s.index(ctx, child, m, Result{State: "branched", Checkpoint: state.Version})
}

// ForkSummary creates a new session from a compacted copy of a completed run.
// The source checkpoint is left untouched.
func (s *Service) ForkSummary(ctx context.Context, id string) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := s.register(id, cancel, ctx, "compaction"); err != nil {
		return "", err
	}
	defer s.unregister(id, nil)
	view, memory, compacted, err := s.summarizeCheckpoint(ctx, id)
	if err != nil {
		return "", err
	}
	if !compacted.Applied {
		return "", errors.New("session could not be summarized")
	}

	child := rand.Text()
	state, metadata := branchCheckpoint(s.Workspace, id, child, view)
	state.Agent.Transcript = compacted.Messages
	if err := s.saveMetadata(ctx, child, metadata); err != nil {
		return "", err
	}
	if err := s.Store.Save(ctx, child, 0, state); err != nil {
		return "", err
	}
	memory = summarizer.Context{Markdown: memory.Markdown}
	if err := s.SessionMemory.Commit(ctx, child, memory); err != nil {
		return "", err
	}
	s.materializeContext(ctx, child)
	state, err = s.Store.Load(ctx, child)
	if err != nil {
		return "", err
	}
	return child, s.index(ctx, child, metadata, Result{State: "branched", Checkpoint: state.Version})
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
