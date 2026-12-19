package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/agent/compaction"
	"github.com/diasYuri/y/pkg/ai"
)

func buildLongConversationTurns(prefixNeedle, tailNeedle string) (string, []agenttest.ScriptedTurn) {
	// Prefix turn (~5k tokens) + tail turn (~21k tokens) so the prefix is
	// clearly eligible while preserving >= 20,000 intact tail tokens.
	prefixBody := prefixNeedle + " " + strings.Repeat("archived prefix finding detail. ", 650)
	tailBody := tailNeedle + " " + strings.Repeat("intact recent conversation detail. ", 2600)
	return "initial request", []agenttest.ScriptedTurn{
		agenttest.TextTurn(prefixBody),
		agenttest.TextTurn(tailBody),
	}
}

func executeLongConversation(t *testing.T, ctx context.Context, r *core.Runtime, prefixNeedle, tailNeedle string) (first, second execution.Result) {
	t.Helper()
	var err error
	first, err = r.Service.Execute(ctx, execution.Request{Prompt: "gather initial findings for " + prefixNeedle}, nil)
	if err != nil || first.ExitCode != 0 {
		t.Fatalf("first turn failed: %+v %v", first, err)
	}
	second, err = r.Service.Execute(ctx, execution.Request{Prompt: "continue work keeping " + tailNeedle, ContinueFrom: first.ID}, nil)
	if err != nil || second.ExitCode != 0 {
		t.Fatalf("second turn failed: %+v %v", second, err)
	}
	return first, second
}

func TestManualCompactionShortConversationIsInformativeNoOp(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	provider := agenttest.NewScriptProvider(t, agenttest.TextTurn("short answer"))
	r := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, r)

	result, err := r.Service.Execute(ctx, execution.Request{Prompt: "hello"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reqBefore := len(provider.Requests())

	res, err := r.Service.CompactWithResult(ctx, result.ID)
	if err != nil {
		t.Fatalf("expected non-error no-op for short conversation, got: %v", err)
	}
	if res.Compacted || !res.NoEligiblePrefix || res.CheckpointVersion != result.Checkpoint {
		t.Fatalf("unexpected short-conversation CompactResult: %+v (want version %d)", res, result.Checkpoint)
	}
	if !strings.Contains(strings.ToLower(res.Message), "nothing to compact") {
		t.Fatalf("expected informative no-op message, got %q", res.Message)
	}
	if len(provider.Requests()) != reqBefore {
		t.Fatalf("short compaction made %d extra provider requests", len(provider.Requests())-reqBefore)
	}

	// /compact command must also return structured informative no-op without error.
	cmdOut, err := r.Command(ctx, "/compact "+result.ID)
	if err != nil {
		t.Fatalf("/compact command failed on short conversation: %v", err)
	}
	var cmdRes execution.CompactResult
	if err := json.Unmarshal([]byte(cmdOut), &cmdRes); err != nil {
		t.Fatalf("expected JSON CompactResult from /compact, got %q: %v", cmdOut, err)
	}
	if cmdRes.Compacted || !cmdRes.NoEligiblePrefix {
		t.Fatalf("unexpected /compact command result: %+v", cmdRes)
	}
	if len(provider.Requests()) != reqBefore {
		t.Fatalf("/compact command made unexpected inference on short conversation")
	}

	after, err := r.Service.Store.Load(ctx, result.ID)
	if err != nil || after.Version != result.Checkpoint || len(after.Agent.Transcript) != 2 {
		t.Fatalf("short conversation checkpoint was altered: version %d len %d err %v", after.Version, len(after.Agent.Transcript), err)
	}
	archives, err := r.Service.Records.List(ctx, "compactions")
	if err != nil || len(archives) != 0 {
		t.Fatalf("short conversation wrote compaction archive: %d %v", len(archives), err)
	}
}

func TestManualCompaction400kWindowDynamicTailNoOp(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	// ~30,000 estimated tokens (> 20k fixed floor, < 40k dynamic 10% of 400k window).
	bigBody := strings.Repeat("context detail word ", 5000)
	provider := agenttest.NewScriptProvider(t, agenttest.TextTurn(bigBody))
	r := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, r)
	r.Service.MaxTokens = 400_000
	r.Service.ModelInfo = ai.Model{ID: "large-400k", ContextWindow: 400_000, MaxTokens: 4096}

	result, err := r.Service.Execute(ctx, execution.Request{Prompt: "summarize this"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reqBefore := len(provider.Requests())

	res, err := r.Service.CompactWithResult(ctx, result.ID)
	if err != nil {
		t.Fatalf("expected non-error no-op for 30k conversation in 400k window, got: %v", err)
	}
	if res.Compacted || !res.NoEligiblePrefix {
		t.Fatalf("expected NoEligiblePrefix no-op on 400k window, got %+v", res)
	}
	if !strings.Contains(res.Message, "40,000-token") {
		t.Fatalf("expected no-op message to cite 40,000-token tail, got %q", res.Message)
	}
	if len(provider.Requests()) != reqBefore {
		t.Fatalf("expected 0 inference calls on 400k no-op compaction, got %d", len(provider.Requests())-reqBefore)
	}
}

func TestManualCompactionLongConversationPreservesTailArchivesAndReplays(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 128000, Source: "test"}
	_, turns := buildLongConversationTurns("sqlite-lock-needle-42", "intact-tail-needle-99")
	turns = append(turns, agenttest.TextTurn(contextModeSummary))
	provider := agenttest.NewScriptProvider(t, turns...)
	r := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, r)

	_, second := executeLongConversation(t, ctx, r, "sqlite-lock-needle-42", "intact-tail-needle-99")
	before, err := r.Service.Store.Load(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}

	res, err := r.Service.CompactWithResult(ctx, second.ID)
	if err != nil {
		t.Fatalf("manual compaction failed: %v", err)
	}
	if !res.Compacted || res.NoEligiblePrefix || res.PrefixCount == 0 || res.TailStart != res.PrefixCount {
		t.Fatalf("unexpected CompactResult: %+v", res)
	}

	after, err := r.Service.Store.Load(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectedTail := before.Agent.Transcript[res.TailStart:]
	if len(after.Agent.Transcript) != 1+len(expectedTail) {
		t.Fatalf("expected [marker] + %d intact tail msgs, got %d", len(expectedTail), len(after.Agent.Transcript))
	}
	if md, ok := summarizer.SummaryMarkdown(after.Agent.Transcript[0]); !ok || !strings.Contains(md, contextModeSummary) {
		t.Fatalf("missing valid summary marker at transcript[0]: %+v", after.Agent.Transcript[0])
	}
	if summarizer.DigestMessages(after.Agent.Transcript[1:]) != summarizer.DigestMessages(expectedTail) {
		t.Fatalf("preserved tail was altered during manual rewrite")
	}

	// Verify ContextArchive manifest marks only the marker (PrefixCount=1, TailStart=1)
	// and never double-counts the preserved tail.
	rootScope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: second.SessionID}
	manifest, err := r.Service.ContextArchive.GetManifest(ctx, rootScope)
	if err != nil {
		t.Fatalf("missing published manifest after manual compaction: %v", err)
	}
	if manifest.Boundary.RewrittenMarker == "" || manifest.Boundary.PrefixCount != 1 || manifest.Boundary.TailStart != 1 {
		t.Fatalf("unexpected rewritten manifest boundary: %+v", manifest.Boundary)
	}

	// Wipe the disposable filesystem cache and confirm archived prefix is still
	// searchable and readable from durable storage via ContextArchive (zero inference).
	_ = os.RemoveAll(filepath.Join(cfg.Paths.Data, "sessions"))
	reqCount := len(provider.Requests())
	searchRes, err := r.Service.ContextArchive.Search(ctx, rootScope, "sqlite-lock-needle-42", 0, 5)
	if err != nil || len(searchRes.Response.Results) == 0 {
		t.Fatalf("archived prefix not searchable after rewrite + cache wipe: %+v %v", searchRes, err)
	}
	readRes, err := r.Service.ContextArchive.ReadSegment(ctx, rootScope, searchRes.Response.Results[0].SegmentID)
	if err != nil || !strings.Contains(readRes.Text, "sqlite-lock-needle-42") {
		t.Fatalf("archived prefix not readable after rewrite + cache wipe: %q %v", readRes.Text, err)
	}
	if len(provider.Requests()) != reqCount {
		t.Fatalf("archive search/read triggered unexpected model inference")
	}

	// Replay of the original run result must remain intact.
	replayed, err := r.Service.Execute(ctx, execution.Request{ID: second.ID}, nil)
	if err != nil || replayed.Text != second.Text {
		t.Fatalf("replay failed after manual compaction: got %q want %q err %v", replayed.Text, second.Text, err)
	}
	if len(provider.Requests()) != reqCount {
		t.Fatalf("replay triggered unexpected model inference")
	}
}

func TestManualCompactionReusesPublishedAutomaticSummary(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 48000, Source: "test"}
	_, turns := buildLongConversationTurns("auto-prefix-needle", "auto-tail-needle")
	// Automatic compaction summary runs during turn 2 settle (total > 60% of 48k).
	turns = append(turns, agenttest.TextTurn(contextModeSummary))
	provider := agenttest.NewScriptProvider(t, turns...)
	r := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, r)

	_, second := executeLongConversation(t, ctx, r, "auto-prefix-needle", "auto-tail-needle")
	reqAfterAuto := len(provider.Requests())

	rootScope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: second.SessionID}
	autoManifest, err := r.Service.ContextArchive.GetManifest(ctx, rootScope)
	if err != nil || autoManifest.Boundary.PrefixCount == 0 || autoManifest.Summary.Content() == "" {
		t.Fatalf("expected automatic Context Mode manifest with summary before manual compact: %+v %v", autoManifest, err)
	}

	res, err := r.Service.CompactWithResult(ctx, second.ID)
	if err != nil {
		t.Fatalf("manual compact reusing auto summary failed: %v", err)
	}
	if !res.Compacted || !res.ReusedSummary {
		t.Fatalf("expected manual compact to reuse existing automatic summary, got: %+v", res)
	}
	if len(provider.Requests()) != reqAfterAuto {
		t.Fatalf("manual compact re-ran model inference despite reusable summary (%d -> %d)", reqAfterAuto, len(provider.Requests()))
	}
}

func TestManualCompactionRefusesSummaryWithoutNetGain(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 128000, Source: "test"}
	prefixBody := strings.Repeat("brief prefix line. ", 50)
	tailBody := strings.Repeat("intact tail line kept verbatim. ", 3200)
	// Valid Context Mode headings, larger than the prefix yet below output runaway caps -> fails HasNetGain.
	bloatedSummary := "## Decisions and evidence\n" + strings.Repeat("bloated summary expansion. ", 80) +
		"\n\n## Outcomes and open questions\n" + strings.Repeat("extra outcome noise. ", 40)
	provider := agenttest.NewScriptProvider(t,
		agenttest.TextTurn(prefixBody),
		agenttest.TextTurn(tailBody),
		agenttest.TextTurn(bloatedSummary),
	)
	r := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, r)

	first, err := r.Service.Execute(ctx, execution.Request{Prompt: "start"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Service.Execute(ctx, execution.Request{Prompt: "tail", ContinueFrom: first.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, err = r.Service.CompactWithResult(ctx, second.ID)
	if !errors.Is(err, summarizer.ErrSummaryNoNetGain) {
		t.Fatalf("expected ErrSummaryNoNetGain, got: %v", err)
	}
	after, loadErr := r.Service.Store.Load(ctx, second.ID)
	if loadErr != nil || after.Version != second.Checkpoint {
		t.Fatalf("refused compaction changed checkpoint version: %d vs %d (%v)", after.Version, second.Checkpoint, loadErr)
	}
	archives, _ := r.Service.Records.List(ctx, "compactions")
	if len(archives) != 0 {
		t.Fatalf("refused compaction left durable archive behind: %d", len(archives))
	}
}

func TestManualCompactionRecoversAfterPreparedCrashWithoutDuplicateInference(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 128000, Source: "test"}
	_, turns := buildLongConversationTurns("prepared-needle", "prepared-tail")
	turns = append(turns, agenttest.TextTurn(contextModeSummary))
	firstProvider := agenttest.NewScriptProvider(t, turns...)
	r := openContextRuntime(t, ctx, cfg, namedProvider{firstProvider}, core.Options{Profile: core.ProfileHeadless})

	_, second := executeLongConversation(t, ctx, r, "prepared-needle", "prepared-tail")
	before, err := r.Service.Store.Load(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Inject failure on SessionMemory commit right AFTER prepared archive is written.
	r.Service.SessionMemory.Store = &failSessionContextCAS{Store: r.Service.SessionMemory.Store, failOnce: true}
	if _, err := r.Service.CompactWithResult(ctx, second.ID); err == nil {
		t.Fatal("expected injected SessionMemory failure after prepared archive")
	}
	closeRuntime(t, r)

	// Reopen with zero summary turns: retry MUST finish using the prepared archive.
	retryProvider := agenttest.NewScriptProvider(t)
	r = openContextRuntime(t, ctx, cfg, namedProvider{retryProvider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, r)

	res, err := r.Service.CompactWithResult(ctx, second.ID)
	if err != nil {
		t.Fatalf("retry after prepared crash failed: %v", err)
	}
	if !res.Compacted || !res.ResumedJournal {
		t.Fatalf("expected resumed journal result, got: %+v", res)
	}
	if len(retryProvider.Requests()) != 0 {
		t.Fatalf("retry after prepared crash re-ran inference (%d calls)", len(retryProvider.Requests()))
	}

	after, err := r.Service.Store.Load(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectedTail := before.Agent.Transcript[res.TailStart:]
	if len(after.Agent.Transcript) != 1+len(expectedTail) {
		t.Fatalf("tail duplicated or lost on prepared recovery: got %d want %d", len(after.Agent.Transcript), 1+len(expectedTail))
	}

	// Second repeated invocation after commit must be an idempotent no-op.
	res2, err := r.Service.CompactWithResult(ctx, second.ID)
	if err != nil || !res2.ResumedJournal || res2.CheckpointVersion != after.Version {
		t.Fatalf("idempotent repeat failed: %+v %v", res2, err)
	}
	if len(retryProvider.Requests()) != 0 {
		t.Fatalf("idempotent repeat made unexpected inference")
	}
}

type failSessionContextCAS struct {
	summarizer.Store
	failOnce bool
}

func (f *failSessionContextCAS) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	if bucket == "session-context" && f.failOnce {
		f.failOnce = false
		return errors.New("injected session-context publish failure")
	}
	return f.Store.CAS(ctx, bucket, key, version, value)
}

func TestForkSummaryNoEligiblePrefixAndIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("no_eligible_prefix_intact_copy_zero_inference", func(t *testing.T) {
		cfg := configuration(t)
		provider := agenttest.NewScriptProvider(t, agenttest.TextTurn("short reply"))
		r := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
		defer closeRuntime(t, r)

		run, err := r.Service.Execute(ctx, execution.Request{Prompt: "short question"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		reqBefore := len(provider.Requests())

		res, err := r.Service.ForkSummaryWithResult(ctx, run.ID)
		if err != nil {
			t.Fatalf("ForkSummaryWithResult failed on short session: %v", err)
		}
		if res.Summarized || !res.NoEligiblePrefix {
			t.Fatalf("expected intact no-reduction copy, got: %+v", res)
		}
		if !strings.Contains(strings.ToLower(res.Message), "no reduction") {
			t.Fatalf("expected message explaining no reduction, got %q", res.Message)
		}
		if len(provider.Requests()) != reqBefore {
			t.Fatalf("ForkSummaryWithResult made unexpected inference on short session")
		}
		src, _ := r.Service.Store.Load(ctx, run.ID)
		dst, _ := r.Service.Store.Load(ctx, res.RunID)
		if len(dst.Agent.Transcript) != len(src.Agent.Transcript) {
			t.Fatalf("intact copy changed transcript length: %d vs %d", len(dst.Agent.Transcript), len(src.Agent.Transcript))
		}
	})

	t.Run("eligible_prefix_isolated_branch_blocks_future_parent_messages", func(t *testing.T) {
		cfg := configuration(t)
		cfg.Values["limits.context_tokens"] = config.Value{Value: 128000, Source: "test"}
		_, turns := buildLongConversationTurns("branch-visible-fact", "branch-tail-fact")
		turns = append(turns,
			agenttest.TextTurn("parent-future-secret "+strings.Repeat("future parent data. ", 2600)),
			agenttest.TextTurn(contextModeSummary),
		)
		provider := agenttest.NewScriptProvider(t, turns...)
		r := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
		defer closeRuntime(t, r)

		_, r1 := executeLongConversation(t, ctx, r, "branch-visible-fact", "branch-tail-fact")
		// Continue parent session AFTER r1 so parent has future messages.
		_, err := r.Service.Execute(ctx, execution.Request{Prompt: "future parent turn", ContinueFrom: r1.ID}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Seed a parent segment containing the future secret to verify isolation.
		parentScope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: r1.SessionID}
		futureText := "parent-future-secret leaked"
		futureSeg, _, _ := summarizer.BuildSegment(summarizer.BuildSegmentInput{
			Scope:        parentScope,
			Source:       summarizer.SourceRef{Kind: summarizer.SourceSegmentStore, RunID: r1.ID, StartOrdinal: 99, EndOrdinal: 100},
			RawText:      futureText,
			StartOrdinal: 99,
			EndOrdinal:   100,
			CreatedAt:    time.Now().UTC(),
		})
		futurePage := summarizer.BuildIndexPage(parentScope.ScopeKey(), 99, 99, []summarizer.IndexEntry{summarizer.IndexEntryFromSegment(futureSeg)}, time.Now().UTC())
		existingParent, _ := r.Service.ContextArchive.GetManifest(ctx, parentScope)
		existingParent.Scope = parentScope
		existingParent.FormatVersion = summarizer.ManifestFormatVersion
		existingParent.SegmentIDs = append(existingParent.SegmentIDs, futureSeg.ID)
		existingParent.IndexPageIDs = append(existingParent.IndexPageIDs, futurePage.ID)
		if _, err := r.Service.ContextArchive.PublishRevision(ctx, parentScope, existingParent, []summarizer.Segment{futureSeg}, map[string]string{futureSeg.ID: futureText}, []summarizer.IndexPage{futurePage}); err != nil {
			t.Fatal(err)
		}

		res, err := r.Service.ForkSummaryWithResult(ctx, r1.ID)
		if err != nil {
			t.Fatalf("ForkSummaryWithResult failed: %v", err)
		}
		if !res.Summarized || res.NoEligiblePrefix || res.PrefixCount == 0 {
			t.Fatalf("expected summarized fork, got: %+v", res)
		}

		branchScope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: res.SessionID}
		visible, err := r.Service.ContextArchive.Search(ctx, branchScope, "branch-visible-fact", 0, 5)
		if err != nil || len(visible.Response.Results) == 0 {
			t.Fatalf("branch archive missing prefix fact: %+v %v", visible, err)
		}
		leaked, err := r.Service.ContextArchive.Search(ctx, branchScope, "parent-future-secret", 0, 5)
		if err == nil && len(leaked.Response.Results) > 0 {
			t.Fatalf("branch archive leaked future parent segment: %+v", leaked.Response.Results)
		}
		if _, err := r.Service.ContextArchive.ReadSegment(ctx, branchScope, futureSeg.ID); !errors.Is(err, execution.ErrSegmentNotAuthorized) {
			t.Fatalf("branch was allowed to read parent segment ID directly: %v", err)
		}
	})
}

func TestForkPreservesLegacyGenerationAndRejectsInDoubtOperations(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	provider := agenttest.NewScriptProvider(t, agenttest.TextTurn("ok"))
	r := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, r)

	run, err := r.Service.Execute(ctx, execution.Request{Prompt: "work"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Mark legacy ToolGeneration on source metadata.
	meta, err := r.Service.Metadata(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	meta.ToolGeneration = "legacy-gen-1"
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Service.Store.PutMetadata(ctx, "run:"+run.ID, rawMeta); err != nil {
		t.Fatal(err)
	}

	branch, err := r.Service.Fork(ctx, run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	branchMeta, err := r.Service.Metadata(ctx, branch)
	if err != nil {
		t.Fatal(err)
	}
	if branchMeta.ToolGeneration != "legacy-gen-1" {
		t.Fatalf("Fork lost legacy ToolGeneration: got %q", branchMeta.ToolGeneration)
	}
	if branchMeta.Origin != run.ID {
		t.Fatalf("Fork lost Origin metadata: %+v", branchMeta)
	}

	// Inject an in_doubt pending operation on source run and verify BOTH Fork
	// and ForkSummary refuse without replaying or copying it.
	r.Service.Store = pendingOpStore{
		ExecutionStore: r.Service.Store,
		runID:          run.ID,
		op: agent.OperationRecord{
			ToolCallID: "call-in-doubt",
			ToolName:   "write_file",
			State:      agent.OperationPending,
		},
	}
	if _, err := r.Service.Fork(ctx, run.ID, 0); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Fatalf("Fork did not reject in_doubt operation: %v", err)
	}
	if _, err := r.Service.ForkSummaryWithResult(ctx, run.ID); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Fatalf("ForkSummary did not reject in_doubt operation: %v", err)
	}
}

type pendingOpStore struct {
	execution.ExecutionStore
	runID string
	op    agent.OperationRecord
}

func (s pendingOpStore) Operations(ctx context.Context, id string) ([]agent.OperationRecord, error) {
	if id == s.runID {
		return []agent.OperationRecord{s.op}, nil
	}
	return s.ExecutionStore.Operations(ctx, id)
}

func mustPutMetadata(t *testing.T, ctx context.Context, s *execution.Service, id string, meta execution.Metadata) {
	t.Helper()
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutMetadata(ctx, "run:"+id, raw); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyAdoptionAutoManualChainGapPendingJournalAndIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("legacy_full_coverage_auto_reconstructs_20k_tail", func(t *testing.T) {
		cfg := configuration(t)
		cfg.Values["limits.context_tokens"] = config.Value{Value: 128000, Source: "test"}
		_, turns := buildLongConversationTurns("legacy-auto-prefix", "legacy-auto-tail")
		turns = append(turns, agenttest.TextTurn(contextModeSummary))
		r := openContextRuntime(t, ctx, cfg, namedProvider{agenttest.NewScriptProvider(t, turns...)}, core.Options{Profile: core.ProfileHeadless})
		defer closeRuntime(t, r)

		_, second := executeLongConversation(t, ctx, r, "legacy-auto-prefix", "legacy-auto-tail")
		snap, _ := r.Service.Store.Load(ctx, second.ID)

		// Simulate old ADR 013 full-coverage automatic projection (no 20k tail).
		legacyMem, _ := r.Service.SessionMemory.Read(ctx, second.SessionID)
		legacyMem.Markdown = "old full-coverage legacy summary"
		legacyMem.HeadRun = second.ID
		legacyMem.Projection = summarizer.Projection{
			Count:  len(snap.Agent.Transcript),
			Digest: summarizer.PrefixDigest(snap.Agent.Transcript, len(snap.Agent.Transcript)),
		}
		if err := r.Service.SessionMemory.Commit(ctx, second.SessionID, legacyMem); err != nil {
			t.Fatal(err)
		}

		// Use a dedicated legacy session with no pre-existing Context Mode manifest.
		legacyRunID := "legacy-auto-run"
		legacySess := "legacy-auto-session"
		if err := r.Service.Store.Save(ctx, legacyRunID, 0, agent.Snapshot{
			RunID:       legacyRunID,
			SessionID:   legacySess,
			WorkspaceID: cfg.Paths.Workspace,
			Status:      agent.RunCompleted,
			Agent: agent.AgentSnapshot{
				RunID:      legacyRunID,
				SessionID:  legacySess,
				Transcript: snap.Agent.Transcript,
			},
		}); err != nil {
			t.Fatal(err)
		}
		mustPutMetadata(t, ctx, r.Service, legacyRunID, execution.Metadata{
			Workspace: cfg.Paths.Workspace,
			SessionID: legacySess,
			Provider:  cfg.String("provider"),
			Model:     cfg.String("model"),
		})
		if err := r.Service.SessionMemory.Commit(ctx, legacySess, summarizer.Context{
			Markdown: "old full-coverage legacy summary",
			HeadRun:  legacyRunID,
			Projection: summarizer.Projection{
				Count:  len(snap.Agent.Transcript),
				Digest: summarizer.PrefixDigest(snap.Agent.Transcript, len(snap.Agent.Transcript)),
			},
		}); err != nil {
			t.Fatal(err)
		}

		manifest, err := r.Service.AdoptLegacySessionContext(ctx, legacySess, legacyRunID)
		if err != nil {
			t.Fatalf("AdoptLegacySessionContext failed: %v", err)
		}
		if manifest == nil || manifest.Boundary.PrefixCount >= len(snap.Agent.Transcript) || manifest.Boundary.PrefixCount == 0 {
			t.Fatalf("expected narrowed prefix preserving >=20k tail, got: %+v (total %d)", manifest, len(snap.Agent.Transcript))
		}
		// Legacy SessionMemory record must remain untouched (non-destructive).
		stillLegacy, _ := r.Service.SessionMemory.Read(ctx, legacySess)
		if stillLegacy.Projection.Count != len(snap.Agent.Transcript) {
			t.Fatalf("legacy SessionMemory was destructively modified: %+v", stillLegacy)
		}
	})

	t.Run("legacy_manual_chain_and_missing_archive_gap", func(t *testing.T) {
		cfg := configuration(t)
		r := openContextRuntime(t, ctx, cfg, namedProvider{agenttest.NewScriptProvider(t)}, core.Options{Profile: core.ProfileHeadless})
		defer closeRuntime(t, r)

		// 1. Chain of 2 durable legacy archives.
		sess := "legacy-chain-sess"
		runID := "legacy-chain-run"
		orig1 := []ai.Message{
			{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "origin-turn-one chain-needle-alpha"}}},
			{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "reply-one"}}},
		}
		m1 := summarizer.SummaryMessage("## L1\nFirst legacy summary.")
		arch1 := map[string]any{
			"Before":     agent.Snapshot{RunID: runID, SessionID: sess, Version: 1, Agent: agent.AgentSnapshot{RunID: runID, SessionID: sess, Transcript: orig1}},
			"Compaction": compaction.Result{Applied: true, Messages: []ai.Message{m1}},
			"State":      "committed",
			"Session":    sess,
		}
		if err := r.Service.Records.Put(ctx, "compactions", runID+":1", arch1); err != nil {
			t.Fatal(err)
		}
		orig2 := []ai.Message{
			m1,
			{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "origin-turn-two chain-needle-beta"}}},
			{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "reply-two"}}},
		}
		m2 := summarizer.SummaryMessage("## L1\nSecond legacy summary.")
		arch2 := map[string]any{
			"Before":     agent.Snapshot{RunID: runID, SessionID: sess, Version: 2, Agent: agent.AgentSnapshot{RunID: runID, SessionID: sess, Transcript: orig2}},
			"Compaction": compaction.Result{Applied: true, Messages: []ai.Message{m2}},
			"State":      "committed",
			"Session":    sess,
		}
		if err := r.Service.Records.Put(ctx, "compactions", runID+":2", arch2); err != nil {
			t.Fatal(err)
		}
		finalTranscript := []ai.Message{m2, {Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "recent verifiable message"}}}}
		if err := r.Service.Store.Save(ctx, runID, 0, agent.Snapshot{
			RunID: runID, SessionID: sess, WorkspaceID: cfg.Paths.Workspace, Status: agent.RunCompleted,
			Agent: agent.AgentSnapshot{RunID: runID, SessionID: sess, Transcript: finalTranscript},
		}); err != nil {
			t.Fatal(err)
		}
		mustPutMetadata(t, ctx, r.Service, runID, execution.Metadata{Workspace: cfg.Paths.Workspace, SessionID: sess})

		manifest, err := r.Service.AdoptLegacySessionContext(ctx, sess, runID)
		if err != nil {
			t.Fatalf("AdoptLegacySessionContext manual chain failed: %v", err)
		}
		if manifest.Boundary.LegacyGap {
			t.Fatalf("expected LegacyGap=false when full chain archive exists")
		}
		chainScope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: sess}
		for _, needle := range []string{"chain-needle-alpha", "chain-needle-beta"} {
			found, err := r.Service.ContextArchive.Search(ctx, chainScope, needle, 0, 5)
			if err != nil || len(found.Response.Results) == 0 {
				t.Fatalf("chain archive missing %q: %+v %v", needle, found, err)
			}
		}

		// 2. Orphan legacy summary with NO durable archive -> explicit LegacyGap=true.
		gapSess := "legacy-gap-sess"
		gapRun := "legacy-gap-run"
		orphanMarker := summarizer.SummaryMessage("Only legacy summary text exists.")
		if err := r.Service.Store.Save(ctx, gapRun, 0, agent.Snapshot{
			RunID: gapRun, SessionID: gapSess, WorkspaceID: cfg.Paths.Workspace, Status: agent.RunCompleted,
			Agent: agent.AgentSnapshot{RunID: gapRun, SessionID: gapSess, Transcript: []ai.Message{orphanMarker, {Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "verifiable after gap"}}}}},
		}); err != nil {
			t.Fatal(err)
		}
		mustPutMetadata(t, ctx, r.Service, gapRun, execution.Metadata{Workspace: cfg.Paths.Workspace, SessionID: gapSess})
		gapManifest, err := r.Service.AdoptLegacySessionContext(ctx, gapSess, gapRun)
		if err != nil {
			t.Fatalf("AdoptLegacySessionContext orphan marker failed: %v", err)
		}
		if !gapManifest.Boundary.LegacyGap {
			t.Fatalf("expected LegacyGap=true when durable archive is missing")
		}
		if !strings.Contains(gapManifest.Summary.Content(), "Only legacy summary text exists.") {
			t.Fatalf("legacy summary text was not preserved verbatim: %q", gapManifest.Summary.Content())
		}

		// 3. Cross-lineage rejection.
		if _, err := r.Service.AdoptLegacySessionContext(ctx, sess, gapRun); err == nil {
			t.Fatal("expected cross-lineage adoption to be rejected")
		}
	})

	t.Run("pending_legacy_journal_recovered_without_cross_session_mixing", func(t *testing.T) {
		cfg := configuration(t)
		r := openContextRuntime(t, ctx, cfg, namedProvider{agenttest.NewScriptProvider(t)}, core.Options{Profile: core.ProfileHeadless})
		defer closeRuntime(t, r)

		sessA, runA := "sess-a", "run-a"
		sessB, runB := "sess-b", "run-b"
		origA := []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "alpha-origin"}}}}
		origB := []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "beta-origin"}}}}
		mA := summarizer.SummaryMessage("summary A")
		mB := summarizer.SummaryMessage("summary B")

		for _, item := range []struct {
			sess, run string
			orig      []ai.Message
			marker    ai.Message
		}{
			{sessA, runA, origA, mA},
			{sessB, runB, origB, mB},
		} {
			if err := r.Service.Store.Save(ctx, item.run, 0, agent.Snapshot{
				RunID: item.run, SessionID: item.sess, WorkspaceID: cfg.Paths.Workspace, Status: agent.RunCompleted,
				Agent: agent.AgentSnapshot{RunID: item.run, SessionID: item.sess, Transcript: item.orig},
			}); err != nil {
				t.Fatal(err)
			}
			snap, _ := r.Service.Store.Load(ctx, item.run)
			mustPutMetadata(t, ctx, r.Service, item.run, execution.Metadata{Workspace: cfg.Paths.Workspace, SessionID: item.sess})
			if err := r.Service.Records.Put(ctx, "compactions", fmt.Sprintf("%s:%d", item.run, snap.Version), map[string]any{
				"Before":     snap,
				"Compaction": compaction.Result{Applied: true, Messages: []ai.Message{item.marker}},
				"State":      "published",
				"Session":    item.sess,
			}); err != nil {
				t.Fatal(err)
			}
		}

		if err := r.Service.RecoverPendingCompactionJournals(ctx, sessA); err != nil {
			t.Fatalf("RecoverPendingCompactionJournals(sessA) failed: %v", err)
		}
		afterA, _ := r.Service.Store.Load(ctx, runA)
		afterB, _ := r.Service.Store.Load(ctx, runB)
		if len(afterA.Agent.Transcript) != 1 {
			t.Fatalf("expected sessA pending journal to be recovered, got %d msgs", len(afterA.Agent.Transcript))
		}
		if len(afterB.Agent.Transcript) != 1 || afterB.Agent.Transcript[0].Content[0].Text != "beta-origin" {
			t.Fatalf("recovering sessA mutated unrelated sessB: %+v", afterB.Agent.Transcript)
		}
	})
}
