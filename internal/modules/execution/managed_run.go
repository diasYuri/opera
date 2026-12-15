package execution

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"

	"github.com/diasYuri/y/pkg/agent"
)

// ManagedRun is one invocation of a durable run. Keep the handle to reattach
// while the service is open. The event cursor is the SDK sequence for this ID.
type ManagedRun struct {
	id      string
	service *Service
	done    chan struct{}
	result  Result
	runErr  error

	mu      sync.Mutex
	cursor  uint64
	changed chan struct{}
}

// RunEventCursor identifies a durable event position. The zero value starts
// from the beginning; a nonzero position belongs to exactly one run ID.
type RunEventCursor struct {
	RunID    string
	Sequence uint64
}

// StartRun admits a run whose lifetime belongs to scope, independently of
// any observer. Admission errors are synchronous. Execution errors are in Wait.
func (s *Service) StartRun(scope context.Context, request Request) (*ManagedRun, error) {
	if err := scope.Err(); err != nil {
		return nil, err
	}
	if request.Approve != "" && request.Deny != "" {
		return nil, errors.New("choose either approve or deny")
	}
	if s.Runner == nil || s.Store == nil {
		return nil, errors.New("managed execution requires a runner and durable store")
	}
	id := request.ID
	if id == "" {
		id = rand.Text()
	}
	ctx, cancel, observation, err := s.beginRun(scope, id)
	if err != nil {
		return nil, err
	}
	run := &ManagedRun{id: id, service: s, done: make(chan struct{}), changed: make(chan struct{})}
	go func() {
		run.result, run.runErr = s.executeRun(ctx, cancel, id, request, observation, nil, run)
		if ctx.Err() != nil && errors.Is(run.runErr, ctx.Err()) {
			run.result.ExitCode = 130
		}
		cancel()
		s.unregister(id, run.done)
	}()
	return run, nil
}

// trackEvents runs after checkpoint identity validation, before the runner can
// append events. Until then the durable prefix is unavailable to observers.
func (r *ManagedRun) trackEvents(ctx context.Context, resume bool) (func(), error) {
	if resume {
		events, err := r.service.Store.Read(ctx, r.id, 0)
		if err != nil {
			return nil, fmt.Errorf("read event prefix for %s: %w", r.id, err)
		}
		if len(events) > 0 {
			r.advance(events[len(events)-1].Sequence)
		}
	}
	return r.service.Runner.Subscribe(func(envelope agent.EventEnvelope) {
		if envelope.RunID == r.id {
			r.advance(envelope.Sequence)
		}
	}), nil
}

func (r *ManagedRun) advance(sequence uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence > r.cursor {
		r.cursor = sequence
		close(r.changed)
		r.changed = make(chan struct{})
	}
}

func (r *ManagedRun) ID() string { return r.id }

// Wait returns the invocation outcome after finalization, independently of
// event consumption. Canceling ctx stops waiting and leaves the run active.
func (r *ManagedRun) Wait(ctx context.Context) (Result, error) {
	select {
	case <-r.done:
		return r.outcome()
	default:
	}
	select {
	case <-r.done:
		return r.outcome()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func (r *ManagedRun) outcome() (Result, error) {
	result := r.result
	result.StructuredOutput = append([]byte(nil), result.StructuredOutput...)
	if result.Approval != nil {
		approval := *result.Approval
		approval.Arguments = append([]byte(nil), approval.Arguments...)
		result.Approval = &approval
	}
	return result, r.runErr
}

// Observe streams this run ID's events after its exclusive durable cursor.
// Child runs have their own cursors. An active observer receives a terminal
// update after the last event. Cancel ctx to detach, and use Wait for the
// outcome if reading events is unnecessary or observation is interrupted.
func (r *ManagedRun) Observe(ctx context.Context, after RunEventCursor) <-chan Update {
	updates := make(chan Update, 1)
	if after != (RunEventCursor{}) && after.RunID != r.id {
		updates <- Update{Error: fmt.Errorf("observation cursor does not belong to run %s", r.id)}
		close(updates)
		return updates
	}
	ctx, release, err := r.service.beginObservation(ctx)
	if err != nil {
		updates <- Update{Error: err}
		close(updates)
		return updates
	}
	go func() {
		defer release()
		defer close(updates)
		r.observe(ctx, after.Sequence, updates)
	}()
	return updates
}

func (s *Service) beginObservation(parent context.Context) (context.Context, func(), error) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.closed {
		return nil, nil, errors.New("execution service is closed")
	}
	if s.observers == nil {
		s.observers, s.stopObservers = context.WithCancel(context.Background())
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(s.observers, cancel)
	s.activeWG.Add(1)
	return ctx, func() {
		stop()
		cancel()
		s.activeWG.Done()
	}, nil
}

func (r *ManagedRun) observe(ctx context.Context, after uint64, updates chan<- Update) {
	send := func(update Update) bool {
		select {
		case <-ctx.Done():
			return false
		case updates <- update:
			return true
		}
	}
	for ctx.Err() == nil {
		// Check completion before taking the watermark. A completed
		// invocation cannot advance it, even if the same ID is resumed.
		settled := false
		select {
		case <-r.done:
			settled = true
		default:
		}
		r.mu.Lock()
		cursor, changed := r.cursor, r.changed
		r.mu.Unlock()
		if after < cursor {
			events, err := r.service.Store.Read(ctx, r.id, after)
			if err != nil {
				send(Update{Error: fmt.Errorf("observe run %s after %d: %w", r.id, after, err)})
				return
			}
			for _, envelope := range events {
				if envelope.Sequence > cursor {
					break
				}
				if envelope.Sequence <= after {
					continue
				}
				event := executionEvent(envelope, "", envelope.SessionID)
				if !send(Update{Event: &event}) {
					return
				}
				after = event.Sequence
			}
			if after < cursor {
				send(Update{Error: fmt.Errorf("durable cursor %d for run %s is unavailable", cursor, r.id)})
				return
			}
		}
		if settled {
			if after > cursor {
				send(Update{Error: fmt.Errorf("observation cursor %d exceeds the durable cursor %d for run %s", after, cursor, r.id)})
				return
			}
			result, err := r.outcome()
			send(Update{Result: &result, Error: err})
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-r.done:
		case <-changed:
		}
	}
}
