package execution

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
)

type Update struct {
	Event  *Event
	Result *Result
	Error  error
}
type Execution struct {
	ID      string
	Updates <-chan Update
	cancel  context.CancelFunc
}

// NewExecution creates an execution stream for adapters that implement the
// Executor contract outside the app package. Cancel remains owned by the app
// so callers cannot replace it after the run starts.
func NewExecution(id string, updates <-chan Update, cancel context.CancelFunc) *Execution {
	return &Execution{ID: id, Updates: updates, cancel: cancel}
}

func (e *Execution) Cancel() {
	if e.cancel != nil {
		e.cancel()
	}
}

// Start owns the worker goroutine. UI commands only consume actions/events.
func (s *Service) Start(root context.Context, request Request) *Execution {
	if request.ID == "" {
		request.ID = rand.Text()
		request.newRun = true
	}
	ctx, cancel := context.WithCancel(root)
	updates := make(chan Update, 32)
	execution := NewExecution(request.ID, updates, cancel)
	go func() {
		defer close(updates)
		defer cancel()
		result, err := s.executeWithClaim(ctx, request, func(runCtx context.Context, event Event) error {
			select {
			case updates <- Update{Event: &event}:
				return nil
			case <-runCtx.Done():
				return runCtx.Err()
			}
		})
		terminal := Update{Result: &result, Error: err}
		select {
		case updates <- terminal:
			return
		default:
		}
		if result.ExitCode == 130 || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// An abandoned foreground consumer cannot hold a canceled run open.
			// If needed, evict one buffered update to publish its terminal result.
			select {
			case <-updates:
			default:
			}
			updates <- terminal
			return
		}
		select {
		case updates <- terminal:
		case <-ctx.Done():
		}
	}()
	return execution
}

// foregroundEvents preserves reception order across a run and its descendants.
func (s *Service) foregroundEvents(ctx context.Context, cancel context.CancelFunc, id, sessionID string, emit func(Event) error) (func() error, func()) {
	if emit == nil {
		return func() error { return nil }, func() {}
	}
	var mu sync.Mutex
	var streamErr error
	unsubscribe := s.Runner.Subscribe(func(envelope agent.EventEnvelope) {
		parent := ""
		if envelope.RunID != id {
			if s.Work == nil || !s.Work.Descendant(ctx, envelope.RunID, id) {
				return
			}
			parent = id
		}
		event, safeTools := projectExecutionEvent(envelope, parent, sessionID)
		if s.Work != nil && envelope.Type == "tool_completed" && isSupervisionMutation(safeTools) {
			if snapshot, err := s.Work.Supervision(ctx, envelope.RunID); err == nil {
				event.Supervision = &snapshot
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if streamErr == nil {
			streamErr = emit(event)
			if streamErr != nil {
				cancel()
			}
		}
	})
	return func() error {
		mu.Lock()
		defer mu.Unlock()
		return streamErr
	}, unsubscribe
}

func executionEvent(envelope agent.EventEnvelope, parent, sessionID string) Event {
	event, _ := projectExecutionEvent(envelope, parent, sessionID)
	return event
}

func projectExecutionEvent(envelope agent.EventEnvelope, parent, sessionID string) (Event, []string) {
	event := Event{
		ParentRunID: parent, SchemaVersion: 1, Type: string(envelope.Type), RunID: envelope.RunID,
		SessionID: sessionID, Sequence: envelope.Sequence, Timestamp: envelope.Timestamp, Data: envelope.Payload,
	}
	return projectForegroundEvent(event)
}

// ProjectForegroundEvent sanitizes product event data for foreground display.
// Subagent tool-call IDs become opaque stable keys so the TUI can correlate
// calls and results without exposing provider identifiers.
func ProjectForegroundEvent(event Event) Event {
	projected, _ := projectForegroundEvent(event)
	return projected
}

func projectForegroundEvent(event Event) (Event, []string) {
	var tools []string
	event.Data, tools = safeEventPayload(event.Data)
	var payload struct {
		Text string `json:"text_delta"`
		Tool struct {
			Name string `json:"name"`
		} `json:"tool_call"`
	}
	_ = json.Unmarshal(event.Data, &payload)
	event.Text = payload.Text
	event.Tool = payload.Tool.Name
	return event, tools
}

type Control struct {
	ID, RunID, Kind, Text, State, Error string
	Created                             time.Time
}

func (s *Service) FollowUp(id, text string) error {
	return s.sendControl(id, "follow_up", text, func(message ai.Message) error { return s.Runner.FollowUp(id, message) })
}
func (s *Service) FollowUpWithImages(id, text string, paths []string) error {
	return s.sendControlMessage(id, "follow_up", text, paths, func(message ai.Message) error { return s.Runner.FollowUp(id, message) })
}
func (s *Service) Steer(id, text string) error {
	return s.sendControl(id, "steer", text, func(message ai.Message) error { return s.Runner.Steer(id, message) })
}
func (s *Service) sendControl(id, kind, text string, apply func(ai.Message) error) error {
	return s.sendControlMessage(id, kind, text, nil, apply)
}
func (s *Service) sendControlMessage(id, kind, text string, paths []string, apply func(ai.Message) error) error {
	s.activeMu.Lock()
	if s.closed {
		s.activeMu.Unlock()
		return errors.New("execution service is closed")
	}
	s.activeWG.Add(1)
	s.activeMu.Unlock()
	defer s.activeWG.Done()

	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	seq := uint64(0)
	if s.Records != nil {
		doc, err := s.Records.Get(context.Background(), "control-sequences", id)
		if err == nil {
			if err := json.Unmarshal(doc.Data, &seq); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		seq++
		if err := s.Records.Put(context.Background(), "control-sequences", id, seq); err != nil {
			return err
		}
	}
	key := id + ":" + fmt.Sprintf("%020d", seq) + ":" + rand.Text()
	content := []ai.ContentBlock{{Type: ai.ContentText, Text: text}}
	if len(paths) > 0 {
		if s.LoadImages == nil {
			return errors.New("image input is unavailable")
		}
		_, err := s.LoadImages(context.Background(), paths)
		if err != nil {
			return err
		}
		for _, path := range paths {
			content = append(content, contextdata.ImageReference(path))
		}
	}
	message := ai.Message{ID: key, Role: ai.RoleUser, Content: content}
	if s.Records == nil {
		return apply(message)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	event := Control{ID: key, RunID: id, Kind: kind, Text: text, State: "requested", Created: time.Now().UTC()}
	if err := s.Records.Put(ctx, "controls", key, event); err != nil {
		return err
	}
	err := apply(message)
	event.State = "accepted"
	if err != nil {
		event.State = "rejected"
		event.Error = err.Error()
	}
	if saveErr := s.Records.Put(ctx, "controls", key, event); saveErr != nil {
		return saveErr
	}
	return err
}
