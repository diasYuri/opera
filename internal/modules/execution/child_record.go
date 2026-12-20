package execution

import (
	"encoding/json"
	"fmt"
	"time"
)

// ChildStatus is Opera's durable projection of a delegated run. Its wire
// values intentionally match the historical Y subagents record.
type ChildStatus string

const (
	ChildQueued          ChildStatus = "queued"
	ChildRunning         ChildStatus = "running"
	ChildWaitingApproval ChildStatus = "waiting_approval"
	ChildCompleted       ChildStatus = "completed"
	ChildFailed          ChildStatus = "failed"
	ChildCanceled        ChildStatus = "canceled"
	ChildInterrupted     ChildStatus = "interrupted"
)

type ChildRequest struct {
	ParentID string                     `json:"parent_id"`
	Name     string                     `json:"name,omitempty"`
	Prompt   string                     `json:"prompt"`
	Mode     string                     `json:"mode,omitempty"`
	Extra    map[string]json.RawMessage `json:"-"`
}

func (r *ChildRequest) UnmarshalJSON(data []byte) error {
	type plain ChildRequest
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range []string{"parent_id", "name", "prompt", "mode"} {
		delete(fields, name)
	}
	*r = ChildRequest(decoded)
	if len(fields) != 0 {
		r.Extra = fields
	}
	return nil
}

func (r ChildRequest) MarshalJSON() ([]byte, error) {
	type plain ChildRequest
	encoded, err := json.Marshal(plain(r))
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	for key, value := range r.Extra {
		if _, known := fields[key]; known {
			continue
		}
		if !json.Valid(value) {
			return nil, fmt.Errorf("invalid preserved child request field %q", key)
		}
		fields[key] = value
	}
	return json.Marshal(fields)
}

// Child preserves the former flat subagents.Record JSON shape. Result is kept
// as opaque legacy data; Outcome is Opera's execution result and CAS versions
// remain persistence metadata on records.Document.
type Child struct {
	ID                      string          `json:"id"`
	ParentID                string          `json:"parent_id"`
	Depth                   int             `json:"depth"`
	Name                    string          `json:"name"`
	Mode                    string          `json:"mode"`
	Status                  ChildStatus     `json:"status"`
	DeliveryState           string          `json:"delivery_state,omitempty"`
	DeliveryContractVersion uint8           `json:"delivery_contract_version,omitempty"`
	Request                 ChildRequest    `json:"request"`
	LegacyResult            json.RawMessage `json:"result,omitempty"`
	Error                   string          `json:"error,omitempty"`
	CreatedAt               time.Time       `json:"created_at"`
	StartedAt               time.Time       `json:"started_at,omitempty"`
	FinishedAt              time.Time       `json:"finished_at,omitempty"`
	Version                 uint64          `json:"version"`
	ExplicitCancel          bool            `json:"explicit_cancel,omitempty"`
	TaskID                  string          `json:"task_id,omitempty"`
	Outcome                 Result          `json:"outcome"`
	admissionFingerprint    string
	nodeID                  string
	attempt                 uint64
	owner                   string
	skillPrompt             string
	retryCount              uint8
	retryAt                 time.Time
	Extra                   map[string]json.RawMessage `json:"-"`
}

func (c *Child) UnmarshalJSON(data []byte) error {
	type plain Child
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	var stored struct {
		AdmissionFingerprint string    `json:"admission_fingerprint"`
		NodeID               string    `json:"node_id"`
		Attempt              uint64    `json:"attempt"`
		Owner                string    `json:"owner"`
		SkillPrompt          string    `json:"skill_prompt"`
		RetryCount           uint8     `json:"retry_count"`
		RetryAt              time.Time `json:"retry_at"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	for _, name := range []string{"id", "parent_id", "depth", "name", "mode", "status", "delivery_state", "delivery_contract_version", "request", "result", "error", "created_at", "started_at", "finished_at", "version", "explicit_cancel", "task_id", "outcome", "admission_fingerprint", "node_id", "attempt", "owner", "skill_prompt", "retry_count", "retry_at"} {
		delete(fields, name)
	}
	*c = Child(decoded)
	c.admissionFingerprint = stored.AdmissionFingerprint
	c.nodeID = stored.NodeID
	c.attempt = stored.Attempt
	c.owner = stored.Owner
	c.skillPrompt = stored.SkillPrompt
	c.retryCount = stored.RetryCount
	c.retryAt = stored.RetryAt
	if len(fields) != 0 {
		c.Extra = fields
	}
	return nil
}

type storedChild struct{ Child }

func (c storedChild) MarshalJSON() ([]byte, error) {
	encoded, err := json.Marshal(c.Child)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	internal := map[string]any{
		"admission_fingerprint": c.admissionFingerprint,
		"node_id":               c.nodeID,
		"attempt":               c.attempt,
		"owner":                 c.owner,
		"skill_prompt":          c.skillPrompt,
		"retry_count":           c.retryCount,
		"retry_at":              c.retryAt,
	}
	for key, value := range internal {
		if value == "" || value == uint64(0) || value == uint8(0) || value == (time.Time{}) {
			continue
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields[key] = raw
	}
	return json.Marshal(fields)
}

func (c Child) MarshalJSON() ([]byte, error) {
	type plain Child
	encoded, err := json.Marshal(plain(c))
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	for key, value := range c.Extra {
		if _, known := fields[key]; known {
			continue
		}
		if !json.Valid(value) {
			return nil, fmt.Errorf("invalid preserved child field %q", key)
		}
		fields[key] = value
	}
	return json.Marshal(fields)
}
