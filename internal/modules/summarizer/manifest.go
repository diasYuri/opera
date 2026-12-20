package summarizer

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ManifestFormatVersion is the current schema version of persisted Context Mode
// manifests.
const ManifestFormatVersion = 1

// ManifestBoundary records the exact prefix/tail cut, pinning, and rewrite
// digests published in a Manifest revision.
type ManifestBoundary struct {
	PrefixCount        int    `json:"prefix_count"`
	TailStart          int    `json:"tail_start"`
	PrefixDigest       string `json:"prefix_digest,omitempty"`
	TailDigest         string `json:"tail_digest,omitempty"`
	PinnedRequestIndex int    `json:"pinned_request_index"`
	RewrittenMarker    string `json:"rewritten_marker,omitempty"`
	LegacyGap          bool   `json:"legacy_gap,omitempty"`
}

// RuleScope bounds where a verifiable user rule applies (Layer 3a).
type RuleScope string

const (
	RuleScopeSession   RuleScope = "session"
	RuleScopeTask      RuleScope = "task"
	RuleScopeWork      RuleScope = "work"
	RuleScopeWorkspace RuleScope = "workspace"
)

// RuleStatus tracks whether a user rule is active, superseded, or revoked.
type RuleStatus string

const (
	RuleStatusActive     RuleStatus = "active"
	RuleStatusSuperseded RuleStatus = "superseded"
	RuleStatusRevoked    RuleStatus = "revoked"
)

// RuleEntry stores an explicit, verifiable human instruction for Layer 3a.
// It is strictly prompt guidance and never grants permissions, approvals, or
// security policy overrides.
type RuleEntry struct {
	ID              string        `json:"id"`
	Quote           string        `json:"quote"`
	Text            string        `json:"text,omitempty"`
	Origin          MessageOrigin `json:"origin"`
	MessageIndex    int           `json:"message_index"`
	MessageID       string        `json:"message_id,omitempty"`
	MessageDigest   string        `json:"message_digest,omitempty"`
	OriginSegmentID string        `json:"origin_segment_id,omitempty"`
	OriginOrdinal   int           `json:"origin_ordinal,omitempty"`
	OriginMessageID string        `json:"origin_message_id,omitempty"`
	OriginDigest    string        `json:"origin_digest,omitempty"`
	Scope           RuleScope     `json:"scope"`
	Status          RuleStatus    `json:"status"`
	SupersededBy    string        `json:"superseded_by,omitempty"`
	ReplacedBy      string        `json:"replaced_by,omitempty"`
	RevokedBy       string        `json:"revoked_by,omitempty"`
	UpdatedRevision int64         `json:"updated_revision,omitempty"`
	CreatedAt       time.Time     `json:"created_at,omitempty"`
	UpdatedAt       time.Time     `json:"updated_at,omitempty"`
}

// CanonicalText returns the sanitized rule text regardless of whether Text or
// Quote was populated.
func (r RuleEntry) CanonicalText() string {
	if r.Text != "" {
		return r.Text
	}
	return r.Quote
}

// CanonicalReplacedBy returns the superseding rule ID regardless of whether
// ReplacedBy or SupersededBy was populated.
func (r RuleEntry) CanonicalReplacedBy() string {
	if r.ReplacedBy != "" {
		return r.ReplacedBy
	}
	return r.SupersededBy
}

// TaskHistoryEntry records a closed prior objective when the user or plan
// switches goals, preventing stale failures or attempts from leaking into the
// active task layer.
type TaskHistoryEntry struct {
	TaskID    string    `json:"task_id,omitempty"`
	NodeID    string    `json:"node_id,omitempty"`
	Objective string    `json:"objective"`
	Status    string    `json:"status,omitempty"`
	Outcome   string    `json:"outcome,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Attempt   int       `json:"attempt,omitempty"`
	ClosedAt  time.Time `json:"closed_at,omitempty"`
	Revision  int64     `json:"revision,omitempty"`
}

// TaskState holds the derived current task state for Layer 3b.
type RejectedAttemptIdentity struct {
	TaskID    string `json:"task_id,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
	Objective string `json:"objective,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type TaskState struct {
	TaskID                  string                    `json:"task_id,omitempty"`
	Objective               string                    `json:"objective,omitempty"`
	AcceptanceCriteria      []string                  `json:"acceptance_criteria,omitempty"`
	Status                  string                    `json:"status,omitempty"`
	Attempt                 int                       `json:"attempt,omitempty"`
	RecentActions           []string                  `json:"recent_actions,omitempty"`
	Uncertainty             string                    `json:"uncertainty,omitempty"`
	FailureOrUncertainty    string                    `json:"failure_or_uncertainty,omitempty"`
	ConfirmedDecisions      []string                  `json:"confirmed_decisions,omitempty"`
	AcceptedOutcomes        []string                  `json:"accepted_outcomes,omitempty"`
	RejectedAttempts        []string                  `json:"rejected_attempts,omitempty"`
	ObservedRejectedHistory []RejectedAttemptIdentity `json:"observed_rejected_history,omitempty"`
	NextStep                string                    `json:"next_step,omitempty"`
	EvidenceRefs            []string                  `json:"evidence_refs,omitempty"`
	History                 []TaskHistoryEntry        `json:"history,omitempty"`
	WorkRevision            uint64                    `json:"work_revision,omitempty"`
	UpdatedRevision         int64                     `json:"updated_revision,omitempty"`
	UpdatedAt               time.Time                 `json:"updated_at,omitempty"`
}

// CanonicalFailureOrUncertainty returns the active failure/uncertainty text
// regardless of whether FailureOrUncertainty or Uncertainty was populated.
func (t TaskState) CanonicalFailureOrUncertainty() string {
	if t.FailureOrUncertainty != "" {
		return t.FailureOrUncertainty
	}
	return t.Uncertainty
}

// SummaryLayer holds the incremental Layer 4 synthesis of the archived prefix.
type SummaryLayer struct {
	Markdown        string    `json:"markdown,omitempty"`
	Text            string    `json:"text,omitempty"`
	CoverageCount   int       `json:"coverage_count"`
	CoverageDigest  string    `json:"coverage_digest,omitempty"`
	SegmentRefs     []string  `json:"segment_refs,omitempty"`
	UpdatedRevision int64     `json:"updated_revision,omitempty"`
	UpdatedAt       time.Time `json:"updated_at,omitempty"`
}

// Content returns the summary body regardless of whether Text or Markdown was
// populated.
func (s SummaryLayer) Content() string {
	if s.Text != "" {
		return s.Text
	}
	return s.Markdown
}

// Manifest is the versioned CAS pointer for a ContextScope revision. All
// referenced segments and index pages must be durably committed before a
// Manifest revision is published via CAS.
type Manifest struct {
	FormatVersion int              `json:"format_version"`
	Scope         ContextScope     `json:"scope"`
	Base          string           `json:"base,omitempty"`
	HeadRun       string           `json:"head_run,omitempty"`
	Boundary      ManifestBoundary `json:"boundary"`
	Counter       CounterSpec      `json:"counter"`
	Rules         []RuleEntry      `json:"rules,omitempty"`
	Task          TaskState        `json:"task,omitempty"`
	Summary       SummaryLayer     `json:"summary,omitempty"`
	SegmentIDs    []string         `json:"segment_ids,omitempty"`
	IndexPageIDs  []string         `json:"index_page_ids,omitempty"`
	NotesConsumed uint64           `json:"notes_consumed,omitempty"`
	Version       uint64           `json:"-"`
	PublishedAt   time.Time        `json:"published_at,omitempty"`
}

// Validate checks manifest format version, scope, boundary invariants, and
// uniqueness of referenced segment and index page IDs.
func (m Manifest) Validate() error {
	if m.FormatVersion != ManifestFormatVersion {
		return fmt.Errorf("summarizer: unsupported manifest format_version %d", m.FormatVersion)
	}
	if err := m.Scope.Validate(); err != nil {
		return err
	}
	if m.Boundary.PrefixCount < 0 || m.Boundary.TailStart < 0 {
		return errors.New("summarizer: manifest boundary counts must be non-negative")
	}
	if hasDuplicateOrEmpty(m.SegmentIDs) {
		return errors.New("summarizer: manifest segment_ids must be non-empty and unique")
	}
	if hasDuplicateOrEmpty(m.IndexPageIDs) {
		return errors.New("summarizer: manifest index_page_ids must be non-empty and unique")
	}
	return nil
}

// HasSegment reports whether segID is authorized in this manifest revision.
func (m Manifest) HasSegment(segID string) bool {
	return segID != "" && slices.Contains(m.SegmentIDs, segID)
}

// HasIndexPage reports whether pageID is authorized in this manifest revision.
func (m Manifest) HasIndexPage(pageID string) bool {
	return pageID != "" && slices.Contains(m.IndexPageIDs, pageID)
}

// ContentDigest returns a deterministic SHA-256 digest of the published
// manifest content (excluding storage CAS Version) for lineage/base tracking.
func (m Manifest) ContentDigest() string {
	raw, _ := json.Marshal(m)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func hasDuplicateOrEmpty(items []string) bool {
	if len(items) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item == "" {
			return true
		}
		if _, exists := seen[item]; exists {
			return true
		}
		seen[item] = struct{}{}
	}
	return false
}
