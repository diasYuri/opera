package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/adapters/persistence/sqlite"
	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

func TestLegacyChildFixturesRoundTripWithoutChangingWireShape(t *testing.T) {
	raw, err := os.ReadFile("testdata/subagents/legacy_children.json")
	if err != nil {
		t.Fatal(err)
	}
	var children []Child
	if err := json.Unmarshal(raw, &children); err != nil {
		t.Fatal(err)
	}
	if len(children) != 7 {
		t.Fatalf("fixture count = %d, want 7", len(children))
	}
	wantStatuses := []ChildStatus{ChildQueued, ChildRunning, ChildWaitingApproval, ChildCompleted, ChildFailed, ChildCanceled, ChildInterrupted}
	for i, child := range children {
		if child.Status != wantStatuses[i] {
			t.Errorf("%s status = %q, want %q", child.ID, child.Status, wantStatuses[i])
		}
		encoded, err := json.Marshal(child)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"id", "parent_id", "depth", "name", "mode", "status", "request", "result", "created_at", "version", "outcome"} {
			if _, ok := wire[key]; !ok {
				t.Errorf("%s lost top-level legacy field %q", child.ID, key)
			}
		}
		if _, nested := wire["Record"]; nested {
			t.Errorf("%s changed the flat record shape", child.ID)
		}
		for _, key := range []string{"admission_fingerprint", "node_id", "attempt", "owner", "skill_prompt"} {
			if _, exposed := wire[key]; exposed {
				t.Errorf("%s exposed internal ownership field %q in the public child JSON", child.ID, key)
			}
		}
		var again Child
		if err := json.Unmarshal(encoded, &again); err != nil {
			t.Fatal(err)
		}
		var oldResult, newResult any
		if err := json.Unmarshal(child.LegacyResult, &oldResult); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(again.LegacyResult, &newResult); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(newResult, oldResult) || again.Version != child.Version || again.ExplicitCancel != child.ExplicitCancel {
			t.Errorf("%s changed legacy result/version/cancel fields on round trip", child.ID)
		}
	}
	var queued map[string]json.RawMessage
	if err := json.Unmarshal(mustMarshal(t, children[0]), &queued); err != nil {
		t.Fatal(err)
	}
	var request map[string]json.RawMessage
	if err := json.Unmarshal(queued["request"], &request); err != nil {
		t.Fatal(err)
	}
	if _, ok := request["timeout"]; !ok {
		t.Fatal("unknown legacy request field was discarded")
	}
	if _, ok := queued["legacy_record_note"]; !ok {
		t.Fatal("unknown legacy record field was discarded")
	}
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	for _, child := range children {
		if err := store.Put(ctx, "children", child.ID, child); err != nil {
			t.Fatal(err)
		}
	}
	projected, err := NewWork(store, 1, 2).Children(ctx, "run-root")
	if err != nil || len(projected) != len(children) {
		t.Fatalf("project legacy children: %d %v", len(projected), err)
	}
	for _, child := range projected {
		if child.ID == "child-running" && child.Status != ChildRunning {
			t.Fatal("absence of a local job incorrectly proved interruption")
		}
		if child.ID == "child-interrupted" && child.Status != ChildInterrupted {
			t.Fatal("interrupted projection was lost")
		}
	}
}

func TestChildSkillPromptPersistsWithoutChangingPublicChildShape(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("skill-prompt-child")
	child.skillPrompt = "assignment objective and criteria"
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	recovered, err := NewWork(store, 1, 1).child(ctx, child.ID)
	if err != nil || recovered.skillPrompt != child.skillPrompt {
		t.Fatalf("recovered skill activation input = %q, %v", recovered.skillPrompt, err)
	}
	wire, err := json.Marshal(recovered)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire, &fields); err != nil {
		t.Fatal(err)
	}
	request := make(map[string]json.RawMessage)
	if err := json.Unmarshal(fields["request"], &request); err != nil {
		t.Fatal(err)
	}
	if _, exposed := request["skill_prompt"]; exposed {
		t.Fatal("child skill activation input changed the public request JSON shape")
	}
}

func TestChildAdmissionIsIdempotentAndRejectsPayloadReuse(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "records.db")
	firstStore := openChildStore(t, ctx, path)
	closeChildStoreOnCleanup(t, firstStore)
	secondStore := openChildStore(t, ctx, path)
	closeChildStoreOnCleanup(t, secondStore)
	first, second := NewWork(firstStore, 2, 2), NewWork(secondStore, 2, 2)
	start := make(chan struct{})
	type result struct {
		child   Child
		created bool
		err     error
	}
	results := make(chan result, 2)
	for _, work := range []*Work{first, second} {
		go func(work *Work) {
			<-start
			child, created, err := work.admitChild(ctx, "parent", "review", "inspect package", "task-1", 1, "op-123")
			results <- result{child, created, err}
		}(work)
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil {
		t.Fatalf("concurrent admission: %v / %v", a.err, b.err)
	}
	if a.child.ID != b.child.ID || a.created == b.created {
		t.Fatalf("admission did not converge to one assignment: %+v / %+v", a, b)
	}
	repeated, created, err := first.admitChild(ctx, "parent", "review", "inspect package", "task-1", 1, "op-123")
	if err != nil || created || repeated.ID != a.child.ID {
		t.Fatalf("same request was not idempotent: %+v created=%v err=%v", repeated, created, err)
	}
	if _, _, err := second.admitChild(ctx, "parent", "review", "different payload", "task-1", 1, "op-123"); err == nil {
		t.Fatal("reusing an idempotency key with different content succeeded")
	}
}

func TestAdmissionRetryRepairsMetadataWithoutDuplicatingIntent(t *testing.T) {
	ctx := context.Background()
	recordsStore := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, recordsStore)
	metadataStore := &childMetadataStore{metadata: map[string]json.RawMessage{}}
	parentMetadata, err := json.Marshal(Metadata{Workspace: "workspace"})
	if err != nil {
		t.Fatal(err)
	}
	metadataStore.metadata["run:parent"] = parentMetadata
	childID := childIDForAdmission("parent", "operation-1")
	metadataStore.failKey = "run:" + childID
	metadataStore.failNext = true
	service := &Service{Store: metadataStore}
	work := NewWork(recordsStore, 1, 1)
	work.Service = service
	service.Work = work
	first, err := work.SpawnIdempotent(ctx, "parent", "review", "inspect files", "", "operation-1")
	if err == nil || first.ID != childID {
		t.Fatalf("injected metadata failure did not return the durable intent: %+v %v", first, err)
	}
	stored, err := work.child(ctx, childID)
	if err != nil || stored.Status != ChildQueued {
		t.Fatalf("intent was not durable before metadata: %+v %v", stored, err)
	}
	work.mu.Lock()
	work.closed = true // prevent dispatch; this test covers admission recovery only
	work.mu.Unlock()
	second, err := work.SpawnIdempotent(ctx, "parent", "review", "inspect files", "", "operation-1")
	if err == nil || !strings.Contains(err.Error(), "worker scope is closed") || second.ID != childID {
		t.Fatalf("retry did not resume the same intent: %+v %v", second, err)
	}
	metadataStore.mu.Lock()
	_, saved := metadataStore.metadata["run:"+childID]
	metadataStore.mu.Unlock()
	children, listErr := work.Children(ctx, "parent")
	if !saved || listErr != nil || len(children) != 1 || children[0].ID != childID {
		t.Fatalf("retry duplicated intent or left metadata missing: saved=%v children=%+v err=%v", saved, children, listErr)
	}
}

func TestChildClaimProcessHelper(t *testing.T) {
	if os.Getenv("OPERA_CHILD_CLAIM_HELPER") != "1" {
		return
	}
	ctx := context.Background()
	store, err := sqlite.Open(ctx, os.Getenv("OPERA_CHILD_CLAIM_DB"), "workspace")
	if err != nil {
		t.Fatal(err)
	}
	closeChildStoreOnCleanup(t, store)
	ready := os.Getenv("OPERA_CHILD_CLAIM_READY")
	if err := os.WriteFile(ready, []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(os.Getenv("OPERA_CHILD_CLAIM_START")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("parent did not release claim barrier")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_, err = NewWork(store, 1, 1).claimChild(ctx, os.Getenv("OPERA_CHILD_CLAIM_ID"))
	result := "claimed"
	if errors.Is(err, ErrChildOwned) {
		result = "owned"
	} else if err != nil {
		result = "error: " + err.Error()
	}
	if err := os.WriteFile(os.Getenv("OPERA_CHILD_CLAIM_RESULT"), []byte(result), 0600); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(result, "error:") {
		t.Fatal(result)
	}
}

func TestChildClaimHasSingleOwnerAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "records.db")
	store := openChildStore(t, ctx, dbPath)
	child := queuedChild("claim-child")
	if err := store.CAS(ctx, "children", child.ID, 0, child); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	start := filepath.Join(dir, "start")
	commands := make([]*exec.Cmd, 2)
	results := make([]string, 2)
	outputs := make([]bytes.Buffer, 2)
	for i := range commands {
		ready := filepath.Join(dir, fmt.Sprintf("ready-%d", i))
		result := filepath.Join(dir, fmt.Sprintf("result-%d", i))
		results[i] = result
		cmd := exec.Command(os.Args[0], "-test.run=^TestChildClaimProcessHelper$")
		cmd.Env = append(os.Environ(),
			"OPERA_CHILD_CLAIM_HELPER=1",
			"OPERA_CHILD_CLAIM_DB="+dbPath,
			"OPERA_CHILD_CLAIM_ID="+child.ID,
			"OPERA_CHILD_CLAIM_START="+start,
			"OPERA_CHILD_CLAIM_READY="+ready,
			"OPERA_CHILD_CLAIM_RESULT="+result,
		)
		cmd.Stdout = &outputs[i]
		cmd.Stderr = &outputs[i]
		commands[i] = cmd
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for i := range commands {
		ready := filepath.Join(dir, fmt.Sprintf("ready-%d", i))
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			if time.Now().After(deadline) {
				for _, cmd := range commands {
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
				}
				t.Fatal("claim helper did not become ready")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if err := os.WriteFile(start, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("claim helper failed: %v: %s", err, outputs[0].String()+outputs[1].String())
		}
	}
	claimed, owned := 0, 0
	for _, path := range results {
		result, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		switch string(result) {
		case "claimed":
			claimed++
		case "owned":
			owned++
		default:
			t.Fatalf("unexpected claim result %q", result)
		}
	}
	if claimed != 1 || owned != 1 {
		t.Fatalf("claims=%d owned=%d; want exactly one executor", claimed, owned)
	}
}

func TestCancellationAndFinalizationAreFenced(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	work := NewWork(store, 1, 1)
	child := queuedChild("cancel-child")
	if err := store.CAS(ctx, "children", child.ID, 0, child); err != nil {
		t.Fatal(err)
	}
	claim, err := work.claimChild(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	work.setActiveClaim(claim)
	if err := work.ValidateClaim(ctx, child.ID); err != nil {
		t.Fatal(err)
	}
	if err := work.CancelChild(ctx, child.ParentID, child.ID); err != nil {
		t.Fatal(err)
	}
	if err := work.finishClaim(claim, Result{ID: child.ID, State: "completed", ExitCode: 0}, nil); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Status != ChildCanceled || !current.ExplicitCancel || current.Outcome.ExitCode != 130 || current.Outcome.State != "canceled" {
		t.Fatalf("late success overwrote explicit cancellation: %+v", current)
	}
	if err := work.ValidateClaim(ctx, child.ID); !errors.Is(err, ErrChildOwned) {
		t.Fatalf("stale canceled attempt passed effect validation: %v", err)
	}
}

func TestChildFinalizesOnceAndErrorBeatsZeroExitCode(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	work := NewWork(store, 1, 1)
	child := queuedChild("final-child")
	if err := store.CAS(ctx, "children", child.ID, 0, child); err != nil {
		t.Fatal(err)
	}
	claim, err := work.claimChild(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.finishClaim(claim, Result{ID: child.ID, State: "completed", ExitCode: 0, Text: "first"}, errors.New("execution failed")); err != nil {
		t.Fatal(err)
	}
	if err := work.finishClaim(claim, Result{ID: child.ID, State: "completed", ExitCode: 0, Text: "late success"}, nil); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Status != ChildFailed || current.Error != "execution failed" || current.Outcome.Text != "first" {
		t.Fatalf("final result was not fenced: %+v", current)
	}
	doc, err := store.Get(ctx, "children", child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Version != child.Version || doc.Version <= 1 {
		t.Fatalf("CAS version leaked into legacy payload version: payload=%d document=%d", current.Version, doc.Version)
	}
}

func TestProcessCancellationFinalizesAsInterruptedAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	work := NewWork(store, 1, 1)
	child := queuedChild("interrupted-child")
	if err := store.CAS(ctx, "children", child.ID, 0, child); err != nil {
		t.Fatal(err)
	}
	claim, err := work.claimChild(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	result := Result{ID: child.ID, State: "canceled", ExitCode: 130}
	if err := work.finishClaim(claim, result, context.Canceled); err != nil {
		t.Fatal(err)
	}
	if err := work.finishClaim(claim, Result{ID: child.ID, State: "completed", ExitCode: 0}, nil); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Status != ChildInterrupted || current.ExplicitCancel || current.Outcome.ExitCode != 130 {
		t.Fatalf("process shutdown was misclassified: %+v", current)
	}
}

func TestChildToolDescriptorsKeepLegacyJSONContract(t *testing.T) {
	registry := tools.NewRegistry()
	defer func() {
		if err := registry.Close(context.Background()); err != nil {
			t.Errorf("close child tool registry: %v", err)
		}
	}()
	if err := NewWork(nil, 1, 1).registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	wantCurrent := map[string][]string{
		"subagent_spawn":  {"name", "prompt", "task_id"},
		"subagent_list":   nil,
		"subagent_wait":   {"id"},
		"subagent_cancel": {"id"},
	}
	for name, wantProps := range wantCurrent {
		descriptor, _, ok := registry.Get(name)
		if !ok {
			t.Fatalf("tool %q is not registered", name)
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Additional bool                       `json:"additionalProperties"`
		}
		if err := json.Unmarshal(descriptor.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		if schema.Additional || len(schema.Properties) != len(wantProps) {
			t.Fatalf("%s schema changed: %s", name, descriptor.InputSchema)
		}
		for _, property := range wantProps {
			if _, ok := schema.Properties[property]; !ok {
				t.Errorf("%s missing property %q", name, property)
			}
		}
	}

	restored, changed := RestorePreSubagentSchemasDescriptors(registry.List())
	if !changed {
		t.Fatal("expected RestorePreSubagentSchemasDescriptors to restore legacy child schemas")
	}
	byName := make(map[string]tools.ToolDescriptor, len(restored))
	for _, descriptor := range restored {
		byName[descriptor.Name] = descriptor
	}
	for name := range wantCurrent {
		descriptor, ok := byName[name]
		if !ok {
			t.Fatalf("restored tool %q is missing", name)
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Additional bool                       `json:"additionalProperties"`
		}
		if err := json.Unmarshal(descriptor.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		if schema.Additional || len(schema.Properties) != 4 {
			t.Fatalf("restored %s legacy schema changed: %s", name, descriptor.InputSchema)
		}
		for _, property := range []string{"prompt", "name", "id", "task_id"} {
			if _, ok := schema.Properties[property]; !ok {
				t.Errorf("restored %s lost legacy property %q", name, property)
			}
		}
	}
}

func TestLegacySubagentListPreservesChildContentShape(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	child := Child{
		ID: "child", ParentID: "root", Status: ChildCompleted,
		Request:      ChildRequest{ParentID: "root", Name: "legacy", Prompt: "legacy prompt"},
		LegacyResult: json.RawMessage(`{"result":"legacy result"}`),
		Outcome:      Result{ID: "child", State: "completed", Text: "legacy output"},
	}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	work.Service = &Service{Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationLegacy)
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_list", Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	var children []map[string]json.RawMessage
	if err := json.Unmarshal(response.Details, &children); err != nil {
		t.Fatal(err)
	}
	if len(children) != 1 || len(children[0]["result"]) == 0 {
		t.Fatalf("legacy child result shape changed: %s", response.Details)
	}
	var request ChildRequest
	if err := json.Unmarshal(children[0]["request"], &request); err != nil {
		t.Fatal(err)
	}
	var outcome Result
	if err := json.Unmarshal(children[0]["outcome"], &outcome); err != nil {
		t.Fatal(err)
	}
	if request.Prompt != "legacy prompt" || outcome.Text != "legacy output" {
		t.Fatalf("legacy child content changed: request=%+v outcome=%+v", request, outcome)
	}
}

func TestPlannedSubagentListReportsLogicalAssignmentAttempt(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	child := Child{
		ID: "child-repair", ParentID: "root", Status: ChildCompleted, attempt: 3,
		Outcome: Result{ID: "child-repair", State: "completed", Text: "verified result"},
	}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		ParentID: "root", Decision: "delegate",
		Nodes: []DelegationNode{{ID: "repair", Owner: "child", State: "review", ChildID: child.ID, Attempt: 2}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_list", Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	var children []map[string]json.RawMessage
	if err := json.Unmarshal(response.Details, &children); err != nil {
		t.Fatal(err)
	}
	if len(children) != 1 || string(children[0]["attempt"]) != "2" {
		t.Fatalf("planned child list exposed a lease counter instead of logical attempt 2: %+v", children)
	}
}

func TestPlannedSubagentListIncludesCurrentSupervisionProjection(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	for _, id := range []string{"rejected-run-1", "rejected-run-2"} {
		child := Child{
			ID: id, ParentID: "root", Status: ChildCompleted,
			Outcome: Result{ID: id, State: "completed", Text: "private rejected delivery"},
		}
		if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
			t.Fatal(err)
		}
	}
	plan := DelegationPlan{
		ParentID: "root", Decision: "delegate", Revision: 5,
		Nodes: []DelegationNode{{
			ID: "repair", Owner: "parent", State: "running", Attempt: 3,
			History: []DelegationAttempt{
				{Attempt: 1, Owner: "child", State: "rejected", ChildID: "rejected-run-1", Rejected: "inadequate first delivery"},
				{Attempt: 2, Owner: "child", State: "rejected", ChildID: "rejected-run-2", Rejected: "inadequate second delivery"},
			},
		}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_list", Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	var supervision SupervisionSnapshot
	if len(response.Content) == 0 || json.Unmarshal([]byte(response.Content[0].Text), &supervision) != nil || supervision.Plan == nil {
		t.Fatalf("subagent_list did not lead with the current supervision projection: %+v", response.Content)
	}
	if supervision.Plan.Revision != 5 || supervision.Plan.State != "in_progress" || supervision.Plan.NextAction != "continue_parent_work" {
		t.Fatalf("current plan projection = %+v", supervision.Plan)
	}
	if len(supervision.Assignments) != 3 {
		t.Fatalf("projected assignments = %+v", supervision.Assignments)
	}
	current := supervision.Assignments[0]
	if current.NodeID != "repair" || current.AssignmentOwner != "parent" || current.State != "running" || current.Attempt != 3 || current.NextAction != "continue_parent_work" {
		t.Fatalf("current parent attempt projection = %+v", current)
	}
	for _, assignment := range supervision.Assignments[1:] {
		if !assignment.Archived || assignment.State != "rejected" || assignment.CurrentNodeID != "repair" || assignment.CurrentAttempt != 3 || assignment.NextAction != "inspect_history_and_current_attempt" {
			t.Fatalf("historical rejection projection = %+v", assignment)
		}
	}
	for _, block := range response.Content {
		if strings.Contains(block.Text, "private rejected delivery") {
			t.Fatal("subagent_list exposed private rejected delivery content")
		}
	}
	if strings.Contains(string(response.Details), "private rejected delivery") {
		t.Fatal("legacy child-list details exposed private rejected delivery content")
	}
	var children []json.RawMessage
	if err := json.Unmarshal(response.Details, &children); err != nil || len(children) != 2 {
		t.Fatalf("legacy child list details changed: %s %v", response.Details, err)
	}
}

func TestBoardOnlySubagentListRedactsArchivedPlannedHistory(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	child := Child{
		ID: "archived-run", ParentID: "nested-parent", Status: ChildCompleted,
		Request:      ChildRequest{ParentID: "nested-parent", Name: "old", Prompt: "rejected prompt secret"},
		LegacyResult: json.RawMessage(`{"text":"rejected result secret"}`),
		Outcome:      Result{ID: "archived-run", State: "completed", Text: "rejected result secret"},
		attempt:      1,
	}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		ParentID: "nested-parent", Decision: "delegate",
		RejectedHistory: []DelegationNode{{
			ID: "old", TaskID: "task", Owner: "child", State: "rejected", ChildID: child.ID,
			Attempt: 1, Rejected: "rejected result secret", SupersededBy: "current",
		}},
		Nodes: []DelegationNode{{ID: "current", TaskID: "task", Owner: "child", State: "accepted", Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, "nested-parent", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	work.Service = &Service{Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("nested-parent", delegationBoardOnly)
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{RunID: "nested-parent", Name: "subagent_list", Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(response.Details), "rejected prompt secret") || strings.Contains(string(response.Details), "rejected result secret") {
		t.Fatalf("board-only listing exposed archived delivery content: %s", response.Details)
	}
	var children []Child
	if err := json.Unmarshal(response.Details, &children); err != nil {
		t.Fatal(err)
	}
	if len(children) != 1 || children[0].Request.Prompt != "" || len(children[0].LegacyResult) != 0 || children[0].Outcome.Text != "" {
		t.Fatalf("board-only listing did not return metadata-only archived delivery: %+v", children)
	}
	if children[0].nodeID != "old" || string(children[0].Extra["archived"]) != "true" || string(children[0].Extra["current_node_id"]) != `"current"` {
		t.Fatalf("board-only listing lost archive metadata: %+v", children[0].Extra)
	}
}

func TestSubagentWaitRedactsSupersededChildOutput(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := Child{
		ID: "old-child", ParentID: "parent", Name: "old assignment", Status: ChildCompleted,
		Request:      ChildRequest{ParentID: "parent", Name: "old assignment", Prompt: "superseded prompt secret"},
		LegacyResult: json.RawMessage(`{"text":"superseded output secret"}`),
		Outcome:      Result{ID: "old-child", State: "completed", Text: "superseded output secret"},
		attempt:      1,
	}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		ParentID: "parent", Decision: "delegate",
		RejectedHistory: []DelegationNode{{ID: "old", Owner: "child", State: "rejected", ChildID: child.ID, Attempt: 1, SupersededBy: "current"}},
		Nodes:           []DelegationNode{{ID: "current", Owner: "child", State: "review", Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, "parent", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{RunID: "parent", Name: "subagent_wait", Arguments: json.RawMessage(`{"id":"old-child"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(response.Details), "superseded prompt secret") || strings.Contains(string(response.Details), "superseded output secret") {
		t.Fatalf("subagent_wait returned superseded output: %s", response.Details)
	}
	var waited Child
	if err := json.Unmarshal(response.Details, &waited); err != nil {
		t.Fatal(err)
	}
	if waited.Outcome.Text != "" || len(waited.LegacyResult) != 0 || waited.nodeID != "old" || string(waited.Extra["archived"]) != "true" || string(waited.Extra["current_node_id"]) != `"current"` {
		t.Fatalf("subagent_wait did not mark its result as superseded metadata: %+v", waited)
	}
}

func TestChildWaitSupportsIDAndAllWithInDoubtPropagation(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	work := NewWork(store, 1, 1)
	for _, child := range []Child{
		{ID: "child-one", ParentID: "parent", Status: ChildCompleted, Outcome: Result{ID: "child-one", ExitCode: 0}, CreatedAt: time.Now().UTC()},
		{ID: "child-two", ParentID: "parent", Status: ChildCompleted, Outcome: Result{ID: "child-two", ExitCode: 0}, CreatedAt: time.Now().UTC()},
	} {
		if err := store.CAS(ctx, "children", child.ID, 0, child); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	close(done)
	work.jobs["child-one"] = &childJob{done: done}
	if err := work.Wait(ctx, "child-one"); err != nil {
		t.Fatalf("wait by id: %v", err)
	}
	if err := work.WaitChildren(ctx, "parent"); err != nil {
		t.Fatalf("wait for all children: %v", err)
	}
	uncertain := queuedChild("child-uncertain")
	uncertain.Status = ChildFailed
	uncertain.Outcome = Result{ID: uncertain.ID, State: "in_doubt", ExitCode: 4}
	if err := store.CAS(ctx, "children", uncertain.ID, 0, uncertain); err != nil {
		t.Fatal(err)
	}
	if err := work.Wait(ctx, uncertain.ID); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Errorf("wait by id for in-doubt child returned %v", err)
	}
	registry := tools.NewRegistry()
	defer func() {
		if err := registry.Close(ctx); err != nil {
			t.Errorf("close child tool registry: %v", err)
		}
	}()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Handle(ctx, tools.ToolRequest{
		RunID: "parent", Name: "subagent_wait", Arguments: json.RawMessage(`{"id":"child-uncertain"}`),
	}); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Errorf("subagent_wait for in-doubt child returned %v", err)
	}
	if err := work.WaitChildren(ctx, "parent"); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Fatalf("in-doubt child returned %v", err)
	}
}

func TestFinalizePendingChildrenClassifiesChildListReadFailure(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	injected := errors.New("injected child list read failure")
	work := NewWork(&childrenListFailureRecords{Records: store, err: injected}, 1, 1)
	service := &Service{Store: &supervisorExecutionStore{}, Records: store, Work: work}
	response := agent.RunResponse{Snapshot: agent.NewSnapshot("parent", agent.AgentSnapshot{RunID: "parent"})}
	result, err := service.finalizeRun(ctx, Result{ID: "parent"}, Metadata{}, 0, response, ErrChildrenPending, nil, func() error { return nil })
	if !errors.Is(err, ErrExecutionInfrastructure) || !errors.Is(err, injected) {
		t.Fatalf("finalize error = %v, want wrapped infrastructure failure", err)
	}
	if result.ExitCode != 1 {
		t.Fatalf("result after failed child listing = %+v, want failed finalization", result)
	}
}

func TestWaitChildrenHonorsExplicitCancellationBeforeChildJobError(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("explicitly-canceled-child")
	child.Status = ChildCanceled
	child.ExplicitCancel = true
	child.Outcome = Result{ID: child.ID, State: "canceled", ExitCode: 130}
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	done := make(chan struct{})
	close(done)
	work.jobs[child.ID] = &childJob{done: done, err: context.Canceled}

	if err := work.WaitChildren(ctx, child.ParentID); err != nil {
		t.Fatalf("explicitly canceled child blocked aggregate wait while parent context was live: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("parent context was unexpectedly canceled: %v", ctx.Err())
	}
}

func TestWaitChildrenPreservesInfrastructureErrorAfterExplicitCancellation(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("explicitly-canceled-child-with-infrastructure-error")
	child.Status = ChildCanceled
	child.ExplicitCancel = true
	child.Outcome = Result{ID: child.ID, State: "canceled", ExitCode: 130}
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	done := make(chan struct{})
	close(done)
	jobErr := fmt.Errorf("%w: injected child persistence failure", ErrExecutionInfrastructure)
	work.jobs[child.ID] = &childJob{done: done, err: jobErr}

	if err := work.WaitChildren(ctx, child.ParentID); !errors.Is(err, ErrExecutionInfrastructure) {
		t.Fatalf("explicitly canceled child hid registered job infrastructure error: %v", err)
	}
}

func TestWaitChildrenPreservesInfrastructureErrorWrappingCancellation(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("explicitly-canceled-child-with-wrapped-cancellation")
	child.Status = ChildCanceled
	child.ExplicitCancel = true
	child.Outcome = Result{ID: child.ID, State: "canceled", ExitCode: 130}
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	done := make(chan struct{})
	close(done)
	jobErr := fmt.Errorf("%w: %w", ErrExecutionInfrastructure, context.Canceled)
	work.jobs[child.ID] = &childJob{done: done, err: jobErr}

	err := work.WaitChildren(ctx, child.ParentID)
	if !errors.Is(err, ErrExecutionInfrastructure) || !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitChildren error = %v, want infrastructure failure wrapping cancellation", err)
	}
}

type childrenListFailureRecords struct {
	Records
	err error
}

func (r *childrenListFailureRecords) List(ctx context.Context, bucket string) ([]records.Document, error) {
	if bucket == "children" {
		return nil, r.err
	}
	return r.Records.List(ctx, bucket)
}

func openChildStore(t *testing.T, ctx context.Context, path string) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func closeChildStoreOnCleanup(t *testing.T, store *sqlite.Store) {
	t.Helper()
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close child fixture store: %v", err)
		}
	})
}

type childMetadataStore struct {
	ExecutionStore
	mu       sync.Mutex
	metadata map[string]json.RawMessage
	failKey  string
	failNext bool
}

func (s *childMetadataStore) GetMetadata(_ context.Context, key string) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.metadata[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append(json.RawMessage(nil), raw...), nil
}

func (s *childMetadataStore) PutMetadata(_ context.Context, key string, raw json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext && key == s.failKey {
		s.failNext = false
		return errors.New("injected metadata failure")
	}
	s.metadata[key] = append(json.RawMessage(nil), raw...)
	return nil
}

func queuedChild(id string) Child {
	return Child{
		ID:        id,
		ParentID:  "parent",
		Depth:     1,
		Name:      id,
		Mode:      "durable",
		Status:    ChildQueued,
		Request:   ChildRequest{ParentID: "parent", Name: id, Prompt: "work"},
		CreatedAt: time.Now().UTC(),
	}
}

func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
