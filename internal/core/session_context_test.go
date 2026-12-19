package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/tools"
)

const contextModeSummary = "## Decisions and evidence\nReviewed code evidence and verified findings.\n\n## Outcomes and open questions\nInspection reported; ready for follow-up."

func TestAutomaticSessionContextSurvivesRestart(t *testing.T) {
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 48000, Source: "test"}
	ctx := context.Background()
	verbose := strings.Repeat("verbose result to archive in the durable transcript. ", 2700)
	var attachment bytes.Buffer
	if err := png.Encode(&attachment, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	imagePath := filepath.Join(cfg.Paths.Workspace, "sample.png")
	if err := os.WriteFile(imagePath, attachment.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	firstProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn(verbose), agenttest.TextTurn(contextModeSummary))
	runtime := openContextRuntime(t, ctx, cfg, imageContextProvider{namedProvider{firstProvider}}, core.Options{Profile: core.ProfileHeadless})
	var readings []execution.ContextUsage
	observed := execution.WithContextUsage(ctx, func(usage execution.ContextUsage) { readings = append(readings, usage) })
	first, err := runtime.Service.Execute(observed, execution.Request{Prompt: "inspect the code", ImagePaths: []string{"sample.png"}}, nil)
	if err != nil || first.Text != verbose {
		t.Fatalf("main response changed: %q %v", first.State, err)
	}
	requests := firstProvider.Requests()
	if len(readings) < 3 || !readings[0].Estimated || readings[0].CounterVersion == "" ||
		readings[0].ContextTokens <= 0 || readings[1].InputTokens <= readings[0].InputTokens ||
		readings[len(readings)-1].InputTokens >= readings[1].InputTokens {
		t.Fatalf("expected input, completed checkpoint and smaller compacted context, got %+v", readings)
	}
	if len(requests) != 2 || len(requests[1].Context.Tools) != 0 ||
		requests[1].Options.SessionID == requests[0].Options.SessionID ||
		!strings.HasPrefix(requests[1].Options.SessionID, "compaction-") {
		t.Fatal("summary did not use an isolated inference thread")
	}
	rootScope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: first.SessionID}
	manifest, err := runtime.Service.ContextArchive.GetManifest(ctx, rootScope)
	if err != nil || manifest.Boundary.PrefixCount != 2 || len(manifest.SegmentIDs) == 0 {
		t.Fatalf("missing durable Context Mode manifest: %+v %v", manifest, err)
	}
	memory, err := runtime.Service.SessionMemory.Read(ctx, first.SessionID)
	if err != nil || memory.Projection.Count != 2 {
		t.Fatalf("missing durable projection mirror: %+v %v", memory, err)
	}
	files, err := filepath.Glob(filepath.Join(cfg.Paths.Data, "sessions", "*", "context.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one context.md: %v %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil || !strings.Contains(string(data), contextModeSummary) {
		t.Fatalf("context.md missing Context Mode summary: %q %v", data, err)
	}
	raw, err := runtime.Service.Store.Load(ctx, first.ID)
	if err != nil || raw.Agent.Transcript[1].Content[0].Text != verbose {
		t.Fatal("automatic compaction changed the durable transcript", err)
	}
	closeRuntime(t, runtime)
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(imagePath); err != nil {
		t.Fatal(err)
	}

	secondProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("continued"))
	runtime = openContextRuntime(t, ctx, cfg, namedProvider{secondProvider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, runtime)
	second, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "verify the result", ContinueFrom: first.ID}, nil)
	if err != nil || second.SessionID != first.SessionID || second.Text != "continued" {
		t.Fatalf("continuation: %+v %v", second, err)
	}
	if restored, err := os.ReadFile(files[0]); err != nil || !strings.Contains(string(restored), contextModeSummary) {
		t.Fatalf("context.md was not restored from the durable manifest: %v", err)
	}
	messages := secondProvider.Requests()[0].Context.Messages
	if len(messages) != 2 || !strings.Contains(messages[0].Content[0].Text, contextModeSummary) || messages[1].Content[0].Text != "verify the result" {
		t.Fatalf("continuation did not use the durable Context Mode projection: %+v", messages)
	}
}

type imageContextProvider struct{ namedProvider }

func (imageContextProvider) Capabilities(string) providers.Capabilities {
	return providers.Capabilities{Streaming: true, Vision: true}
}

type blockedSummaryProvider struct {
	namedProvider
	started  chan struct{}
	finished chan struct{}
}

func (p blockedSummaryProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	if !strings.HasPrefix(request.Options.SessionID, "compaction-") {
		return p.namedProvider.Stream(ctx, request)
	}
	close(p.started)
	defer close(p.finished)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestInteractiveSessionDoesNotWaitForBackgroundSummary(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 48000, Source: "test"}
	provider := blockedSummaryProvider{
		namedProvider: namedProvider{agenttest.NewScriptProvider(t, agenttest.TextTurn(strings.Repeat("long output ", 14000)))},
		started:       make(chan struct{}), finished: make(chan struct{}),
	}
	runtime := openContextRuntime(t, ctx, cfg, provider, core.Options{})
	defer closeRuntime(t, runtime)
	stream := runtime.Service.Start(ctx, execution.Request{Prompt: "inspect"})
	for update := range stream.Updates {
		if update.Result != nil && update.Result.ExitCode != 0 {
			t.Fatalf("interactive turn failed: %v", update.Error)
		}
	}
	select {
	case <-provider.started:
	case <-ctx.Done():
		t.Fatal("automatic summary never started")
	}
	select {
	case <-provider.finished:
		t.Fatal("summary ended with the originating turn")
	default:
	}
	if err := runtime.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-provider.finished:
	default:
		t.Fatal("runtime closed while summarizer was still running")
	}
}

func TestSessionNotesAreSharedWithChildrenAndIsolatedFromOtherSessions(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	provider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("session_context_note", `{"note":"root handoff fact"}`),
		agenttest.TextTurn("noted"),
		agenttest.ToolTurn("session_context_note", `{"note":"child handoff fact"}`),
		agenttest.TextTurn("done"),
		agenttest.TextTurn("isolated"),
	)
	runtime := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{})
	defer closeRuntime(t, runtime)
	parent, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "remember this"}, nil)
	if err != nil || parent.ExitCode != 0 {
		t.Fatal(parent, err)
	}
	child, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "use the handoff", ParentID: parent.ID}, nil)
	if err != nil || child.ExitCode != 0 || child.SessionID == parent.SessionID {
		t.Fatal(child, err)
	}
	memory, err := runtime.Service.SessionMemory.Read(ctx, parent.SessionID)
	if err != nil || !strings.Contains(memory.Markdown, "root handoff fact") || !strings.Contains(memory.Markdown, "child handoff fact") {
		t.Fatalf("notes did not share the main session: %+v %v", memory, err)
	}
	if _, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "different conversation"}, nil); err != nil {
		t.Fatal(err)
	}
	requests := provider.Requests()
	if !strings.Contains(requests[2].Context.Messages[0].Content[0].Text, "root handoff fact") ||
		!strings.Contains(requests[3].Context.Messages[0].Content[0].Text, "child handoff fact") ||
		requests[4].Context.Messages[0].Content[0].Text != "different conversation" {
		t.Fatal("inference received incorrect session scope")
	}
}

func TestCheckpointBeforeSessionContextToolStillResumesApproval(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	first := namedProvider{agenttest.NewScriptProvider(t, agenttest.ToolTurn("write_file", `{"path":"approved.txt","content":"done"}`))}
	runtime := openContextRuntime(t, ctx, cfg, first, core.Options{DisabledToolPacks: []string{"session-context"}})
	result, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "write the file"}, nil)
	if err != nil || result.Approval == nil {
		t.Fatal(result, err)
	}
	closeRuntime(t, runtime)

	resume := agenttest.NewScriptProvider(t, agenttest.TextTurn("approved"))
	runtime = openContextRuntime(t, ctx, cfg, namedProvider{resume}, core.Options{ResumeID: result.ID})
	defer closeRuntime(t, runtime)
	next, err := runtime.Service.Execute(ctx, execution.Request{ID: result.ID, Approve: result.Approval.ID}, nil)
	if err != nil || next.ExitCode != 0 {
		t.Fatal(next, err)
	}
	for _, request := range resume.Requests() {
		for _, tool := range request.Context.Tools {
			if tool.Name == execution.SessionContextNote {
				t.Fatal("new context tool leaked into the legacy approval generation")
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(cfg.Paths.Workspace, "approved.txt")); string(data) != "done" || err != nil {
		t.Fatalf("approved effect failed: %q %v", data, err)
	}
}

func openContextRuntime(t *testing.T, ctx context.Context, cfg config.Resolved, provider providers.Provider, options core.Options) *core.Runtime {
	t.Helper()
	options.ProviderFactory = func(context.Context, config.Resolved) (providers.Provider, error) { return provider, nil }
	runtime, err := core.Open(ctx, cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func TestOverBudgetToolExchangeIsCompactedAtRequestBoundary(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 18000, Source: "test"}
	evidence := strings.Repeat("large unneeded output ", 2400)
	if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "evidence.txt"), []byte(evidence), 0600); err != nil {
		t.Fatal(err)
	}
	provider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("read_file", `{"path":"evidence.txt"}`),
		agenttest.TextTurn(contextModeSummary),
		agenttest.TextTurn("verified"),
	)
	runtime := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "inspect this file"}, nil)
	if err != nil || result.ExitCode != 0 || result.Text != "verified" {
		t.Fatalf("active tool exchange could not continue: %+v %v", result, err)
	}
	requests := provider.Requests()
	if len(requests) != 3 || !strings.HasPrefix(requests[1].Options.SessionID, "compaction-") {
		t.Fatalf("expected initial turn, one urgent compaction, and final turn; got %d requests", len(requests))
	}
	last := requests[2].Context.Messages
	if len(last) != 2 || !strings.Contains(last[0].Content[0].Text, contextModeSummary) || last[1].Content[0].Text != "inspect this file" {
		t.Fatalf("active objective or summary was missing at the next request: %+v", last)
	}
	ops, err := runtime.Service.Store.Operations(ctx, result.ID)
	if err != nil || len(ops) != 1 || ops[0].ToolName != "read_file" {
		t.Fatalf("tool was replayed or lost from operation journal: %v %v", ops, err)
	}
}

func TestInvalidManualSummaryDoesNotReplaceCheckpoint(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 128000, Source: "test"}
	runtime := open(t, cfg,
		agenttest.TextTurn(strings.Repeat("prefix inspection finding. ", 650)),
		agenttest.TextTurn(strings.Repeat("recent intact tail finding. ", 2600)),
		agenttest.TextTurn("invalid summary"),
	)
	defer closeRuntime(t, runtime)
	first, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "inspect"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "continue", ContinueFrom: first.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, err := runtime.Service.Store.Load(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Service.Compact(ctx, result.ID); err == nil {
		t.Fatal("manual compaction accepted a malformed summary")
	}
	after, err := runtime.Service.Store.Load(ctx, result.ID)
	if err != nil || after.Version != result.Checkpoint || len(after.Agent.Transcript) != len(before.Agent.Transcript) {
		t.Fatal("failed summary changed checkpoint", err)
	}
}

type delayedCompactionProvider struct{ namedProvider }

func (p delayedCompactionProvider) Stream(ctx context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	if strings.HasPrefix(req.Options.SessionID, "compaction-") {
		select {
		case <-time.After(11 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return p.namedProvider.Stream(ctx, req)
}

func TestHeadlessSummaryCanOutliveRunFinalizationDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 48000, Source: "test"}
	runtime := openContextRuntime(t, ctx, cfg, delayedCompactionProvider{namedProvider{agenttest.NewScriptProvider(t,
		agenttest.TextTurn(strings.Repeat("verbose result to archive in the transcript. ", 3100)),
		agenttest.TextTurn(contextModeSummary),
	)}}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "inspect"}, nil)
	if err != nil || result.State != "completed" || result.ExitCode != 0 {
		t.Fatalf("expected completed run despite summary delay: %s %v", result.State, err)
	}
	sessions, err := runtime.Service.Sessions(ctx, 0, 10)
	if err != nil || len(sessions) != 1 || sessions[0].State != "completed" {
		t.Fatalf("terminal state was not indexed: %v %v", sessions, err)
	}
	memory, err := runtime.Service.SessionMemory.Read(ctx, result.SessionID)
	if err != nil || !strings.Contains(memory.Markdown, contextModeSummary) {
		t.Fatalf("headless run lost the summary: %v", err)
	}
}

func TestHistoricalRunCannotReplaceCurrentSessionContext(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 64000, Source: "test"}
	runtime := openContextRuntime(t, ctx, cfg, namedProvider{agenttest.NewScriptProvider(t,
		agenttest.TextTurn(strings.Repeat("old goal evidence archived beyond tail. ", 1600)),
		agenttest.TextTurn(strings.Repeat("new goal evidence retained in intact tail. ", 1800)),
		agenttest.TextTurn(contextModeSummary),
	)}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, runtime)
	old, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "old goal"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "new goal", ContinueFrom: old.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, err := runtime.Service.SessionMemory.Read(ctx, newer.SessionID)
	if err != nil || before.HeadRun != newer.ID || before.Projection.Count != 3 {
		t.Fatalf("missing current session context (expected prefix 3 preserving >=20k tail): %+v %v", before, err)
	}
	if err := runtime.Service.Compact(ctx, old.ID); err == nil || !strings.Contains(err.Error(), "outside the current session history") {
		t.Fatalf("historical compaction was not rejected: %v", err)
	}
	if _, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "diverge", ContinueFrom: old.ID}, nil); err == nil || !strings.Contains(err.Error(), "create a branch") {
		t.Fatalf("historical continuation was not directed to a branch: %v", err)
	}
	after, err := runtime.Service.SessionMemory.Read(ctx, newer.SessionID)
	if err != nil || before != after {
		t.Fatalf("historical actions changed the latest memory: before %+v after %+v, %v", before, after, err)
	}
}

type unavailableContextMirror struct{}

func (unavailableContextMirror) WriteContext(context.Context, string, string) error {
	return os.ErrPermission
}

type checkpointWriteFault struct {
	execution.ExecutionStore
	fail bool
}

func (f *checkpointWriteFault) Save(ctx context.Context, id string, version uint64, state agent.Snapshot) error {
	if f.fail {
		f.fail = false
		return errors.New("injected snapshot write failure")
	}
	return f.ExecutionStore.Save(ctx, id, version, state)
}

type archiveWriteFault struct {
	summarizer.Store
	failVersion uint64
}

func (f *archiveWriteFault) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	if bucket == "compactions" && version == f.failVersion {
		f.failVersion = 0
		return errors.New("injected archive update failure")
	}
	return f.Store.CAS(ctx, bucket, key, version, value)
}

func TestManualCompactionRecoversAcrossDurableWrites(t *testing.T) {
	for _, phase := range []string{"published", "checkpoint", "archive", "mirror"} {
		t.Run(phase, func(t *testing.T) {
			cfg := configuration(t)
			cfg.Values["limits.context_tokens"] = config.Value{Value: 128000, Source: "test"}
			ctx := context.Background()
			firstProvider := agenttest.NewScriptProvider(t,
				agenttest.TextTurn(strings.Repeat("prefix inspection finding. ", 650)),
				agenttest.TextTurn(strings.Repeat("recent intact tail finding. ", 2600)),
				agenttest.TextTurn(contextModeSummary),
			)
			runtime := openContextRuntime(t, ctx, cfg, namedProvider{firstProvider}, core.Options{Profile: core.ProfileHeadless})
			first, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "inspect"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "continue inspection", ContinueFrom: first.ID}, nil)
			if err != nil {
				t.Fatal(err)
			}
			before, err := runtime.Service.Store.Load(ctx, result.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "checkpoint":
				runtime.Service.Store = &checkpointWriteFault{ExecutionStore: runtime.Service.Store, fail: true}
			case "published":
				runtime.Service.SessionMemory.Store = &archiveWriteFault{Store: runtime.Service.SessionMemory.Store, failVersion: 1}
			case "archive":
				runtime.Service.SessionMemory.Store = &archiveWriteFault{Store: runtime.Service.SessionMemory.Store, failVersion: 2}
			case "mirror":
				runtime.Service.SessionMemory.File = unavailableContextMirror{}
			}
			err = runtime.Service.Compact(ctx, result.ID)
			if (err != nil) != (phase != "mirror") {
				t.Fatalf("unexpected result at %s: %v", phase, err)
			}
			closeRuntime(t, runtime)

			nextProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("continuation"))
			runtime = openContextRuntime(t, ctx, cfg, namedProvider{nextProvider}, core.Options{Profile: core.ProfileHeadless})
			defer closeRuntime(t, runtime)
			// The canonical projection already covers the original checkpoint.
			// The next run can advance while the archived rewrite is retried.
			if phase == "checkpoint" {
				if _, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "continue", ContinueFrom: result.ID}, nil); err != nil {
					t.Fatal(err)
				}
			}
			res, err := runtime.Service.CompactWithResult(ctx, result.ID)
			if err != nil {
				t.Fatal("retry should resume the same compaction", err)
			}
			snapshot, err := runtime.Service.Store.Load(ctx, result.ID)
			if err != nil {
				t.Fatal(err)
			}
			// [marker] + intact tail selected by 20k tail protection
			if res.TailStart <= 0 || res.TailStart >= len(before.Agent.Transcript) {
				t.Fatalf("unexpected TailStart %d for transcript length %d: %+v", res.TailStart, len(before.Agent.Transcript), res)
			}
			expectedTail := before.Agent.Transcript[res.TailStart:]
			wantLen := 1 + len(expectedTail)
			if snapshot.Version != result.Checkpoint+1 || len(snapshot.Agent.Transcript) != wantLen {
				t.Fatalf("expected checkpoint %d and %d messages ([marker]+tail), found version %d and %d messages", result.Checkpoint+1, wantLen, snapshot.Version, len(snapshot.Agent.Transcript))
			}
			if summarizer.DigestMessages(snapshot.Agent.Transcript[1:]) != summarizer.DigestMessages(expectedTail) {
				t.Fatalf("preserved tail was altered across %s recovery", phase)
			}
			archives, err := runtime.Service.Records.List(ctx, "compactions")
			if err != nil || len(archives) != 1 {
				t.Fatal("expected a single durable compaction archive", err)
			}
			var archive struct{ State string }
			if err := json.Unmarshal(archives[0].Data, &archive); err != nil || archive.State != "committed" {
				t.Fatalf("archive was not finalized: %+v %v", archive, err)
			}
			if phase != "checkpoint" {
				if _, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "continue", ContinueFrom: result.ID}, nil); err != nil {
					t.Fatal(err)
				}
			}
			requests := nextProvider.Requests()
			if len(requests) != 1 || !strings.Contains(requests[0].Context.Messages[0].Content[0].Text, contextModeSummary) {
				t.Fatalf("retry re-ran inference or lost compacted context: got %d requests", len(requests))
			}
		})
	}
}

type contextThresholdProvider struct {
	namedProvider
	threshold int64
}

func (p contextThresholdProvider) Stream(ctx context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	if len(p.Requests()) == 0 {
		counter := summarizer.NewLocalCounter(req.Model.ID, summarizer.DefaultBudgetPolicy())
		base := counter.CountContext(req.Context)
		// First turn emits an eligible prefix (~4k tokens); second turn keeps >=20k
		// intact tail and pushes total across the 60% threshold thanks to the large
		// advertised tool schema.
		secondTokens := max(int64(21000), p.threshold-base-4000+200)
		p.AppendTurns(
			agenttest.TextTurn(strings.Repeat("prefix findings ", 1000)),
			agenttest.TextTurn(strings.Repeat("tail ", int(secondTokens))),
			agenttest.TextTurn(contextModeSummary),
		)
	}
	return p.namedProvider.Stream(ctx, req)
}

func TestCompletedWindowIncludesAdvertisedToolSchemas(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 64000, Source: "test"}
	provider := contextThresholdProvider{namedProvider{agenttest.NewScriptProvider(t)}, 38400}
	pack := core.ToolPack{ID: "large-schema", Register: func(_ context.Context, r *tools.Registry, _ core.ToolPackContext) error {
		return r.Add(tools.ToolDescriptor{Name: "measure_large_schema", Description: strings.Repeat("schema content ", 600)},
			tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
				return tools.ToolResponse{}, nil
			}))
	}}
	runtime := openContextRuntime(t, ctx, cfg, provider, core.Options{Profile: core.ProfileHeadless, ToolPacks: []core.ToolPack{pack}})
	defer closeRuntime(t, runtime)
	first, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "inspect prefix"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "inspect tail", ContinueFrom: first.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	memory, err := runtime.Service.SessionMemory.Read(ctx, result.SessionID)
	if err != nil || memory.Projection.Count != 3 {
		t.Fatalf("completed forecast missed compaction at the measured threshold: %+v %v", memory, err)
	}
}

func TestChildCompactionKeepsItsProjectionPrivate(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "large.txt"), []byte(strings.Repeat("large unneeded output ", 2400)), 0600); err != nil {
		t.Fatal(err)
	}
	// Keep the parent's short transcript below its own compaction threshold;
	// reopen with the child limit to exercise only the child's projection.
	parentCfg := cfg
	parentCfg.Values["limits.context_tokens"] = config.Value{Value: 24000, Source: "test"}
	parentRuntime := openContextRuntime(t, ctx, parentCfg, namedProvider{agenttest.NewScriptProvider(t,
		agenttest.TextTurn("root complete"),
	)}, core.Options{Profile: core.ProfileHeadless})
	parent, err := parentRuntime.Service.Execute(ctx, execution.Request{Prompt: "root task"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := parentRuntime.Service.SessionMemory.Note(ctx, parent.SessionID, "root handoff fact"); err != nil {
		t.Fatal(err)
	}
	closeRuntime(t, parentRuntime)

	cfg.Values["limits.context_tokens"] = config.Value{Value: 18000, Source: "test"}
	provider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("read_file", `{"path":"large.txt"}`),
		agenttest.TextTurn(contextModeSummary),
		agenttest.TextTurn("child verified"),
	)
	runtime := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, runtime)
	before, err := runtime.Service.SessionMemory.Read(ctx, parent.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	child, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "inspect child file", ParentID: parent.ID}, nil)
	if err != nil || child.Text != "child verified" {
		t.Fatalf("child failed to compact an over-budget request: %+v %v", child, err)
	}
	after, err := runtime.Service.SessionMemory.Read(ctx, parent.SessionID)
	if err != nil || before != after {
		t.Fatal("child projection changed canonical root memory", err)
	}
	private, err := runtime.Service.SessionMemory.ReadPrivate(ctx, child.ID)
	if err != nil || private.Projection.Count == 0 {
		t.Fatal("child has no private projection", err)
	}
	checkpoint, err := runtime.Service.Store.Load(ctx, child.ID)
	if err != nil || !private.Projection.Matches(checkpoint.Agent.Transcript) {
		t.Fatalf("child projection does not cover its own transcript: %+v %v", private.Projection, err)
	}
	childScope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: parent.SessionID, PrivateRunID: child.ID}
	childManifest, err := runtime.Service.ContextArchive.GetManifest(ctx, childScope)
	if err != nil || childManifest.Boundary.PrefixCount == 0 {
		t.Fatalf("child has no private Context Mode manifest: %+v %v", childManifest, err)
	}
	requests := provider.Requests()
	if len(requests) != 3 || !strings.HasPrefix(requests[1].Options.SessionID, "compaction-") ||
		requests[1].Options.SessionID == requests[0].Options.SessionID {
		t.Fatalf("child did not use an isolated compaction thread: %+v", requests)
	}
	last := requests[2].Context.Messages
	if len(last) != 2 || !strings.Contains(last[0].Content[0].Text, "root handoff fact") ||
		!strings.Contains(last[0].Content[0].Text, contextModeSummary) || last[1].Content[0].Text != "inspect child file" {
		t.Fatalf("child lost its task, shared notes or compacted evidence: %+v", last)
	}
}

type blockedContinuationProvider struct {
	namedProvider
	started chan struct{}
	release chan struct{}
}

func (p blockedContinuationProvider) Stream(ctx context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	close(p.started)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.release:
		return p.namedProvider.Stream(ctx, req)
	}
}

func TestConcurrentContinuationsKeepTheWinningSessionHead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := configuration(t)
	original := open(t, cfg, agenttest.TextTurn("root complete"))
	first, err := original.Service.Execute(ctx, execution.Request{Prompt: "root task"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	closeRuntime(t, original)

	blocked := blockedContinuationProvider{
		namedProvider: namedProvider{agenttest.NewScriptProvider(t, agenttest.TextTurn("parallel complete"))},
		started:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	parallel := openContextRuntime(t, ctx, cfg, blocked, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, parallel)
	stream := parallel.Service.Start(ctx, execution.Request{Prompt: "parallel task", ContinueFrom: first.ID})
	select {
	case <-blocked.started:
	case <-ctx.Done():
		t.Fatal("parallel run never entered inference")
	}
	current := open(t, cfg, agenttest.TextTurn("current complete"))
	defer closeRuntime(t, current)
	winner, err := current.Service.Execute(ctx, execution.Request{Prompt: "current task", ContinueFrom: first.ID}, nil)
	if err != nil || winner.State != "completed" {
		t.Fatalf("current run did not complete: %s %v", winner.State, err)
	}
	close(blocked.release)
	var loser execution.Result
	for update := range stream.Updates {
		if update.Result != nil {
			loser = *update.Result
			if update.Error != nil {
				t.Fatal(update.Error)
			}
		}
	}
	if loser.State != "completed" {
		t.Fatalf("parallel run did not complete: %s", loser.State)
	}
	memory, err := current.Service.SessionMemory.Read(ctx, first.SessionID)
	if err != nil || memory.HeadRun != winner.ID {
		t.Fatalf("parallel completion replaced the session head: %q %v", memory.HeadRun, err)
	}
	inspection, err := core.Open(ctx, cfg, core.Options{Profile: core.ProfileInspection})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, inspection)
	sessions, err := inspection.Service.Sessions(ctx, 0, 10)
	if err != nil || len(sessions) != 1 || sessions[0].ID != winner.ID {
		t.Fatalf("session selection exposed the losing continuation: %+v %v", sessions, err)
	}
}

func TestLegacySessionHeadUsesCheckpointCompletionOnReplay(t *testing.T) {
	ctx := context.Background()
	runtime := open(t, configuration(t), agenttest.TextTurn("old answer"), agenttest.TextTurn("new answer"))
	defer closeRuntime(t, runtime)
	old, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "old"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	newest, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "new", ContinueFrom: old.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	memory, err := runtime.Service.SessionMemory.Read(ctx, newest.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	memory.HeadRun = ""
	if err := runtime.Service.SessionMemory.Commit(ctx, newest.SessionID, memory); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Service.Execute(ctx, execution.Request{ID: old.ID}, nil); err != nil {
		t.Fatal(err)
	}
	memory, err = runtime.Service.SessionMemory.Read(ctx, newest.SessionID)
	if err != nil || memory.HeadRun != newest.ID {
		t.Fatalf("historical replay took over a legacy session: %q %v", memory.HeadRun, err)
	}
}

func TestAutomaticCompactionAcceptsSummaryOver5000Bytes(t *testing.T) {
	ctx := context.Background()
	verbose := strings.Repeat("verbose result to archive in the durable transcript. ", 2700)
	oversized := contextModeSummary + "\n" + strings.Repeat("😀", 1300)
	provider := agenttest.NewScriptProvider(t, agenttest.TextTurn(verbose), agenttest.TextTurn(oversized))
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 48000, Source: "test"}
	cfg.Values["model"] = config.Value{Value: "gpt-6-luna", Source: "test"}
	runtime := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "inspect"}, nil)
	if err != nil || result.Text != verbose {
		t.Fatalf("main response changed: %v", err)
	}
	rootScope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: result.SessionID}
	manifest, err := runtime.Service.ContextArchive.GetManifest(ctx, rootScope)
	if err != nil || manifest.Boundary.PrefixCount != 2 || !strings.Contains(manifest.Summary.Content(), strings.Repeat("😀", 1300)) {
		t.Fatalf("summary over 5000 bytes was not published in manifest: coverage=%d err=%v", manifest.Boundary.PrefixCount, err)
	}
	memory, err := runtime.Service.SessionMemory.Read(ctx, result.SessionID)
	if err != nil || memory.Projection.Count != 2 || !strings.Contains(memory.Markdown, strings.Repeat("😀", 1300)) {
		t.Fatalf("summary over 5000 bytes was not published in mirror: coverage=%d err=%v", memory.Projection.Count, err)
	}
	requests := provider.Requests()
	for _, request := range requests {
		if request.Model.ID != "gpt-6-luna" {
			t.Fatalf("unexpected model %q", request.Model.ID)
		}
	}
	if len(requests) != 2 {
		t.Fatalf("expected one summary request, got %d provider requests", len(requests))
	}
}
