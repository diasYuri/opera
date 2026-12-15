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
	Decisions       []policy.AuditEvent     `json:"decisions"`
	Usage           accounting.Summary      `json:"usage"`
	ArchivedOutputs []records.Document      `json:"archived_outputs"`
	Controls        []records.Document      `json:"controls"`
	Boundaries      []records.Document      `json:"boundaries"`
	SchemaVersion   int                     `json:"schema_version"`
	Metadata        Metadata                `json:"metadata"`
	Snapshot        agent.Snapshot          `json:"checkpoint"`
	Events          []agent.EventEnvelope   `json:"events"`
	Operations      []agent.OperationRecord `json:"operations"`
	Tasks           any                     `json:"tasks"`
	Children        []Child                 `json:"children"`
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
	archived, err := s.Records.List(ctx, "tool-output")
	if err != nil {
		return out, err
	}
	for _, doc := range archived {
		if strings.HasPrefix(doc.Key, id+":") {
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
	out.Events, err = s.Store.Read(ctx, id, 0)
	if err != nil {
		return out, err
	}
	out.Operations, err = s.Store.Operations(ctx, id)
	if err != nil {
		return out, err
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
	}
	return out, s.ensureSessionIndexed(ctx, id, sessionCheckpoint{Metadata: m, Snapshot: out.Snapshot})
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
