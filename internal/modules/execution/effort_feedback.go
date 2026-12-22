package execution

import (
	"github.com/diasYuri/y/pkg/ai"
)

func repeatedReadFeedback(messages []ai.Message, advertised []ai.Tool) string {
	if len(messages) > maxOperationFeedbackMessages {
		messages = messages[len(messages)-maxOperationFeedbackMessages:]
	}
	allowed := make(map[string]struct{}, len(advertised))
	for _, tool := range advertised {
		allowed[tool.Name] = struct{}{}
	}
	calls := make(map[string]ai.ToolCall)
	var previous [32]byte
	count := 0
	for _, message := range messages {
		if isUserTurnBoundary(message) {
			count = 0
			clear(calls)
			continue
		}
		for _, call := range message.ToolCalls {
			if call.ID != "" && call.Name != "" {
				calls[call.ID] = call
			}
		}
		if message.ToolResult == nil {
			continue
		}
		result := message.ToolResult
		call, ok := calls[result.ToolCallID]
		if !ok || result.IsError || !isAdvertisedFeedbackTool(allowed, call.Name) || !isRepeatedReadTool(call.Name) {
			count = 0
			continue
		}
		signature := toolFailureSignature(call.Name, call, result)
		if count > 0 && signature == previous {
			count++
		} else {
			count = 1
			previous = signature
		}
	}
	if count < 3 {
		return ""
	}
	return "- Repeated reads returned the same evidence. Reassess whether the request is already answered, whether a different targeted step is needed, or whether a blocker should be reported. Continue when further work can make progress."
}

func isRepeatedReadTool(name string) bool {
	switch name {
	case "read_file", "search_text", "search_ast", "git_status", "git_diff", "git_show":
		return true
	default:
		return false
	}
}
