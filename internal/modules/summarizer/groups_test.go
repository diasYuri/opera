package summarizer

import (
	"errors"
	"testing"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
)

func TestGroupMessagesParallelAndInterleavedToolCalls(t *testing.T) {
	messages := []ai.Message{
		SummaryMessage("## L1 — Current objective\nPrior"),
		{ID: "u1", Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Investigate lock"}, contextdata.ImageReference("img.png")}},
		{
			Role: ai.RoleAssistant,
			ToolCalls: []ai.ToolCall{
				{ID: "call_a", Name: "read_file", Arguments: []byte(`{"path":"a.go"}`)},
				{ID: "call_b", Name: "read_file", Arguments: []byte(`{"path":"b.go"}`)},
			},
		},
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "call_b", ToolName: "read_file", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "b"}}}},
		{ID: "steer1", Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Check busy_timeout too"}}},
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "call_a", ToolName: "read_file", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "a"}}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Found it"}}},
		TagMessageDetails(ai.Message{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "board update"}}}, OriginEnvelope{Origin: OriginBoardNotice}),
	}

	classCtx := ClassificationContext{KnownControlIDs: map[string]bool{"steer1": true}}
	counter := NewLocalCounter("claude-sonnet-4-5", DefaultBudgetPolicy())
	groups, err := GroupMessages(messages, classCtx, counter)
	if err != nil {
		t.Fatalf("GroupMessages() unexpected error: %v", err)
	}

	if len(groups) != 5 {
		t.Fatalf("got %d groups, want 5: %+v", len(groups), groups)
	}

	// Group 0: legacy summary (ineligible)
	if groups[0].Start != 0 || groups[0].End != 1 || groups[0].Eligible || !groups[0].Settled {
		t.Fatalf("unexpected group 0: %+v", groups[0])
	}
	// Group 1: user prompt with image ref
	if groups[1].Start != 1 || groups[1].End != 2 || !groups[1].Eligible || !groups[1].HasImages || !groups[1].Settled {
		t.Fatalf("unexpected group 1: %+v", groups[1])
	}
	// Group 2: parallel tool calls + interleaved steer + both tool results (atomic [2, 6))
	if groups[2].Start != 2 || groups[2].End != 6 || !groups[2].Settled || !groups[2].Eligible || len(groups[2].Identities) != 4 {
		t.Fatalf("unexpected atomic tool group 2: %+v", groups[2])
	}
	if groups[2].Identities[2].Origin != OriginHumanControl {
		t.Fatalf("expected interleaved steer to be OriginHumanControl, got %q", groups[2].Identities[2].Origin)
	}
	if groups[2].Digest != DigestMessages(messages[2:6]) {
		t.Fatalf("group digest mismatch: got %s, want %s", groups[2].Digest, DigestMessages(messages[2:6]))
	}
	// Group 3: final assistant text
	if groups[3].Start != 6 || groups[3].End != 7 || !groups[3].Eligible || !groups[3].Settled {
		t.Fatalf("unexpected group 3: %+v", groups[3])
	}
	// Group 4: board notice (ineligible)
	if groups[4].Start != 7 || groups[4].End != 8 || groups[4].Eligible || !groups[4].Settled {
		t.Fatalf("unexpected group 4: %+v", groups[4])
	}
}

func TestGroupMessagesRejectsOrphanToolResults(t *testing.T) {
	tests := []struct {
		name     string
		messages []ai.Message
	}{
		{
			name: "orphan tool result at start",
			messages: []ai.Message{
				{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "missing_call", ToolName: "read"}},
			},
		},
		{
			name: "mismatched tool call ID",
			messages: []ai.Message{
				{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "call_1", Name: "read"}}},
				{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "call_other", ToolName: "read"}},
			},
		},
		{
			name: "duplicate tool result for already closed call",
			messages: []ai.Message{
				{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "call_1", Name: "read"}}},
				{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "call_1", ToolName: "read"}},
				{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "call_1", ToolName: "read"}},
			},
		},
		{
			name: "tool result with missing ToolResult struct",
			messages: []ai.Message{
				{Role: ai.RoleToolResult},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := GroupMessages(tc.messages, ClassificationContext{}, nil)
			if !errors.Is(err, ErrOrphanToolResult) {
				t.Fatalf("expected ErrOrphanToolResult, got %v", err)
			}
		})
	}
}

func TestGroupMessagesMarksPendingToolCallUnsettledWithoutAbsorbingTransientNotice(t *testing.T) {
	messages := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Run build"}}},
		{
			Role: ai.RoleAssistant,
			ToolCalls: []ai.ToolCall{
				{ID: "call_1", Name: "shell"},
				{ID: "call_2", Name: "read_file"},
			},
		},
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "call_1", ToolName: "shell", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "ok"}}}},
		TagMessageDetails(ai.Message{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "board notice"}}}, OriginEnvelope{Origin: OriginBoardNotice}),
	}

	groups, err := GroupMessages(messages, ClassificationContext{}, nil)
	if err != nil {
		t.Fatalf("GroupMessages() unexpected error: %v", err)
	}
	if len(groups) != 3 {
		t.Fatalf("expected 3 groups, got %d: %+v", len(groups), groups)
	}
	if !groups[0].Settled || !groups[0].Eligible {
		t.Fatalf("expected group 0 settled & eligible: %+v", groups[0])
	}
	if groups[1].Start != 1 || groups[1].End != 3 || groups[1].Settled || !groups[1].Eligible {
		t.Fatalf("expected group 1 [1,3) unsettled & eligible: %+v", groups[1])
	}
	if groups[2].Start != 3 || groups[2].End != 4 || !groups[2].Settled || groups[2].Eligible {
		t.Fatalf("expected group 2 [3,4) settled & ineligible board notice: %+v", groups[2])
	}
}
