package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/adapters/persistence/sqlite"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestAgentsCommandReturnsSafeSupervisionProjection(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	store, err := sqlite.Open(ctx, workspace+"/records.db", workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	metadata, err := json.Marshal(execution.Metadata{Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "delegation_plans", "root-run", execution.DelegationPlan{
		Decision: "delegate", Reason: "private free-form reason", Revision: 2,
		Nodes: []execution.DelegationNode{{
			ID: "review-cli", Objective: "private objective", Deliverable: "private deliverable",
			Owner: "child", State: "review", Attempt: 2, Evidence: "private evidence",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	work := execution.NewWork(store, 2, 2)
	service := &execution.Service{Store: projectionMetadataStore{metadata: metadata}, Workspace: workspace, Work: work}
	runtime := &Runtime{Service: service}

	text, err := runtime.Command(ctx, "/agents root-run")
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private free-form reason", "private objective", "private deliverable", "private evidence"} {
		if strings.Contains(text, private) {
			t.Fatalf("/agents exposed %q: %s", private, text)
		}
	}
	for _, expected := range []string{"awaiting_parent_review", "assignment_owner", "child", "attempt", "inspect_evidence_and_review"} {
		if !strings.Contains(text, expected) {
			t.Fatalf("/agents omitted %q: %s", expected, text)
		}
	}
}

type projectionMetadataStore struct {
	execution.ExecutionStore
	metadata json.RawMessage
}

func (s projectionMetadataStore) GetMetadata(context.Context, string) (json.RawMessage, error) {
	return append(json.RawMessage(nil), s.metadata...), nil
}
