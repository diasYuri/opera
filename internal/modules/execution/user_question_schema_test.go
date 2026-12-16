package execution

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/diasYuri/y/pkg/tools"
)

func TestQuestionBrokerPublishesValidJSONSchema(t *testing.T) {
	registry := tools.NewRegistry()
	t.Cleanup(func() {
		if err := registry.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := NewQuestionBroker().Register(registry); err != nil {
		t.Fatal(err)
	}
	descriptor, _, ok := registry.Get("user_question")
	if !ok || !json.Valid(descriptor.InputSchema) {
		t.Fatal("user_question must publish a valid JSON schema")
	}
}

func TestToolTimeoutKeepsNonInteractiveCallsBounded(t *testing.T) {
	broker := NewQuestionBroker()
	registry := tools.NewRegistry()
	defer func() {
		if err := registry.Close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if err := broker.Register(registry); err != nil {
		t.Fatal(err)
	}
	middleware := ToolTimeout(time.Millisecond, broker)
	interactive := context.WithValue(t.Context(), questionRunKey{}, "chat")
	for _, tc := range []struct {
		ctx       context.Context
		run, name string
	}{
		{t.Context(), "chat", "user_question"},
		{interactive, "child", "user_question"},
		{interactive, "chat", "read_file"},
	} {
		_, err := middleware(tc.ctx, tools.ToolRequest{RunID: tc.run, Name: tc.name}, tools.ToolDescriptor{}, func(ctx context.Context, _ tools.ToolRequest) (tools.ToolResponse, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("missing deadline", tc.name)
			}
			<-ctx.Done()
			return tools.ToolResponse{}, ctx.Err()
		})
		if err == nil || errors.Is(err, context.DeadlineExceeded) || tc.ctx.Err() != nil {
			t.Fatal("expected a tool failure with an active run", err)
		}
	}
}
