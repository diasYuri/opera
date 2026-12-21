package execution

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/diasYuri/y/pkg/agent"
)

type activeOperation struct {
	ctx       context.Context
	cancel    context.CancelFunc
	exclusive bool
}

func (s *Service) register(id string, cancel context.CancelFunc, ctx context.Context, exclusiveAction string) error {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.closed {
		return errors.New("execution service is closed")
	}
	exclusive := exclusiveAction != ""
	if exclusive && (s.reconfiguring || len(s.active) > 0) {
		return errors.New(exclusiveAction + " requires idle execution")
	}
	if s.reconfiguring {
		return errors.New("execution service is applying a composition change")
	}
	if _, ok := s.active[id]; ok {
		return errors.New("run is already active")
	}
	if s.active == nil {
		s.active = make(map[string]activeOperation)
	}
	s.active[id] = activeOperation{ctx: ctx, cancel: cancel, exclusive: exclusive}
	if exclusive {
		s.reconfiguring = true
	}
	s.activeWG.Add(1)
	return nil
}

func (s *Service) unregister(id string, settled chan struct{}) {
	s.activeMu.Lock()
	if s.active[id].exclusive {
		s.reconfiguring = false
	}
	delete(s.active, id)
	if settled != nil {
		close(settled)
	}
	s.activeMu.Unlock()
	s.activeWG.Done()
}

// Close drains complete application executions and stops managed observers before dependent runners, providers and stores close.
func (s *Service) Close(ctx context.Context) error {
	s.activeMu.Lock()
	s.closed = true
	if s.stopObservers != nil {
		s.stopObservers()
	}
	for _, operation := range s.active {
		operation.cancel()
	}
	s.activeMu.Unlock()
	if s.Backstage != nil {
		s.Backstage.stop()
	}
	var errs []error
	if s.Work != nil {
		if err := s.Work.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	done := make(chan struct{})
	go func() { s.activeWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		errs = append(errs, ctx.Err())
		return errors.Join(errs...)
	}
	if s.Backstage != nil {
		if err := s.Backstage.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// CancelRun cancels an admitted run in this execution service by ID.
func (s *Service) CancelRun(id string) error {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if operation, ok := s.active[id]; ok && !operation.exclusive {
		operation.cancel()
		return nil
	}
	return agent.ErrRunNotActive
}

func (s *Service) Active() bool {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	return len(s.active) > 0
}

// AtReconfigurationPoint prevents new executions from entering between the
// persisted safe-point check and a change. A management tool can apply its
// change from the sole active run identified by exceptRun.
func (s *Service) AtReconfigurationPoint(ctx context.Context, exceptRun string, apply func() error) error {
	return s.AtIdlePoint(exceptRun, func() error {
		if err := s.CheckReconfiguration(ctx, exceptRun); err != nil {
			return err
		}
		return apply()
	})
}

func (s *Service) AtIdlePoint(exceptRun string, apply func() error) error {
	s.activeMu.Lock()
	_, own := s.active[exceptRun]
	if s.closed || s.reconfiguring || len(s.active) > 1 || (len(s.active) == 1 && !own) {
		s.activeMu.Unlock()
		return errors.New("reconfiguration requires an idle execution safe point")
	}
	s.reconfiguring = true
	s.activeMu.Unlock()
	defer func() {
		s.activeMu.Lock()
		s.reconfiguring = false
		s.activeMu.Unlock()
	}()
	return apply()
}

func (s *Service) CheckReconfiguration(ctx context.Context, exceptRun string) error {
	s.activeMu.Lock()
	count := len(s.active)
	_, own := s.active[exceptRun]
	s.activeMu.Unlock()
	if count != 0 && (count > 1 || !own) {
		return errors.New("reconfiguration requires an idle execution safe point")
	}
	documents, err := s.Records.List(ctx, "sessions")
	if err != nil {
		return err
	}
	latest := make(map[string]SessionEntry, len(documents))
	for _, doc := range documents {
		var entry SessionEntry
		if err := json.Unmarshal(doc.Data, &entry); err != nil {
			return err
		}
		sessionID := entry.SessionID
		if sessionID == "" {
			sessionID = entry.ID
		}
		previous, found := latest[sessionID]
		if !found || entry.Updated.After(previous.Updated) {
			latest[sessionID] = entry
		}
	}
	for _, entry := range latest {
		if entry.ID == exceptRun {
			continue
		}
		if entry.State == "waiting_approval" || entry.State == "awaiting_approval" || entry.State == "waiting_children" {
			return errors.New("resolve pending approvals before changing extension generations")
		}
	}
	return nil
}
