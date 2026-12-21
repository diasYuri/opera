package execution

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/agent"
)

var ErrChildOwned = errors.New("child assignment is owned by another attempt")

type versionedRecords interface {
	CAS(context.Context, string, string, uint64, any) error
}

type batchVersionedRecords interface {
	versionedRecords
	CASBatch(context.Context, []records.CASWrite) error
}

func (w *Work) casChild(ctx context.Context, child Child, version uint64) error {
	store, ok := w.Store.(versionedRecords)
	if !ok {
		return errors.New("child admission requires a versioned record store")
	}
	return delegationPersistenceError("save child assignment", store.CAS(ctx, "children", child.ID, version, storedChild{Child: child}))
}

func (w *Work) admitChild(ctx context.Context, parent, name, prompt, taskID string, depth int, idempotencyKey string) (Child, bool, error) {
	return w.admitChildWithSkillPrompt(ctx, parent, name, prompt, "", taskID, depth, idempotencyKey)
}

func (w *Work) admitChildWithSkillPrompt(ctx context.Context, parent, name, prompt, skillPrompt, taskID string, depth int, idempotencyKey string) (Child, bool, error) {
	child := Child{
		ID:                   newOwnerToken(),
		ParentID:             parent,
		Depth:                depth,
		Name:                 name,
		Mode:                 "durable",
		Status:               ChildQueued,
		CreatedAt:            time.Now().UTC(),
		Request:              ChildRequest{ParentID: parent, Name: name, Prompt: prompt, Mode: "durable"},
		TaskID:               taskID,
		admissionFingerprint: childAdmissionFingerprint(parent, name, prompt, taskID),
		nodeID:               taskID,
		skillPrompt:          skillPrompt,
	}
	if idempotencyKey != "" {
		child.ID = childIDForAdmission(parent, idempotencyKey)
	}
	if err := w.casChild(ctx, child, 0); err == nil {
		return child, true, nil
	} else if !errors.Is(err, records.ErrConflict) || idempotencyKey == "" {
		return Child{}, false, err
	}
	stored, err := w.child(ctx, child.ID)
	if err != nil {
		return Child{}, false, err
	}
	if stored.admissionFingerprint != child.admissionFingerprint {
		return Child{}, false, errors.New("idempotency key was already used for a different child assignment")
	}
	return stored, false, nil
}

func (w *Work) claimChild(ctx context.Context, id string) (Child, error) {
	for range 8 {
		doc, err := w.Store.Get(ctx, "children", id)
		if err != nil {
			return Child{}, err
		}
		var child Child
		if err := json.Unmarshal(doc.Data, &child); err != nil {
			return Child{}, err
		}
		switch child.Status {
		case ChildQueued, ChildWaitingApproval:
		case ChildInterrupted:
			if child.owner != "" {
				return Child{}, fmt.Errorf("%w: interrupted assignment still has an owner", ErrChildOwned)
			}
		case ChildRunning:
			return Child{}, fmt.Errorf("%w: %s", ErrChildOwned, child.owner)
		default:
			return Child{}, fmt.Errorf("child assignment is already finalized as %s", child.Status)
		}
		child.Status = ChildRunning
		child.attempt++
		child.owner = newOwnerToken()
		child.StartedAt = time.Now().UTC()
		child.FinishedAt = time.Time{}
		child.retryAt = time.Time{}
		child.DeliveryState = ""
		child.Error = ""
		child.LegacyResult = nil
		child.Outcome = Result{ID: child.ID, SessionID: child.Outcome.SessionID, State: "running", Checkpoint: child.Outcome.Checkpoint}
		if err := w.casChild(ctx, child, doc.Version); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return Child{}, err
		}
		return child, nil
	}
	return Child{}, records.ErrConflict
}

func (w *Work) finishClaim(child Child, result Result, runErr error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range 8 {
		doc, err := w.Store.Get(ctx, "children", child.ID)
		if err != nil {
			return executionInfrastructureError("load child record for finalization", err)
		}
		var current Child
		if err := json.Unmarshal(doc.Data, &current); err != nil {
			return executionInfrastructureError("decode child record for finalization", err)
		}
		if current.attempt != child.attempt {
			return ErrChildOwned
		}
		if current.owner != child.owner || current.owner == "" {
			if current.owner == "" && !current.FinishedAt.IsZero() && (current.Status == ChildCanceled || current.Status == ChildCompleted || current.Status == ChildFailed || current.Status == ChildWaitingApproval || current.Status == ChildInterrupted) {
				return nil
			}
			return ErrChildOwned
		}
		if current.FinishedAt.IsZero() && current.Status == ChildRunning {
			current.Outcome = result
			current.FinishedAt = time.Now().UTC()
			current.retryAt = time.Time{}
			if runErr != nil {
				current.Error = runErr.Error()
			} else {
				current.Error = ""
			}
			switch {
			case current.ExplicitCancel:
				current.Status = ChildCanceled
				current.Outcome.Approval = nil
				current.Outcome.ExitCode = 130
				current.Outcome.State = "canceled"
			case result.ExitCode == 4 || errors.Is(runErr, agent.ErrOperationInDoubt):
				current.Status = ChildFailed
				current.Outcome.State = "in_doubt"
				current.Outcome.ExitCode = 4
			case errors.Is(runErr, ErrExecutionInfrastructure):
				current.Status = ChildFailed
				current.Outcome.State = childInfrastructureErrorState
			case errors.Is(runErr, context.Canceled), errors.Is(runErr, context.DeadlineExceeded), result.ExitCode == 130:
				current.Status = ChildInterrupted
			case runErr != nil:
				retryable, retryErr := w.retryableCheckpoint(ctx, child.ID)
				retryable = retryable && result.State == string(agent.RunRecoverable) && !errors.Is(runErr, errDelegationCompletionStalled) && !errors.Is(runErr, errWorkIncomplete)
				if errors.Is(retryErr, agent.ErrOperationInDoubt) {
					current.Status = ChildFailed
					current.Outcome.State = "in_doubt"
					current.Outcome.ExitCode = 4
					current.Error = retryErr.Error()
				} else if retryErr != nil {
					return executionInfrastructureError("inspect child recovery checkpoint", retryErr)
				} else if retryable && current.retryCount < maxAutomaticChildRetries {
					current.Status = ChildInterrupted
					current.retryCount++
					current.retryAt = time.Now().UTC().Add(childRetryDelay(current.ID, current.retryCount))
				} else {
					current.Status = ChildFailed
					if retryable {
						current.Error = "automatic recovery attempts exhausted: " + runErr.Error()
					}
				}
			case result.ExitCode == 0:
				current.Status = ChildCompleted
			case result.ExitCode == 3:
				current.Status = ChildWaitingApproval
			case result.ExitCode == 130:
				current.Status = ChildCanceled
			default:
				current.Status = ChildFailed
			}
			current.DeliveryState = classifyDelivery(result, current.Status, runErr, current.DeliveryContractVersion)
			current.owner = ""
			if err := w.casChild(ctx, current, doc.Version); errors.Is(err, records.ErrConflict) {
				continue
			} else if err != nil {
				return executionInfrastructureError("persist child finalization", err)
			}
			return nil
		}
		// A cancellation or another terminal decision won the CAS. Repeated
		// finalization for the same attempt is intentionally a no-op.
		if current.Status == ChildCanceled || current.Status == ChildCompleted || current.Status == ChildFailed || current.Status == ChildWaitingApproval || current.Status == ChildInterrupted {
			return nil
		}
		return ErrChildOwned
	}
	return executionInfrastructureError("finalize child after repeated record conflicts", records.ErrConflict)
}

func newOwnerToken() string {
	return rand.Text()
}

func childIDForAdmission(parent, key string) string {
	sum := sha256.Sum256([]byte(parent + "\x00" + key))
	return "child-" + hex.EncodeToString(sum[:16])
}

func childAdmissionFingerprint(parent, name, prompt, taskID string) string {
	payload, _ := json.Marshal(struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
		Prompt string `json:"prompt"`
		TaskID string `json:"task_id"`
	}{parent, name, prompt, taskID})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func (w *Work) CancelChild(ctx context.Context, parent, id string) error {
	for range 8 {
		doc, err := w.Store.Get(ctx, "children", id)
		if err != nil {
			return err
		}
		var child Child
		if err := json.Unmarshal(doc.Data, &child); err != nil {
			return err
		}
		if child.ParentID != parent {
			return errors.New("child does not belong to parent")
		}
		if child.Status == ChildCompleted || child.Status == ChildFailed {
			return fmt.Errorf("child assignment is already finalized as %s", child.Status)
		}
		if child.Status != ChildCanceled {
			child.ExplicitCancel = true
			child.Status = ChildCanceled
			child.DeliveryState = "canceled"
			child.retryAt = time.Time{}
			child.Error = ""
			child.LegacyResult = nil
			child.Outcome = Result{ID: child.ID, SessionID: child.Outcome.SessionID, State: "canceled", ExitCode: 130, Checkpoint: child.Outcome.Checkpoint}
			child.FinishedAt = time.Now().UTC()
			if err := w.casChild(ctx, child, doc.Version); errors.Is(err, records.ErrConflict) {
				continue
			} else if err != nil {
				return err
			}
		}
		w.mu.Lock()
		if job := w.jobs[id]; job != nil {
			job.cancel()
		}
		w.mu.Unlock()
		return nil
	}
	return records.ErrConflict
}

func (w *Work) setActiveClaim(child Child) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeClaims == nil {
		w.activeClaims = make(map[string]Child)
	}
	w.activeClaims[child.ID] = child
}

func (w *Work) clearActiveClaim(id string, attempt uint64, owner string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if claim, ok := w.activeClaims[id]; ok && claim.attempt == attempt && claim.owner == owner {
		delete(w.activeClaims, id)
	}
}

// ValidateClaim is called at the tool-effect boundary. Root runs have no child
// record and pass through; a stale child attempt is denied before tool effects.
func (w *Work) ValidateClaim(ctx context.Context, id string) error {
	child, err := w.child(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if child.ParentID == "" {
		return nil
	}
	w.mu.Lock()
	claim, ok := w.activeClaims[id]
	w.mu.Unlock()
	if !ok || child.Status != ChildRunning || claim.attempt != child.attempt || claim.owner != child.owner {
		return ErrChildOwned
	}
	return nil
}
