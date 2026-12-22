package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"unicode"

	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

const operationFeedbackHeading = "\n\n## Current operation feedback\n"

const maxOperationFeedbackMessages = 128

type toolFeedbackState struct {
	kind      string
	signature [32]byte
	count     int
}

type activeToolFeedback struct {
	name     string
	action   string
	position int
}

func operationFeedback(messages []ai.Message, advertised []ai.Tool) string {
	if len(messages) > maxOperationFeedbackMessages {
		messages = messages[len(messages)-maxOperationFeedbackMessages:]
	}
	allowedTools := make(map[string]struct{}, len(advertised))
	for _, tool := range advertised {
		allowedTools[tool.Name] = struct{}{}
	}
	states := map[string]toolFeedbackState{}
	active := map[string]activeToolFeedback{}
	toolCalls := make(map[string]ai.ToolCall)
	for position, message := range messages {
		if isUserTurnBoundary(message) {
			clear(states)
			clear(active)
			clear(toolCalls)
			continue
		}
		for _, call := range message.ToolCalls {
			if call.ID != "" && call.Name != "" {
				toolCalls[call.ID] = call
			}
		}
		if message.ToolResult == nil {
			continue
		}
		result := message.ToolResult
		call, hasCall := toolCalls[result.ToolCallID]
		tool := strings.TrimSpace(call.Name)
		if tool == "" {
			tool = strings.TrimSpace(result.ToolName)
		}
		if tool == "" || !isAdvertisedFeedbackTool(allowedTools, tool) {
			continue
		}
		if result.IsError {
			if !hasCall {
				delete(states, tool)
				delete(active, tool)
				continue
			}
			delete(active, tool)
			signature := toolFailureSignature(tool, call, result)
			previous := states[tool]
			if previous.kind == "failure" && previous.signature == signature {
				previous.count++
			} else {
				previous = toolFeedbackState{kind: "failure", signature: signature, count: 1}
			}
			states[tool] = previous
			if previous.count >= 2 {
				active[tool] = newActiveToolFeedback(tool, repeatedFailureAction(tool), position)
			}
			continue
		}
		if containsTruncationMarker(result) {
			states[tool] = toolFeedbackState{kind: "truncated", count: 1}
			active[tool] = newActiveToolFeedback(tool, truncatedResultAction(tool), position)
			continue
		}
		delete(states, tool)
		delete(active, tool)
	}

	type feedbackItem struct {
		tool  string
		value activeToolFeedback
	}
	items := make([]feedbackItem, 0, len(active))
	for tool, value := range active {
		items = append(items, feedbackItem{tool: tool, value: value})
	}
	slices.SortFunc(items, func(a, b feedbackItem) int {
		if a.value.position != b.value.position {
			return b.value.position - a.value.position
		}
		return strings.Compare(a.tool, b.tool)
	})
	if len(items) > 2 {
		items = items[:2]
	}
	var guidance strings.Builder
	for _, item := range items {
		if guidance.Len() > 0 {
			guidance.WriteByte('\n')
		}
		guidance.WriteString("- `")
		guidance.WriteString(item.value.name)
		guidance.WriteString("`: ")
		guidance.WriteString(item.value.action)
	}
	return guidance.String()
}

func toolFailureSignature(tool string, call ai.ToolCall, result *ai.ToolResult) [32]byte {
	argumentsSignature := sha256.Sum256(call.Arguments)
	detailsSignature := sha256.Sum256(result.Details)
	metadataSignature := sha256.Sum256(result.Metadata)
	failureTextSignature := toolFailureTextSignature(result.Content)
	hash := sha256.New()
	_, _ = hash.Write([]byte(tool))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write(argumentsSignature[:])
	_, _ = hash.Write(failureTextSignature[:])
	_, _ = hash.Write(detailsSignature[:])
	_, _ = hash.Write(metadataSignature[:])
	var signature [32]byte
	copy(signature[:], hash.Sum(nil))
	return signature
}

func toolFailureTextSignature(content []ai.ContentBlock) [32]byte {
	hash := sha256.New()
	for _, block := range content {
		if block.Type != ai.ContentText {
			continue
		}
		_, _ = hash.Write([]byte(block.Text))
		_, _ = hash.Write([]byte{0})
	}
	var signature [32]byte
	copy(signature[:], hash.Sum(nil))
	return signature
}

func isAdvertisedFeedbackTool(allowed map[string]struct{}, name string) bool {
	_, ok := allowed[name]
	return ok
}

func newActiveToolFeedback(tool, action string, position int) activeToolFeedback {
	return activeToolFeedback{name: safeFeedbackToolName(tool), action: action, position: position}
}

func safeFeedbackToolName(name string) string {
	if len(name) == 0 || len(name) > 64 {
		return "tool"
	}
	for _, character := range []byte(name) {
		if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune("_.:-", rune(character)) {
			continue
		}
		return "tool"
	}
	return name
}

func containsTruncationMarker(result *ai.ToolResult) bool {
	if result == nil {
		return false
	}
	var metadata struct {
		Truncated       bool `json:"truncated"`
		StdoutTruncated bool `json:"stdout_truncated"`
	}
	if json.Unmarshal(result.Metadata, &metadata) == nil && (metadata.Truncated || metadata.StdoutTruncated) {
		return true
	}
	var details struct {
		Truncated       bool `json:"truncated"`
		StdoutTruncated bool `json:"stdout_truncated"`
	}
	if json.Unmarshal(result.Details, &details) == nil && (details.Truncated || details.StdoutTruncated) {
		return true
	}
	return false
}

func repeatedFailureAction(tool string) string {
	switch tool {
	case workCriteriaTool:
		return "do not replay the rejected arguments; call `task_criteria` with `action=list`, then use its current revision, criterion IDs, and freshly observed operation IDs in one corrected call"
	case "task_complete", "task_refine":
		return "do not replay the rejected arguments; refresh the current task and criteria state, correct the reported field or revision, and try once with current evidence"
	default:
		return "do not replay the same request unchanged; use the latest error to correct its arguments or choose a narrower alternative, and report the exact blocker if neither is safe"
	}
}

func truncatedResultAction(tool string) string {
	switch tool {
	case "git_diff", "git_show", "read_file":
		return "the result is truncated; narrow the next read to relevant paths or line ranges, or stop if the evidence already answers the request"
	case "search_text", "search_ast", "bash":
		return "the result is truncated; narrow the path, query, or command output instead of requesting the same broad result again"
	default:
		return "the result is truncated; request only the missing slice and stop once the available evidence is sufficient"
	}
}

func applyOperationFeedback(systemPrompt, feedback string) string {
	feedback = strings.TrimSpace(feedback)
	if feedback == "" {
		return systemPrompt
	}
	trimmed := strings.TrimRight(systemPrompt, "\n")
	if trimmed == "" {
		return strings.TrimPrefix(operationFeedbackHeading, "\n\n") + feedback
	}
	return trimmed + operationFeedbackHeading + feedback
}

func isUserTurnBoundary(message ai.Message) bool {
	if message.Role != ai.RoleUser || message.ToolResult != nil {
		return false
	}
	var env summarizer.OriginEnvelope
	if len(message.Details) > 0 && json.Unmarshal(message.Details, &env) == nil && env.Origin == summarizer.OriginRuntimeSteer {
		return false
	}
	return true
}

func (w *Work) prepareAgentRequest(ctx context.Context, request *providers.StreamRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.acquire(ctx, request.Options.RunID); err != nil {
		return err
	}
	if err := w.checkWorkToolProgress(ctx, request.Options.RunID); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	feedback := operationFeedback(request.Context.Messages, request.Context.Tools)
	if repetition := repeatedReadFeedback(request.Context.Messages, request.Context.Tools); repetition != "" {
		if feedback != "" {
			feedback += "\n"
		}
		feedback += repetition
	}
	request.Context.SystemPrompt = applyOperationFeedback(request.Context.SystemPrompt, feedback)
	return nil
}

func clearlyBoundedTask(task string) bool {
	task = strings.TrimSpace(task)
	if task == "" || len([]rune(task)) > 220 || strings.ContainsAny(task, ",;\r\n") {
		return false
	}
	words := strings.Fields(task)
	if len(words) > 32 {
		return false
	}
	tokens := make([]string, 0, len(words))
	for _, word := range words {
		cleaned := strings.TrimFunc(strings.ToLower(word), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if cleaned != "" {
			tokens = append(tokens, cleaned)
		}
	}
	for i, token := range tokens {
		if slices.Contains([]string{
			"and", "then", "also", "plus", "e", "depois", "também", "tambem",
			"multiple", "several", "every", "all", "across", "throughout",
			"entire", "whole", "todos", "todas", "cada", "inteiro", "abrangente",
			"compare", "review", "audit", "investigate", "analyze", "analyse",
		}, token) {
			return false
		}
		if i+1 < len(tokens) {
			bigram := token + " " + tokens[i+1]
			if bigram == "all of" || bigram == "além disso" || bigram == "alem disso" {
				return false
			}
		}
	}
	sentenceEndings := 0
	for _, word := range words {
		word = strings.TrimRight(word, "\"')]")
		if strings.HasSuffix(word, ".") || strings.HasSuffix(word, "?") || strings.HasSuffix(word, "!") {
			sentenceEndings++
		}
	}
	return sentenceEndings <= 1
}

func simpleTaskGuidance(task string) string {
	if !clearlyBoundedTask(task) {
		return ""
	}
	return "For this bounded request, scale exploration, retained context, edits, and verification to what the request needs. Inspect the directly relevant code and contract, keep only context needed to support the result, and stop when the answer or change is backed by sufficient evidence. Expand only when ambiguity, dependencies, or a failing check requires it. For truncated output, narrow the next read instead of repeating the same broad call."
}
