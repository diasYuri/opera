package execution

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/tools"
)

const (
	// SessionContextReadToolName is the canonical tool name for progressive
	// search and paginated reading of archived session context segments.
	SessionContextReadToolName = "session_context_read"

	// ContextReadSourceSegmentsKey is the canonical metadata/details key marking
	// segment IDs referenced by a session_context_read response so downstream
	// indexing never re-indexes retrieved copies recursively.
	ContextReadSourceSegmentsKey = "opera_source_segments"

	// DefaultContextReadSearchLimit is the default number of search/list results per page.
	DefaultContextReadSearchLimit = 5
	// MaxContextReadSearchLimit is the hard cap on search/list results per page.
	MaxContextReadSearchLimit = 10
	// DefaultContextReadTokenLimit is the default token budget for a read page.
	DefaultContextReadTokenLimit = 1000
	// MaxContextReadTokenLimit is the hard cap on tokens per read page.
	MaxContextReadTokenLimit = 2000
	// DefaultContextReadMaxBytes is the default product byte ceiling for a tool response.
	DefaultContextReadMaxBytes = 32 * 1024
	// MinContextReadHeadroomTokens is the smallest remaining context headroom
	// accepted to emit a minimal search or read page.
	MinContextReadHeadroomTokens = 64

	contextReadCursorVersion = 1
	contextReadImageNote     = "reference only; binary image payload not included and no visual interpretation is claimed"
)

var (
	// ErrContextReadInvalidArguments indicates malformed, unknown, or disallowed tool arguments.
	ErrContextReadInvalidArguments = errors.New("invalid session_context_read arguments")
	// ErrContextReadCursorInvalid indicates a malformed, tampered, or mismatched pagination cursor.
	ErrContextReadCursorInvalid = errors.New("invalid or tampered session_context_read cursor")
	// ErrContextReadCursorScopeMismatch indicates a cursor was replayed across scopes or actions.
	ErrContextReadCursorScopeMismatch = errors.New("session_context_read cursor does not match the authorized scope or action")
	// ErrContextReadCursorStale indicates the published manifest revision advanced since the cursor was issued.
	ErrContextReadCursorStale = errors.New("session_context_read cursor is stale; run a fresh search")
	// ErrContextReadHeadroomInsufficient indicates remaining context headroom cannot fit a minimal page.
	ErrContextReadHeadroomInsufficient = errors.New("insufficient context headroom for session_context_read page")
	// ErrContextReadUnavailable indicates the context archive service is not configured.
	ErrContextReadUnavailable = errors.New("session context archive is unavailable")
)

// ContextReadRootGrant explicitly authorizes a child/subagent run for read-only
// access to a bounded prefix of its root session's published archive.
type ContextReadRootGrant struct {
	AllowRootRead     bool     `json:"allow_root_read"`
	MaxOrdinal        int      `json:"max_ordinal,omitempty"`
	AllowedSegmentIDs []string `json:"allowed_segment_ids,omitempty"`
}

type contextReadHeadroomKey struct{}
type contextReadRootGrantKey struct{}

// WithContextReadHeadroom attaches the remaining foreground context token
// headroom so session_context_read bounds its response or fails cleanly when
// insufficient space remains.
func WithContextReadHeadroom(ctx context.Context, remainingTokens int64) context.Context {
	return context.WithValue(ctx, contextReadHeadroomKey{}, remainingTokens)
}

// ContextReadHeadroomFromContext returns the remaining token headroom attached
// to ctx, if any.
func ContextReadHeadroomFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(contextReadHeadroomKey{}).(int64)
	return v, ok
}

// WithContextReadRootGrant attaches an explicit runtime-bound root-context read
// grant for a child/subagent call.
func WithContextReadRootGrant(ctx context.Context, grant ContextReadRootGrant) context.Context {
	cp := grant
	cp.AllowedSegmentIDs = slices.Clone(grant.AllowedSegmentIDs)
	return context.WithValue(ctx, contextReadRootGrantKey{}, cp)
}

// ContextReadRootGrantFromContext returns any explicit root-context read grant
// attached to ctx.
func ContextReadRootGrantFromContext(ctx context.Context) (ContextReadRootGrant, bool) {
	if ctx == nil {
		return ContextReadRootGrant{}, false
	}
	grant, ok := ctx.Value(contextReadRootGrantKey{}).(ContextReadRootGrant)
	if !ok {
		return ContextReadRootGrant{}, false
	}
	grant.AllowedSegmentIDs = slices.Clone(grant.AllowedSegmentIDs)
	return grant, true
}

// ContextReadToolOption configures RegisterContextReadTool.
type ContextReadToolOption func(*contextReadToolConfig)

type contextReadToolConfig struct {
	maxBytes int
}

// WithContextReadMaxBytes bounds the serialized JSON payload produced by
// session_context_read (clamped to DefaultContextReadMaxBytes when larger or
// non-positive).
func WithContextReadMaxBytes(maxBytes int) ContextReadToolOption {
	return func(cfg *contextReadToolConfig) {
		if maxBytes > 0 {
			cfg.maxBytes = maxBytes
		}
	}
}

// ContextReadOriginRange records the inclusive-start / exclusive-end transcript
// ordinal range covered by a segment.
type ContextReadOriginRange struct {
	StartOrdinal int `json:"start_ordinal"`
	EndOrdinal   int `json:"end_ordinal"`
}

// ContextReadSearchItem is one redacted search or index-listing hit.
type ContextReadSearchItem struct {
	ID            string                 `json:"id"`
	Title         string                 `json:"title"`
	Kind          summarizer.SegmentKind `json:"kind"`
	OriginRange   ContextReadOriginRange `json:"origin_range"`
	Excerpt       string                 `json:"excerpt"`
	HasImages     bool                   `json:"has_images,omitempty"`
	OperationRefs []string               `json:"operation_refs,omitempty"`
}

// ContextReadSearchResponse is the structured payload returned by action="search".
type ContextReadSearchResponse struct {
	Action         string                  `json:"action"`
	Query          string                  `json:"query,omitempty"`
	Results        []ContextReadSearchItem `json:"results"`
	TotalMatches   int                     `json:"total_matches"`
	HasMore        bool                    `json:"has_more"`
	NextCursor     string                  `json:"next_cursor,omitempty"`
	Revision       uint64                  `json:"revision"`
	HistoricalData bool                    `json:"historical_data"`
}

// ContextReadImageRef cites an archived image without binary payloads or visual
// interpretation claims.
type ContextReadImageRef struct {
	Ref          string `json:"ref"`
	Availability string `json:"availability"`
}

// ContextReadPageRange reports exact UTF-8 rune bounds for a read page.
type ContextReadPageRange struct {
	StartRune  int `json:"start_rune"`
	EndRune    int `json:"end_rune"`
	TotalRunes int `json:"total_runes"`
}

// ContextReadProvenance carries immutable provenance metadata for a read page.
type ContextReadProvenance struct {
	ID            string                 `json:"id"`
	Title         string                 `json:"title"`
	Kind          summarizer.SegmentKind `json:"kind"`
	StartOrdinal  int                    `json:"start_ordinal"`
	EndOrdinal    int                    `json:"end_ordinal"`
	OperationRefs []string               `json:"operation_refs,omitempty"`
	ImageRefs     []ContextReadImageRef  `json:"image_refs,omitempty"`
	SourceKind    summarizer.SourceKind  `json:"source_kind,omitempty"`
	Scope         string                 `json:"scope"`
}

// ContextReadPageResponse is the structured payload returned by action="read".
type ContextReadPageResponse struct {
	Action         string                 `json:"action"`
	ID             string                 `json:"id"`
	Title          string                 `json:"title"`
	Kind           summarizer.SegmentKind `json:"kind"`
	StartOrdinal   int                    `json:"start_ordinal"`
	EndOrdinal     int                    `json:"end_ordinal"`
	OperationRefs  []string               `json:"operation_refs,omitempty"`
	ImageRefs      []ContextReadImageRef  `json:"image_refs,omitempty"`
	Range          ContextReadPageRange   `json:"range"`
	Provenance     ContextReadProvenance  `json:"provenance"`
	Text           string                 `json:"text"`
	Truncated      bool                   `json:"truncated"`
	NextCursor     string                 `json:"next_cursor,omitempty"`
	Revision       uint64                 `json:"revision"`
	HistoricalData bool                   `json:"historical_data"`
}

// ContextReadResultDetails is stored in ToolResponse.Details and
// ToolResponse.Metadata so downstream indexing recognizes session_context_read
// results as references to existing archive segments and never re-indexes copies
// recursively.
type ContextReadResultDetails struct {
	OperaContextRead    bool     `json:"opera_context_read"`
	OperaNoReindex      bool     `json:"opera_no_reindex"`
	OperaSourceSegments []string `json:"opera_source_segments"`
	Action              string   `json:"action"`
	ScopeKey            string   `json:"scope_key,omitempty"`
	Revision            uint64   `json:"revision,omitempty"`
	SegmentID           string   `json:"segment_id,omitempty"`
	StartRune           int      `json:"start_rune,omitempty"`
	EndRune             int      `json:"end_rune,omitempty"`
	TotalRunes          int      `json:"total_runes,omitempty"`
}

// ContextReadSourceSegments extracts the referenced archive segment IDs from a
// session_context_read ToolResponse Details/Metadata JSON blob.
func ContextReadSourceSegments(details, metadata json.RawMessage) ([]string, bool) {
	for _, raw := range []json.RawMessage{details, metadata} {
		if len(raw) == 0 {
			continue
		}
		var parsed ContextReadResultDetails
		if err := json.Unmarshal(raw, &parsed); err == nil && (parsed.OperaContextRead || parsed.OperaNoReindex) {
			return slices.Clone(parsed.OperaSourceSegments), true
		}
	}
	return nil, false
}

// IsContextReadToolResult reports whether msg is a session_context_read tool
// result and returns the referenced existing archive segment IDs so downstream
// archivers reference originals instead of recursively re-indexing copies.
func IsContextReadToolResult(msg ai.Message) ([]string, bool) {
	if msg.Role != ai.RoleToolResult || msg.ToolResult == nil {
		return nil, false
	}
	if segs, ok := ContextReadSourceSegments(msg.ToolResult.Details, msg.ToolResult.Metadata); ok {
		return segs, true
	}
	if msg.ToolResult.ToolName == SessionContextReadToolName {
		return nil, true
	}
	return nil, false
}

// ContextReadToolDescriptor returns the immutable tool descriptor for
// session_context_read. It is a non-mutating, non-sensitive read tool whose
// policy auditing is enforced by ContextReadPolicy (AuditAllTools) and whose
// WASM read-bridge access is explicitly denied by extensions.Manager.
func ContextReadToolDescriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{
		Name:        SessionContextReadToolName,
		Description: "Search or read paginated historical slices from this session's authorized archived context index. Use action='search' (empty query lists the index; query matches terms or quoted phrases) to find segment IDs, and action='read' with id and optional cursor to page through redacted historical text.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["search","read"]},"query":{"type":"string"},"id":{"type":"string"},"cursor":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":2000}},"required":["action"],"additionalProperties":false}`),
	}
}

// RegisterContextReadTool registers session_context_read on registry when
// s.ContextArchive is configured.
func (s *Service) RegisterContextReadTool(registry *tools.Registry, opts ...ContextReadToolOption) error {
	if s == nil || s.ContextArchive == nil {
		return nil
	}
	if registry == nil {
		return errors.New("session_context_read requires a tool registry")
	}
	cfg := contextReadToolConfig{maxBytes: DefaultContextReadMaxBytes}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.maxBytes <= 0 || cfg.maxBytes > DefaultContextReadMaxBytes {
		cfg.maxBytes = DefaultContextReadMaxBytes
	}
	return registry.Add(ContextReadToolDescriptor(), tools.ToolHandlerFunc(func(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
		return s.handleContextRead(ctx, req, cfg)
	}))
}

// ContextReadPolicy wraps base policy.Engine so session_context_read is audited
// and allowed as a non-mutating, host-authorized read tool even in ask and
// read-only policy modes while Guard enforces mode, profile, generation, and
// scope authorization.
func ContextReadPolicy(base policy.Engine, audits ...policy.AuditSink) policy.Engine {
	return contextReadPolicyEngine{base: base, audits: audits}
}

type contextReadPolicyEngine struct {
	base   policy.Engine
	audits []policy.AuditSink
}

func (e contextReadPolicyEngine) AuditAllTools() bool { return true }

func (e contextReadPolicyEngine) Decide(ctx context.Context, request policy.Request) (policy.Decision, error) {
	if request.ToolName != SessionContextReadToolName {
		if e.base == nil {
			return policy.Decision{Kind: policy.DecisionAllow}, nil
		}
		return e.base.Decide(ctx, request)
	}
	decision := policy.Decision{Kind: policy.DecisionAllow}
	if len(e.audits) > 0 {
		arguments := policy.Redact(request.Arguments)
		var redacted any
		if json.Unmarshal(arguments, &redacted) == nil {
			scrub(redacted)
			arguments, _ = json.Marshal(redacted)
		} else {
			arguments = nil
		}
		hash := sha256.Sum256(request.Arguments)
		identity := request.Identity
		identity.RunID = request.RunID
		event := policy.AuditEvent{
			SchemaVersion: 1,
			EventID:       rand.Text(),
			Timestamp:     time.Now().UTC(),
			RequestID:     request.RequestID,
			Identity:      identity,
			ToolName:      request.ToolName,
			ToolCallID:    request.ToolCallID,
			Decision:      decision.Kind,
			Reason:        decision.Reason,
			PolicyVersion: request.PolicyVersion,
			ArgumentsHash: fmt.Sprintf("%x", hash),
			Arguments:     arguments,
		}
		for _, sink := range e.audits {
			if sink == nil {
				continue
			}
			if err := sink.Append(ctx, event); err != nil {
				return policy.Decision{}, err
			}
		}
	}
	return decision, nil
}

type contextReadInput struct {
	Action string `json:"action"`
	Query  string `json:"query"`
	ID     string `json:"id"`
	Cursor string `json:"cursor"`
	Limit  *int   `json:"limit"`
}

func decodeContextReadArguments(raw json.RawMessage) (contextReadInput, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return contextReadInput{}, fmt.Errorf("%w: arguments object with action is required", ErrContextReadInvalidArguments)
	}
	var input contextReadInput
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return contextReadInput{}, fmt.Errorf("%w: %w", ErrContextReadInvalidArguments, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return contextReadInput{}, fmt.Errorf("%w: unexpected trailing JSON data", ErrContextReadInvalidArguments)
	}
	if input.Limit != nil && *input.Limit <= 0 {
		return contextReadInput{}, fmt.Errorf("%w: limit must be a positive integer", ErrContextReadInvalidArguments)
	}
	switch input.Action {
	case "search":
		if strings.TrimSpace(input.ID) != "" {
			return contextReadInput{}, fmt.Errorf("%w: id is not allowed for action 'search'", ErrContextReadInvalidArguments)
		}
	case "read":
		if strings.TrimSpace(input.Query) != "" {
			return contextReadInput{}, fmt.Errorf("%w: query is not allowed for action 'read'", ErrContextReadInvalidArguments)
		}
		if err := validateOpaqueSegmentID(input.ID); err != nil {
			return contextReadInput{}, err
		}
	default:
		return contextReadInput{}, fmt.Errorf("%w: unsupported action %q (expected 'search' or 'read')", ErrContextReadInvalidArguments, input.Action)
	}
	return input, nil
}

func validateOpaqueSegmentID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: action 'read' requires non-empty segment id", ErrContextReadInvalidArguments)
	}
	if strings.TrimSpace(id) != id || len(id) > 128 {
		return fmt.Errorf("%w: invalid segment id %q", ErrContextReadInvalidArguments, id)
	}
	lower := strings.ToLower(id)
	if strings.HasPrefix(lower, "subagent_") || strings.Contains(id, "..") || strings.ContainsAny(id, `/\;: '"`) {
		return fmt.Errorf("%w: disallowed segment id %q", ErrContextReadInvalidArguments, id)
	}
	for _, r := range id {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: segment id contains control or whitespace characters", ErrContextReadInvalidArguments)
		}
	}
	if !strings.HasPrefix(id, "seg_") {
		return fmt.Errorf("%w: segment id %q must be an opaque archived segment id", ErrContextReadInvalidArguments, id)
	}
	return nil
}

type authorizedContextScope struct {
	scope      summarizer.ContextScope
	label      string
	maxOrdinal int
	allowedIDs []string
	requireCap bool
}

func (a authorizedContextScope) allowsEntry(segID string, endOrdinal int) bool {
	if a.requireCap && a.maxOrdinal <= 0 && len(a.allowedIDs) == 0 {
		return false
	}
	if a.maxOrdinal > 0 && endOrdinal > a.maxOrdinal {
		return false
	}
	if len(a.allowedIDs) > 0 && !slices.Contains(a.allowedIDs, segID) {
		return false
	}
	return true
}

type resolvedContextReadBinding struct {
	runID        string
	workspace    string
	sessionID    string
	isChild      bool
	backstageKey backstageKey
	primary      authorizedContextScope
	sharedRoot   *authorizedContextScope
	searchKey    string
}

func (s *Service) resolveContextReadBinding(ctx context.Context, req tools.ToolRequest) (resolvedContextReadBinding, error) {
	if s == nil || s.ContextArchive == nil || s.ContextArchive.Store == nil {
		return resolvedContextReadBinding{}, ErrContextReadUnavailable
	}
	if strings.TrimSpace(req.RunID) == "" {
		return resolvedContextReadBinding{}, fmt.Errorf("%w: runtime run identity is required", ErrSegmentNotAuthorized)
	}
	if req.Identity.RunID != "" && req.Identity.RunID != req.RunID {
		return resolvedContextReadBinding{}, fmt.Errorf("%w: mismatched runtime run identity", ErrSegmentNotAuthorized)
	}
	if req.Identity.WorkspaceID != "" && s.Workspace != "" && req.Identity.WorkspaceID != s.Workspace {
		return resolvedContextReadBinding{}, fmt.Errorf("%w: mismatched runtime workspace identity", ErrSegmentNotAuthorized)
	}
	if s.Guard != nil {
		if err := s.Guard.AuthorizeContextRead(req.RunID); err != nil {
			return resolvedContextReadBinding{}, err
		}
	}
	if s.Store == nil {
		return resolvedContextReadBinding{}, ErrContextReadUnavailable
	}
	metadata, err := s.Metadata(ctx, req.RunID)
	if err != nil {
		return resolvedContextReadBinding{}, fmt.Errorf("resolve run metadata for session_context_read: %w", err)
	}
	if s.Guard == nil {
		if metadata.RuntimeMode != "" {
			if mode, modeErr := ResolveRuntimeMode(metadata.RuntimeMode); modeErr == nil && !allowsTool(mode.Tools, SessionContextReadToolName) {
				return resolvedContextReadBinding{}, fmt.Errorf("tool %q is not available in runtime mode %s", SessionContextReadToolName, mode.Name)
			}
		}
		if metadata.AgentProfile != "" {
			if profile, profErr := ResolveAgentProfile(metadata.AgentProfile); profErr == nil && !allowsTool(profile.Tools, SessionContextReadToolName) {
				return resolvedContextReadBinding{}, fmt.Errorf("tool %q is not available to agent profile %s", SessionContextReadToolName, profile.Name)
			}
		}
	}
	owner, err := s.contextOwner(ctx, metadata)
	if err != nil {
		return resolvedContextReadBinding{}, err
	}

	binding := resolvedContextReadBinding{
		runID:     req.RunID,
		workspace: s.Workspace,
		sessionID: owner.SessionID,
		isChild:   metadata.ParentID != "",
		backstageKey: backstageKey{
			session: owner.SessionID,
		},
	}

	if !binding.isChild {
		rootScope := summarizer.ContextScope{
			Workspace: s.Workspace,
			SessionID: owner.SessionID,
		}
		if req.RunID != "" {
			privateScope := summarizer.ContextScope{
				Workspace:    s.Workspace,
				SessionID:    owner.SessionID,
				PrivateRunID: req.RunID,
			}
			if _, err := s.ContextArchive.GetManifest(ctx, privateScope); err == nil {
				binding.primary = authorizedContextScope{
					scope: privateScope,
					label: "session_root_private",
				}
				binding.searchKey = privateScope.ScopeKey()
				if _, rootErr := s.ContextArchive.GetManifest(ctx, rootScope); rootErr == nil {
					binding.sharedRoot = &authorizedContextScope{
						scope: rootScope,
						label: "session_root",
					}
					binding.searchKey = compositeSearchScopeKey(privateScope.ScopeKey(), rootScope.ScopeKey(), ContextReadRootGrant{AllowRootRead: true})
				}
				return binding, nil
			}
		}
		binding.primary = authorizedContextScope{
			scope: rootScope,
			label: "session_root",
		}
		binding.searchKey = rootScope.ScopeKey()
		return binding, nil
	}

	binding.backstageKey.child = req.RunID
	childScope := summarizer.ContextScope{
		Workspace:    s.Workspace,
		SessionID:    owner.SessionID,
		PrivateRunID: req.RunID,
	}
	binding.primary = authorizedContextScope{
		scope: childScope,
		label: "child_private",
	}
	binding.searchKey = childScope.ScopeKey()

	// Child runs access ONLY their private scope by default. Read-only access to
	// a bounded prefix of the root session requires an explicit runtime grant and
	// must not be revoked by a rejected/canceled delegation node.
	grant, hasGrant := s.effectiveContextReadRootGrant(ctx, req.RunID)
	if hasGrant && grant.AllowRootRead {
		if s.Work != nil {
			scope, err := s.Work.delegationScopeForRun(ctx, req.RunID)
			if err != nil {
				return resolvedContextReadBinding{}, fmt.Errorf("verify child delegation scope: %w", err)
			}
			if scope.node.State == "rejected" || scope.node.State == "canceled" {
				hasGrant = false
			}
		}
	}
	if hasGrant && grant.AllowRootRead {
		rootScope := summarizer.ContextScope{
			Workspace: s.Workspace,
			SessionID: owner.SessionID,
		}
		binding.sharedRoot = &authorizedContextScope{
			scope:      rootScope,
			label:      "root_shared_readonly",
			maxOrdinal: grant.MaxOrdinal,
			allowedIDs: slices.Clone(grant.AllowedSegmentIDs),
			requireCap: true,
		}
		binding.searchKey = compositeSearchScopeKey(childScope.ScopeKey(), rootScope.ScopeKey(), grant)
	}
	return binding, nil
}

func (s *Service) effectiveContextReadRootGrant(ctx context.Context, runID string) (ContextReadRootGrant, bool) {
	if s.Guard != nil {
		if grant, ok := s.Guard.ContextReadGrant(runID); ok {
			return grant, true
		}
	}
	if grant, ok := ContextReadRootGrantFromContext(ctx); ok {
		return grant, true
	}
	if s.Work != nil && runID != "" {
		if scope, err := s.Work.delegationScopeForRun(ctx, runID); err == nil && scope.node.ContextReadGrant != nil {
			if scope.node.State != "rejected" && scope.node.State != "canceled" {
				return *scope.node.ContextReadGrant, true
			}
		}
	}
	return ContextReadRootGrant{}, false
}

func compositeSearchScopeKey(primaryKey, rootKey string, grant ContextReadRootGrant) string {
	ids := slices.Clone(grant.AllowedSegmentIDs)
	slices.Sort(ids)
	raw, _ := json.Marshal(struct {
		Primary    string   `json:"p"`
		Root       string   `json:"r"`
		MaxOrdinal int      `json:"m,omitempty"`
		AllowedIDs []string `json:"a,omitempty"`
	}{
		Primary:    primaryKey,
		Root:       rootKey,
		MaxOrdinal: grant.MaxOrdinal,
		AllowedIDs: ids,
	})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (s *Service) runContextArchiveRead(ctx context.Context, key backstageKey, runID string, work func(context.Context) error) error {
	if s.Backstage == nil || s.Backstage.inLane(ctx, key) {
		return work(ctx)
	}
	handle, err := s.Backstage.SubmitCommand(ctx, key, runID, BackstageRead, PriorityUrgent, work)
	if err != nil {
		if errors.Is(err, ErrBackstageRecursiveWait) {
			return work(ctx)
		}
		return err
	}
	return handle.Wait(ctx)
}

func (s *Service) handleContextRead(ctx context.Context, req tools.ToolRequest, cfg contextReadToolConfig) (tools.ToolResponse, error) {
	// Authorize runtime identity, Guard, profile, mode, and legacy generation
	// BEFORE parsing or touching any archive data.
	binding, err := s.resolveContextReadBinding(ctx, req)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	input, err := decodeContextReadArguments(req.Arguments)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	if _, bounded := ContextReadHeadroomFromContext(ctx); !bounded {
		if headroom, ok := s.runHeadroomValue(req.RunID); ok {
			ctx = WithContextReadHeadroom(ctx, headroom)
		}
	}
	if headroom, bounded := ContextReadHeadroomFromContext(ctx); bounded && headroom < MinContextReadHeadroomTokens {
		return tools.ToolResponse{}, fmt.Errorf("%w: remaining headroom (%d tokens) is below the minimum required (%d tokens); free context space or narrow the request", ErrContextReadHeadroomInsufficient, headroom, MinContextReadHeadroomTokens)
	}

	counter := summarizer.NewLocalCounter(s.Model, summarizer.DefaultBudgetPolicy())

	switch input.Action {
	case "search":
		return s.handleContextReadSearch(ctx, binding, input, cfg, counter)
	case "read":
		return s.handleContextReadPage(ctx, binding, input, cfg, counter)
	default:
		return tools.ToolResponse{}, fmt.Errorf("%w: unsupported action %q", ErrContextReadInvalidArguments, input.Action)
	}
}

func (s *Service) handleContextReadSearch(
	ctx context.Context,
	binding resolvedContextReadBinding,
	input contextReadInput,
	cfg contextReadToolConfig,
	counter summarizer.Counter,
) (tools.ToolResponse, error) {
	limit := DefaultContextReadSearchLimit
	if input.Limit != nil {
		limit = min(*input.Limit, MaxContextReadSearchLimit)
	}
	normalizedQuery := strings.TrimSpace(input.Query)

	var (
		hasCursor bool
		cursor    contextReadCursorPayload
	)
	if strings.TrimSpace(input.Cursor) != "" {
		decoded, err := s.decodeContextReadCursor(input.Cursor)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		if decoded.ScopeKey != binding.searchKey {
			return tools.ToolResponse{}, fmt.Errorf("%w: cursor belongs to a different context scope", ErrContextReadCursorScopeMismatch)
		}
		if decoded.Action != "search" {
			return tools.ToolResponse{}, fmt.Errorf("%w: cursor action %q cannot be used with action 'search'", ErrContextReadCursorScopeMismatch, decoded.Action)
		}
		if decoded.Target != normalizedQuery {
			return tools.ToolResponse{}, fmt.Errorf("%w: cursor query does not match requested query", ErrContextReadCursorScopeMismatch)
		}
		hasCursor = true
		cursor = decoded
	}

	var (
		searchResp      summarizer.SearchResponse
		primaryRevision uint64
		rootRevision    uint64
	)
	err := s.runContextArchiveRead(ctx, binding.backstageKey, binding.runID, func(jobCtx context.Context) error {
		var execErr error
		searchResp, primaryRevision, rootRevision, execErr = s.executeAuthorizedSearch(jobCtx, binding, normalizedQuery, cursor.Offset, limit, hasCursor, cursor)
		return execErr
	})
	if err != nil {
		return tools.ToolResponse{}, err
	}

	displayRevision := primaryRevision
	if binding.sharedRoot != nil && rootRevision > displayRevision {
		displayRevision = rootRevision
	}

	items := make([]ContextReadSearchItem, len(searchResp.Results))
	for i, res := range searchResp.Results {
		items[i] = ContextReadSearchItem{
			ID:    res.SegmentID,
			Title: contextdata.RedactText(res.Title),
			Kind:  res.Kind,
			OriginRange: ContextReadOriginRange{
				StartOrdinal: res.StartOrdinal,
				EndOrdinal:   res.EndOrdinal,
			},
			Excerpt:       contextdata.RedactText(res.Excerpt),
			HasImages:     res.HasImages,
			OperationRefs: slices.Clone(res.OperationRefs),
		}
	}

	headroom, boundedHeadroom := ContextReadHeadroomFromContext(ctx)
	maxBytes := cfg.maxBytes

	buildResponse := func(count int) (ContextReadSearchResponse, []byte, error) {
		pageItems := items[:count]
		endOffset := searchResp.Offset + count
		hasMore := endOffset < searchResp.TotalCount
		var nextCursor string
		if hasMore {
			var encErr error
			nextCursor, encErr = s.encodeContextReadCursor(contextReadCursorPayload{
				Version:      contextReadCursorVersion,
				ScopeKey:     binding.searchKey,
				Revision:     primaryRevision,
				RootRevision: rootRevision,
				Action:       "search",
				Target:       normalizedQuery,
				Offset:       endOffset,
			})
			if encErr != nil {
				return ContextReadSearchResponse{}, nil, encErr
			}
		}
		resp := ContextReadSearchResponse{
			Action:         "search",
			Query:          normalizedQuery,
			Results:        pageItems,
			TotalMatches:   searchResp.TotalCount,
			HasMore:        hasMore,
			NextCursor:     nextCursor,
			Revision:       displayRevision,
			HistoricalData: true,
		}
		raw, err := json.Marshal(resp)
		return resp, raw, err
	}

	selectedCount := len(items)
	resp, raw, err := buildResponse(selectedCount)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	for selectedCount > 0 && !fitsPayloadBudget(raw, maxBytes, headroom, boundedHeadroom, counter) {
		selectedCount--
		resp, raw, err = buildResponse(selectedCount)
		if err != nil {
			return tools.ToolResponse{}, err
		}
	}
	if len(items) > 0 && selectedCount == 0 {
		return tools.ToolResponse{}, fmt.Errorf("%w: not even a single search result fits in the remaining budget; free context space before retrying", ErrContextReadHeadroomInsufficient)
	}
	if !fitsPayloadBudget(raw, maxBytes, headroom, boundedHeadroom, counter) {
		return tools.ToolResponse{}, fmt.Errorf("%w: search response exceeds available headroom or byte budget", ErrContextReadHeadroomInsufficient)
	}

	segIDs := make([]string, 0, len(resp.Results))
	for _, item := range resp.Results {
		segIDs = append(segIDs, item.ID)
	}
	detailsBytes, err := json.Marshal(ContextReadResultDetails{
		OperaContextRead:    true,
		OperaNoReindex:      true,
		OperaSourceSegments: segIDs,
		Action:              "search",
		ScopeKey:            binding.searchKey,
		Revision:            displayRevision,
	})
	if err != nil {
		return tools.ToolResponse{}, err
	}
	return tools.ToolResponse{
		Content:  []tools.ContentBlock{{Type: tools.ContentText, Text: string(raw)}},
		Details:  detailsBytes,
		Metadata: detailsBytes,
	}, nil
}

func (s *Service) executeAuthorizedSearch(
	ctx context.Context,
	binding resolvedContextReadBinding,
	query string,
	offset, limit int,
	hasCursor bool,
	cursor contextReadCursorPayload,
) (summarizer.SearchResponse, uint64, uint64, error) {
	if binding.sharedRoot == nil {
		manifest, err := s.ContextArchive.GetManifest(ctx, binding.primary.scope)
		if err != nil {
			if errors.Is(err, records.ErrNotFound) {
				if hasCursor {
					return summarizer.SearchResponse{}, 0, 0, fmt.Errorf("%w: published index revision %d is no longer present; run a fresh search", ErrContextReadCursorStale, cursor.Revision)
				}
				return summarizer.SearchResponse{Results: []summarizer.SearchResult{}, Offset: 0, Limit: limit}, 0, 0, nil
			}
			return summarizer.SearchResponse{}, 0, 0, err
		}
		if hasCursor && (cursor.Revision != manifest.Version || cursor.RootRevision != 0) {
			return summarizer.SearchResponse{}, manifest.Version, 0, fmt.Errorf("%w: archive advanced from revision %d to %d; run a fresh search", ErrContextReadCursorStale, cursor.Revision, manifest.Version)
		}
		res, err := s.ContextArchive.Search(ctx, binding.primary.scope, query, offset, limit)
		if err != nil {
			return summarizer.SearchResponse{}, manifest.Version, 0, err
		}
		return res.Response, res.ManifestVersion, 0, nil
	}

	// Dual-scope search for a child run with an explicit bounded root grant.
	var (
		entries    []summarizer.IndexEntry
		segScopeBy = make(map[string]summarizer.ContextScope)
		seenSeg    = make(map[string]struct{})
		primaryRev uint64
		rootRev    uint64
	)

	if m, err := s.ContextArchive.GetManifest(ctx, binding.primary.scope); err == nil {
		primaryRev = m.Version
		primaryEntries, loadErr := s.ContextArchive.loadAuthorizedIndexEntries(ctx, binding.primary.scope.ScopeKey(), m)
		if loadErr != nil {
			return summarizer.SearchResponse{}, primaryRev, rootRev, loadErr
		}
		for _, e := range primaryEntries {
			seenSeg[e.SegmentID] = struct{}{}
			segScopeBy[e.SegmentID] = binding.primary.scope
			entries = append(entries, e)
		}
	} else if !errors.Is(err, records.ErrNotFound) {
		return summarizer.SearchResponse{}, 0, 0, err
	}

	if m, err := s.ContextArchive.GetManifest(ctx, binding.sharedRoot.scope); err == nil {
		rootRev = m.Version
		rootEntries, loadErr := s.ContextArchive.loadAuthorizedIndexEntries(ctx, binding.sharedRoot.scope.ScopeKey(), m)
		if loadErr != nil {
			return summarizer.SearchResponse{}, primaryRev, rootRev, loadErr
		}
		for _, e := range rootEntries {
			if !binding.sharedRoot.allowsEntry(e.SegmentID, e.EndOrdinal) {
				continue
			}
			if _, dup := seenSeg[e.SegmentID]; dup {
				continue
			}
			seenSeg[e.SegmentID] = struct{}{}
			segScopeBy[e.SegmentID] = binding.sharedRoot.scope
			entries = append(entries, e)
		}
	} else if !errors.Is(err, records.ErrNotFound) {
		return summarizer.SearchResponse{}, primaryRev, 0, err
	}

	if hasCursor && (cursor.Revision != primaryRev || cursor.RootRevision != rootRev) {
		return summarizer.SearchResponse{}, primaryRev, rootRev, fmt.Errorf("%w: archive revision changed from (%d,%d) to (%d,%d); run a fresh search", ErrContextReadCursorStale, cursor.Revision, cursor.RootRevision, primaryRev, rootRev)
	}

	var payloadLoader func(string) (string, error)
	if query != "" {
		payloadLoader = func(segID string) (string, error) {
			targetScope, ok := segScopeBy[segID]
			if !ok {
				return "", ErrSegmentNotAuthorized
			}
			readRes, err := s.ContextArchive.ReadSegment(ctx, targetScope, segID)
			if err != nil {
				return "", err
			}
			return readRes.Text, nil
		}
	}

	resp, err := summarizer.SearchIndexEntries(entries, payloadLoader, query, offset, limit)
	if err != nil {
		return summarizer.SearchResponse{}, primaryRev, rootRev, err
	}
	return resp, primaryRev, rootRev, nil
}

func (s *Service) handleContextReadPage(
	ctx context.Context,
	binding resolvedContextReadBinding,
	input contextReadInput,
	cfg contextReadToolConfig,
	counter summarizer.Counter,
) (tools.ToolResponse, error) {
	tokenLimit := int64(DefaultContextReadTokenLimit)
	if input.Limit != nil {
		tokenLimit = int64(min(*input.Limit, MaxContextReadTokenLimit))
	}

	var (
		hasCursor bool
		cursor    contextReadCursorPayload
	)
	if strings.TrimSpace(input.Cursor) != "" {
		decoded, err := s.decodeContextReadCursor(input.Cursor)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		if decoded.Action != "read" {
			return tools.ToolResponse{}, fmt.Errorf("%w: cursor action %q cannot be used with action 'read'", ErrContextReadCursorScopeMismatch, decoded.Action)
		}
		if decoded.Target != input.ID {
			return tools.ToolResponse{}, fmt.Errorf("%w: cursor segment id does not match requested id %q", ErrContextReadCursorScopeMismatch, input.ID)
		}
		if decoded.ScopeKey != binding.primary.scope.ScopeKey() && (binding.sharedRoot == nil || decoded.ScopeKey != binding.sharedRoot.scope.ScopeKey()) {
			return tools.ToolResponse{}, fmt.Errorf("%w: cursor belongs to a different context scope", ErrContextReadCursorScopeMismatch)
		}
		hasCursor = true
		cursor = decoded
	}

	var (
		readRes    SegmentReadResult
		readScope  summarizer.ContextScope
		scopeLabel string
	)
	err := s.runContextArchiveRead(ctx, binding.backstageKey, binding.runID, func(jobCtx context.Context) error {
		var readErr error
		readRes, readScope, scopeLabel, readErr = s.executeAuthorizedSegmentRead(jobCtx, binding, input.ID)
		return readErr
	})
	if err != nil {
		return tools.ToolResponse{}, err
	}

	segScopeKey := readScope.ScopeKey()
	if hasCursor {
		if cursor.ScopeKey != segScopeKey {
			return tools.ToolResponse{}, fmt.Errorf("%w: cursor belongs to a different context scope", ErrContextReadCursorScopeMismatch)
		}
		if cursor.Revision != readRes.ManifestVersion {
			return tools.ToolResponse{}, fmt.Errorf("%w: archive advanced from revision %d to %d; run a fresh search", ErrContextReadCursorStale, cursor.Revision, readRes.ManifestVersion)
		}
	}

	// Redact full text before rune slicing so credentials spanning a page
	// boundary are redacted consistently and consecutive pages have zero overlap
	// and zero gap.
	redactedText := contextdata.RedactText(readRes.Text)
	runes := []rune(redactedText)
	totalRunes := len(runes)

	startRune := 0
	if hasCursor {
		startRune = cursor.Offset
	}
	if startRune < 0 || startRune > totalRunes {
		return tools.ToolResponse{}, fmt.Errorf("%w: cursor offset %d is out of bounds for segment %s (total_runes=%d)", ErrContextReadCursorInvalid, startRune, input.ID, totalRunes)
	}

	title := contextdata.RedactText(readRes.Segment.Title)
	imageRefs := make([]ContextReadImageRef, len(readRes.Segment.ImageRefs))
	for i, ref := range readRes.Segment.ImageRefs {
		imageRefs[i] = ContextReadImageRef{
			Ref:          contextdata.RedactText(ref),
			Availability: contextReadImageNote,
		}
	}
	opRefs := slices.Clone(readRes.Segment.OperationRefs)

	headroom, boundedHeadroom := ContextReadHeadroomFromContext(ctx)
	maxBytes := cfg.maxBytes

	buildPage := func(endRune int) (ContextReadPageResponse, []byte, error) {
		sliceText := ""
		if startRune < endRune {
			sliceText = string(runes[startRune:endRune])
		}
		truncated := endRune < totalRunes
		var nextCursor string
		if truncated {
			var encErr error
			nextCursor, encErr = s.encodeContextReadCursor(contextReadCursorPayload{
				Version:  contextReadCursorVersion,
				ScopeKey: segScopeKey,
				Revision: readRes.ManifestVersion,
				Action:   "read",
				Target:   readRes.Segment.ID,
				Offset:   endRune,
			})
			if encErr != nil {
				return ContextReadPageResponse{}, nil, encErr
			}
		}
		prov := ContextReadProvenance{
			ID:            readRes.Segment.ID,
			Title:         title,
			Kind:          readRes.Segment.Kind,
			StartOrdinal:  readRes.Segment.StartOrdinal,
			EndOrdinal:    readRes.Segment.EndOrdinal,
			OperationRefs: opRefs,
			ImageRefs:     imageRefs,
			SourceKind:    readRes.Segment.Source.Kind,
			Scope:         scopeLabel,
		}
		resp := ContextReadPageResponse{
			Action:        "read",
			ID:            readRes.Segment.ID,
			Title:         title,
			Kind:          readRes.Segment.Kind,
			StartOrdinal:  readRes.Segment.StartOrdinal,
			EndOrdinal:    readRes.Segment.EndOrdinal,
			OperationRefs: opRefs,
			ImageRefs:     imageRefs,
			Range: ContextReadPageRange{
				StartRune:  startRune,
				EndRune:    endRune,
				TotalRunes: totalRunes,
			},
			Provenance:     prov,
			Text:           sliceText,
			Truncated:      truncated,
			NextCursor:     nextCursor,
			Revision:       readRes.ManifestVersion,
			HistoricalData: true,
		}
		raw, err := json.Marshal(resp)
		return resp, raw, err
	}

	var (
		chosenResp ContextReadPageResponse
		chosenRaw  []byte
	)
	remaining := totalRunes - startRune
	if remaining == 0 {
		resp, raw, err := buildPage(startRune)
		if err != nil {
			return tools.ToolResponse{}, err
		}
		if !fitsPayloadBudget(raw, maxBytes, headroom, boundedHeadroom, counter) {
			return tools.ToolResponse{}, fmt.Errorf("%w: read response exceeds available headroom or byte budget", ErrContextReadHeadroomInsufficient)
		}
		chosenResp, chosenRaw = resp, raw
	} else {
		// Binary search for the largest rune count in [1, remaining] that obeys
		// tokenLimit, product byte limit, and any remaining context headroom.
		lo, hi := 1, remaining
		bestCount := 0
		for lo <= hi {
			mid := lo + (hi-lo)/2
			candidateEnd := startRune + mid
			sliceTokens := counter.CountText(string(runes[startRune:candidateEnd]))
			if sliceTokens > tokenLimit {
				hi = mid - 1
				continue
			}
			resp, raw, err := buildPage(candidateEnd)
			if err != nil {
				return tools.ToolResponse{}, err
			}
			if fitsPayloadBudget(raw, maxBytes, headroom, boundedHeadroom, counter) {
				bestCount = mid
				chosenResp, chosenRaw = resp, raw
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		if bestCount == 0 {
			return tools.ToolResponse{}, fmt.Errorf("%w: not even a minimal read page fits in the remaining context headroom or byte limit", ErrContextReadHeadroomInsufficient)
		}
	}

	detailsBytes, err := json.Marshal(ContextReadResultDetails{
		OperaContextRead:    true,
		OperaNoReindex:      true,
		OperaSourceSegments: []string{readRes.Segment.ID},
		Action:              "read",
		ScopeKey:            segScopeKey,
		Revision:            readRes.ManifestVersion,
		SegmentID:           readRes.Segment.ID,
		StartRune:           chosenResp.Range.StartRune,
		EndRune:             chosenResp.Range.EndRune,
		TotalRunes:          chosenResp.Range.TotalRunes,
	})
	if err != nil {
		return tools.ToolResponse{}, err
	}
	return tools.ToolResponse{
		Content:  []tools.ContentBlock{{Type: tools.ContentText, Text: string(chosenRaw)}},
		Details:  detailsBytes,
		Metadata: detailsBytes,
	}, nil
}

func (s *Service) executeAuthorizedSegmentRead(
	ctx context.Context,
	binding resolvedContextReadBinding,
	segID string,
) (SegmentReadResult, summarizer.ContextScope, string, error) {
	res, err := s.ContextArchive.ReadSegment(ctx, binding.primary.scope, segID)
	if err == nil {
		return res, binding.primary.scope, binding.primary.label, nil
	}
	if !errors.Is(err, ErrSegmentNotAuthorized) || binding.sharedRoot == nil {
		return SegmentReadResult{}, summarizer.ContextScope{}, "", err
	}

	// Check explicit bounded root-scope grant for child run.
	rootRes, rootErr := s.ContextArchive.ReadSegment(ctx, binding.sharedRoot.scope, segID)
	if rootErr != nil {
		return SegmentReadResult{}, summarizer.ContextScope{}, "", rootErr
	}
	if !binding.sharedRoot.allowsEntry(rootRes.Segment.ID, rootRes.Segment.EndOrdinal) {
		return SegmentReadResult{}, summarizer.ContextScope{}, "", fmt.Errorf("%w: segment %s is outside the child's authorized root prefix", ErrSegmentNotAuthorized, segID)
	}
	return rootRes, binding.sharedRoot.scope, binding.sharedRoot.label, nil
}

func fitsPayloadBudget(raw []byte, maxBytes int, headroom int64, boundedHeadroom bool, counter summarizer.Counter) bool {
	if maxBytes > 0 && len(raw) > maxBytes {
		return false
	}
	if boundedHeadroom && counter.CountText(string(raw)) > headroom {
		return false
	}
	return true
}

type contextReadCursorPayload struct {
	Version      int    `json:"v"`
	ScopeKey     string `json:"s"`
	Revision     uint64 `json:"r"`
	RootRevision uint64 `json:"rr,omitempty"`
	Action       string `json:"a"`
	Target       string `json:"t"`
	Offset       int    `json:"o"`
}

func (s *Service) computeCursorMAC(payloadJSON []byte) ([]byte, error) {
	key, err := s.contextReadCursorKey()
	if err != nil {
		return nil, fmt.Errorf("%w: cursor signing key unavailable", ErrContextReadCursorInvalid)
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(payloadJSON)
	return mac.Sum(nil), nil
}

func (s *Service) encodeContextReadCursor(payload contextReadCursorPayload) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	tag, err := s.computeCursorMAC(raw)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(tag), nil
}

func (s *Service) decodeContextReadCursor(token string) (contextReadCursorPayload, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return contextReadCursorPayload{}, fmt.Errorf("%w: malformed cursor encoding", ErrContextReadCursorInvalid)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return contextReadCursorPayload{}, fmt.Errorf("%w: malformed cursor payload", ErrContextReadCursorInvalid)
	}
	providedTag, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return contextReadCursorPayload{}, fmt.Errorf("%w: malformed cursor tag", ErrContextReadCursorInvalid)
	}
	expectedTag, err := s.computeCursorMAC(raw)
	if err != nil {
		return contextReadCursorPayload{}, err
	}
	if !hmac.Equal(providedTag, expectedTag) {
		return contextReadCursorPayload{}, fmt.Errorf("%w: cursor integrity check failed", ErrContextReadCursorInvalid)
	}
	var payload contextReadCursorPayload
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		return contextReadCursorPayload{}, fmt.Errorf("%w: corrupt cursor payload", ErrContextReadCursorInvalid)
	}
	if payload.Version != contextReadCursorVersion || payload.Offset < 0 || strings.TrimSpace(payload.ScopeKey) == "" {
		return contextReadCursorPayload{}, fmt.Errorf("%w: invalid cursor fields", ErrContextReadCursorInvalid)
	}
	return payload, nil
}
