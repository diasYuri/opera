package execution

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/tools"
)

func TestPrepareAllowsPreCloseToolGeneration(t *testing.T) {
	store := &supervisorExecutionStore{
		metadata: Metadata{
			ToolGeneration: "pre-close",
			Workspace:      "/workspace",
			Provider:       "provider",
			Model:          "model",
			HarnessVersion: HarnessVersion,
		},
		loadErr: agent.ErrStateNotFound,
	}
	service := &Service{
		Store:                    store,
		Workspace:                "/workspace",
		Provider:                 "provider",
		Model:                    "model",
		ToolGenerationSource:     func() string { return "current" },
		PreCloseGenerationSource: func() string { return "pre-close" },
	}
	_, _, ok, err := service.prepare(context.Background(), "run", Request{ID: "run"})
	if err != nil || !ok {
		t.Fatalf("prepare pre-close generation: ok=%t err=%v", ok, err)
	}
}

func TestPrepareClassifiesInitialPersistenceFailures(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(error) (ExecutionStore, Records)
	}{
		{
			name: "metadata",
			prepare: func(injected error) (ExecutionStore, Records) {
				return initialMetadataFailureStore{err: injected}, nil
			},
		},
		{
			name: "created session index",
			prepare: func(injected error) (ExecutionStore, Records) {
				return initialMetadataFailureStore{}, initialSessionIndexFailureRecords{err: injected}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			injected := errors.New("injected initial persistence failure")
			executionStore, recordsStore := test.prepare(injected)
			service := &Service{Store: executionStore, Records: recordsStore}

			_, _, _, err := service.prepare(ctx, "initial-run", Request{})
			if !errors.Is(err, ErrExecutionInfrastructure) || !errors.Is(err, injected) {
				t.Fatalf("prepare error = %v, want wrapped infrastructure failure preserving the injected cause", err)
			}
		})
	}
}

func TestRepairTranscriptRestoresPersistedEffectResultWithoutReplay(t *testing.T) {
	call := ai.ToolCall{ID: "write-call", Name: "write_file", Arguments: json.RawMessage(`{"path":"result.txt"}`)}
	state := agent.Snapshot{RunID: "run", Agent: agent.AgentSnapshot{
		Transcript: []ai.Message{{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{call}}},
	}}
	operations := []agent.OperationRecord{{
		RunID: "run", ToolCallID: call.ID, ToolName: call.Name, State: agent.OperationCompleted,
		Response: &tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "write persisted"}}},
	}}
	repairTranscript(&state, operations)
	if len(state.Agent.Transcript) != 2 {
		t.Fatalf("repaired transcript has %d messages, want the persisted tool result", len(state.Agent.Transcript))
	}
	result := state.Agent.Transcript[1].ToolResult
	if result == nil || result.ToolCallID != call.ID || result.ToolName != call.Name || result.IsError || len(result.Content) != 1 || result.Content[0].Text != "write persisted" {
		t.Fatalf("persisted effect result was not restored: %+v", result)
	}
	repairTranscript(&state, operations)
	if len(state.Agent.Transcript) != 2 {
		t.Fatalf("repair duplicated a persisted result: messages=%d", len(state.Agent.Transcript))
	}
}

func TestChildSkillActivationDoesNotFallBackToDependencyPrompt(t *testing.T) {
	request := Request{ParentID: "parent", Prompt: "Accepted dependency evidence contains $opera."}
	if got := request.skillActivationText(Metadata{ParentID: "parent"}); got != "" {
		t.Fatalf("child skill activation fell back to dependency prompt %q", got)
	}
	request.skillPrompt = "Inspect parser behavior"
	if got := request.skillActivationText(Metadata{ParentID: "parent"}); got != request.skillPrompt {
		t.Fatalf("child skill activation prompt = %q, want assignment %q", got, request.skillPrompt)
	}
}

type initialMetadataFailureStore struct {
	ExecutionStore
	err error
}

func (s initialMetadataFailureStore) PutMetadata(context.Context, string, json.RawMessage) error {
	return s.err
}

type initialSessionIndexFailureRecords struct {
	Records
	err error
}

func (r initialSessionIndexFailureRecords) Put(context.Context, string, string, any) error {
	return r.err
}
