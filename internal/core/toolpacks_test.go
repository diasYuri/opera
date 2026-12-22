package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
	yruntime "github.com/diasYuri/y/pkg/runtime"
	"github.com/diasYuri/y/pkg/search"
	"github.com/diasYuri/y/pkg/tools"
)

const historicalSubagentPlanSchema = `{"type":"object","properties":{"decision":{"type":"string","enum":["local","delegate"]},"reason":{"type":"string"},"nodes":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"task_id":{"type":"string"},"objective":{"type":"string"},"deliverable":{"type":"string"},"owner":{"type":"string","enum":["parent","child"]},"depends_on":{"type":"array","items":{"type":"string"}},"read_scope":{"type":"array","items":{"type":"string"}},"write_scope":{"type":"array","items":{"type":"string"}}},"required":["id","objective","deliverable","owner"],"additionalProperties":false}}},"required":["decision","reason"],"additionalProperties":false}`

type fakeSearchProvider struct{ calls int }

func (*fakeSearchProvider) Capabilities() search.Capabilities { return search.Capabilities{} }
func (p *fakeSearchProvider) Search(_ context.Context, request search.Request) (search.Response, error) {
	p.calls++
	return search.Response{Results: []search.Result{{Title: "Source", URL: "https://example.com/source", Snippet: request.Query, Metadata: map[string]string{"provider": "test"}}}}, nil
}

func TestToolPackSelectionAllowsCustomPackAndRejectsInvalidSelection(t *testing.T) {
	registry := tools.NewRegistry()
	t.Cleanup(func() {
		if err := registry.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	var registered int
	custom := ToolPack{ID: "custom", Register: func(context.Context, *tools.Registry, ToolPackContext) error { registered++; return nil }}
	disabled := []string{"filesystem", "shell", "code-search", "git", "lsp", "skills", "work", "user-question", "web-search"}
	if err := registerToolPacks(context.Background(), registry, ToolPackContext{}, []ToolPack{custom}, disabled); err != nil {
		t.Fatal(err)
	}
	if registered != 1 {
		t.Fatalf("custom pack registered %d times", registered)
	}
	if err := registerToolPacks(context.Background(), registry, ToolPackContext{}, nil, []string{"missing"}); err == nil {
		t.Fatal("unknown pack selection accepted")
	}
	if err := registerToolPacks(context.Background(), registry, ToolPackContext{}, []ToolPack{custom, custom}, disabled); err == nil {
		t.Fatal("duplicate pack ID accepted")
	}
}

func TestWebSearchToolPackRegistersAuditedCitationTool(t *testing.T) {
	registry := tools.NewRegistry()
	t.Cleanup(func() {
		if err := registry.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	provider := &fakeSearchProvider{}
	disabled := []string{"filesystem", "shell", "code-search", "git", "lsp", "skills", "work", "user-question"}
	if err := registerToolPacks(context.Background(), registry, ToolPackContext{Search: provider}, nil, disabled); err != nil {
		t.Fatal(err)
	}
	descriptors := registry.List()
	if len(descriptors) != 1 || descriptors[0].Name != tools.WebSearchToolName || !descriptors[0].Sensitive || len(descriptors[0].Capabilities) != 1 || descriptors[0].Capabilities[0] != tools.CapabilityWebSearch {
		t.Fatalf("registered descriptors = %#v", descriptors)
	}
	response, err := registry.Handle(context.Background(), tools.ToolRequest{Name: tools.WebSearchToolName, Arguments: json.RawMessage(`{"query":"current product information"}`), Approval: &policy.ApprovalResolution{State: policy.ApprovalApproved}})
	if err != nil {
		t.Fatal(err)
	}
	if provider.calls != 1 || len(response.Content) != 1 || response.Content[0].Text == "" || !strings.Contains(response.Content[0].Text, "https://example.com/source") {
		t.Fatalf("search call/response = %d, %#v", provider.calls, response)
	}
}

func TestSessionContextToolPackRegistersAndExecutesSessionContextRead(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	cfg.Values["policy"] = config.Value{Value: "read-only", Source: "flag"}
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := Open(ctx, cfg, Options{
		Profile: ProfileHeadless,
		Offline: true,
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return providertest.NewFakeProvider(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})

	registry, err := yruntime.Resolve(r.Harness, yruntime.ToolRegistryKey)
	if err != nil {
		t.Fatal(err)
	}
	descriptors := registry.List()
	idx := slices.IndexFunc(descriptors, func(d tools.ToolDescriptor) bool {
		return d.Name == execution.SessionContextReadToolName
	})
	if idx < 0 {
		t.Fatalf("%s not registered in default session-context toolpack", execution.SessionContextReadToolName)
	}
	if descriptors[idx].Sensitive {
		t.Fatalf("%s must not be marked sensitive", execution.SessionContextReadToolName)
	}

	// Seed run metadata and publish a segment into the real SQLite-backed ContextArchive.
	runID := "run-toolpack-read"
	sessionID := "sess-toolpack-read"
	rawMeta, err := json.Marshal(execution.Metadata{
		Workspace:      cfg.Paths.Workspace,
		SessionID:      sessionID,
		ToolGeneration: r.Extensions.ToolGeneration(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Service.Store.PutMetadata(ctx, "run:"+runID, rawMeta); err != nil {
		t.Fatal(err)
	}
	scope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: sessionID}
	seg, text, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope:        scope,
		Kind:         summarizer.SegmentKindConversation,
		RawText:      "Verified end-to-end toolpack registration with secret Authorization: Bearer secret_token_xyz123456.",
		StartOrdinal: 0,
		EndOrdinal:   2,
		Title:        "Archived Decision Log",
	})
	if err != nil {
		t.Fatal(err)
	}
	page := summarizer.BuildIndexPage(scope.ScopeKey(), 1, 1, []summarizer.IndexEntry{summarizer.IndexEntryFromSegment(seg)}, seg.CreatedAt)
	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         scope,
		HeadRun:       runID,
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 2, TailStart: 2, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		SegmentIDs:    []string{seg.ID},
		IndexPageIDs:  []string{page.ID},
	}
	if _, err := r.Service.ContextArchive.PublishRevision(ctx, scope, manifest, []summarizer.Segment{seg}, map[string]string{seg.ID: text}, []summarizer.IndexPage{page}); err != nil {
		t.Fatal(err)
	}

	// Execute search through full Registry + Policy ("read-only") + Guard + Backstage stack.
	resp, err := registry.Handle(ctx, tools.ToolRequest{
		ID:        "tc-search-1",
		RunID:     runID,
		Name:      execution.SessionContextReadToolName,
		Arguments: json.RawMessage(`{"action":"search","query":"toolpack"}`),
	})
	if err != nil {
		t.Fatalf("session_context_read search failed under read-only policy: %v", err)
	}
	var searchOut execution.ContextReadSearchResponse
	if err := json.Unmarshal([]byte(resp.Content[0].Text), &searchOut); err != nil {
		t.Fatal(err)
	}
	if searchOut.TotalMatches != 1 || searchOut.Results[0].ID != seg.ID {
		t.Fatalf("unexpected search output: %+v", searchOut)
	}
	if strings.Contains(searchOut.Results[0].Excerpt, "secret_token_xyz") {
		t.Fatalf("unredacted secret in search excerpt: %q", searchOut.Results[0].Excerpt)
	}

	// Execute read and verify audit event was persisted in decisions bucket.
	readResp, err := registry.Handle(ctx, tools.ToolRequest{
		ID:        "tc-read-1",
		RunID:     runID,
		Name:      execution.SessionContextReadToolName,
		Arguments: json.RawMessage(`{"action":"read","id":"` + seg.ID + `","limit":200}`),
	})
	if err != nil {
		t.Fatalf("session_context_read read failed under read-only policy: %v", err)
	}
	if ids, ok := execution.ContextReadSourceSegments(readResp.Details, readResp.Metadata); !ok || len(ids) != 1 || ids[0] != seg.ID {
		t.Fatalf("missing opera_source_segments metadata: ok=%v ids=%v", ok, ids)
	}
	decisions, err := r.Service.Records.List(ctx, "decisions")
	if err != nil {
		t.Fatal(err)
	}
	foundAudit := false
	for _, doc := range decisions {
		if strings.Contains(string(doc.Data), execution.SessionContextReadToolName) {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected policy audit event for %s in decisions bucket", execution.SessionContextReadToolName)
	}
}

func TestPreContextReadCheckpointResumesPendingApprovalWithoutToolDrift(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}

	// Simulate a Gen 3 checkpoint created when session_context_note & delegation existed,
	// BEFORE session_context_read was introduced: disable default session-context pack and
	// register a custom pack with ONLY session_context_note.
	noteOnlyPack := ToolPack{
		ID: "legacy-session-note-only",
		Register: func(_ context.Context, r *tools.Registry, c ToolPackContext) error {
			if c.Service == nil || c.Service.SessionMemory == nil {
				return nil
			}
			return c.Service.RegisterContextTools(r)
		},
	}

	firstProvider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("write_file", `{"path":"note.txt","content":"legacy ok"}`),
	)
	oldRuntime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"session-context", "git", "work"},
		ToolPacks:         []ToolPack{noteOnlyPack, preTakeoverWorkPack("legacy-work-no-takeover")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{firstProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	oldGen := oldRuntime.Extensions.ToolGeneration()
	if _, _, ok := oldRuntime.Extensions.Registry.Get("subagent_takeover"); ok {
		t.Fatal("pre-context-read composition registered subagent_takeover")
	}
	if _, _, ok := oldRuntime.Extensions.Registry.Get("subagent_retry"); ok {
		t.Fatal("pre-context-read composition registered subagent_retry")
	}
	if _, _, ok := oldRuntime.Extensions.Registry.Get("subagent_close"); ok {
		t.Fatal("pre-context-read composition registered subagent_close")
	}

	firstResult, err := oldRuntime.Service.Execute(ctx, execution.Request{Prompt: "write note"}, nil)
	if err != nil {
		t.Fatalf("initial run failed: %v", err)
	}
	if firstResult.State != "waiting_approval" || firstResult.Approval == nil {
		t.Fatalf("expected waiting_approval, got state=%q approval=%+v", firstResult.State, firstResult.Approval)
	}
	if err := oldRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Now open the NEW default runtime (which includes session_context_read) with ResumeID pointing
	// at the Gen 3 checkpoint, and approve the pending write_file tool call!
	resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("resumed cleanly"))
	newRuntime, err := Open(ctx, cfg, Options{
		Profile:  ProfileHeadless,
		ResumeID: firstResult.ID,
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{resumeProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := newRuntime.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})

	if got := newRuntime.Extensions.PreContextReadGeneration(); got != oldGen {
		t.Fatalf("PreContextReadGeneration() = %q, want oldGen %q", got, oldGen)
	}
	if newRuntime.Service.PreContextReadGenerationSource == nil || newRuntime.Service.PreContextReadGenerationSource() != oldGen {
		t.Fatalf("expected PreContextReadGenerationSource() to return %q", oldGen)
	}
	if newRuntime.Service.Guard.IsContextReadAllowed(firstResult.ID) {
		t.Fatal("Guard must keep session_context_read disabled for resumed Gen 3 checkpoint")
	}

	resumed, err := newRuntime.Service.Execute(ctx, execution.Request{
		ID:      firstResult.ID,
		Approve: firstResult.Approval.ID,
	}, nil)
	if err != nil {
		t.Fatalf("resuming pre-session_context_read checkpoint failed: %v", err)
	}
	if resumed.State != "completed" || resumed.Text != "resumed cleanly" {
		t.Fatalf("unexpected resumed result: %+v", resumed)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Paths.Workspace, "note.txt"))
	if err != nil || string(data) != "legacy ok" {
		t.Fatalf("approved write_file did not apply on resume: %q %v", data, err)
	}

	// Verify the resumed Gen 3 turn did NOT advertise session_context_read, while keeping session_context_note.
	reqs := resumeProvider.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least one provider request on resume")
	}
	hasNote, hasRead, hasTakeover, hasPlan, hasReview := false, false, false, false, false
	for _, tool := range reqs[0].Context.Tools {
		switch tool.Name {
		case execution.SessionContextNote:
			hasNote = true
		case execution.SessionContextReadToolName:
			hasRead = true
		case "subagent_takeover":
			hasTakeover = true
		case "subagent_plan":
			hasPlan = true
		case "subagent_review":
			hasReview = true
		}
	}
	if hasRead {
		t.Fatalf("resumed pre-context-read checkpoint must NOT advertise %s", execution.SessionContextReadToolName)
	}
	if !hasNote {
		t.Fatalf("resumed pre-context-read checkpoint must preserve %s", execution.SessionContextNote)
	}
	if hasTakeover || !hasPlan || !hasReview {
		t.Fatalf("resumed pre-context-read checkpoint tools takeover=%v plan=%v review=%v", hasTakeover, hasPlan, hasReview)
	}
	assertHistoricalSubagentPlanSchema(t, reqs)
	_ = ai.RoleAssistant
}

func TestPreTakeoverCheckpointResumesWithoutTakeoverTool(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	firstProvider := agenttest.NewScriptProvider(t, agenttest.ToolTurn("write_file", `{"path":"takeover.txt","content":"legacy ok"}`))
	runtime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"git", "work"},
		ToolPacks:         []ToolPack{preTakeoverWorkPack("legacy-work-no-takeover")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{firstProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := runtime.Extensions.Registry.Get("subagent_takeover"); ok {
		t.Fatal("pre-takeover composition registered subagent_takeover")
	}
	if _, _, ok := runtime.Extensions.Registry.Get("subagent_retry"); ok {
		t.Fatal("pre-takeover composition registered subagent_retry")
	}
	if _, _, ok := runtime.Extensions.Registry.Get("subagent_close"); ok {
		t.Fatal("pre-takeover composition registered subagent_close")
	}
	oldGeneration := runtime.Extensions.ToolGeneration()
	first, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "write note"}, nil)
	if err != nil || first.State != "waiting_approval" || first.Approval == nil {
		t.Fatalf("initial execution state=%q approval=%+v err=%v", first.State, first.Approval, err)
	}
	if err := runtime.Close(ctx); err != nil {
		t.Fatal(err)
	}
	resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("resumed cleanly"))
	resumed, err := Open(ctx, cfg, Options{Profile: ProfileHeadless, ResumeID: first.ID, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return fixtureModelProvider{resumeProvider}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := resumed.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if resumed.Extensions.PreTakeoverGeneration() != oldGeneration {
		t.Fatalf("pre-takeover generation = %q", resumed.Extensions.PreTakeoverGeneration())
	}
	result, err := resumed.Service.Execute(ctx, execution.Request{ID: first.ID, Approve: first.Approval.ID}, nil)
	if err != nil || result.State != "completed" || result.Text != "resumed cleanly" {
		t.Fatalf("resume result=%+v err=%v", result, err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Paths.Workspace, "takeover.txt"))
	if err != nil || string(data) != "legacy ok" {
		t.Fatalf("approved write_file did not execute after pre-takeover resume: %q %v", data, err)
	}
	requests := resumeProvider.Requests()
	if len(requests) == 0 {
		t.Fatal("resume provider received no request")
	}
	hasTakeover, hasPlan, hasReview := false, false, false
	for _, tool := range requests[0].Context.Tools {
		switch tool.Name {
		case "subagent_takeover":
			hasTakeover = true
		case "subagent_plan":
			hasPlan = true
		case "subagent_review":
			hasReview = true
		}
	}
	hasRetry := false
	for _, tool := range requests[0].Context.Tools {
		if tool.Name == "subagent_retry" {
			hasRetry = true
		}
	}
	if hasTakeover || hasRetry || !hasPlan || !hasReview {
		t.Fatalf("resumed pre-takeover checkpoint tools takeover=%v retry=%v plan=%v review=%v", hasTakeover, hasRetry, hasPlan, hasReview)
	}
	assertHistoricalSubagentPlanSchema(t, requests)
}

func TestPreRetryCheckpointResumesWithTakeoverToolAndPendingApproval(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	firstProvider := agenttest.NewScriptProvider(t, agenttest.ToolTurn("write_file", `{"path":"retry-generation.txt","content":"legacy ok"}`))
	oldRuntime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"git", "work"},
		ToolPacks:         []ToolPack{preRetryWorkPack("legacy-work-no-retry")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{firstProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := oldRuntime.Extensions.Registry.Get("subagent_takeover"); !ok {
		t.Fatal("pre-retry composition omitted subagent_takeover")
	}
	if _, _, ok := oldRuntime.Extensions.Registry.Get("subagent_retry"); ok {
		t.Fatal("pre-retry composition registered subagent_retry")
	}
	oldGeneration := oldRuntime.Extensions.ToolGeneration()
	first, err := oldRuntime.Service.Execute(ctx, execution.Request{Prompt: "write note"}, nil)
	if err != nil || first.State != "waiting_approval" || first.Approval == nil {
		t.Fatalf("initial execution state=%q approval=%+v err=%v", first.State, first.Approval, err)
	}
	if err := oldRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}
	resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("resumed cleanly"))
	resumed, err := Open(ctx, cfg, Options{Profile: ProfileHeadless, ResumeID: first.ID, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return fixtureModelProvider{resumeProvider}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := resumed.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	result, err := resumed.Service.Execute(ctx, execution.Request{ID: first.ID, Approve: first.Approval.ID}, nil)
	if err != nil || result.State != "completed" || result.Text != "resumed cleanly" {
		t.Fatalf("pre-retry pending approval resume result=%+v err=%v", result, err)
	}
	if resumed.Extensions.PreRetryGeneration() != oldGeneration {
		t.Fatalf("pre-retry generation = %q, want %q", resumed.Extensions.PreRetryGeneration(), oldGeneration)
	}
	writePath := filepath.Join(cfg.Paths.Workspace, "retry-generation.txt")
	if contents, readErr := os.ReadFile(writePath); readErr != nil || string(contents) != "legacy ok" {
		t.Fatalf("approved pre-retry write contents=%q err=%v", contents, readErr)
	}
	snapshot, err := resumed.Service.Store.Load(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range snapshot.Agent.Transcript {
		if message.ToolResult != nil && strings.Contains(fmt.Sprint(message.ToolResult.Content), "runtime view changed while tool approval was pending") {
			t.Fatalf("approved pre-retry write was rejected by a changed runtime view: %#v", message.ToolResult.Content)
		}
	}
	requests := resumeProvider.Requests()
	if len(requests) == 0 {
		t.Fatal("resumed provider received no request")
	}
	hasTakeover, hasRetry, hasClose := false, false, false
	for _, tool := range requests[0].Context.Tools {
		switch tool.Name {
		case "subagent_takeover":
			hasTakeover = true
		case "subagent_retry":
			hasRetry = true
		case "subagent_close":
			hasClose = true
		}
	}
	if !hasTakeover || hasRetry || hasClose {
		t.Fatalf("resumed pre-retry checkpoint tools takeover=%v retry=%v close=%v", hasTakeover, hasRetry, hasClose)
	}
	assertHistoricalSubagentPlanSchema(t, requests)
}

func TestPreCloseCheckpointResumesApprovedWriteAndDelegationTools(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	firstProvider := agenttest.NewScriptProvider(t, agenttest.ToolTurn("write_file", `{"path":"pre-close-approved.txt","content":"approved"}`))
	oldRuntime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"git", "work"},
		ToolPacks:         []ToolPack{compatibilityWorkPack("legacy-work-pre-close", "subagent_close")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{firstProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oldRuntime.Close(context.Background()) })
	oldGeneration := oldRuntime.Extensions.ToolGeneration()
	for _, name := range []string{"subagent_plan", "subagent_review", "subagent_takeover", "subagent_retry"} {
		if _, _, ok := oldRuntime.Extensions.Registry.Get(name); !ok {
			t.Fatalf("pre-close composition omitted %s", name)
		}
	}
	if _, _, ok := oldRuntime.Extensions.Registry.Get("subagent_close"); ok {
		t.Fatal("pre-close composition registered subagent_close")
	}
	first, err := oldRuntime.Service.Execute(ctx, execution.Request{Prompt: "write approved pre-close file"}, nil)
	if err != nil || first.State != "waiting_approval" || first.Approval == nil {
		t.Fatalf("initial pre-close execution state=%q approval=%+v err=%v", first.State, first.Approval, err)
	}
	if err := oldRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}
	resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("resumed cleanly"))
	resumedRuntime, err := Open(ctx, cfg, Options{
		Profile:  ProfileHeadless,
		ResumeID: first.ID,
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{resumeProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resumedRuntime.Close(context.Background()) })
	if got := resumedRuntime.Extensions.PreCloseGeneration(); got != oldGeneration {
		t.Fatalf("pre-close generation=%q, prior composition=%q", got, oldGeneration)
	}
	result, err := resumedRuntime.Service.Execute(ctx, execution.Request{ID: first.ID, Approve: first.Approval.ID}, nil)
	if err != nil || result.State != "completed" || result.Text != "resumed cleanly" {
		t.Fatalf("approved pre-close resume result=%+v err=%v", result, err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Paths.Workspace, "pre-close-approved.txt"))
	if err != nil || string(data) != "approved" {
		t.Fatalf("approved write_file did not execute after pre-close resume: %q %v", data, err)
	}
	assertScriptProviderTools(t, resumeProvider.Requests(), []string{"subagent_plan", "subagent_review", "subagent_takeover", "subagent_retry"}, []string{"subagent_close"})
	assertHistoricalSubagentPlanSchema(t, resumeProvider.Requests())
}

func TestPreOptionalPlanWithCloseCheckpointResumesApprovedWrite(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	firstProvider := agenttest.NewScriptProvider(t, agenttest.ToolTurn("write_file", `{"path":"pre-optional-close.txt","content":"approved"}`))
	oldRuntime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"git", "work"},
		ToolPacks:         []ToolPack{compatibilityWorkPack("legacy-work-pre-optional-close")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{firstProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := oldRuntime.Extensions.Registry.Get("subagent_close"); !ok {
		t.Fatal("pre-optional composition omitted subagent_close")
	}
	first, err := oldRuntime.Service.Execute(ctx, execution.Request{Prompt: "write approved pre-optional file"}, nil)
	if err != nil || first.State != "waiting_approval" || first.Approval == nil {
		t.Fatalf("initial pre-optional execution state=%q approval=%+v err=%v", first.State, first.Approval, err)
	}
	assertHistoricalSubagentPlanSchema(t, firstProvider.Requests())
	if err := oldRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}
	resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("resumed cleanly"))
	resumedRuntime, err := Open(ctx, cfg, Options{
		Profile:  ProfileHeadless,
		ResumeID: first.ID,
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{resumeProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resumedRuntime.Close(context.Background()) })
	result, err := resumedRuntime.Service.Execute(ctx, execution.Request{ID: first.ID, Approve: first.Approval.ID}, nil)
	if err != nil || result.State != "completed" || result.Text != "resumed cleanly" {
		t.Fatalf("pre-optional close resume result=%+v err=%v", result, err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Paths.Workspace, "pre-optional-close.txt"))
	if err != nil || string(data) != "approved" {
		t.Fatalf("approved write_file did not execute after pre-optional close resume: %q %v", data, err)
	}
	assertScriptProviderTools(t, resumeProvider.Requests(), []string{"subagent_plan", "subagent_review", "subagent_takeover", "subagent_retry", "subagent_close"}, []string{"git_status", "git_diff"})
	assertHistoricalSubagentPlanSchema(t, resumeProvider.Requests())
}

func TestHistoricalDelegationCheckpointsResumeWithMatchingTools(t *testing.T) {
	for _, test := range []struct {
		name       string
		excluded   []string
		generation string
		present    []string
		absent     []string
	}{
		{name: "pre-close", excluded: []string{"subagent_close"}, generation: "close", present: []string{"subagent_plan", "subagent_review", "subagent_takeover", "subagent_retry"}, absent: []string{"subagent_close", "git_status", "git_diff"}},
		{name: "pre-retry", excluded: []string{"subagent_retry", "subagent_close"}, generation: "retry", present: []string{"subagent_plan", "subagent_review", "subagent_takeover"}, absent: []string{"subagent_retry", "subagent_close", "git_status", "git_diff"}},
		{name: "pre-takeover", excluded: []string{"subagent_takeover", "subagent_retry", "subagent_close"}, generation: "takeover", present: []string{"subagent_plan", "subagent_review"}, absent: []string{"subagent_takeover", "subagent_retry", "subagent_close", "git_status", "git_diff"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := compositionConfig(t)
			oldProvider := &blockingCheckpointProvider{FakeProvider: providertest.NewFakeProvider(), entered: make(chan struct{}, 1)}
			oldRuntime, err := Open(ctx, cfg, Options{
				Profile:           ProfileHeadless,
				DisabledToolPacks: []string{"git", "work"},
				ToolPacks:         []ToolPack{compatibilityWorkPack("legacy-work-"+test.name, test.excluded...)},
				ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
					return oldProvider, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			oldRun := oldRuntime.Service.Start(ctx, execution.Request{Prompt: "start historical checkpoint"})
			<-oldProvider.entered
			oldRun.Cancel()
			var interrupted execution.Result
			for update := range oldRun.Updates {
				if update.Result != nil {
					interrupted = *update.Result
				}
			}
			if interrupted.ExitCode != 130 || interrupted.Checkpoint == 0 {
				t.Fatalf("historical run did not persist an interrupted checkpoint: %+v", interrupted)
			}
			if err := oldRuntime.Close(ctx); err != nil {
				t.Fatal(err)
			}
			resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("resumed historical checkpoint"))
			resumedRuntime, err := Open(ctx, cfg, Options{
				Profile:  ProfileHeadless,
				ResumeID: interrupted.ID,
				ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
					return fixtureModelProvider{resumeProvider}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = resumedRuntime.Close(context.Background()) })
			var historicalGeneration string
			switch test.generation {
			case "close":
				historicalGeneration = resumedRuntime.Extensions.PreCloseGeneration()
			case "retry":
				historicalGeneration = resumedRuntime.Extensions.PreRetryGeneration()
			case "takeover":
				historicalGeneration = resumedRuntime.Extensions.PreTakeoverGeneration()
			}
			metadata, err := resumedRuntime.Service.Metadata(ctx, interrupted.ID)
			if err != nil || historicalGeneration != metadata.ToolGeneration {
				t.Fatalf("%s generation=%q checkpoint=%q err=%v", test.name, historicalGeneration, metadata.ToolGeneration, err)
			}
			result, err := resumedRuntime.Service.Execute(ctx, execution.Request{ID: interrupted.ID}, nil)
			if err != nil || result.State != "completed" || result.Text != "resumed historical checkpoint" {
				t.Fatalf("%s resume result=%+v err=%v", test.name, result, err)
			}
			assertScriptProviderTools(t, resumeProvider.Requests(), test.present, test.absent)
			assertHistoricalSubagentPlanSchema(t, resumeProvider.Requests())
		})
	}
}

type blockingCheckpointProvider struct {
	*providertest.FakeProvider
	entered chan struct{}
}

func (p *blockingCheckpointProvider) ID() string { return "openai" }

func (p *blockingCheckpointProvider) Stream(ctx context.Context, _ providers.StreamRequest) (providers.EventStream, error) {
	p.entered <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestHistoricalDelegationCheckpointRejectsUnrelatedToolMismatch(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	oldProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("saved without task_list"))
	oldRuntime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"work"},
		ToolPacks:         []ToolPack{compatibilityWorkPack("legacy-work-missing-task-list", "task_list")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{oldProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := oldRuntime.Service.Execute(ctx, execution.Request{Prompt: "save unrelated mismatch checkpoint"}, nil)
	if err != nil || first.State != "completed" {
		t.Fatalf("initial unrelated-mismatch run=%+v err=%v", first, err)
	}
	if err := oldRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}
	newRuntime, err := Open(ctx, cfg, Options{Profile: ProfileHeadless, ResumeID: first.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = newRuntime.Close(context.Background()) })
	if _, err := newRuntime.Service.Execute(ctx, execution.Request{ID: first.ID}, nil); err == nil || !strings.Contains(err.Error(), "tool generation differs from checkpoint") {
		t.Fatalf("unrelated tool mismatch was accepted: %v", err)
	}
}

func preTakeoverWorkPack(id string) ToolPack {
	return compatibilityWorkPack(id, "subagent_takeover", "subagent_retry", "subagent_close")
}

func preSubagentSchemasWorkPack(id string, excluded ...string) ToolPack {
	omitted := make(map[string]bool, len(excluded))
	for _, name := range excluded {
		omitted[name] = true
	}
	return ToolPack{ID: id, Register: func(ctx context.Context, registry *tools.Registry, pack ToolPackContext) error {
		legacy := tools.NewRegistry()
		defer func() { _ = legacy.Close(ctx) }()
		if err := pack.Work.Register(legacy); err != nil {
			return err
		}
		descriptors, _ := execution.RestorePreSubagentSchemasDescriptors(legacy.List())
		for _, descriptor := range descriptors {
			if omitted[descriptor.Name] {
				continue
			}
			_, handler, ok := legacy.Get(descriptor.Name)
			if !ok {
				return errors.New("legacy work handler disappeared during composition")
			}
			if err := registry.Add(descriptor, handler); err != nil {
				return err
			}
		}
		return nil
	}}
}

func preAlternativeGroupWorkPack(id string) ToolPack {
	return ToolPack{ID: id, Register: func(ctx context.Context, registry *tools.Registry, pack ToolPackContext) error {
		legacy := tools.NewRegistry()
		defer func() { _ = legacy.Close(ctx) }()
		if err := pack.Work.Register(legacy); err != nil {
			return err
		}
		descriptors, changed := execution.RestorePreAlternativeGroupDescriptors(legacy.List())
		if !changed {
			return errors.New("alternative group compatibility descriptor was not restored")
		}
		for _, descriptor := range descriptors {
			_, handler, ok := legacy.Get(descriptor.Name)
			if !ok {
				return errors.New("legacy work handler disappeared during composition")
			}
			if err := registry.Add(descriptor, handler); err != nil {
				return err
			}
		}
		return nil
	}}
}

func compatibilityWorkPack(id string, excluded ...string) ToolPack {
	omitted := make(map[string]bool, len(excluded))
	for _, name := range excluded {
		omitted[name] = true
	}
	return ToolPack{ID: id, Register: func(ctx context.Context, registry *tools.Registry, pack ToolPackContext) error {
		legacy := tools.NewRegistry()
		defer func() { _ = legacy.Close(ctx) }()
		if err := pack.Work.Register(legacy); err != nil {
			return err
		}
		descriptors, _ := execution.RestorePreSubagentSchemasDescriptors(legacy.List())
		for _, descriptor := range descriptors {
			if omitted[descriptor.Name] {
				continue
			}
			if descriptor.Name == "subagent_plan" {
				descriptor.InputSchema = json.RawMessage(historicalSubagentPlanSchema)
			}
			_, handler, ok := legacy.Get(descriptor.Name)
			if !ok {
				return errors.New("legacy work handler disappeared during composition")
			}
			if err := registry.Add(descriptor, handler); err != nil {
				return err
			}
		}
		return nil
	}}
}

func preRetryWorkPack(id string) ToolPack {
	return compatibilityWorkPack(id, "subagent_retry", "subagent_close")
}

func assertScriptProviderTools(t *testing.T, requests []providers.StreamRequest, present, absent []string) {
	t.Helper()
	if len(requests) == 0 {
		t.Fatal("expected at least one provider request on resume")
	}
	seen := make(map[string]bool, len(requests[0].Context.Tools))
	for _, tool := range requests[0].Context.Tools {
		seen[tool.Name] = true
	}
	for _, name := range present {
		if !seen[name] {
			t.Errorf("resumed provider request omitted %s", name)
		}
	}
	for _, name := range absent {
		if seen[name] {
			t.Errorf("resumed provider request unexpectedly included %s", name)
		}
	}
}

func assertHistoricalSubagentPlanSchema(t *testing.T, requests []providers.StreamRequest) {
	t.Helper()
	if len(requests) == 0 {
		t.Fatal("expected at least one provider request on resume")
	}
	for _, tool := range requests[0].Context.Tools {
		if tool.Name == "subagent_plan" {
			if string(tool.InputSchema) != historicalSubagentPlanSchema {
				t.Fatalf("resumed subagent_plan schema = %s, want historical schema without optional", tool.InputSchema)
			}
			return
		}
	}
	t.Fatal("resumed provider request omitted subagent_plan")
}

func registerToolPacks(ctx context.Context, registry *tools.Registry, inputs ToolPackContext, custom []ToolPack, disabled []string) error {
	selection, err := selectToolPacks(custom, disabled)
	if err != nil {
		return err
	}
	return installToolPacks(ctx, registry, inputs, selection)
}

func TestPreSubagentSchemasCheckpointResumesWithHistoricalDescriptors(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}

	firstProvider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("write_file", `{"path":"pre-subagent-schemas.txt","content":"resumed ok"}`),
	)
	oldRuntime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"work"},
		ToolPacks:         []ToolPack{preSubagentSchemasWorkPack("legacy-work-pre-subagent-schemas")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{firstProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	oldGen := oldRuntime.Extensions.ToolGeneration()

	first, err := oldRuntime.Service.Execute(ctx, execution.Request{Prompt: "write pre-subagent-schemas file"}, nil)
	if err != nil || first.State != "waiting_approval" || first.Approval == nil {
		t.Fatalf("initial run state=%q approval=%+v err=%v", first.State, first.Approval, err)
	}
	if err := oldRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}

	resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("pre-subagent-schemas resumed cleanly"))
	newRuntime, err := Open(ctx, cfg, Options{
		Profile:  ProfileHeadless,
		ResumeID: first.ID,
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{resumeProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = newRuntime.Close(context.Background()) })

	if got := newRuntime.Extensions.PreSubagentSchemasGeneration(); got != oldGen {
		t.Fatalf("PreSubagentSchemasGeneration() = %q, want %q", got, oldGen)
	}
	if newRuntime.Service.PreSubagentSchemasGenerationSource == nil || newRuntime.Service.PreSubagentSchemasGenerationSource() != oldGen {
		t.Fatalf("PreSubagentSchemasGenerationSource() mismatch: want %q", oldGen)
	}

	resumed, err := newRuntime.Service.Execute(ctx, execution.Request{
		ID:      first.ID,
		Approve: first.Approval.ID,
	}, nil)
	if err != nil || resumed.State != "completed" || resumed.Text != "pre-subagent-schemas resumed cleanly" {
		t.Fatalf("resumed result=%+v err=%v", resumed, err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Paths.Workspace, "pre-subagent-schemas.txt"))
	if err != nil || string(data) != "resumed ok" {
		t.Fatalf("approved write_file did not apply on resume: %q %v", data, err)
	}
	reqs := resumeProvider.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected provider request on resume")
	}
	foundList := false
	for _, tool := range reqs[0].Context.Tools {
		if tool.Name == "subagent_list" {
			foundList = true
			if !strings.Contains(string(tool.InputSchema), `"prompt"`) {
				t.Fatalf("resumed checkpoint advertised upgraded subagent_list schema %s instead of historical schema", tool.InputSchema)
			}
		}
	}
	if !foundList {
		t.Fatal("resumed provider request omitted subagent_list")
	}
}

func TestPreAlternativeGroupCheckpointResumesWithHistoricalTools(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	firstProvider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("write_file", `{"path":"pre-alternative-group.txt","content":"resumed ok"}`),
	)
	oldRuntime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"work"},
		ToolPacks:         []ToolPack{preAlternativeGroupWorkPack("legacy-work-pre-alternative-group")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{firstProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	oldGeneration := oldRuntime.Extensions.ToolGeneration()
	first, err := oldRuntime.Service.Execute(ctx, execution.Request{Prompt: "write pre-alternative-group file"}, nil)
	if err != nil || first.State != "waiting_approval" || first.Approval == nil {
		t.Fatalf("initial run state=%q approval=%+v err=%v", first.State, first.Approval, err)
	}
	if err := oldRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}

	resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("pre-alternative-group resumed cleanly"))
	newRuntime, err := Open(ctx, cfg, Options{
		Profile:  ProfileHeadless,
		ResumeID: first.ID,
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{resumeProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = newRuntime.Close(context.Background()) })
	if got := newRuntime.Extensions.PreAlternativeGroupGeneration(); got != oldGeneration {
		t.Fatalf("PreAlternativeGroupGeneration() = %q, want %q", got, oldGeneration)
	}
	if newRuntime.Service.PreAlternativeGroupGenerationSource == nil || newRuntime.Service.PreAlternativeGroupGenerationSource() != oldGeneration {
		t.Fatalf("PreAlternativeGroupGenerationSource() mismatch: want %q", oldGeneration)
	}

	resumed, err := newRuntime.Service.Execute(ctx, execution.Request{ID: first.ID, Approve: first.Approval.ID}, nil)
	if err != nil || resumed.State != "completed" || resumed.Text != "pre-alternative-group resumed cleanly" {
		t.Fatalf("resumed result=%+v err=%v", resumed, err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Paths.Workspace, "pre-alternative-group.txt"))
	if err != nil || string(data) != "resumed ok" {
		t.Fatalf("approved write_file did not apply on resume: %q %v", data, err)
	}
	reqs := resumeProvider.Requests()
	assertScriptProviderTools(t, reqs, []string{"git_diff", "subagent_plan"}, nil)
	for _, tool := range reqs[0].Context.Tools {
		if tool.Name != "subagent_plan" {
			continue
		}
		var schema struct {
			Properties map[string]struct {
				Items struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"items"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		if _, ok := schema.Properties["nodes"].Items.Properties["alternative_group"]; ok {
			t.Fatal("resumed checkpoint advertised alternative_group to the historical provider request")
		}
		return
	}
	t.Fatal("resumed provider request omitted subagent_plan")
}
