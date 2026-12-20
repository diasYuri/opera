package execution

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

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
