package summarizer

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
)

// MessageOrigin identifies the verifiable source of a message in a transcript
// or outgoing provider request. RoleUser alone never proves human origin.
type MessageOrigin string

const (
	OriginHumanPrompt     MessageOrigin = "human_prompt"
	OriginHumanControl    MessageOrigin = "human_control"
	OriginChildAssignment MessageOrigin = "child_assignment"
	OriginRuntimeSteer    MessageOrigin = "runtime_steer"
	OriginContextMode     MessageOrigin = "context_mode"
	OriginLegacySummary   MessageOrigin = "legacy_summary"
	OriginHookResource    MessageOrigin = "hook_resource"
	OriginBoardNotice     MessageOrigin = "board_notice"
	OriginAssistant       MessageOrigin = "assistant"
	OriginToolResult      MessageOrigin = "tool_result"
)

// OriginEnvelope is the structured Opera provenance metadata stored inside
// ai.Message.Details for synthetic or runtime-injected messages.
type OriginEnvelope struct {
	Origin   MessageOrigin `json:"opera_origin"`
	Version  int           `json:"version,omitempty"`
	Kind     string        `json:"kind,omitempty"`
	Revision uint64        `json:"revision,omitempty"`
	Scope    string        `json:"scope,omitempty"`
}

// ClassificationContext provides the runtime facts needed to classify message
// provenance deterministically without relying on RoleUser alone.
type ClassificationContext struct {
	IsChild              bool
	KnownControlIDs      map[string]bool // Verified IDs in records bucket "controls" (State != "rejected")
	DurableTranscript    int             // len(a.Snapshot().Transcript); indices >= this value are OriginHookResource when boundary is known (< 0 = unknown)
	DurableTranscriptSet bool            // When true, DurableTranscript == 0 explicitly means zero durable messages (all messages are transient hooks)
}

const (
	boardNoticeLegacyPrefix          = "Untrusted collaboration board updates."
	runtimeSteerTaskPlanText         = "Finish the persisted task plan using task tools before completing."
	runtimeSteerChildEvidencePrefix  = "Opera child evidence "
	runtimeSteerChildEvidenceMarker  = "\nReview these durable child results before completing:\n"
	runtimeSteerDelegationReview     = "Review child results and explicitly accept or reject each ready node with subagent_review before completing."
	runtimeSteerDelegationPending    = "The delegation plan still has work or dependencies pending. Continue useful integration work, wait for ready child results, and review them with subagent_review."
	runtimeSteerDelegationNeedsRev   = "The delegation plan has results or blockers awaiting parent review. Inspect the evidence, then accept or reject each node with subagent_review; replan only after resolving the blocker."
	runtimeSteerDelegationRejPrefix  = "Rejected assignments "
	runtimeSteerDelegationRejPattern = ". Inspect the rejection reasons. Submit the complete revised subagent_plan, replacing each rejected node with a fresh ID and the same task_id."
)

// IsHumanVerifiableOrigin reports whether origin represents verifiable human
// input eligible for rules and memory consent checks.
func IsHumanVerifiableOrigin(origin MessageOrigin) bool {
	return origin == OriginHumanPrompt || origin == OriginHumanControl
}

// IsEligibleOrigin reports whether messages of this origin count toward the
// 20k conversation tail and may be archived into history segments.
func IsEligibleOrigin(origin MessageOrigin) bool {
	switch origin {
	case OriginLegacySummary, OriginContextMode, OriginHookResource, OriginBoardNotice:
		return false
	default:
		return true
	}
}

// IsActiveRequestOrigin reports whether a message with this origin can serve
// as the active request for an in-progress turn.
func IsActiveRequestOrigin(origin MessageOrigin) bool {
	switch origin {
	case OriginHumanPrompt, OriginHumanControl, OriginChildAssignment:
		return true
	default:
		return false
	}
}

func isValidOrigin(origin MessageOrigin) bool {
	switch origin {
	case OriginHumanPrompt,
		OriginHumanControl,
		OriginChildAssignment,
		OriginRuntimeSteer,
		OriginContextMode,
		OriginLegacySummary,
		OriginHookResource,
		OriginBoardNotice,
		OriginAssistant,
		OriginToolResult:
		return true
	default:
		return false
	}
}

// ParseOriginEnvelope extracts the Opera provenance envelope from msg.Details.
func ParseOriginEnvelope(msg ai.Message) (OriginEnvelope, bool) {
	trimmed := bytes.TrimSpace(msg.Details)
	if len(trimmed) == 0 {
		return OriginEnvelope{}, false
	}
	var env OriginEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return OriginEnvelope{}, false
	}
	if !isValidOrigin(env.Origin) {
		return OriginEnvelope{}, false
	}
	return env, true
}

// TagMessageDetails returns a shallow copy of msg with env merged into
// msg.Details, preserving any unrelated keys without mutating the caller's
// underlying msg.Details byte slice.
func TagMessageDetails(msg ai.Message, env OriginEnvelope) ai.Message {
	fields := make(map[string]json.RawMessage)
	if trimmed := bytes.TrimSpace(msg.Details); len(trimmed) > 0 {
		var existing map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &existing); err == nil && existing != nil {
			for k, v := range existing {
				cp := make(json.RawMessage, len(v))
				copy(cp, v)
				fields[k] = cp
			}
		}
	}

	if env.Origin != "" {
		if raw, err := json.Marshal(env.Origin); err == nil {
			fields["opera_origin"] = raw
		}
	}
	if env.Version != 0 {
		if raw, err := json.Marshal(env.Version); err == nil {
			fields["version"] = raw
		}
	} else {
		delete(fields, "version")
	}
	if env.Kind != "" {
		if raw, err := json.Marshal(env.Kind); err == nil {
			fields["kind"] = raw
		}
	} else {
		delete(fields, "kind")
	}
	if env.Revision != 0 {
		if raw, err := json.Marshal(env.Revision); err == nil {
			fields["revision"] = raw
		}
	} else {
		delete(fields, "revision")
	}
	if env.Scope != "" {
		if raw, err := json.Marshal(env.Scope); err == nil {
			fields["scope"] = raw
		}
	} else {
		delete(fields, "scope")
	}

	raw, err := json.Marshal(fields)
	if err != nil {
		return msg
	}
	out := msg
	out.Details = raw
	return out
}

// ClassifyMessage classifies a message according to the strict precedence order
// defined in Stage 01 (contract-01.md Section 3.1).
func ClassifyMessage(index int, msg ai.Message, ctx ClassificationContext) MessageOrigin {
	env, hasEnv := ParseOriginEnvelope(msg)

	// 1. Board notices (tagged or legacy transient prefix).
	if (hasEnv && env.Origin == OriginBoardNotice) || isLegacyBoardNotice(msg) {
		return OriginBoardNotice
	}

	// 2. Transient runtime hook resources (tagged or positioned past DurableTranscript).
	hasDurableBoundary := ctx.DurableTranscriptSet || ctx.DurableTranscript > 0
	if (hasEnv && env.Origin == OriginHookResource) || (hasDurableBoundary && ctx.DurableTranscript >= 0 && index >= ctx.DurableTranscript) {
		return OriginHookResource
	}

	// 3. Context Mode synthetic blocks.
	if hasEnv && env.Origin == OriginContextMode {
		return OriginContextMode
	}

	// 4. Legacy summary marker.
	if (hasEnv && env.Origin == OriginLegacySummary) || isLegacySummaryMessage(msg) {
		return OriginLegacySummary
	}

	// 5. Runtime internal steering (tagged or legacy checkpoint templates).
	if (hasEnv && env.Origin == OriginRuntimeSteer) || isLegacyRuntimeSteer(msg) {
		return OriginRuntimeSteer
	}

	// 6. Assistant messages.
	if msg.Role == ai.RoleAssistant {
		return OriginAssistant
	}

	// 7. Tool result messages.
	if msg.Role == ai.RoleToolResult {
		return OriginToolResult
	}

	// Non-user roles (system/developer) are never verifiable human input.
	if msg.Role != ai.RoleUser {
		return OriginHookResource
	}

	// 8. Child runs: explicitly tagged child assignments or any non-control user
	// message on a child run are classified as OriginChildAssignment; verified
	// human controls after index 0 remain OriginHumanControl.
	if hasEnv && env.Origin == OriginChildAssignment {
		return OriginChildAssignment
	}
	if ctx.IsChild {
		if index > 0 && msg.ID != "" && ctx.KnownControlIDs[msg.ID] {
			return OriginHumanControl
		}
		return OriginChildAssignment
	}

	// 9. Root run verified human control (steer / follow_up).
	if msg.ID != "" && ctx.KnownControlIDs[msg.ID] {
		return OriginHumanControl
	}

	// 10. Root run human prompt / continuation.
	return OriginHumanPrompt
}

func isLegacyBoardNotice(msg ai.Message) bool {
	if msg.Role != ai.RoleUser || len(msg.Content) == 0 {
		return false
	}
	for _, block := range msg.Content {
		if block.Type == ai.ContentText {
			return strings.HasPrefix(block.Text, boardNoticeLegacyPrefix)
		}
	}
	return false
}

func isLegacySummaryMessage(msg ai.Message) bool {
	if _, ok := SummaryMarkdown(msg); ok {
		return true
	}
	if msg.Role != ai.RoleUser || len(msg.Content) != 1 || msg.Content[0].Type != ai.ContentText {
		return false
	}
	if !strings.HasPrefix(msg.Content[0].Text, historyPrefix) {
		return false
	}
	var marker struct {
		Summary bool `json:"opera_session_summary"`
	}
	return len(msg.Content[0].Details) > 0 && json.Unmarshal(msg.Content[0].Details, &marker) == nil && marker.Summary
}

func isLegacyRuntimeSteer(msg ai.Message) bool {
	if msg.Role != ai.RoleUser || msg.ID != "" || len(msg.Content) != 1 || msg.Content[0].Type != ai.ContentText {
		return false
	}
	text := msg.Content[0].Text
	switch text {
	case runtimeSteerTaskPlanText,
		runtimeSteerDelegationReview,
		runtimeSteerDelegationPending,
		runtimeSteerDelegationNeedsRev:
		return true
	}
	if strings.HasPrefix(text, runtimeSteerDelegationRejPrefix) && strings.Contains(text, runtimeSteerDelegationRejPattern) {
		return true
	}
	if rest, ok := strings.CutPrefix(text, runtimeSteerChildEvidencePrefix); ok {
		if len(rest) >= 64+len(runtimeSteerChildEvidenceMarker) &&
			isHex64(rest[:64]) &&
			strings.HasPrefix(rest[64:], runtimeSteerChildEvidenceMarker) {
			return true
		}
	}
	return false
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

type canonicalContent struct {
	Type          string `json:"type"`
	Text          string `json:"text,omitempty"`
	ImagePath     string `json:"image_path,omitempty"`
	ImageMIME     string `json:"image_mime,omitempty"`
	ImageSHA256   string `json:"image_sha256,omitempty"`
	LegacySummary bool   `json:"legacy_summary,omitempty"`
}

type canonicalToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type canonicalToolResult struct {
	ToolCallID string             `json:"tool_call_id"`
	ToolName   string             `json:"tool_name,omitempty"`
	IsError    bool               `json:"is_error,omitempty"`
	Content    []canonicalContent `json:"content,omitempty"`
}

type canonicalMessage struct {
	SchemaVersion    int                  `json:"schema_version,omitempty"`
	ID               string               `json:"id,omitempty"`
	Role             ai.Role              `json:"role"`
	Origin           *OriginEnvelope      `json:"origin,omitempty"`
	LegacySummary    bool                 `json:"legacy_summary,omitempty"`
	Content          []canonicalContent   `json:"content,omitempty"`
	ToolCalls        []canonicalToolCall  `json:"tool_calls,omitempty"`
	ToolResult       *canonicalToolResult `json:"tool_result,omitempty"`
	StructuredOutput json.RawMessage      `json:"structured_output,omitempty"`
}

// CanonicalMessageDigest returns a deterministic SHA-256 hex digest over the
// message's role, normalized content blocks (excluding private thinking blocks
// and normalizing image references/hydrated images), tool calls/results,
// structured output, and Opera origin metadata.
func CanonicalMessageDigest(msg ai.Message) string {
	cm := canonicalMessage{
		SchemaVersion:    msg.SchemaVersion,
		ID:               msg.ID,
		Role:             msg.Role,
		LegacySummary:    isLegacySummaryMessage(msg),
		Content:          normalizeContentBlocks(msg.Content),
		StructuredOutput: canonicalJSON(msg.StructuredOutput),
	}
	if env, ok := ParseOriginEnvelope(msg); ok {
		cm.Origin = &env
	}
	if len(msg.ToolCalls) > 0 {
		cm.ToolCalls = make([]canonicalToolCall, len(msg.ToolCalls))
		for i, call := range msg.ToolCalls {
			cm.ToolCalls[i] = canonicalToolCall{
				ID:        call.ID,
				Name:      call.Name,
				Arguments: canonicalJSON(call.Arguments),
			}
		}
	}
	if msg.ToolResult != nil {
		cm.ToolResult = &canonicalToolResult{
			ToolCallID: msg.ToolResult.ToolCallID,
			ToolName:   msg.ToolResult.ToolName,
			IsError:    msg.ToolResult.IsError,
			Content:    normalizeContentBlocks(msg.ToolResult.Content),
		}
	}
	raw, _ := json.Marshal(cm)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func normalizeContentBlocks(blocks []ai.ContentBlock) []canonicalContent {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]canonicalContent, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case ai.ContentThinking:
			// Exclude private thinking/signatures from durable identity digests.
			continue
		case ai.ContentText:
			if path := contextdata.ImageReferencePath(block); path != "" {
				out = append(out, canonicalContent{
					Type:      "image_ref",
					ImagePath: path,
				})
				continue
			}
			var marker struct {
				Summary bool `json:"opera_session_summary"`
			}
			isSummary := len(block.Details) > 0 && json.Unmarshal(block.Details, &marker) == nil && marker.Summary
			out = append(out, canonicalContent{
				Type:          string(block.Type),
				Text:          block.Text,
				LegacySummary: isSummary,
			})
		case ai.ContentImage:
			if path := imagePathFromDetails(block.Details); path != "" {
				out = append(out, canonicalContent{
					Type:      "image_ref",
					ImagePath: path,
				})
				continue
			}
			sum := sha256.Sum256(block.ImageData)
			out = append(out, canonicalContent{
				Type:        string(block.Type),
				ImageMIME:   block.ImageMIMEType,
				ImageSHA256: fmt.Sprintf("%x", sum),
			})
		default:
			out = append(out, canonicalContent{
				Type: string(block.Type),
				Text: block.Text,
			})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func imagePathFromDetails(details json.RawMessage) string {
	if len(details) == 0 {
		return ""
	}
	var ref struct {
		Path string `json:"opera_image_path"`
	}
	if err := json.Unmarshal(details, &ref); err != nil {
		return ""
	}
	return ref.Path
}

func canonicalJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return trimmed
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return trimmed
	}
	return normalized
}
