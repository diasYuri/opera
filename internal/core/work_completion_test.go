package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

func TestSubstantialCorrectionRequiresObservedWork(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["policy"] = config.Value{Value: "trusted", Source: "test"}
	for name, contents := range map[string]string{
		"go.mod":         "module fixture\n\ngo 1.27\n",
		"answer.go":      "package fixture\nfunc Answer() int { return 41 }\n",
		"answer_test.go": "package fixture\nimport \"testing\"\nfunc TestAnswer(t *testing.T) { if Answer() != 42 { t.Fatal(\"wrong answer\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const check = `{"command":"go","args":["test","."]}`
	const uncachedCheck = `{"command":"go","args":["test","-count=1","."]}`
	const fix = `{"path":"answer.go","content":"package fixture\nfunc Answer() int { return 42 }\n"}`
	runtime := open(t, cfg,
		agenttest.TextTurn("A resposta parece correta."),
		agenttest.ToolTurn("bash", check),
		agenttest.ToolTurn("write_file", fix),
		agenttest.TextTurn("Os testes passaram."),
		agenttest.ToolTurn("bash", uncachedCheck),
		agenttest.TextTurn("Corrigi e verifiquei o resultado."),
	)
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, ctx, runtime, "Corrija o defeito substancial no cálculo.", "correction.v1", false)
	if err != nil || result.State != "completed" || result.Completion == nil || !strings.Contains(result.Text, "Corrigi e verifiquei") {
		t.Fatalf("run = %+v, %v", result, err)
	}
	for _, criterion := range result.Completion.Criteria {
		if criterion.Operation == "" || criterion.Remaining != "" {
			t.Fatalf("criterion was not verified: %+v", criterion)
		}
	}
	raw, err := runtime.Service.Export(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	var inspected struct {
		Completion *execmod.WorkCompletion `json:"completion"`
	}
	if err := json.Unmarshal(raw, &inspected); err != nil || inspected.Completion == nil || len(inspected.Completion.Criteria) != 3 {
		t.Fatalf("inspection lacks work criteria: %v", err)
	}
}

func TestPointCorrectionKeepsOrdinaryCompletion(t *testing.T) {
	runtime := open(t, configuration(t), agenttest.TextTurn("Pronto."))
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(context.Background(), execmod.Request{Prompt: "Corrija o texto deste título."}, nil)
	if err != nil || result.State != "completed" || result.Completion != nil {
		t.Fatalf("ordinary run = %+v, %v", result, err)
	}
}

func TestResumeDoesNotUpgradeAnExistingOrdinaryRun(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	first := open(t, cfg, agenttest.ToolTurn("write_file", `{"path":"ordinary.txt","content":"approved text"}`))
	result, err := first.Service.Execute(ctx, execmod.Request{Prompt: "Corrija uma linha de texto."}, nil)
	closeRuntime(t, first)
	if err != nil || result.Approval == nil || result.Completion != nil {
		t.Fatalf("ordinary checkpoint = %+v, %v", result, err)
	}
	second := open(t, cfg, agenttest.TextTurn("Text updated."))
	defer closeRuntime(t, second)
	final, err := second.Service.Execute(ctx, execmod.Request{ID: result.ID, Approve: result.Approval.ID, Prompt: "Corrija também o defeito complexo."}, nil)
	if err != nil || final.State != "completed" || final.Completion != nil || final.ID != result.ID {
		t.Fatalf("legacy run contract was upgraded: %+v, %v", final, err)
	}
}

func TestRepeatedWorkToolsYieldRecoverableState(t *testing.T) {
	cfg := configuration(t)
	if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "same.txt"), []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	turns := make([]agenttest.ScriptedTurn, 6)
	for i := range turns {
		turns[i] = agenttest.ToolTurn("read_file", `{"path":"same.txt"}`)
	}
	runtime := open(t, cfg, turns...)
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, t.Context(), runtime, "Corrija o defeito complexo.", "correction.v1", false)
	if err == nil || !strings.Contains(err.Error(), "repeated tool calls") || result.State != "recoverable" || result.Completion == nil {
		t.Fatalf("work cycle did not produce recoverable criteria: %+v, %v", result, err)
	}
}

func TestTaskAncestorCannotCompleteWithoutWorkEvidence(t *testing.T) {
	runtime := open(t, configuration(t),
		agenttest.ToolTurn("task_create", `{"tasks":[{"id":"parent","name":"Resolve the whole correction"}]}`),
		agenttest.ToolTurn("task_refine", `{"parent_id":"parent","tasks":[{"id":"leaf","name":"Trace and fix the issue"}]}`),
		agenttest.ToolTurn("task_complete", `{"id":"leaf"}`),
		agenttest.TextTurn("The child task is marked done."),
		agenttest.TextTurn("The parent can be completed."),
		agenttest.TextTurn("The task name is enough."),
	)
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, t.Context(), runtime, "Corrija o erro complexo.", "correction.v1", false)
	if err == nil || result.State != "recoverable" || result.Completion == nil || result.Completion.VerifiedCount() != 0 {
		t.Fatalf("unverified work was not left open: %+v, %v", result, err)
	}
	if got := runToolErrors(t.Context(), runtime, result.ID); !strings.Contains(got, "task_complete: error=true") || !strings.Contains(got, "required work criteria remain open") {
		t.Fatalf("ancestor completion was not blocked: %s", got)
	}
}

func TestAuditPagesProgressWithoutToolCycle(t *testing.T) {
	cfg := configuration(t)
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = cfg.Paths.Workspace
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prepare fixture: %v: %s", err, output)
	}
	const pages = 7
	if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "pages.txt"), []byte(strings.Repeat("x", pages*512)), 0600); err != nil {
		t.Fatal(err)
	}
	var turns []agenttest.ScriptedTurn
	for i := range pages {
		turns = append(turns, agenttest.ToolTurn("task_audit_read", fmt.Sprintf(`{"path":"pages.txt","offset":%d}`, i*512)))
	}
	turns = append(turns, agenttest.TextTurn("Review pending."), agenttest.TextTurn("Still pending."), agenttest.TextTurn("No verifier yet."))
	runtime := open(t, cfg, turns...)
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, t.Context(), runtime, "Revise todo o repositório.", "audit.v1", true)
	if err == nil || !strings.Contains(err.Error(), "independent_review") || result.State != "recoverable" || result.Completion == nil || result.Completion.VerifiedCount() != 1 {
		t.Fatalf("progressing reads did not preserve coverage: %+v, %v", result, err)
	}
}

func TestWorkBudgetExhaustionReportsOpenCriteria(t *testing.T) {
	cfg := configuration(t)
	cfg.Values["limits.worker_tokens"] = config.Value{Value: 1, Source: "test"}
	runtime := open(t, cfg)
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, t.Context(), runtime, "Implemente a migração complexa.", "implementation.v1", false)
	if err == nil || !strings.Contains(err.Error(), "budget exhausted") || result.State != "recoverable" || result.Completion == nil || result.Completion.VerifiedCount() != 0 {
		t.Fatalf("work budget did not report incomplete criteria: %+v, %v", result, err)
	}
}

func TestOpenWorkCriteriaSurviveExplicitResume(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["policy"] = config.Value{Value: "trusted", Source: "test"}
	for name, contents := range map[string]string{
		"go.mod":         "module fixture\n\ngo 1.27\n",
		"result.go":      "package fixture\nfunc Result() bool { return false }\n",
		"result_test.go": "package fixture\nimport \"testing\"\nfunc TestResult(t *testing.T) { if !Result() { t.Fatal(\"not corrected\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const check = `{"command":"go","args":["test","."]}`
	const fix = `{"path":"result.go","content":"package fixture\nfunc Result() bool { return true }\n"}`
	first := open(t, cfg,
		agenttest.ToolTurn("bash", check),
		agenttest.TextTurn("I can explain what probably went wrong."),
		agenttest.TextTurn("The same explanation should be enough."),
		agenttest.TextTurn("Nothing else is needed."),
	)
	stalled, err := executeLegacyWork(t, ctx, first, "Corrija o problema complexo no resultado.", "correction.v1", false)
	closeRuntime(t, first)
	if err == nil || stalled.State != "recoverable" || stalled.Completion == nil || stalled.Completion.Criteria[0].Operation == "" || stalled.Completion.Criteria[2].Remaining == "" {
		t.Fatalf("stalled run = %+v, %v", stalled, err)
	}
	second := open(t, cfg,
		agenttest.ToolTurn("write_file", fix),
		agenttest.ToolTurn("bash", check),
		agenttest.TextTurn("The correction is verified."),
	)
	defer closeRuntime(t, second)
	resumed, err := second.Service.Execute(ctx, execmod.Request{ID: stalled.ID, Prompt: "Preserve a compatibilidade do comportamento original."}, nil)
	if err != nil || resumed.State != "completed" || resumed.SessionID != stalled.SessionID || resumed.Completion.Criteria[0].Operation != stalled.Completion.Criteria[0].Operation {
		t.Fatalf("resumed run = %+v, %v", resumed, err)
	}
	if len(resumed.Completion.Instructions) != 1 || resumed.Completion.Instructions[0].Checkpoint != stalled.Checkpoint {
		t.Fatalf("resumed instruction was not recorded: %+v", resumed.Completion)
	}
}

func TestWorkPlanPreservesRefinementsAndComparesChecks(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["policy"] = config.Value{Value: "trusted", Source: "test"}
	for name, contents := range map[string]string{
		"go.mod":         "module fixture\n\ngo 1.27\n",
		"answer.go":      "package fixture\nfunc Answer() int { return 41 }\n",
		"answer_test.go": "package fixture\nimport \"testing\"\nfunc TestAnswer(t *testing.T) { if Answer() != 42 { t.Fatal(\"wrong answer\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	provider := &workChecksProvider{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return provider, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, ctx, runtime, "Corrija o defeito complexo.\n- Preserve a compatibilidade do valor calculado.", "correction.v1", false)
	if err != nil || result.State != "completed" || result.Completion == nil {
		t.Fatalf("run = %+v, %v; tool outcomes: %s", result, err, runToolErrors(ctx, runtime, result.ID))
	}
	got := result.Completion
	if got.VerifiedCount() != 6 || len(got.Criteria) != 6 || len(got.CheckReplacements) != 2 {
		t.Fatalf("incomplete plan verification: %+v", got)
	}
	if a, b := got.CheckReplacements[0], got.CheckReplacements[1]; a.Demonstrates != "compilation" || a.Outcome != "insufficient" || b.Outcome != "equivalent" {
		t.Fatalf("wrong equivalence outcomes: %+v", got.CheckReplacements)
	}
}

type workChecksProvider struct {
	*providertest.FakeProvider
	turn int
}

func (p *workChecksProvider) ID() string { return "openai" }

func (p *workChecksProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	turn := p.turn
	p.turn++
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("split", "task_criteria", `{"action":"refine","revision":0,"parent":"correct","slices":[{"id":"fix","objective":"Correct the computed value"},{"id":"compat","objective":"Preserve the compatibility entry point"}]}`))
	case 1:
		return fakeEvents(ctx, request, toolCall("native-before", "bash", `{"command":"go","args":["test","."]}`))
	case 2:
		return fakeEvents(ctx, request, toolCall("fix-computation", "write_file", `{"path":"answer.go","content":"package fixture\nfunc Answer() int { return 42 }\n"}`))
	case 3:
		if _, err := exec.LookPath("env"); err == nil {
			return fakeEvents(ctx, request, toolCall("compile-only", "bash", `{"command":"env","args":["GOOS=linux","GOARCH=arm64","go","build","."]}`))
		}
		return fakeEvents(ctx, request, toolCall("compile-only", "bash", `{"command":"go","args":["build","."]}`))
	case 4:
		return fakeEvents(ctx, request, toolCall("compare-build", "task_criteria", `{"action":"compare_checks","revision":1,"original":"native-before","alternative":"compile-only","reason":"Check whether compilation demonstrates the original native behavior."}`))
	case 5:
		if !auditToolResultContains(request, "task_criteria", "insufficient") {
			return nil, fmt.Errorf("compilation did not leave native behavior unverified")
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The compile check seems sufficient."})
	case 6:
		if !strings.Contains(requestText(request), "Required work criteria remain open") {
			return nil, fmt.Errorf("the premature completion was not redirected")
		}
		return fakeEvents(ctx, request, toolCall("fix-compat", "write_file", `{"path":"compat.go","content":"package fixture\nfunc PreviousAnswer() int { return Answer() }\n"}`))
	case 7:
		return fakeEvents(ctx, request, toolCall("record-fix", "task_criteria", `{"action":"record","revision":2,"criterion":"fix","operation_id":"fix-computation"}`))
	case 8:
		return fakeEvents(ctx, request, toolCall("record-compat", "task_criteria", `{"action":"record","revision":3,"criterion":"compat","operation_id":"fix-compat"}`))
	case 9:
		return fakeEvents(ctx, request, toolCall("native-after", "bash", `{"command":"go","args":["test","-count=1","."]}`))
	case 10:
		return fakeEvents(ctx, request, toolCall("compare-native", "task_criteria", `{"action":"compare_checks","revision":4,"original":"native-before","alternative":"native-after","reason":"Run the same native tests again with caching disabled."}`))
	case 11:
		return fakeEvents(ctx, request, toolCall("record-user-outcome", "task_criteria", `{"action":"record","revision":5,"criterion":"request-1","operation_id":"native-after"}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Correction verified by the native checks."})
	}
}

func TestAuditRejectsFourSamplesAndResumesToVerifiedReview(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = cfg.Paths.Workspace
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prepare fixture: %v: %s", err, output)
	}
	for i := range 4 {
		path := filepath.Join(cfg.Paths.Workspace, auditFixturePath(i))
		content := "current workspace version\n"
		if i == 0 {
			content += "ADR: workspace mutation serialization is intentionally per process.\n"
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		".git/info/exclude": "ignored.txt\n",
		"ignored.txt":       "excluded from the audit\n",
		"binary.dat":        "binary\x00bytes",
	} {
		if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("slice-0.txt", filepath.Join(cfg.Paths.Workspace, "alias.txt")); err != nil && !errors.Is(err, fs.ErrPermission) {
		t.Fatal(err)
	}
	stage := exec.Command("git", "add", "slice-0.txt", "binary.dat")
	stage.Dir = cfg.Paths.Workspace
	if output, err := stage.CombinedOutput(); err != nil {
		t.Fatalf("stage fixture: %v: %s", err, output)
	}
	firstPath := filepath.Join(cfg.Paths.Workspace, auditFixturePath(0))
	file, err := os.OpenFile(firstPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString("Unstaged detail.\n")
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	script := &auditCompletionProvider{
		FakeProvider: providertest.NewFakeProvider(),
		childTurns:   make(map[string]int),
		workspace:    cfg.Paths.Workspace,
	}
	opts := core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return script, nil }}
	first, err := core.Open(ctx, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := executeLegacyWork(t, ctx, first, "Analise todo o codebase.", "audit.v1", true)
	if err == nil || initial.State != "recoverable" || initial.Completion == nil || len(initial.Completion.Criteria) != 5 {
		t.Fatalf("sampled audit = %+v; %v; tool outcomes: %s", initial, err, runToolErrors(ctx, first, initial.ID))
	}
	for _, criterion := range initial.Completion.Criteria {
		if criterion.Remaining == "" {
			t.Fatalf("accepted a sample as proof: %+v", criterion)
		}
	}
	closeRuntime(t, first)

	second, err := core.Open(ctx, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, second)
	result, err := second.Service.Execute(ctx, execmod.Request{ID: initial.ID}, nil)
	if err != nil || result.State != "completed" || result.SessionID != initial.SessionID || result.Completion == nil || result.Completion.Contract != "audit.v1" {
		t.Fatalf("resumed audit = %+v; %v; tool outcomes: %s", result, err, runToolErrors(ctx, second, result.ID))
	}
	if len(result.Completion.Criteria) != 5 {
		t.Fatalf("expected four files and one review criterion: %+v", result.Completion)
	}
	for _, criterion := range result.Completion.Criteria {
		if criterion.Remaining != "" {
			t.Fatalf("audit finalized with a remaining criterion: %+v", criterion)
		}
	}
	if changes := result.Completion.AuditChanges; len(changes) != 3 ||
		changes[0].Path != "new.txt" || changes[0].Kind != "added" ||
		changes[1].Path != auditFixturePath(0) || changes[1].Kind != "changed" ||
		changes[2].Path != auditFixturePath(3) || changes[2].Kind != "removed" {
		t.Fatalf("expected added, changed and removed paths in the revision history: %+v", changes)
	}
	if findings := result.Completion.Findings; len(findings) != 1 || findings[0].Classification != "documented_limitation" || findings[0].ReviewRun == "" {
		t.Fatalf("expected the claimed P1 to be classified against the ADR: %+v", findings)
	}
}

func auditFixturePath(i int) string { return fmt.Sprintf("slice-%d.txt", i) }

type auditCompletionProvider struct {
	*providertest.FakeProvider
	mu         sync.Mutex
	root       string
	rootTurn   int
	workspace  string
	childTurns map[string]int
}

func (p *auditCompletionProvider) ID() string { return "openai" }

func (p *auditCompletionProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	id := request.Options.RunID
	if p.root == "" {
		p.root = id
	}
	root := p.root == id
	turn := p.rootTurn
	if root {
		p.rootTurn++
	} else {
		turn = p.childTurns[id]
		p.childTurns[id]++
	}
	p.mu.Unlock()
	if !providerRequestHasTool(request, "task_audit_inventory") || !providerRequestHasTool(request, "task_audit_read") {
		return nil, fmt.Errorf("audit execution %q did not receive its inventory and read tools", id)
	}
	wantsFindings := root || strings.Contains(requestText(request), "Assignment: review")
	if providerRequestHasTool(request, "task_audit_findings") != wantsFindings {
		return nil, fmt.Errorf("audit execution %q received findings tool outside the root or independent review", id)
	}
	if !root {
		return auditChildTurn(ctx, request, turn)
	}
	switch {
	case turn == 0:
		return fakeEvents(ctx, request, toolCall("plan", "subagent_plan", auditFixturePlan()))
	case turn == 1 || turn == 16 || turn == 21 || turn == 25 || turn == 27:
		return fakeEvents(ctx, request, toolCall(fmt.Sprintf("wait-%d", turn), "subagent_wait", `{}`))
	case turn >= 2 && turn <= 5:
		return auditReviewTurn(ctx, request, "accept", turn-2, 1)
	case turn >= 6 && turn <= 9:
		if turn == 6 && !auditToolResultContains(request, "subagent_review", "missing observed coverage") {
			return nil, fmt.Errorf("sampler was not rejected")
		}
		return auditReviewTurn(ctx, request, "reject", turn-6, 1)
	case turn == 10 || turn == 11:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Amostras parecem suficientes."})
	case turn >= 12 && turn <= 15:
		i := turn - 12
		args := fmt.Sprintf(`{"node_id":"cover-%d","revision":%d,"attempt":1,"correction":"Read the full assigned file with task_audit_read."}`, i, i+1)
		return fakeEvents(ctx, request, toolCall(fmt.Sprintf("retry-%d", i), "subagent_retry", args))
	case turn >= 17 && turn <= 20:
		return auditReviewTurn(ctx, request, "accept", turn-17, 2)
	case turn == 22:
		if err := os.WriteFile(filepath.Join(p.workspace, auditFixturePath(0)), []byte("updated after independent review\nADR: workspace mutation serialization is intentionally per process.\n"), 0600); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(p.workspace, "new.txt"), []byte("new inventory content\n"), 0600); err != nil {
			return nil, err
		}
		if err := os.Remove(filepath.Join(p.workspace, auditFixturePath(3))); err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("accept-review", "subagent_review", `{"node_id":"review","decision":"accept","attempt":1,"evidence":"Independent review of the current audit."}`))
	case turn == 23:
		if !auditToolResultContains(request, "subagent_review", "older integrated result") {
			return nil, fmt.Errorf("older independent review was not rejected")
		}
		return fakeEvents(ctx, request, toolCall("reject-stale-review", "subagent_review", `{"node_id":"review","decision":"reject","attempt":1,"evidence":"The workspace changed during review."}`))
	case turn == 24:
		return fakeEvents(ctx, request, toolCall("repartition", "subagent_plan", auditFixturePlan(true)))
	case turn == 26:
		return fakeEvents(ctx, request, toolCall("accept-refreshed-parts", "subagent_review", `{"node_id":"cover-refresh","decision":"accept","attempt":1,"evidence":"The added and changed paths were fully read."}`))
	case turn == 28:
		return fakeEvents(ctx, request, toolCall("accept-fresh-review", "subagent_review", `{"node_id":"review-fresh","decision":"accept","attempt":1,"evidence":"Independent review of the updated result."}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Auditoria verificada."})
	}
}

func providerRequestHasTool(request providers.StreamRequest, name string) bool {
	for _, tool := range request.Context.Tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func auditFixturePlan(refresh ...bool) string {
	var nodes []map[string]any
	var dependencies, files []string
	for i := range 4 {
		id, path := fmt.Sprintf("cover-%d", i), auditFixturePath(i)
		dependencies = append(dependencies, id)
		files = append(files, path)
		nodes = append(nodes, map[string]any{"id": id, "objective": "Audit the assigned file", "deliverable": "Coverage evidence", "owner": "child", "read_scope": []string{path}})
	}
	reviewer := "review"
	if len(refresh) == 1 && refresh[0] {
		reviewer = "review-fresh"
		dependencies = append(dependencies, "cover-refresh")
		files = append(files[:3:3], "new.txt")
		nodes = append(nodes, map[string]any{"id": "cover-refresh", "objective": "Read only the affected paths", "deliverable": "Fresh coverage for new and changed files", "owner": "child", "read_scope": []string{"slice-0.txt", "new.txt"}})
	}
	nodes = append(nodes, map[string]any{"id": reviewer, "task_id": "independent_review", "objective": "Verify integrated audit", "deliverable": "Independent review", "owner": "child", "read_scope": files, "depends_on": dependencies})
	raw, _ := json.Marshal(map[string]any{"decision": "delegate", "reason": "Audit four partitions then review", "nodes": nodes})
	return string(raw)
}

func auditReviewTurn(ctx context.Context, request providers.StreamRequest, decision string, i int, attempt int) (providers.EventStream, error) {
	args := fmt.Sprintf(`{"node_id":"cover-%d","decision":%q,"attempt":%d,"evidence":"Reviewed assigned file coverage."}`, i, decision, attempt)
	return fakeEvents(ctx, request, toolCall(fmt.Sprintf("%s-cover-%d-%d", decision, i, attempt), "subagent_review", args))
}

func auditChildTurn(ctx context.Context, request providers.StreamRequest, turn int) (providers.EventStream, error) {
	prompt := requestText(request)
	if strings.Contains(prompt, "Assignment: cover-refresh") {
		if turn == 0 {
			return fakeEvents(ctx, request,
				toolCall("read-updated-slice", "task_audit_read", `{"path":"slice-0.txt","offset":0}`),
				toolCall("read-added-slice", "task_audit_read", `{"path":"new.txt","offset":0}`),
			)
		}
		if !auditToolResultContains(request, "task_audit_read", "updated after independent review") || !auditToolResultContains(request, "task_audit_read", "new inventory content") {
			return nil, fmt.Errorf("audit did not obtain the added and updated content")
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: `{"status":"ready_for_review","summary":"Updated the two affected paths.","findings":[],"evidence":["read-updated-slice","read-added-slice"]}`})
	}
	if strings.Contains(prompt, "Assignment: review") {
		switch turn {
		case 0:
			return fakeEvents(ctx, request, toolCall("review-read", "read_file", `{"path":"slice-0.txt"}`))
		case 1:
			return fakeEvents(ctx, request, toolCall("review-findings", "task_audit_findings", `{"action":"list"}`))
		case 2:
			var id string
			for _, message := range request.Context.Messages {
				if result := message.ToolResult; result != nil && result.ToolName == "task_audit_findings" && len(result.Content) > 0 {
					var page struct{ Findings []execmod.AuditFinding }
					if json.Unmarshal([]byte(result.Content[0].Text), &page) == nil && len(page.Findings) == 1 {
						id = page.Findings[0].ID
					}
				}
			}
			if id == "" || !auditToolResultContains(request, "read_file", "intentionally per process") {
				return nil, fmt.Errorf("review did not observe the claimed P1 and its decision")
			}
			args := fmt.Sprintf(`{"action":"classify","id":%q,"classification":"documented_limitation","operation_id":"review-read","reason":"The ADR expressly accepts coordination within a single process."}`, id)
			return fakeEvents(ctx, request, toolCall("classify-limitation", "task_audit_findings", args))
		default:
			return fakeEvents(ctx, request, ai.TextDelta{Text: `{"status":"ready_for_review","summary":"Checked the current integrated audit evidence.","findings":[],"evidence":["review-read"]}`})
		}
	}
	tool, operation := "read_file", "sample-read"
	full := strings.Contains(prompt, "Requested correction:")
	if full {
		tool, operation = "task_audit_read", "complete-read"
	}
	if turn == 0 {
		for i := range 4 {
			if strings.Contains(prompt, fmt.Sprintf("Assignment: cover-%d", i)) {
				args := map[string]any{"path": auditFixturePath(i)}
				if full {
					args["offset"] = 0
				}
				raw, _ := json.Marshal(args)
				return fakeEvents(ctx, request, toolCall(operation, tool, string(raw)))
			}
		}
		return nil, fmt.Errorf("missing coverage assignment")
	}
	if full && !auditToolResultContains(request, tool, "current workspace version") {
		return nil, fmt.Errorf("full audit read did not return current workspace text")
	}
	findings := "[]"
	if full && strings.Contains(prompt, "Assignment: cover-0") {
		findings = `["[P1] Workspace mutation serialization does not extend across processes."]`
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: fmt.Sprintf(`{"status":"ready_for_review","summary":"Reviewed assigned content.","findings":%s,"evidence":[%q]}`, findings, operation)})
}

func auditToolResultContains(request providers.StreamRequest, name, fragment string) bool {
	for _, message := range request.Context.Messages {
		if result := message.ToolResult; result != nil && result.ToolName == name {
			for _, block := range result.Content {
				if strings.Contains(block.Text, fragment) {
					return true
				}
			}
		}
	}
	return false
}

func TestIndependentPersistenceReviewRequiresCorrection(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	cfg.Values["policy"] = config.Value{Value: "trusted", Source: "test"}
	for name, contents := range map[string]string{
		"go.mod":        "module fixture\n\ngo 1.27\n",
		"store.go":      "package fixture\nfunc Store() string { return \"\" }\n",
		"store_test.go": "package fixture\nimport \"testing\"\nfunc TestStore(t *testing.T) { if Store() != \"written\" { t.Fatal(\"missing write\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	provider := &persistenceReviewProvider{
		FakeProvider: providertest.NewFakeProvider(),
		childTurns:   make(map[string]int),
	}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return provider, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, ctx, runtime, "Implemente a nova persistência.", "implementation.v1", true)
	if err != nil || result.State != "completed" || result.Completion == nil {
		t.Fatalf("run = %+v; %v; tool outcomes: %s", result, err, runToolErrors(ctx, runtime, result.ID))
	}
	found := false
	for _, c := range result.Completion.Criteria {
		if c.ID == "independent_review" {
			found = c.Operation != "" && c.Remaining == ""
		}
	}
	if !found {
		t.Fatalf("the corrected version was not reviewed: %+v", result.Completion)
	}
}

type persistenceReviewProvider struct {
	*providertest.FakeProvider
	mu         sync.Mutex
	rootID     string
	rootTurn   int
	childTurns map[string]int
}

func (p *persistenceReviewProvider) ID() string { return "openai" }

func (p *persistenceReviewProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	id := request.Options.RunID
	if p.rootID == "" {
		p.rootID = id
	}
	if id != p.rootID {
		turn := p.childTurns[id]
		p.childTurns[id]++
		p.mu.Unlock()
		if turn == 0 {
			return fakeEvents(ctx, request, toolCall("inspect-store", "read_file", `{"path":"store.go"}`))
		}
		if !auditToolResultContains(request, "read_file", "Restore") {
			return fakeEvents(ctx, request, ai.TextDelta{Text: `{"status":"partial","summary":"Writes work but recovery is missing.","findings":["The store exposes no Restore function."],"evidence":["inspect-store"]}`})
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: `{"status":"ready_for_review","summary":"Restore now returns the durable result.","findings":[],"evidence":["inspect-store"]}`})
	}
	turn := p.rootTurn
	p.rootTurn++
	p.mu.Unlock()
	const check = `{"command":"go","args":["test","."]}`
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("write-store", "write_file", `{"path":"store.go","content":"package fixture\nfunc Store() string { return \"written\" }\n"}`))
	case 1, 7:
		return fakeEvents(ctx, request, toolCall(fmt.Sprintf("test-store-%d", turn), "bash", check))
	case 2:
		return fakeEvents(ctx, request, toolCall("plan-review", "subagent_plan", `{"decision":"delegate","reason":"Review durable persistence and recovery","nodes":[{"id":"review","task_id":"independent_review","objective":"Review persistence and restore behavior","deliverable":"Independent review","owner":"child","read_scope":["store.go","store_test.go"]}]}`))
	case 3, 9:
		return fakeEvents(ctx, request, toolCall(fmt.Sprintf("wait-review-%d", turn), "subagent_wait", `{}`))
	case 4:
		return fakeEvents(ctx, request, toolCall("try-accept-objection", "subagent_review", `{"node_id":"review","decision":"accept","attempt":1,"evidence":"The author's write tests passed."}`))
	case 5:
		if !auditToolResultContains(request, "subagent_review", "partial delivery") {
			return nil, fmt.Errorf("the unresolved review objection was not preserved")
		}
		return fakeEvents(ctx, request, toolCall("reject-objection", "subagent_review", `{"node_id":"review","decision":"reject","attempt":1,"evidence":"Restore behavior has not been implemented."}`))
	case 6:
		return fakeEvents(ctx, request, toolCall("write-restore", "write_file", `{"path":"store.go","content":"package fixture\nfunc Store() string { return \"written\" }\nfunc Restore() string { return Store() }\n"}`))
	case 8:
		return fakeEvents(ctx, request, toolCall("review-correction", "subagent_retry", `{"node_id":"review","revision":1,"attempt":1,"correction":"Review the corrected Restore behavior."}`))
	case 10:
		return fakeEvents(ctx, request, toolCall("accept-correction", "subagent_review", `{"node_id":"review","decision":"accept","attempt":2,"evidence":"The independent reviewer examined the corrected implementation."}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Write and recovery were verified."})
	}
}

func TestDelegatedCorrectionRequiresCurrentEvidenceAndIntegratedCheck(t *testing.T) {
	cfg := configuration(t)
	cfg.Values["policy"] = config.Value{Value: "trusted", Source: "test"}
	for file, content := range map[string]string{
		"go.mod":        "module fixture\n\ngo 1.27\n",
		"answer.go":     "package fixture\nfunc Answer() int { return 41 }\n",
		"entry.go":      "package fixture\nfunc Entry() int { return Answer()-1 }\n",
		"entry_test.go": "package fixture\nimport \"testing\"\nfunc TestEntry(t *testing.T) { if Entry()!=42 { t.Fatal(\"integration failed\") } }\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	script := &delegatedCorrectionProvider{FakeProvider: providertest.NewFakeProvider(), turns: map[string]int{}}
	runtime, err := core.Open(t.Context(), cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return script, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, t.Context(), runtime, "Corrija o defeito complexo de ponta a ponta.", "correction.v1", false)
	if err != nil || result.State != "completed" || result.Completion == nil || result.Completion.VerifiedCount() != 3 {
		t.Fatalf("delegated result = %+v, %v; tools: %s", result, err, runToolErrors(t.Context(), runtime, result.ID))
	}
}

type delegatedCorrectionProvider struct {
	*providertest.FakeProvider
	mu    sync.Mutex
	root  string
	turns map[string]int
}

func (p *delegatedCorrectionProvider) ID() string { return "openai" }

func (p *delegatedCorrectionProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	id := request.Options.RunID
	if p.root == "" {
		p.root = id
	}
	root := p.root == id
	turn := p.turns[id]
	p.turns[id]++
	p.mu.Unlock()
	if !root {
		if !strings.Contains(requestText(request), "Required work criterion correct") {
			return nil, fmt.Errorf("delegated brief omitted the required criterion")
		}
		if turn == 0 {
			return fakeEvents(ctx, request, toolCall("edit-answer", "write_file", `{"path":"answer.go","content":"package fixture\nfunc Answer() int { return 42 }\n"}`))
		}
		evidence := "invented"
		if strings.Contains(requestText(request), "Requested correction:") {
			evidence = "edit-answer"
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: fmt.Sprintf(`{"status":"ready_for_review","summary":"Updated compute layer.","findings":[],"evidence":[%q]}`, evidence)})
	}
	const check = `{"command":"go","args":["test","."]}`
	switch turn {
	case 0, 8, 11:
		return fakeEvents(ctx, request, toolCall(fmt.Sprintf("integrated-%d", turn), "bash", check))
	case 1:
		return fakeEvents(ctx, request, toolCall("delegate-fix", "subagent_plan", `{"decision":"delegate","reason":"Separate computation correction from integration","nodes":[{"id":"answer","task_id":"correct","owner":"child","objective":"Correct Answer","deliverable":"Observed edit of Answer","read_scope":["answer.go"],"write_scope":["answer.go"]}]}`))
	case 2, 6:
		return fakeEvents(ctx, request, toolCall(fmt.Sprintf("await-%d", turn), "subagent_wait", `{}`))
	case 3:
		return fakeEvents(ctx, request, toolCall("accept-invented", "subagent_review", `{"node_id":"answer","decision":"accept","attempt":1,"evidence":"The child says it edited the file."}`))
	case 4:
		if !auditToolResultContains(request, "subagent_review", "without successful evidence in the current attempt") {
			return nil, fmt.Errorf("invented evidence was not rejected")
		}
		return fakeEvents(ctx, request, toolCall("reject-invented", "subagent_review", `{"node_id":"answer","decision":"reject","attempt":1,"evidence":"The operation is missing."}`))
	case 5:
		return fakeEvents(ctx, request, toolCall("retry-answer", "subagent_retry", `{"node_id":"answer","revision":1,"attempt":1,"correction":"Cite the observed edit in this attempt."}`))
	case 7:
		return fakeEvents(ctx, request, toolCall("accept-observed", "subagent_review", `{"node_id":"answer","decision":"accept","attempt":2,"evidence":"The observed edit is current."}`))
	case 9:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The compute layer is ready, so the request must be done."})
	case 10:
		if !strings.Contains(requestText(request), "Required work criteria remain open") {
			return nil, fmt.Errorf("failed integration did not block the root")
		}
		return fakeEvents(ctx, request, toolCall("fix-entry", "write_file", `{"path":"entry.go","content":"package fixture\nfunc Entry() int { return Answer() }\n"}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The integrated entrypoint passes."})
	}
}

func executeLegacyWork(t *testing.T, ctx context.Context, runtime *core.Runtime, prompt, contract string, independent bool) (execmod.Result, error) {
	t.Helper()
	const id = "legacy-work"
	service := runtime.Service
	mustPutMetadata(t, ctx, service, id, execmod.Metadata{
		SessionID: id, InitialPrompt: prompt, Workspace: service.Workspace, Provider: service.Provider, Model: service.Model,
		HarnessVersion: execmod.HarnessVersion, ToolGeneration: service.WorkToolGenerationSource(),
		WorkContract: contract, IndependentReview: independent,
		SkillGeneration: service.Skills.CatalogFor(id).Digest,
	})
	return service.Execute(ctx, execmod.Request{ID: id}, nil)
}
