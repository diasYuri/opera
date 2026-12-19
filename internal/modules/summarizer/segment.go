package summarizer

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
)

// SegmentSanitizationVersion identifies the canonical redaction and formatting
// pipeline applied when creating immutable archive segments.
const SegmentSanitizationVersion = "v1"

const (
	maxIndexedTerms        = 512
	maxSegmentTitleRunes   = 120
	maxTermLength          = 64
	minTermLength          = 2
	regionSampleTermBudget = maxIndexedTerms / 3
)

// ContextScope uniquely identifies an isolated Context Mode archive namespace:
// per workspace, session, lineage, and (for subagent private projections) run.
type ContextScope struct {
	Workspace    string `json:"workspace"`
	SessionID    string `json:"session_id"`
	LineageID    string `json:"lineage_id,omitempty"`
	PrivateRunID string `json:"private_run_id,omitempty"`
}

// ScopeKey returns a deterministic, collision-free SHA-256 hex key for s.
func (s ContextScope) ScopeKey() string {
	raw, _ := json.Marshal(struct {
		Workspace    string `json:"w"`
		SessionID    string `json:"s"`
		LineageID    string `json:"l,omitempty"`
		PrivateRunID string `json:"p,omitempty"`
	}{
		Workspace:    s.Workspace,
		SessionID:    s.SessionID,
		LineageID:    s.LineageID,
		PrivateRunID: s.PrivateRunID,
	})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// Validate checks that required scope fields are populated.
func (s ContextScope) Validate() error {
	if strings.TrimSpace(s.Workspace) == "" {
		return errors.New("summarizer: context scope requires workspace")
	}
	if strings.TrimSpace(s.SessionID) == "" {
		return errors.New("summarizer: context scope requires session_id")
	}
	return nil
}

// IsPrivate reports whether this scope belongs to a private child/run projection.
func (s ContextScope) IsPrivate() bool {
	return strings.TrimSpace(s.PrivateRunID) != ""
}

// SourceKind identifies the immutable durable origin from which a segment's
// sanitized text can be reconstructed without model inference.
// Mutable in-flight Y transcript rows are intentionally NOT a valid SourceKind.
type SourceKind string

const (
	SourceSegmentStore      SourceKind = "opera_segment_store"
	SourceBoundary          SourceKind = "opera_boundary"
	SourceCompactionArchive SourceKind = "compaction_archive"
	SourceToolOutputArchive SourceKind = "tool_output_archive"
)

// Valid reports whether k is one of the supported immutable durable source kinds.
func (k SourceKind) Valid() bool {
	switch k {
	case SourceSegmentStore, SourceBoundary, SourceCompactionArchive, SourceToolOutputArchive:
		return true
	default:
		return false
	}
}

// SourceRef locates the exact immutable durable source of a segment and carries
// the SHA-256 digest and policy authorization metadata required for zero-inference
// reconstruction.
type SourceRef struct {
	Kind         SourceKind `json:"kind"`
	Namespace    string     `json:"namespace,omitempty"`
	Key          string     `json:"key,omitempty"`
	RunID        string     `json:"run_id,omitempty"`
	StartOrdinal int        `json:"start_ordinal"`
	EndOrdinal   int        `json:"end_ordinal"`
	Digest       string     `json:"digest"`
	Authorized   bool       `json:"authorized,omitempty"`
	OperationID  string     `json:"operation_id,omitempty"`
}

// Validate enforces that SourceRef points to a verifiable immutable durable origin.
func (r SourceRef) Validate() error {
	if !r.Kind.Valid() {
		return fmt.Errorf("summarizer: unsupported or mutable segment source kind %q", r.Kind)
	}
	if strings.TrimSpace(r.Digest) == "" {
		return errors.New("summarizer: segment source_ref requires non-empty digest")
	}
	if r.StartOrdinal < 0 || r.EndOrdinal < r.StartOrdinal {
		return fmt.Errorf("summarizer: invalid segment source ordinal range [%d,%d)", r.StartOrdinal, r.EndOrdinal)
	}
	switch r.Kind {
	case SourceSegmentStore:
		if strings.TrimSpace(r.Key) == "" {
			return errors.New("summarizer: opera_segment_store source_ref requires key")
		}
	case SourceBoundary, SourceCompactionArchive:
		if strings.TrimSpace(r.Key) == "" {
			return fmt.Errorf("summarizer: %s source_ref requires key", r.Kind)
		}
	case SourceToolOutputArchive:
		if strings.TrimSpace(r.Key) == "" {
			return errors.New("summarizer: tool_output_archive source_ref requires key")
		}
		if !r.Authorized {
			return errors.New("summarizer: tool_output_archive source_ref requires explicit policy authorization")
		}
		if strings.TrimSpace(r.OperationID) == "" {
			return errors.New("summarizer: tool_output_archive source_ref requires operation_id")
		}
	}
	return nil
}

// SegmentKind classifies the content represented by an archived segment.
type SegmentKind string

const (
	SegmentKindConversation SegmentKind = "conversation"
	SegmentKindToolExchange SegmentKind = "tool_exchange"
	SegmentKindToolOutput   SegmentKind = "tool_output"
	SegmentKindCompaction   SegmentKind = "compaction"
	SegmentKindNote         SegmentKind = "note"
)

// Segment is an immutable descriptor for an archived slice of conversation or
// authorized operational evidence.
type Segment struct {
	ID                  string      `json:"id"`
	ScopeKey            string      `json:"scope_key"`
	Source              SourceRef   `json:"source"`
	StartOrdinal        int         `json:"start_ordinal"`
	EndOrdinal          int         `json:"end_ordinal"`
	Digest              string      `json:"digest"`
	SanitizationVersion string      `json:"sanitization_version"`
	Kind                SegmentKind `json:"kind"`
	Title               string      `json:"title"`
	Terms               []string    `json:"terms,omitempty"`
	OperationRefs       []string    `json:"operation_refs,omitempty"`
	TokenCount          int64       `json:"token_count"`
	ByteSize            int64       `json:"byte_size"`
	HasImages           bool        `json:"has_images,omitempty"`
	ImageRefs           []string    `json:"image_refs,omitempty"`
	CreatedAt           time.Time   `json:"created_at"`
}

// Validate checks core structural and immutability invariants on a Segment.
func (s Segment) Validate() error {
	if strings.TrimSpace(s.ID) == "" {
		return errors.New("summarizer: segment requires id")
	}
	if strings.TrimSpace(s.ScopeKey) == "" {
		return errors.New("summarizer: segment requires scope_key")
	}
	if strings.TrimSpace(s.Digest) == "" {
		return errors.New("summarizer: segment requires digest")
	}
	if s.StartOrdinal < 0 || s.EndOrdinal < s.StartOrdinal {
		return fmt.Errorf("summarizer: invalid segment ordinal range [%d,%d)", s.StartOrdinal, s.EndOrdinal)
	}
	if err := s.Source.Validate(); err != nil {
		return err
	}
	if s.Source.Digest != s.Digest {
		return errors.New("summarizer: segment digest does not match source_ref digest")
	}
	if s.Source.Kind == SourceToolOutputArchive && !slices.Contains(s.OperationRefs, s.Source.OperationID) {
		return errors.New("summarizer: tool_output_archive segment operation_id must be present in operation_refs")
	}
	return nil
}

// SegmentPayload is the durable append-only sanitized content stored in
// opera_segment_store.
type SegmentPayload struct {
	SegmentID           string `json:"segment_id"`
	ScopeKey            string `json:"scope_key"`
	Digest              string `json:"digest"`
	SanitizationVersion string `json:"sanitization_version"`
	Text                string `json:"text"`
}

// BuildSegmentInput specifies the inputs for constructing a deterministic,
// sanitized, digest-verified Segment and its canonical text payload.
type BuildSegmentInput struct {
	Scope         ContextScope
	Source        SourceRef
	Messages      []ai.Message
	RawText       string
	StartOrdinal  int
	EndOrdinal    int
	Kind          SegmentKind
	Title         string
	OperationRefs []string
	ImageRefs     []string
	Counter       Counter
	CreatedAt     time.Time
}

// SegmentDigest returns the SHA-256 hex digest of canonical sanitized segment text.
func SegmentDigest(text string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
}

// FormatSegmentID builds a deterministic opaque segment identifier within scopeKey.
func FormatSegmentID(scopeKey string, startOrdinal, endOrdinal int, digest string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d:%s", scopeKey, startOrdinal, endOrdinal, digest)))
	return fmt.Sprintf("seg_%x", sum[:6])
}

// SanitizeSegmentText redacts credential assignments and ensures valid UTF-8.
func SanitizeSegmentText(raw string) string {
	valid := strings.ToValidUTF8(raw, "\uFFFD")
	return contextdata.RedactText(valid)
}

// BuildSegment constructs a canonical sanitized Segment and returns both the
// immutable descriptor and the sanitized payload text.
func BuildSegment(input BuildSegmentInput) (Segment, string, error) {
	if err := input.Scope.Validate(); err != nil {
		return Segment{}, "", err
	}
	scopeKey := input.Scope.ScopeKey()

	startOrd := input.StartOrdinal
	endOrd := input.EndOrdinal
	if startOrd < 0 {
		return Segment{}, "", fmt.Errorf("summarizer: negative start_ordinal %d", startOrd)
	}
	if endOrd < startOrd {
		if len(input.Messages) > 0 {
			endOrd = startOrd + len(input.Messages)
		} else {
			return Segment{}, "", fmt.Errorf("summarizer: end_ordinal %d < start_ordinal %d", endOrd, startOrd)
		}
	}
	if endOrd == startOrd && len(input.Messages) > 0 {
		endOrd = startOrd + len(input.Messages)
	}

	var (
		sanitized string
		opRefs    []string
		imgRefs   []string
		kind      = input.Kind
	)
	if len(input.Messages) > 0 {
		var detectedKind SegmentKind
		sanitized, opRefs, imgRefs, detectedKind = FormatSegmentMessages(input.Messages)
		if kind == "" {
			kind = detectedKind
		}
	} else {
		sanitized = SanitizeSegmentText(input.RawText)
		if kind == "" {
			if input.Source.Kind == SourceToolOutputArchive {
				kind = SegmentKindToolOutput
			} else {
				kind = SegmentKindConversation
			}
		}
	}

	opRefs = mergeUniqueStrings(opRefs, input.OperationRefs)
	imgRefs = mergeUniqueStrings(imgRefs, input.ImageRefs)

	digest := SegmentDigest(sanitized)
	segID := FormatSegmentID(scopeKey, startOrd, endOrd, digest)

	source := input.Source
	if source.Kind == "" {
		source.Kind = SourceSegmentStore
	}
	if source.Kind == SourceSegmentStore && strings.TrimSpace(source.Key) == "" {
		source.Key = segID
	}
	if source.StartOrdinal == 0 && source.EndOrdinal == 0 {
		source.StartOrdinal = startOrd
		source.EndOrdinal = endOrd
	}
	source.Digest = digest

	if err := source.Validate(); err != nil {
		return Segment{}, "", err
	}
	if source.Kind == SourceToolOutputArchive && !slices.Contains(opRefs, source.OperationID) {
		return Segment{}, "", errors.New("summarizer: tool_output_archive segment requires matching operation_id in operation_refs")
	}

	title := strings.TrimSpace(SanitizeSegmentText(input.Title))
	if title == "" {
		title = deriveSegmentTitle(sanitized, kind, startOrd, endOrd)
	}
	title = truncateRunes(title, maxSegmentTitleRunes)

	counter := input.Counter
	if counter == nil {
		counter = NewLocalCounter("", DefaultBudgetPolicy())
	}
	createdAt := input.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	terms := ExtractSearchTerms(title + "\n" + sanitized)
	for _, ref := range opRefs {
		terms = appendUniqueTerm(terms, strings.ToLower(strings.TrimSpace(ref)))
	}

	seg := Segment{
		ID:                  segID,
		ScopeKey:            scopeKey,
		Source:              source,
		StartOrdinal:        startOrd,
		EndOrdinal:          endOrd,
		Digest:              digest,
		SanitizationVersion: SegmentSanitizationVersion,
		Kind:                kind,
		Title:               title,
		Terms:               terms,
		OperationRefs:       opRefs,
		TokenCount:          counter.CountText(sanitized),
		ByteSize:            int64(len(sanitized)),
		HasImages:           len(imgRefs) > 0,
		ImageRefs:           imgRefs,
		CreatedAt:           createdAt,
	}
	if err := seg.Validate(); err != nil {
		return Segment{}, "", err
	}
	return seg, sanitized, nil
}

// FormatSegmentMessages deterministically formats a slice of transcript
// messages into canonical sanitized archival text while extracting stable
// operation and image references. Reconstructing a segment from a durable
// boundary or compaction archive calls this exact function so SHA-256 digests
// match identically without model inference.
func FormatSegmentMessages(messages []ai.Message) (string, []string, []string, SegmentKind) {
	var (
		out      strings.Builder
		opRefs   []string
		imgRefs  []string
		hasTools bool
	)
	for i, msg := range messages {
		if i > 0 {
			out.WriteString("\n")
		}
		if prior, ok := SummaryMarkdown(msg); ok {
			fmt.Fprintf(&out, "[legacy_summary]\n%s\n", SanitizeSegmentText(prior))
			continue
		}
		if msg.ID != "" {
			fmt.Fprintf(&out, "[%s id=%s]\n", msg.Role, msg.ID)
		} else {
			fmt.Fprintf(&out, "[%s]\n", msg.Role)
		}
		for _, block := range msg.Content {
			switch block.Type {
			case ai.ContentThinking:
				// Never archive or expose private reasoning blocks.
				continue
			case ai.ContentText:
				if path := contextdata.ImageReferencePath(block); path != "" {
					cleanPath := SanitizeSegmentText(path)
					imgRefs = appendUniqueString(imgRefs, cleanPath)
					fmt.Fprintf(&out, "[image attachment %q]\n", cleanPath)
					continue
				}
				if block.Text != "" {
					out.WriteString(SanitizeSegmentText(block.Text))
					out.WriteString("\n")
				}
			case ai.ContentImage:
				if path := imagePathFromDetails(block.Details); path != "" {
					cleanPath := SanitizeSegmentText(path)
					imgRefs = appendUniqueString(imgRefs, cleanPath)
					fmt.Fprintf(&out, "[image attachment %q]\n", cleanPath)
				} else {
					ref := fmt.Sprintf("inline:%s:%x", block.ImageMIMEType, sha256.Sum256(block.ImageData))
					imgRefs = appendUniqueString(imgRefs, ref)
					out.WriteString("[image attachment]\n")
				}
			default:
				if block.Text != "" {
					out.WriteString(SanitizeSegmentText(block.Text))
					out.WriteString("\n")
				}
			}
		}
		for _, call := range msg.ToolCalls {
			hasTools = true
			if call.ID != "" {
				opRefs = appendUniqueString(opRefs, call.ID)
			}
			redactedArgs := SanitizeSegmentText(string(policy.Redact(call.Arguments)))
			fmt.Fprintf(&out, "[tool_call id=%s name=%s] %s\n", call.ID, call.Name, redactedArgs)
		}
		if res := msg.ToolResult; res != nil {
			hasTools = true
			if res.ToolCallID != "" {
				opRefs = appendUniqueString(opRefs, res.ToolCallID)
			}
			fmt.Fprintf(&out, "[tool_result id=%s name=%s error=%t]\n", res.ToolCallID, res.ToolName, res.IsError)
			for _, block := range res.Content {
				switch block.Type {
				case ai.ContentText:
					if path := contextdata.ImageReferencePath(block); path != "" {
						cleanPath := SanitizeSegmentText(path)
						imgRefs = appendUniqueString(imgRefs, cleanPath)
						fmt.Fprintf(&out, "[image attachment %q]\n", cleanPath)
						continue
					}
					if block.Text != "" {
						out.WriteString(SanitizeSegmentText(block.Text))
						out.WriteString("\n")
					}
				case ai.ContentImage:
					if path := imagePathFromDetails(block.Details); path != "" {
						cleanPath := SanitizeSegmentText(path)
						imgRefs = appendUniqueString(imgRefs, cleanPath)
						fmt.Fprintf(&out, "[image attachment %q]\n", cleanPath)
					} else {
						ref := fmt.Sprintf("inline:%s:%x", block.ImageMIMEType, sha256.Sum256(block.ImageData))
						imgRefs = appendUniqueString(imgRefs, ref)
						out.WriteString("[image attachment]\n")
					}
				}
			}
		}
		if len(msg.StructuredOutput) > 0 {
			fmt.Fprintf(&out, "[structured_output] %s\n", SanitizeSegmentText(string(policy.Redact(msg.StructuredOutput))))
		}
	}
	kind := SegmentKindConversation
	if hasTools {
		kind = SegmentKindToolExchange
	}
	return out.String(), opRefs, imgRefs, kind
}

// FormatToolOutputText deterministically formats an authorized archived tool
// output into canonical sanitized text for storage and zero-inference rebuild.
func FormatToolOutputText(toolName, toolCallID string, blocks []ai.ContentBlock, isError bool) string {
	var out strings.Builder
	fmt.Fprintf(&out, "[tool_output id=%s name=%s error=%t]\n", toolCallID, toolName, isError)
	for _, block := range blocks {
		switch block.Type {
		case ai.ContentText:
			if block.Text != "" {
				out.WriteString(SanitizeSegmentText(block.Text))
				out.WriteString("\n")
			}
		case ai.ContentImage:
			if path := imagePathFromDetails(block.Details); path != "" {
				fmt.Fprintf(&out, "[image attachment %q]\n", SanitizeSegmentText(path))
			} else {
				out.WriteString("[image attachment]\n")
			}
		}
	}
	return out.String()
}

// ExtractSearchTerms extracts normalized searchable tokens with guaranteed
// coverage of the beginning, middle, and END of long texts so late errors or
// identifiers are never truncated out of the segment index.
func ExtractSearchTerms(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	all := tokenizeAll(text)
	if len(all) <= maxIndexedTerms {
		return all
	}
	// Guarantee coverage across beginning, middle, and END regions of long text.
	n := len(text)
	third := n / 3
	headCut := alignUTF8Boundary(text, third)
	midStart := alignUTF8Boundary(text, max(0, (n/2)-(third/2)))
	midEnd := alignUTF8Boundary(text, min(n, midStart+third))
	tailStart := alignUTF8Boundary(text, max(0, n-third))

	headTerms := tokenizeAll(text[:headCut])
	midTerms := tokenizeAll(text[midStart:midEnd])
	tailTerms := tokenizeAll(text[tailStart:])

	seen := make(map[string]struct{}, maxIndexedTerms)
	out := make([]string, 0, maxIndexedTerms)

	addRegion := func(region []string, quota int, fromEnd bool) {
		added := 0
		if fromEnd {
			for i := len(region) - 1; i >= 0 && added < quota && len(out) < maxIndexedTerms; i-- {
				t := region[i]
				if _, ok := seen[t]; ok {
					continue
				}
				seen[t] = struct{}{}
				out = append(out, t)
				added++
			}
			return
		}
		for _, t := range region {
			if added >= quota || len(out) >= maxIndexedTerms {
				break
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			out = append(out, t)
			added++
		}
	}

	// Reserve guaranteed budget for tail (end of output), beginning, and middle.
	tailQuota := maxIndexedTerms - 2*regionSampleTermBudget
	addRegion(tailTerms, tailQuota, true)
	addRegion(headTerms, regionSampleTermBudget, false)
	addRegion(midTerms, regionSampleTermBudget, false)

	// Fill any leftover capacity with remaining tail then middle then head tokens.
	if len(out) < maxIndexedTerms {
		addRegion(tailTerms, maxIndexedTerms-len(out), false)
	}
	if len(out) < maxIndexedTerms {
		addRegion(midTerms, maxIndexedTerms-len(out), false)
	}
	if len(out) < maxIndexedTerms {
		addRegion(headTerms, maxIndexedTerms-len(out), false)
	}
	return out
}

func alignUTF8Boundary(s string, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(s) {
		return len(s)
	}
	for idx < len(s) && !utf8.RuneStart(s[idx]) {
		idx++
	}
	return idx
}

func tokenizeAll(text string) []string {
	var (
		out  []string
		seen = make(map[string]struct{})
	)
	add := func(tok string) {
		tok = strings.ToLower(strings.Trim(tok, "_-."))
		if len(tok) < minTermLength || len(tok) > maxTermLength {
			return
		}
		if _, ok := seen[tok]; ok {
			return
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}

	// Split into compound identifier-like runs first (preserving snake_case,
	// kebab-case, dotted paths) and also emit their alphanumeric subtokens.
	start := -1
	flush := func(end int) {
		if start < 0 || end <= start {
			start = -1
			return
		}
		compound := text[start:end]
		add(compound)
		subStart := -1
		for i, r := range compound {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				if subStart < 0 {
					subStart = i
				}
			} else if subStart >= 0 {
				add(compound[subStart:i])
				subStart = -1
			}
		}
		if subStart >= 0 {
			add(compound[subStart:])
		}
		start = -1
	}

	for i, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' {
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(text))
	return out
}

func deriveSegmentTitle(sanitized string, kind SegmentKind, startOrd, endOrd int) string {
	for _, line := range strings.Split(sanitized, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			continue
		}
		return truncateRunes(trimmed, maxSegmentTitleRunes)
	}
	return fmt.Sprintf("%s msgs %d..%d", kind, startOrd, max(startOrd, endOrd-1))
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= limit-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
}

func appendUniqueString(slice []string, value string) []string {
	if value == "" || slices.Contains(slice, value) {
		return slice
	}
	return append(slice, value)
}

func appendUniqueTerm(slice []string, value string) []string {
	if len(value) < minTermLength || slices.Contains(slice, value) {
		return slice
	}
	return append(slice, value)
}

func mergeUniqueStrings(base, extra []string) []string {
	out := slices.Clone(base)
	for _, item := range extra {
		out = appendUniqueString(out, strings.TrimSpace(item))
	}
	return out
}
