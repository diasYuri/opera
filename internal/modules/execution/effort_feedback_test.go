package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/tools"
)

func TestRepeatedReadFeedbackDistinguishesProgress(t *testing.T) {
	tools := []ai.Tool{{Name: "read_file"}}
	read := func(id, args, output string) ai.Message {
		return toolResultWithIdentity("read_file", id, []byte(args), false, output, nil)
	}
	repeated := []ai.Message{read("1", `{"path":"a"}`, "same"), read("2", `{"path":"a"}`, "same"), read("3", `{"path":"a"}`, "same")}
	if got := repeatedReadFeedback(repeated, tools); !strings.Contains(got, "Reassess") {
		t.Fatalf("missing feedback: %q", got)
	}
	progressing := []ai.Message{repeated[0], repeated[1], read("3", `{"path":"a"}`, "new evidence")}
	if got := repeatedReadFeedback(progressing, tools); got != "" {
		t.Fatalf("progress received feedback: %q", got)
	}
	different := []ai.Message{repeated[0], repeated[1], read("3", `{"path":"b"}`, "same")}
	if got := repeatedReadFeedback(different, tools); got != "" {
		t.Fatalf("different read received feedback: %q", got)
	}
	if got := repeatedReadFeedback(repeated, nil); got != "" {
		t.Fatalf("unadvertised tool received feedback: %q", got)
	}
	emptyRaw := func(id string) ai.Message {
		return toolResultWithIdentity("read_file", id, []byte{}, false, "same", []byte{})
	}
	if got := repeatedReadFeedback([]ai.Message{emptyRaw("1"), emptyRaw("2"), emptyRaw("3")}, tools); !strings.Contains(got, "Reassess") {
		t.Fatalf("empty raw JSON arguments silenced repeated-read feedback: %q", got)
	}
}

func TestRepeatedReadFeedbackStartsFreshAfterUserMessage(t *testing.T) {
	read := func(id string) ai.Message {
		return toolResultWithIdentity("read_file", id, []byte(`{"path":"a"}`), false, "same", nil)
	}
	messages := []ai.Message{read("1"), read("2"), {Role: ai.RoleUser}, read("3")}
	if got := feedbackForRepeatedReadTest(messages); got != "" {
		t.Fatalf("previous request affected feedback: %q", got)
	}
	messages = append(messages, read("4"), read("5"))
	if got := feedbackForRepeatedReadTest(messages); got == "" {
		t.Fatal("repeated reads in current request did not trigger feedback")
	}
}

func feedbackForRepeatedReadTest(messages []ai.Message) string {
	return repeatedReadFeedback(messages, []ai.Tool{{Name: "read_file"}})
}

func TestRepeatedReadFeedbackReachesProviderWithoutWorkContract(t *testing.T) {
	for _, changing := range []bool{false, true} {
		t.Run(fmt.Sprint("changing=", changing), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			provider := agenttest.NewScriptProvider(t, agenttest.ToolTurn("read_file", `{}`), agenttest.ToolTurn("read_file", `{}`), agenttest.ToolTurn("read_file", `{}`), agenttest.ToolTurn("cancel", `{}`))
			registry := tools.NewRegistry()
			count := 0
			agenttest.MustRegister(t, registry, tools.ToolDescriptor{Name: "read_file", InputSchema: []byte(`{"type":"object"}`)}, tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
				count++
				output := "same"
				if changing {
					output = fmt.Sprint(count)
				}
				return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: output}}}, nil
			}))
			agenttest.MustRegister(t, registry, tools.ToolDescriptor{Name: "cancel", InputSchema: []byte(`{"type":"object"}`)}, tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
				cancel()
				return tools.ToolResponse{}, nil
			}))
			work := NewWork(newMemArchiveRecords(), 1, 1)
			runner := agenttest.NewTestAgent(t, provider, registry, work.AgentOption())
			_, err := runner.Run(ctx, "inspect the file")
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("run error = %v", err)
			}
			requests := provider.Requests()
			if len(requests) != 4 {
				t.Fatalf("requests = %d", len(requests))
			}
			got := strings.Contains(requests[3].Context.SystemPrompt, "Repeated reads returned the same evidence")
			if got == changing {
				t.Fatalf("feedback present = %v; changing = %v", got, changing)
			}
		})
	}
}
