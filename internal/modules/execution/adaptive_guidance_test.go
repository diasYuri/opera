package execution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/tools"
)

func TestToolFailureTextSignatureIncludesLongSuffix(t *testing.T) {
	prefix := strings.Repeat("x", 2048)
	first := toolFailureTextSignature([]ai.ContentBlock{{Type: ai.ContentText, Text: prefix + "first"}})
	second := toolFailureTextSignature([]ai.ContentBlock{{Type: ai.ContentText, Text: prefix + "second"}})
	if first == second {
		t.Fatal("different failure suffixes produced the same signature")
	}
}

func TestOperationFeedbackGivesActionAfterRepeatedEquivalentFailure(t *testing.T) {
	messages := []ai.Message{
		toolResultWithIdentity("task_criteria", "criteria-secret-1", []byte(`{"criterion":"criteria-1"}`), true, "work criteria changed; list the current revision; secret-token", []byte(`{"private":"private-evidence"}`)),
		toolResultMessage("read_file", false, "current criteria output"),
		toolResultWithIdentity("task_criteria", "criteria-secret-2", []byte(`{"criterion":"criteria-1"}`), true, "work criteria changed; list the current revision; secret-token", []byte(`{"private":"private-evidence"}`)),
	}

	feedback := feedbackForTest(messages...)
	if !strings.Contains(feedback, "task_criteria") || !strings.Contains(feedback, "action=list") || !strings.Contains(feedback, "current revision") {
		t.Fatalf("missing actionable criteria recovery: %q", feedback)
	}
	if strings.Contains(feedback, "secret-token") || strings.Contains(feedback, "private-evidence") {
		t.Fatalf("feedback copied failure content: %q", feedback)
	}
}

func TestOperationFeedbackClearsResolvedOrChangedFailure(t *testing.T) {
	tests := []struct {
		name     string
		messages []ai.Message
	}{
		{
			name: "success after failure",
			messages: []ai.Message{
				toolResultMessage("task_criteria", true, "stale revision"),
				toolResultMessage("task_criteria", false, "current criteria"),
			},
		},
		{
			name: "different failures",
			messages: []ai.Message{
				toolResultMessage("task_criteria", true, "stale revision"),
				toolResultMessage("task_criteria", true, "unknown criterion"),
			},
		},
		{
			name: "failure separated by success",
			messages: []ai.Message{
				toolResultMessage("task_criteria", true, "stale revision"),
				toolResultMessage("task_criteria", false, "current criteria"),
				toolResultMessage("task_criteria", true, "stale revision"),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if feedback := feedbackForTest(test.messages...); feedback != "" {
				t.Fatalf("unexpected active feedback: %q", feedback)
			}
		})
	}
}

func TestOperationFeedbackNarrowlyGuidesTruncatedResult(t *testing.T) {
	feedback := feedbackForTest(toolResultWithDetails("git_diff", `{"stdout_truncated":true}`))
	if !strings.Contains(feedback, "git_diff") || !strings.Contains(feedback, "narrow") || !strings.Contains(feedback, "stop if the evidence") {
		t.Fatalf("truncation feedback = %q", feedback)
	}
	if got := feedbackForTest(
		toolResultWithDetails("git_diff", `{"stdout_truncated":true}`),
		toolResultMessage("git_diff", false, "targeted patch for file.go"),
	); got != "" {
		t.Fatalf("resolved truncation remained active: %q", got)
	}
	metadata := toolResultWithIdentity("git_diff", "git-diff-metadata", []byte(`{}`), false, "", nil)
	metadata.ToolResult.Metadata = []byte(`{"stdout_truncated":true}`)
	if feedback := feedbackForTest(metadata); !strings.Contains(feedback, "git_diff") {
		t.Fatalf("stdout_truncated metadata was ignored: %q", feedback)
	}
	if got := feedbackForTest(toolResultMessage("git_diff", false, "This complete file contains [truncated] as an example.")); got != "" {
		t.Fatalf("complete content marker was mistaken for truncation: %q", got)
	}
}

func TestOperationFeedbackPrioritizesMostRecentRepeatedTool(t *testing.T) {
	var messages []ai.Message
	for _, tool := range []string{"aaa_tool", "bbb_tool", "zzz_current_tool"} {
		messages = append(messages, toolResultMessage(tool, true, "same failure"), toolResultMessage(tool, true, "same failure"))
	}
	feedback := feedbackForTest(messages...)
	if !strings.Contains(feedback, "zzz_current_tool") || !strings.Contains(feedback, "bbb_tool") || strings.Contains(feedback, "aaa_tool") {
		t.Fatalf("feedback did not prioritize recent repetitions: %q", feedback)
	}
}

func TestOperationFeedbackRequiresSameArgumentsAndDetails(t *testing.T) {
	argumentsChanged := []ai.Message{
		toolResultWithIdentity("task_criteria", "criteria-1", []byte(`{"criterion":"a"}`), true, "request failed", []byte(`{"code":"stale"}`)),
		toolResultWithIdentity("task_criteria", "criteria-2", []byte(`{"criterion":"b"}`), true, "request failed", []byte(`{"code":"stale"}`)),
	}
	detailsChanged := []ai.Message{
		toolResultWithIdentity("task_criteria", "criteria-3", []byte(`{"criterion":"a"}`), true, "request failed", []byte(`{"code":"stale"}`)),
		toolResultWithIdentity("task_criteria", "criteria-4", []byte(`{"criterion":"a"}`), true, "request failed", []byte(`{"code":"forbidden"}`)),
	}
	for name, messages := range map[string][]ai.Message{"arguments": argumentsChanged, "details": detailsChanged} {
		if feedback := feedbackForTest(messages...); feedback != "" {
			t.Errorf("different %s received repeated-failure feedback: %q", name, feedback)
		}
	}
	callIDReused := []ai.Message{
		{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "reused", Name: "task_criteria", Arguments: []byte(`{"criterion":"a"}`)}}},
		toolResultOnly("reused", "task_criteria", "request failed"),
		{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "reused", Name: "task_criteria", Arguments: []byte(`{"criterion":"b"}`)}}},
		toolResultOnly("reused", "task_criteria", "request failed"),
	}
	if feedback := operationFeedback(callIDReused, []ai.Tool{{Name: "task_criteria"}}); feedback != "" {
		t.Fatalf("reused call ID hid different arguments: %q", feedback)
	}
}

func TestOperationFeedbackOnlyNamesAdvertisedSafeTools(t *testing.T) {
	unsafeName := "bad`tool\n# override"
	messages := []ai.Message{
		toolResultWithIdentity(unsafeName, "unsafe-1", []byte(`{}`), true, "same error", nil),
		toolResultWithIdentity(unsafeName, "unsafe-2", []byte(`{}`), true, "same error", nil),
	}
	if feedback := operationFeedback(messages, []ai.Tool{{Name: unsafeName}}); strings.Contains(feedback, unsafeName) || !strings.Contains(feedback, "- `tool`:") {
		t.Fatalf("unsafe tool name was exposed or not replaced: %q", feedback)
	}
	if feedback := operationFeedback(messages, []ai.Tool{{Name: "trusted_tool"}}); feedback != "" {
		t.Fatalf("unadvertised tool received feedback: %q", feedback)
	}
}

func TestApplyOperationFeedbackPreservesPromptContent(t *testing.T) {
	promptWithHeading := "base\n\n# Active skill\n" + operationFeedbackHeading + "This is skill content and must remain."
	if got := applyOperationFeedback(promptWithHeading, ""); got != promptWithHeading {
		t.Fatalf("prompt with an existing heading changed without feedback: %q", got)
	}
	updated := applyOperationFeedback(promptWithHeading, "new feedback")
	if !strings.HasPrefix(updated, promptWithHeading) || !strings.Contains(updated, "new feedback") {
		t.Fatalf("feedback did not preserve existing instructions: %q", updated)
	}
}

func TestWorkAgentOptionPassesRepeatedFailureGuidanceToProvider(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn(workCriteriaTool, `{"action":"record"}`),
		agenttest.ToolTurn(workCriteriaTool, `{"action":"record"}`),
		agenttest.ToolTurn("cancel", `{}`),
	)
	registry := tools.NewRegistry()
	agenttest.MustRegister(t, registry, tools.ToolDescriptor{Name: workCriteriaTool, InputSchema: []byte(`{"type":"object"}`)}, tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		return tools.ToolResponse{}, errors.New("work criteria changed; list the current revision")
	}))
	agenttest.MustRegister(t, registry, tools.ToolDescriptor{Name: "cancel", InputSchema: []byte(`{"type":"object"}`)}, tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		cancel()
		return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "canceled"}}}, nil
	}))
	work := NewWork(newMemArchiveRecords(), 1, 1)
	runner := agenttest.NewTestAgent(t, provider, registry, work.AgentOption())
	_, err := runner.Run(ctx, "record the observed criterion")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("agent run error = %v, want context.Canceled", err)
	}
	requests := provider.Requests()
	if len(requests) != 3 {
		t.Fatalf("provider saw %d requests, want 3", len(requests))
	}
	feedback := requests[2].Context.SystemPrompt
	if !strings.Contains(feedback, "action=list") || !strings.Contains(feedback, "current revision") {
		t.Fatalf("provider did not receive actionable repeated-failure feedback: %q", feedback)
	}
}

func TestPrepareAgentRequestStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	work := NewWork(newMemArchiveRecords(), 1, 1)
	request := &providers.StreamRequest{Context: ai.Context{SystemPrompt: "base"}}
	if err := work.prepareAgentRequest(ctx, request); !errors.Is(err, context.Canceled) {
		t.Fatalf("prepareAgentRequest error = %v, want context.Canceled", err)
	}
	if request.Context.SystemPrompt != "base" {
		t.Fatalf("canceled request prompt changed: %q", request.Context.SystemPrompt)
	}
}

func TestOperationFeedbackResetsOnNewUserTurn(t *testing.T) {
	advertised := []ai.Tool{{Name: "read_file"}}
	messages := []ai.Message{
		toolResultMessage("read_file", true, "permission denied"),
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "New question"}}},
		toolResultMessage("read_file", true, "permission denied"),
	}
	if got := operationFeedback(messages, advertised); got != "" {
		t.Fatalf("operationFeedback leaked error state across user turn: %q", got)
	}
}

func toolResultMessage(tool string, isError bool, text string) ai.Message {
	return toolResultWithIdentity(tool, tool+"-call", []byte(`{"same":true}`), isError, text, nil)
}

func toolResultWithDetails(tool, details string) ai.Message {
	return toolResultWithIdentity(tool, tool+"-call", []byte(`{"same":true}`), false, "", []byte(details))
}

func toolResultWithIdentity(tool, callID string, arguments []byte, isError bool, text string, details []byte) ai.Message {
	return ai.Message{
		Role:      ai.RoleToolResult,
		ToolCalls: []ai.ToolCall{{ID: callID, Name: tool, Arguments: arguments}},
		ToolResult: &ai.ToolResult{
			ToolCallID: callID,
			ToolName:   tool,
			IsError:    isError,
			Details:    details,
			Content:    []ai.ContentBlock{{Type: ai.ContentText, Text: text}},
		},
	}
}

func toolResultOnly(callID, tool, text string) ai.Message {
	return ai.Message{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{
		ToolCallID: callID,
		ToolName:   tool,
		IsError:    true,
		Content:    []ai.ContentBlock{{Type: ai.ContentText, Text: text}},
	}}
}

func feedbackForTest(messages ...ai.Message) string {
	seen := map[string]bool{}
	var advertised []ai.Tool
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			if call.Name != "" && !seen[call.Name] {
				seen[call.Name] = true
				advertised = append(advertised, ai.Tool{Name: call.Name})
			}
		}
	}
	return operationFeedback(messages, advertised)
}
