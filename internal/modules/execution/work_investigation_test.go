package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

func TestInvestigationGitFreshnessRealRepository(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return string(out)
	}
	run("init", "-q")
	path := filepath.Join(root, "file")
	if err := os.WriteFile(path, []byte("one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", "file")
	run("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "initial")
	clean := gitInvestigationOperation("run", "clean", "git_status", root, []string{"status", "--short", "--branch"}, run("status", "--short", "--branch"), false, time.Unix(1, 0))
	read := func(ctx context.Context, workspace string, args []string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = workspace
		output, err := cmd.Output()
		return string(output), err
	}
	if err := os.WriteFile(filepath.Join(root, "new"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if investigationGitCurrent(t.Context(), root, "run", []agent.OperationRecord{clean}, read) {
		t.Fatal("stale clean status accepted")
	}
	if err := os.Remove(filepath.Join(root, "new")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("two\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := [][]string{{"status", "--short", "--branch"}, {"diff", "--no-ext-diff", "--cached"}, {"diff", "--no-ext-diff"}}
	var ops []agent.OperationRecord
	for i, a := range args {
		ops = append(ops, gitInvestigationOperation("run", fmt.Sprint(i), []string{"git_status", "git_diff", "git_diff"}[i], root, a, run(a...), false, time.Unix(int64(i+1), 0)))
	}
	if !investigationGitCurrent(t.Context(), root, "run", ops, read) {
		t.Fatal("current Git evidence rejected")
	}
	if err := os.WriteFile(path, []byte("three\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if investigationGitCurrent(t.Context(), root, "run", ops, read) {
		t.Fatal("stale diff accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if investigationGitCurrent(ctx, root, "run", ops, read) {
		t.Fatal("cancelled verification accepted")
	}
}

func TestInvestigationContractClassifiesPointAndBroadRequests(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		want   string
	}{
		{name: "point lookup", prompt: "Encontre o easter egg no codebase", want: pointInvestigationContractV1},
		{name: "onde fica", prompt: "Onde fica o handler no repositório?", want: pointInvestigationContractV1},
		{name: "where's", prompt: "Where's the handler in the codebase?", want: pointInvestigationContractV1},
		{name: "explicitly broad", prompt: "Find all easter eggs in the codebase", want: broadInvestigationContractV1},
		{name: "plural findings", prompt: "Find vulnerabilities in the codebase", want: broadInvestigationContractV1},
		{name: "broad English search", prompt: "Find where the old setting is used throughout the codebase", want: broadInvestigationContractV1},
		{name: "broad Portuguese search", prompt: "Encontre onde a configuração antiga é usada no repositório", want: broadInvestigationContractV1},
		{name: "ambiguous English request", prompt: "Find the old setting in codebase", want: pointInvestigationContractV1},
		{name: "ambiguous Portuguese request", prompt: "Encontre a configuração antiga no repositório", want: pointInvestigationContractV1},
		{name: "compound mutation in English", prompt: "Find and remove the deprecated flag in the codebase", want: ""},
		{name: "update noun", prompt: "Find the update handler in the codebase", want: pointInvestigationContractV1},
		{name: "update verb", prompt: "Find and update the handler in the codebase", want: ""},
		{name: "compound mutation in Portuguese", prompt: "Encontre e remova a flag obsoleta no codebase", want: ""},
		{name: "clean up mutation", prompt: "Find and clean up the deprecated flag in the codebase", want: ""},
		{name: "prune mutation", prompt: "Find the stale helper throughout the codebase and prune it", want: ""},
		{name: "refactor mutation", prompt: "Find and refactor the helper in the codebase", want: ""},
		{name: "repair mutation", prompt: "Find and repair the helper in the codebase", want: ""},
		{name: "Portuguese refactor mutation", prompt: "Encontre e refatore a função no repositório", want: ""},
		{name: "deprecate mutation", prompt: "Find the old command in the codebase and deprecate it", want: ""},
		{name: "Portuguese cleanup mutation", prompt: "Encontre e limpe a flag obsoleta no repositório", want: ""},
		{name: "audit remains separate", prompt: "Find an easter egg", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := substantialWorkContract(tc.prompt)
			if got == "" {
				got = investigationContract(tc.prompt)
			}
			if got != tc.want {
				t.Fatalf("investigationContract(%q) = %q, want %q", tc.prompt, got, tc.want)
			}
		})
	}
}

func TestInvestigationUntrackedQuotedPaths(t *testing.T) {
	paths := investigationUntrackedPaths("## main\n?? \"dir/\\303\\251 space.txt\"\n?? plain name \n")
	if len(paths) != 2 || paths[0] != "dir/é space.txt" || paths[1] != "plain name " {
		t.Fatalf("paths = %q", paths)
	}
}

func TestInvestigationFullReadRejectsChangedSnapshot(t *testing.T) {
	request := tools.ToolRequest{Name: "read_file", Arguments: json.RawMessage(`{"path":"file.txt"}`)}
	response := tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "old"}}}
	read := func(context.Context, string, string, int64, int) (AuditChunk, error) {
		return AuditChunk{Text: "new", Size: 3, End: 3, Digest: "new"}, nil
	}
	got := investigationReadResponse(context.Background(), t.TempDir(), request, response, read)
	if strings.Contains(string(got.Metadata), "investigation_read") {
		t.Fatal("stale full read acquired a new digest")
	}
}

func TestBroadInvestigationRequiresEveryInventoriedFile(t *testing.T) {
	workspace := t.TempDir()
	inventory := func(context.Context, string) ([]string, error) { return []string{"one", "nested/two"}, nil }
	read := func(path, id string) agent.OperationRecord {
		op := readInvestigationOperation("run", id, path, 1, "line")
		metadata, _ := json.Marshal(struct {
			Read investigationRead `json:"investigation_read"`
		}{investigationRead{Path: path, Full: true, FileDigest: testInvestigationDigest}})
		op.Response.Metadata = metadata
		return op
	}
	ops := []agent.OperationRecord{read("one", "first")}
	completion := investigationCompletion(context.Background(), workspace, "run", broadInvestigationContractV1, workPlan{}, ops, investigationCurrentFile, nil, inventory)
	if completion.Criteria[2].Remaining == "" {
		t.Fatal("one file was treated as complete coverage")
	}
	ops = append(ops, read("nested/two", "second"))
	completion = investigationCompletion(context.Background(), workspace, "run", broadInvestigationContractV1, workPlan{}, ops, investigationCurrentFile, nil, inventory)
	if completion.Criteria[2].Remaining != "" {
		t.Fatalf("full coverage remains open: %s", completion.Criteria[2].Remaining)
	}
	reads := 0
	changed := func(ctx context.Context, workspace, path string, offset int64, limit int) (AuditChunk, error) {
		reads++
		chunk, err := investigationCurrentFile(ctx, workspace, path, offset, limit)
		if reads > 2 {
			chunk.Digest = "changed"
		}
		return chunk, err
	}
	completion = investigationCompletion(context.Background(), workspace, "run", broadInvestigationContractV1, workPlan{}, ops, changed, nil, inventory)
	if completion.Criteria[2].Remaining == "" {
		t.Fatal("changed content was accepted")
	}
	calls := 0
	changing := func(context.Context, string) ([]string, error) {
		calls++
		if calls == 1 {
			return []string{"one", "nested/two"}, nil
		}
		return []string{"one", "nested/two", "new"}, nil
	}
	completion = investigationCompletion(context.Background(), workspace, "run", broadInvestigationContractV1, workPlan{}, ops, investigationCurrentFile, nil, changing)
	if completion.Criteria[2].Remaining == "" {
		t.Fatal("changing inventory was accepted")
	}
}

func TestPartialInvestigationRejectsChangedExclusion(t *testing.T) {
	service := &Service{Workspace: t.TempDir(), AuditRead: investigationCurrentFile}
	service.InvestigationInventory = func(context.Context, string) ([]string, error) { return []string{"binary"}, nil }
	calls := 0
	service.InvestigationExclusion = func(context.Context, string, string) (string, error) {
		calls++
		if calls == 1 {
			return "binary", nil
		}
		return "", nil
	}
	out := &WorkCompletion{Criteria: []WorkCriterion{{ID: "workspace_changes"}, {ID: investigationTarget}, {ID: "workspace_coverage", Remaining: "unverified"}}}
	service.applyPartialInvestigation(t.Context(), "run", workPlan{}, nil, out)
	if out.Criteria[2].Partial || len(out.CoverageExclusions) != 0 {
		t.Fatal("changed exclusion was accepted")
	}
}

func TestUntrackedVerificationReadsEachPathOnce(t *testing.T) {
	var ops []agent.OperationRecord
	for i := 0; i < 200; i++ {
		op := readInvestigationOperation("run", fmt.Sprint(i), "file", 1, "line")
		op.Response.Metadata, _ = json.Marshal(struct {
			Read investigationRead `json:"investigation_read"`
		}{investigationRead{Path: "file", Full: true, FileDigest: testInvestigationDigest}})
		ops = append(ops, op)
	}
	reads := 0
	read := func(ctx context.Context, workspace, path string, offset int64, limit int) (AuditChunk, error) {
		reads++
		return investigationCurrentFile(ctx, workspace, path, offset, limit)
	}
	missing := incompleteInvestigationUntracked(t.Context(), t.TempDir(), "run", agent.OperationRecord{}, []string{"file"}, ops, read)
	if len(missing) != 0 || reads != 1 {
		t.Fatalf("missing=%v reads=%d", missing, reads)
	}
}

func TestInvestigationInventoryMatchesCollapsedStatus(t *testing.T) {
	if !investigationInventoryMatchesStatus([]string{"dir/", "single"}, []string{"dir/é file", "dir/nested/two", "single"}) {
		t.Fatal("collapsed directory did not match")
	}
	if investigationInventoryMatchesStatus([]string{"dir/"}, []string{"elsewhere"}) {
		t.Fatal("changed inventory was accepted")
	}
}

func TestCollapsedUntrackedDirectoryRequiresIndividualCurrentReads(t *testing.T) {
	workspace := t.TempDir()
	status := gitInvestigationOperation("run", "status", "git_status", workspace, []string{"status", "--short", "--branch"}, "## main\n?? dir/\n", false, time.Unix(1, 0))
	staged := gitInvestigationOperation("run", "staged", "git_diff", workspace, []string{"diff", "--no-ext-diff", "--cached"}, "", false, time.Unix(2, 0))
	unstaged := gitInvestigationOperation("run", "unstaged", "git_diff", workspace, []string{"diff", "--no-ext-diff"}, "", false, time.Unix(3, 0))
	read := readInvestigationOperation("run", "read", "dir/é file", 1, "line")
	read.CompletedAt = time.Unix(4, 0)
	read.Response.Metadata, _ = json.Marshal(struct {
		Read investigationRead `json:"investigation_read"`
	}{investigationRead{Path: "dir/é file", Full: true, FileDigest: testInvestigationDigest}})
	inventory := func(context.Context, string) ([]string, error) { return []string{"dir/é file"}, nil }
	ops := []agent.OperationRecord{status, staged, unstaged, read}
	completion := investigationCompletion(context.Background(), workspace, "run", investigationContractV1, workPlan{}, ops, investigationCurrentFile, inventory)
	if completion.Criteria[0].Remaining != "" {
		t.Fatalf("current file not accepted: %s", completion.Criteria[0].Remaining)
	}
	changed := func(context.Context, string, string, int64, int) (AuditChunk, error) {
		return AuditChunk{Digest: "changed"}, nil
	}
	completion = investigationCompletion(context.Background(), workspace, "run", investigationContractV1, workPlan{}, ops, changed, inventory)
	if completion.Criteria[0].Remaining == "" {
		t.Fatal("changed file accepted")
	}
}

func TestPointInvestigationCompletionNeedsPositiveReadEvidence(t *testing.T) {
	const runID = "run"
	workspace := t.TempDir()
	op := readInvestigationOperation(runID, "read-target", "recovery.go", 20, "// o batman está aqui")
	plan := workPlan{}
	if hit, ok := readInvestigationHit(workspace, runID, op, "batman"); !ok {
		t.Fatal("direct single-line read was not accepted")
	} else {
		plan.Located = &hit
	}
	if _, ok := readInvestigationHit(workspace, runID, op, "different source text"); ok {
		t.Fatal("a source fragment absent from the read was accepted")
	}
	completion := investigationCompletion(context.Background(), workspace, runID, pointInvestigationContractV1, plan, []agent.OperationRecord{op}, investigationCurrentFile)
	if completion.VerifiedCount() != 1 || len(completion.Criteria) != 1 || completion.Criteria[0].ID != investigationTarget || completion.Located == nil {
		t.Fatalf("point lookup should close from its positive direct evidence: %+v", completion)
	}
	if len(completion.Observed) != 1 || completion.Observed[0].ObservationID == "" || completion.Observed[0].Operation != "read-target" || completion.Observed[0].Path != "recovery.go" || completion.Observed[0].Line != 20 {
		t.Fatalf("read evidence should have a short observation reference: %+v", completion.Observed)
	}

	withoutEvidence := investigationCompletion(context.Background(), workspace, runID, pointInvestigationContractV1, workPlan{}, nil, investigationCurrentFile)
	if withoutEvidence.VerifiedCount() != 0 || withoutEvidence.Criteria[0].Remaining == "" || withoutEvidence.Located != nil {
		t.Fatalf("point lookup completed without positive evidence: %+v", withoutEvidence)
	}
}

func TestLegacyInvestigationStillRequiresWorkspaceEvidence(t *testing.T) {
	const runID = "run"
	workspace := t.TempDir()
	op := readInvestigationOperation(runID, "read-target", "recovery.go", 20, "// o batman está aqui")
	hit, ok := readInvestigationHit(workspace, runID, op, "batman")
	if !ok {
		t.Fatal("direct single-line read was not accepted")
	}
	completion := investigationCompletion(context.Background(), workspace, runID, investigationContractV1, workPlan{Located: &hit}, []agent.OperationRecord{op}, investigationCurrentFile)
	if completion.VerifiedCount() != 1 || len(completion.Criteria) != 2 || completion.Criteria[0].ID != "workspace_changes" || completion.Criteria[0].Remaining == "" {
		t.Fatalf("legacy investigation recovery contract changed: %+v", completion)
	}
}

func TestInvestigationCompletionExplainsTruncatedDiff(t *testing.T) {
	const runID = "run"
	workspace := t.TempDir()
	status := gitInvestigationOperation(runID, "status", "git_status", workspace, []string{"status", "--short", "--branch"}, "## main\n M recovery.go\n", false, time.Unix(1, 0))
	staged := gitInvestigationOperation(runID, "staged", "git_diff", workspace, []string{"diff", "--no-ext-diff", "--cached"}, "", false, time.Unix(2, 0))
	unstaged := gitInvestigationOperation(runID, "unstaged", "git_diff", workspace, []string{"diff", "--no-ext-diff"}, "[truncated]", true, time.Unix(3, 0))
	completion := investigationCompletion(context.Background(), workspace, runID, investigationContractV1, workPlan{}, []agent.OperationRecord{status, staged, unstaged}, investigationCurrentFile)
	remaining := completion.Criteria[0].Remaining
	if !strings.Contains(remaining, "unstaged diff was truncated") || !strings.Contains(remaining, "Git tool's stdout limit") || !strings.Contains(remaining, "max_output_bytes") || !strings.Contains(remaining, "20684 stdout bytes") {
		t.Fatalf("truncated diff diagnostic is not actionable: %q", remaining)
	}
}

func TestInvestigationTruncationCauseDistinguishesGitAndConfiguredLimits(t *testing.T) {
	gitResponse := &tools.ToolResponse{Details: json.RawMessage(`{"stdout_truncated":true}`)}
	if got := investigationTruncationCause(gitResponse, false); got != "the Git tool's stdout limit" {
		t.Fatalf("Git truncation cause = %q", got)
	}
	configuredResponse := &tools.ToolResponse{Metadata: json.RawMessage(`{"truncated":true}`)}
	if got := investigationTruncationCause(configuredResponse, false); got != "the configured tool output budget" {
		t.Fatalf("configured truncation cause = %q", got)
	}
}

func readInvestigationOperation(runID, callID, path string, line int, content string) agent.OperationRecord {
	details, err := json.Marshal(struct {
		Start int `json:"start_line"`
		End   int `json:"end_line"`
	}{line, line})
	if err != nil {
		panic(err)
	}
	metadata, err := json.Marshal(struct {
		Read investigationRead `json:"investigation_read"`
	}{investigationRead{Path: path, Start: line, End: line, FileDigest: testInvestigationDigest}})
	if err != nil {
		panic(err)
	}
	return agent.OperationRecord{RunID: runID, ToolCallID: callID, IdempotencyKey: callID, ToolName: "read_file", State: agent.OperationCompleted,
		Response: &tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: content}}, Details: details, Metadata: metadata}}
}

const testInvestigationDigest = "current-test-file-digest"

func investigationCurrentFile(_ context.Context, _ string, path string, offset int64, limit int) (AuditChunk, error) {
	text := strings.Repeat("x\n", 19) + "// o batman está aqui\n"
	if path == "notes.md" {
		text = "# notes\n"
	}
	if offset != 0 || limit <= 0 {
		return AuditChunk{}, fmt.Errorf("unexpected current-file range")
	}
	return AuditChunk{Digest: testInvestigationDigest, Start: 0, End: int64(len(text)), Size: int64(len(text)), Text: text}, nil
}

func TestPointInvestigationRejectsChangedSource(t *testing.T) {
	const runID = "run"
	workspace := t.TempDir()
	op := readInvestigationOperation(runID, "read-target", "recovery.go", 20, "// o batman está aqui")
	hit, ok := readInvestigationHit(workspace, runID, op, "batman")
	if !ok {
		t.Fatal("direct single-line read was not accepted")
	}
	changed := func(context.Context, string, string, int64, int) (AuditChunk, error) {
		return AuditChunk{Digest: "changed-file-digest", Start: 0, End: 1, Text: "x"}, nil
	}
	completion := investigationCompletion(context.Background(), workspace, runID, pointInvestigationContractV1, workPlan{Located: &hit}, []agent.OperationRecord{op}, changed)
	if completion.VerifiedCount() != 0 || completion.Criteria[0].Remaining == "" || completion.Located != nil {
		t.Fatalf("changed source remained verified: %+v", completion)
	}
}

func TestInvestigationReadResponseBindsEvidenceToCurrentSource(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	request := tools.ToolRequest{Name: "read_file", Arguments: json.RawMessage(`{"path":"recovery.go","start_line":2,"end_line":2}`)}
	response := tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "// target"}}, Details: json.RawMessage(`{"start_line":2,"end_line":2}`)}
	readCurrent := func(context.Context, string, string, int64, int) (AuditChunk, error) {
		text := "package fixture\n// target\n"
		return AuditChunk{Digest: "source-v1", Start: 0, End: int64(len(text)), Size: int64(len(text)), Text: text}, nil
	}
	observed := investigationReadResponse(ctx, workspace, request, response, readCurrent)
	var metadata struct {
		Read investigationRead `json:"investigation_read"`
	}
	if err := json.Unmarshal(observed.Metadata, &metadata); err != nil || metadata.Read.Path != "recovery.go" || metadata.Read.FileDigest != "source-v1" {
		t.Fatalf("read response omitted its current source snapshot: %+v, %v", metadata, err)
	}

	changedSource := func(context.Context, string, string, int64, int) (AuditChunk, error) {
		text := "package fixture\n// changed\n"
		return AuditChunk{Digest: "source-v2", Start: 0, End: int64(len(text)), Size: int64(len(text)), Text: text}, nil
	}
	stale := investigationReadResponse(ctx, workspace, request, response, changedSource)
	if len(stale.Metadata) != 0 {
		t.Fatalf("read evidence was recorded after its identifying line changed: %s", stale.Metadata)
	}
	truncatedSnapshot := func(context.Context, string, string, int64, int) (AuditChunk, error) {
		text := "package fixture\n// target\n"
		return AuditChunk{Digest: "partial-source", Start: 0, End: int64(len(text)), Size: int64(len(text) + 1), Text: text}, nil
	}
	partial := investigationReadResponse(ctx, workspace, request, response, truncatedSnapshot)
	if len(partial.Metadata) != 0 {
		t.Fatalf("partial source snapshot was accepted as current evidence: %s", partial.Metadata)
	}
}

func TestInvestigationObservationIDsAreStableAndCollisionSafe(t *testing.T) {
	first := WorkObservation{Tool: "read_file", Operation: "read-a", ToolCall: "call-a"}
	second := WorkObservation{Tool: "read_file", Operation: "read-b", ToolCall: "call-b"}
	firstID := assignInvestigationObservationIDs([]WorkObservation{first}, sha256.Sum256)[0].ObservationID
	withEarlier := assignInvestigationObservationIDs([]WorkObservation{second, first}, sha256.Sum256)
	if withEarlier[1].ObservationID != firstID {
		t.Fatalf("adding another operation changed a stable observation ID: before=%q after=%q", firstID, withEarlier[1].ObservationID)
	}
	forcedCollision := func([]byte) [32]byte { return [32]byte{} }
	colliding := assignInvestigationObservationIDs([]WorkObservation{first, second}, forcedCollision)
	if colliding[0].ObservationID == colliding[1].ObservationID || !strings.Contains(colliding[0].ObservationID, "_") {
		t.Fatalf("observation ID collision was not resolved: %+v", colliding)
	}
}

func TestInvestigationCompletionRequiresCurrentFullReadsOfUntrackedFiles(t *testing.T) {
	const runID = "run"
	workspace := t.TempDir()
	status := gitInvestigationOperation(runID, "status", "git_status", workspace, []string{"status", "--short", "--branch"}, "## main\n?? notes.md\n", false, time.Unix(1, 0))
	staged := gitInvestigationOperation(runID, "staged", "git_diff", workspace, []string{"diff", "--no-ext-diff", "--cached"}, "", false, time.Unix(2, 0))
	unstaged := gitInvestigationOperation(runID, "unstaged", "git_diff", workspace, []string{"diff", "--no-ext-diff"}, "", false, time.Unix(3, 0))
	read := readInvestigationOperation(runID, "read-notes", "notes.md", 1, "# notes")
	read.CompletedAt = time.Unix(4, 0)
	var metadata struct {
		Read investigationRead `json:"investigation_read"`
	}
	if err := json.Unmarshal(read.Response.Metadata, &metadata); err != nil {
		t.Fatal(err)
	}
	metadata.Read.Full = true
	read.Response.Metadata, _ = json.Marshal(struct {
		Read investigationRead `json:"investigation_read"`
	}{metadata.Read})
	ops := []agent.OperationRecord{status, staged, unstaged, read}
	completion := investigationCompletion(context.Background(), workspace, runID, investigationContractV1, workPlan{}, ops, investigationCurrentFile)
	if completion.Criteria[0].Remaining != "" {
		t.Fatalf("current full read did not satisfy untracked evidence: %q", completion.Criteria[0].Remaining)
	}
	completion = investigationCompletion(context.Background(), workspace, runID, investigationContractV1, workPlan{}, []agent.OperationRecord{status, staged, unstaged}, investigationCurrentFile)
	if !strings.Contains(completion.Criteria[0].Remaining, "notes.md") || !strings.Contains(completion.Criteria[0].Remaining, "fully read") {
		t.Fatalf("missing untracked read diagnostic is not actionable: %q", completion.Criteria[0].Remaining)
	}
	read.CompletedAt = time.Unix(0, 0)
	completion = investigationCompletion(context.Background(), workspace, runID, investigationContractV1, workPlan{}, []agent.OperationRecord{status, staged, unstaged, read}, investigationCurrentFile)
	if !strings.Contains(completion.Criteria[0].Remaining, "notes.md") {
		t.Fatalf("untracked read predating status was accepted: %q", completion.Criteria[0].Remaining)
	}
}

func TestRestorePreInvestigationWorkCriteriaDescriptor(t *testing.T) {
	current := []tools.ToolDescriptor{{Name: workCriteriaTool, Description: workCriteriaDescription, InputSchema: json.RawMessage(workCriteriaSchema)}}
	previous, changed := RestorePreWorkCriteriaDescriptors(current)
	if !changed || string(previous[0].InputSchema) != preInvestigationWorkCriteriaSchema {
		t.Fatalf("previous work criteria schema not restored: changed=%v schema=%s", changed, previous[0].InputSchema)
	}
	if _, changed := RestorePreWorkCriteriaDescriptors(previous); changed {
		t.Fatal("historical work criteria schema was unexpectedly rewritten")
	}
}

func gitInvestigationOperation(runID, callID, tool, workspace string, args []string, content string, truncated bool, completed time.Time) agent.OperationRecord {
	details, err := json.Marshal(struct {
		CWD         string   `json:"cwd"`
		Args        []string `json:"args"`
		Truncated   bool     `json:"stdout_truncated"`
		StdoutBytes int64    `json:"stdout_bytes"`
	}{workspace, args, truncated, 20684})
	if err != nil {
		panic(err)
	}
	return agent.OperationRecord{RunID: runID, ToolCallID: callID, IdempotencyKey: callID, ToolName: tool, State: agent.OperationCompleted, CompletedAt: completed,
		Response: &tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: content}}, Details: details}}
}
