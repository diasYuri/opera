package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/diasYuri/opera/internal/modules/accounting"
	"github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
)

type SessionEntry struct {
	ID            string    `json:"id"`
	SessionID     string    `json:"session_id"`
	Parent        string    `json:"parent,omitempty"`
	Origin        string    `json:"origin,omitempty"`
	OriginVersion uint64    `json:"origin_version,omitempty"`
	State         string    `json:"state"`
	Checkpoint    uint64    `json:"checkpoint"`
	Updated       time.Time `json:"updated"`
	Worker        bool      `json:"worker"`
}

func (s *Service) index(ctx context.Context, id string, m Metadata, result Result) error {
	if s.Records == nil {
		return nil
	}
	return s.Records.Put(ctx, "sessions", id, SessionEntry{ID: id, SessionID: m.SessionID, Parent: m.ParentID, Origin: m.Origin, OriginVersion: m.OriginVersion, State: result.State, Checkpoint: result.Checkpoint, Updated: time.Now().UTC(), Worker: m.Worker})
}
func (s *Service) Sessions(ctx context.Context, offset, limit int) ([]SessionEntry, error) {
	if offset < 0 || limit < 1 || limit > 1000 {
		return nil, errors.New("invalid pagination: offset >= 0; limit 1..1000")
	}
	docs, err := s.Records.List(ctx, "sessions")
	if err != nil {
		return nil, err
	}
	out := []SessionEntry{}
	for _, doc := range docs {
		var entry SessionEntry
		if err := json.Unmarshal(doc.Data, &entry); err != nil {
			return nil, err
		}
		if entry.State == "running" || entry.State == "queued" {
			s.activeMu.Lock()
			_, active := s.active[entry.ID]
			s.activeMu.Unlock()
			if !active {
				entry.State = "interrupted"
			}
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	grouped := []SessionEntry{}
	seen := map[string]bool{}
	heads := map[string]string{}
	for _, entry := range out {
		key := entry.SessionID
		if key == "" {
			key = entry.ID
		}
		if seen[key] {
			continue
		}
		if s.SessionMemory != nil && entry.Parent == "" && entry.State == "completed" {
			head, known := heads[key]
			if !known {
				memory, err := s.SessionMemory.Read(ctx, key)
				if err != nil {
					return nil, err
				}
				head = memory.HeadRun
				heads[key] = head
			}
			if head != "" && head != entry.ID {
				metadata, err := s.Metadata(ctx, entry.ID)
				if err != nil {
					return nil, err
				}
				if metadata.ContinuedFrom != head {
					continue
				}
			}
		}
		seen[key] = true
		grouped = append(grouped, entry)
	}
	out = grouped
	if offset >= len(out) {
		return []SessionEntry{}, nil
	}
	return out[offset:min(len(out), offset+limit)], nil
}

type Inspection struct {
	Completion       *WorkCompletion            `json:"completion,omitempty"`
	Decisions        []policy.AuditEvent        `json:"decisions"`
	Usage            accounting.Summary         `json:"usage"`
	ArchivedOutputs  []records.Document         `json:"archived_outputs"`
	Controls         []records.Document         `json:"controls"`
	Boundaries       []records.Document         `json:"boundaries"`
	SchemaVersion    int                        `json:"schema_version"`
	Metadata         Metadata                   `json:"metadata"`
	Snapshot         agent.Snapshot             `json:"checkpoint"`
	Events           []agent.EventEnvelope      `json:"events"`
	Operations       []agent.OperationRecord    `json:"operations"`
	Tasks            any                        `json:"tasks"`
	Children         []Child                    `json:"children"`
	Supervision      SupervisionSnapshot        `json:"supervision"`
	DelegationEvents []DelegationLifecycleEvent `json:"delegation_events,omitempty"`
}

func (s *Service) workspaceMetadata(ctx context.Context, id string) (Metadata, error) {
	metadata, err := s.Metadata(ctx, id)
	if err != nil {
		return Metadata{}, err
	}
	if metadata.Workspace != s.Workspace {
		return Metadata{}, errors.New("session belongs to another workspace")
	}
	return metadata, nil
}

func (s *Service) readCheckpoint(ctx context.Context, id string) (sessionCheckpoint, error) {
	var view sessionCheckpoint
	var err error
	view.Metadata, err = s.workspaceMetadata(ctx, id)
	if err != nil {
		return view, err
	}
	view.Snapshot, err = s.Store.Load(ctx, id)
	if err != nil {
		return view, err
	}
	view.Operations, err = s.Store.Operations(ctx, id)
	return view, err
}

type sessionCheckpoint struct {
	Metadata   Metadata
	Snapshot   agent.Snapshot
	Operations []agent.OperationRecord
}

func (s *Service) Inspect(ctx context.Context, id string) (Inspection, error) {
	out := Inspection{SchemaVersion: 1}
	m, err := s.workspaceMetadata(ctx, id)
	if err != nil {
		return out, err
	}
	out.Metadata = m
	if m.WorkContract != "" {
		out.Completion, err = s.workCompletion(ctx, id, m)
		if err != nil {
			return out, err
		}
	}
	decisions, err := s.Records.List(ctx, "decisions")
	if err != nil {
		return out, err
	}
	for _, doc := range decisions {
		var event policy.AuditEvent
		if err := json.Unmarshal(doc.Data, &event); err != nil {
			return out, err
		}
		if event.Identity.RunID == id {
			out.Decisions = append(out.Decisions, event)
		}
	}
	sort.Slice(out.Decisions, func(i, j int) bool { return out.Decisions[i].Timestamp.Before(out.Decisions[j].Timestamp) })
	out.Usage, err = s.Usage(ctx, "run", id, "")
	if err != nil {
		return out, err
	}
	out.Operations, err = s.Store.Operations(ctx, id)
	if err != nil {
		return out, err
	}
	sensitiveOutputKeys := map[string]bool{}
	for i := range out.Operations {
		out.Operations[i] = safeOperationRecord(out.Operations[i])
		if strings.HasPrefix(out.Operations[i].ToolName, "subagent_") && out.Operations[i].ToolCallID != "" {
			sensitiveOutputKeys[id+":"+out.Operations[i].ToolCallID] = true
		}
	}
	archived, err := s.Records.List(ctx, "tool-output")
	if err != nil {
		return out, err
	}
	for _, doc := range archived {
		if strings.HasPrefix(doc.Key, id+":") && !sensitiveOutputKeys[doc.Key] {
			out.ArchivedOutputs = append(out.ArchivedOutputs, doc)
		}
	}
	controls, e := s.Records.List(ctx, "controls")
	if e != nil {
		return out, e
	}
	for _, doc := range controls {
		var v struct{ RunID string }
		if e := json.Unmarshal(doc.Data, &v); e != nil {
			return out, e
		}
		if v.RunID == id {
			out.Controls = append(out.Controls, doc)
		}
	}
	boundaries, e := s.Records.List(ctx, "boundaries")
	if e != nil {
		return out, e
	}
	for _, doc := range boundaries {
		if strings.HasPrefix(doc.Key, id+":") {
			out.Boundaries = append(out.Boundaries, doc)
		}
	}
	out.Snapshot, err = s.Store.Load(ctx, id)
	if err != nil {
		return out, err
	}
	out.Snapshot = safeInspectionSnapshot(out.Snapshot)
	out.Events, err = s.Store.Read(ctx, id, 0)
	if err != nil {
		return out, err
	}
	for i := range out.Events {
		out.Events[i], _ = safeEventEnvelope(out.Events[i])
	}
	if s.Work != nil {
		out.Tasks, err = s.Work.Tasks(ctx, id)
		if err != nil {
			return out, err
		}
		out.Children, err = s.Work.Children(ctx, id)
		if err != nil {
			return out, err
		}
		for i := range out.Children {
			out.Children[i] = safeInspectedChild(out.Children[i])
		}
		out.Supervision, err = s.Work.Supervision(ctx, id)
		if err != nil {
			return out, err
		}
		out.DelegationEvents, err = s.Work.DelegationEvents(ctx, id)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

func safeInspectionSnapshot(snapshot agent.Snapshot) agent.Snapshot {
	// Checkpoints carry runtime handoff and lease identifiers for recovery. They
	// remain durable internally but are not part of the inspection projection.
	snapshot.IdempotencyKey = ""
	snapshot.Owner = ""
	snapshot.LeaseExpiresAt = time.Time{}
	snapshot.Agent.RunNonce = ""
	snapshot.Agent.RuntimeViewInstanceID = ""
	snapshot.Agent.IdempotencyKey = ""
	if snapshot.Agent.PendingApproval != nil {
		pending := *snapshot.Agent.PendingApproval
		pending.RuntimeViewID = ""
		snapshot.Agent.PendingApproval = &pending
	}
	snapshot.Agent.Transcript = safeInspectionMessages(snapshot.Agent.Transcript)
	snapshot.Agent.FollowUpQueue = safeInspectionMessages(snapshot.Agent.FollowUpQueue)
	if snapshot.Result != nil {
		result := *snapshot.Result
		result.Messages = safeInspectionMessages(result.Messages)
		result.RuntimeViews = append([]agent.RuntimeViewInfo(nil), result.RuntimeViews...)
		for i := range result.RuntimeViews {
			view := &result.RuntimeViews[i]
			view.ID = ""
			view.Tools = append([]agent.ToolOrigin(nil), view.Tools...)
			for j := range view.Tools {
				view.Tools[j].Owner = ""
			}
			view.ContextSources = append([]agent.ContextSourceOrigin(nil), view.ContextSources...)
			for j := range view.ContextSources {
				view.ContextSources[j].Owner = ""
			}
			view.Hooks = append([]agent.HookOrigin(nil), view.Hooks...)
			for j := range view.Hooks {
				view.Hooks[j].Owner = ""
			}
		}
		snapshot.Result = &result
	}
	return snapshot
}

func safeInspectionMessages(messages []ai.Message) []ai.Message {
	messages = append([]ai.Message(nil), messages...)
	for i := range messages {
		message := &messages[i]
		message.ToolCalls = append([]ai.ToolCall(nil), message.ToolCalls...)
		sensitive := false
		for j := range message.ToolCalls {
			if !strings.HasPrefix(message.ToolCalls[j].Name, "subagent_") {
				continue
			}
			name, id := message.ToolCalls[j].Name, message.ToolCalls[j].ID
			message.ToolCalls[j] = ai.ToolCall{ID: id, Name: name}
			sensitive = true
		}
		if message.ToolResult != nil && strings.HasPrefix(message.ToolResult.ToolName, "subagent_") {
			message.ToolResult = &ai.ToolResult{ToolName: message.ToolResult.ToolName, IsError: message.ToolResult.IsError}
			sensitive = true
		}
		if sensitive {
			message.Content = nil
			message.StructuredOutput = nil
			message.ProviderMetadata = nil
			message.Details = nil
			message.Error = nil
		}
	}
	return messages
}

func safeInspectedChild(child Child) Child {
	child.Name = ""
	child.Request.Name = ""
	child.Request.Prompt = ""
	child.LegacyResult = nil
	child.Request.Extra = nil
	child.Extra = nil
	child.Error = ""
	child.Outcome = Result{
		ID: child.Outcome.ID, SessionID: child.Outcome.SessionID, State: child.Outcome.State,
		ExitCode: child.Outcome.ExitCode, Checkpoint: child.Outcome.Checkpoint,
	}
	return child
}

func safeOperationRecord(operation agent.OperationRecord) agent.OperationRecord {
	if !strings.HasPrefix(operation.ToolName, "subagent_") {
		return operation
	}
	operation.Response = nil
	if operation.Error != nil {
		operation.Error = &agent.EventError{Code: operation.Error.Code, Message: "delegation operation failed", Retryable: operation.Error.Retryable}
	}
	return operation
}

func (s *Service) ensureSessionIndexed(ctx context.Context, id string, checkpoint sessionCheckpoint) error {
	if _, err := s.Records.Get(ctx, "sessions", id); errors.Is(err, sql.ErrNoRows) {
		return s.index(ctx, id, checkpoint.Metadata, Result{State: string(checkpoint.Snapshot.Status), Checkpoint: checkpoint.Snapshot.Version})
	} else {
		return err
	}
}

func (s *Service) Export(ctx context.Context, id string) (json.RawMessage, error) {
	value, err := s.Inspect(ctx, id)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var redacted any
	if err := json.Unmarshal(policy.Redact(raw), &redacted); err != nil {
		return nil, err
	}
	scrub(redacted)
	return json.Marshal(redacted)
}
func scrub(value any) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if text, ok := child.(string); ok {
				v[key] = contextdata.RedactText(text)
			} else {
				scrub(child)
			}
		}
	case []any:
		for i, child := range v {
			if text, ok := child.(string); ok {
				v[i] = contextdata.RedactText(text)
			} else {
				scrub(child)
			}
		}
	}
}
