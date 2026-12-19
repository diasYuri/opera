package summarizer

import (
	"errors"
	"fmt"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
)

// MessageIdentity provides a stable deterministic identity for a message in a
// transcript even when Message.ID is empty.
type MessageIdentity struct {
	Ordinal   int           `json:"ordinal"`
	MessageID string        `json:"message_id,omitempty"`
	Digest    string        `json:"digest"`
	Origin    MessageOrigin `json:"origin"`
}

// HistoryGroup is the minimum indivisible unit for tail selection and archiving.
// It represents either a single message or an assistant tool-call message
// together with all correlated tool results (including parallel and interleaved
// tool results).
type HistoryGroup struct {
	Start      int               // 0-based inclusive index in input slice
	End        int               // 0-based exclusive index
	Identities []MessageIdentity // len == End-Start
	Digest     string            // SHA-256 of group message digests
	Tokens     int64             // measured by active Counter
	Settled    bool              // false if any ToolCall has no correlated ToolResult
	HasImages  bool
	Eligible   bool // false for OriginLegacySummary, OriginContextMode, OriginHookResource, OriginBoardNotice
}

// ErrOrphanToolResult is returned when a tool result message has no matching
// open assistant tool call in the preceding history.
var ErrOrphanToolResult = errors.New("summarizer: orphan tool result without matching tool call")

// GroupMessages partitions messages into atomic HistoryGroups.
// It rejects any orphan tool result with ErrOrphanToolResult and marks any
// assistant tool-call group with unresolved calls as Settled = false.
func GroupMessages(messages []ai.Message, classCtx ClassificationContext, counter Counter) ([]HistoryGroup, error) {
	if len(messages) == 0 {
		return nil, nil
	}
	if counter == nil {
		counter = NewLocalCounter("", DefaultBudgetPolicy())
	}

	identities := make([]MessageIdentity, len(messages))
	tokens := make([]int64, len(messages))
	hasImages := make([]bool, len(messages))
	for i, msg := range messages {
		origin := ClassifyMessage(i, msg, classCtx)
		identities[i] = MessageIdentity{
			Ordinal:   i,
			MessageID: msg.ID,
			Digest:    CanonicalMessageDigest(msg),
			Origin:    origin,
		}
		tokens[i] = counter.CountMessage(msg)
		hasImages[i] = messageHasImages(msg)
	}

	groups := make([]HistoryGroup, 0, len(messages))
	openCalls := make(map[string]struct{})
	emptyOpenCalls := 0
	groupStart := -1

	flushGroup := func(start, end int, settled bool) {
		ids := make([]MessageIdentity, end-start)
		copy(ids, identities[start:end])
		var totalTokens int64
		groupImages := false
		eligible := true
		for j := start; j < end; j++ {
			totalTokens += tokens[j]
			if hasImages[j] {
				groupImages = true
			}
			if !IsEligibleOrigin(identities[j].Origin) {
				eligible = false
			}
		}
		groups = append(groups, HistoryGroup{
			Start:      start,
			End:        end,
			Identities: ids,
			Digest:     DigestIdentities(ids),
			Tokens:     totalTokens,
			Settled:    settled,
			HasImages:  groupImages,
			Eligible:   eligible,
		})
	}

	hasFutureMatchingResult := func(from int) bool {
		if len(openCalls) == 0 {
			return false
		}
		for j := from; j < len(messages); j++ {
			if r := messages[j].ToolResult; r != nil {
				if _, ok := openCalls[r.ToolCallID]; ok {
					return true
				}
			}
		}
		return false
	}

	for i, msg := range messages {
		isToolResultMsg := msg.Role == ai.RoleToolResult || msg.ToolResult != nil
		if isToolResultMsg {
			if msg.ToolResult == nil || msg.ToolResult.ToolCallID == "" {
				return nil, fmt.Errorf("%w: message %d missing tool_call_id", ErrOrphanToolResult, i)
			}
			callID := msg.ToolResult.ToolCallID
			if _, ok := openCalls[callID]; !ok {
				return nil, fmt.Errorf("%w: message %d tool_call_id %q", ErrOrphanToolResult, i, callID)
			}
			delete(openCalls, callID)
			if len(openCalls) == 0 && emptyOpenCalls == 0 {
				flushGroup(groupStart, i+1, true)
				groupStart = -1
			}
			continue
		}

		// If we are inside an open tool-call group, decide whether this message
		// is interleaved before a remaining tool result or whether the open group
		// has no remaining results in this transcript (unsettled).
		if groupStart >= 0 {
			if !hasFutureMatchingResult(i + 1) {
				flushGroup(groupStart, i, false)
				groupStart = -1
				clear(openCalls)
				emptyOpenCalls = 0
			} else {
				// Message is genuinely interleaved inside the open tool-call group.
				// If it also opens additional tool calls, track them in the same group.
				if msg.Role == ai.RoleAssistant && len(msg.ToolCalls) > 0 {
					for _, call := range msg.ToolCalls {
						if call.ID == "" {
							emptyOpenCalls++
						} else {
							openCalls[call.ID] = struct{}{}
						}
					}
				}
				continue
			}
		}

		// Starting a new group at index i.
		if msg.Role == ai.RoleAssistant && len(msg.ToolCalls) > 0 {
			groupStart = i
			for _, call := range msg.ToolCalls {
				if call.ID == "" {
					emptyOpenCalls++
				} else {
					openCalls[call.ID] = struct{}{}
				}
			}
			continue
		}

		// Single complete message group.
		flushGroup(i, i+1, true)
	}

	if groupStart >= 0 {
		settled := len(openCalls) == 0 && emptyOpenCalls == 0
		flushGroup(groupStart, len(messages), settled)
	}

	return groups, nil
}

func messageHasImages(msg ai.Message) bool {
	if blocksHaveImages(msg.Content) {
		return true
	}
	if msg.ToolResult != nil && blocksHaveImages(msg.ToolResult.Content) {
		return true
	}
	return false
}

func blocksHaveImages(blocks []ai.ContentBlock) bool {
	for _, block := range blocks {
		if block.Type == ai.ContentImage {
			return true
		}
		if block.Type == ai.ContentText && contextdata.ImageReferencePath(block) != "" {
			return true
		}
	}
	return false
}
