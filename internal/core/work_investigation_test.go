package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	app "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

func TestRepositoryInvestigationRequiresDirectEvidence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		found bool
		local bool
	}{
		{name: "alias in committed source", found: true},
		{name: "alias in local change", found: true, local: true},
		{name: "no observed target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configuration(t)
			path := filepath.Join(cfg.Paths.Workspace, "recovery.go")
			fixture := "package fixture\n\n"
			if tc.found && !tc.local {
				fixture += "// o batman está aqui\n"
			}
			if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"init", "-q"}, {"add", "recovery.go"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "Seed fixture"}} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = cfg.Paths.Workspace
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("prepare git fixture: %v: %s", err, output)
				}
			}
			if tc.local {
				if err := os.WriteFile(path, []byte(fixture+"// o batman está aqui\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			script := &investigationScript{FakeProvider: providertest.NewFakeProvider(), found: tc.found, local: tc.local}
			runtime, err := core.Open(t.Context(), cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
				return script, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer closeRuntime(t, runtime)
			result, err := executeLegacyWork(t, t.Context(), runtime, "Investigue o codebase para encontrar o easter egg de heroi", "investigation.coverage.v1", false)
			if result.Completion == nil || result.Completion.Contract != "investigation.coverage.v1" {
				t.Fatalf("request did not activate investigation: %+v, %v", result, err)
			}
			if !tc.found {
				if err != nil || result.State != "completed" || result.Completion.Located != nil || !strings.Contains(result.Text, "does not prove absence") || !result.Completion.Criteria[1].Partial {
					t.Fatalf("absence was treated as established: %+v, %v", result, err)
				}
				return
			}
			hit := result.Completion.Located
			if err != nil || result.State != "completed" || hit == nil || hit.Path != "recovery.go" || hit.Line != 3 || result.Completion.VerifiedCount() != 3 {
				t.Fatalf("investigation evidence: %+v, %v, tool outcomes: %s", result, err, runToolErrors(t.Context(), runtime, result.ID))
			}
		})
	}
}

func TestPointRepositoryLookupCompletesFromPositiveEvidence(t *testing.T) {
	cfg := configuration(t)
	path := filepath.Join(cfg.Paths.Workspace, "recovery.go")
	baseline := "package fixture\n" + strings.Repeat("// baseline line for a large local diff\n", 1000)
	if err := os.WriteFile(path, []byte(baseline), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "add", "recovery.go"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "Seed fixture"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = cfg.Paths.Workspace
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("prepare git fixture: %v: %s", err, output)
		}
	}
	changed := "package fixture\n" + strings.Repeat("// changed local line that makes the complete diff exceed ordinary tool output limits\n", 1000)
	targetLine := strings.Count(changed, "\n") + 1
	changed += "// o batman está aqui\n"
	if err := os.WriteFile(path, []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	diff := exec.CommandContext(t.Context(), "git", "diff", "--no-ext-diff")
	diff.Dir = cfg.Paths.Workspace
	if output, err := diff.Output(); err != nil || len(output) <= 20000 {
		t.Fatalf("fixture diff must exceed the configured output budget: bytes=%d err=%v", len(output), err)
	}
	script := &pointInvestigationScript{FakeProvider: providertest.NewFakeProvider(), targetLine: targetLine}
	runtime, err := core.Open(t.Context(), cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return script, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := executeLegacyWork(t, t.Context(), runtime, "Encontre o easter egg no codebase", "investigation.point.v1", false)
	if err != nil || result.State != "completed" || result.Completion == nil || result.Completion.Contract != "investigation.point.v1" || result.Completion.VerifiedCount() != 1 {
		t.Fatalf("point lookup completion: %+v, %v, tool outcomes: %s", result, err, runToolErrors(t.Context(), runtime, result.ID))
	}
	if result.Completion.Located == nil || result.Completion.Located.Path != "recovery.go" || result.Completion.Located.Line != targetLine {
		t.Fatalf("positive evidence was not retained: %+v", result.Completion)
	}
}

func TestBroadInvestigationReportsVerifiedPartialCoverage(t *testing.T) {
	ctx := t.Context()
	cfg := configuration(t)
	root := cfg.Paths.Workspace
	if err := os.WriteFile(filepath.Join(root, "recovery.go"), []byte("package fixture\n\n// o batman está aqui\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "binary"), []byte{0, 1}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("recovery.go", filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	large, err := os.Create(filepath.Join(root, "large"))
	if err != nil {
		t.Fatal(err)
	}
	if err := large.Truncate(16*1024*1024 + 1); err != nil {
		t.Fatal(err)
	}
	if err := large.Close(); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "fixture"}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	firstScript := &unfinishedPointInvestigationScript{FakeProvider: providertest.NewFakeProvider()}
	firstRuntime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return firstScript, nil }})
	if err != nil {
		t.Fatal(err)
	}
	first, firstErr := executeLegacyWork(t, ctx, firstRuntime, "Find all references in the codebase", "investigation.coverage.v1", false)
	if firstErr == nil || first.State != "recoverable" {
		t.Fatalf("initial checkpoint = %+v, %v", first, firstErr)
	}
	closeRuntime(t, firstRuntime)
	script := &resumePartialInvestigationScript{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ResumeID: first.ID, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return script, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, app.Request{ID: first.ID}, nil)
	if err != nil || result.Completion == nil || len(result.Completion.CoverageExclusions) != 3 || !result.Completion.Criteria[2].Partial || result.Completion.VerifiedCount() != 2 || !strings.Contains(result.Text, "Partial workspace coverage") {
		t.Fatalf("partial result = %+v, %v", result, err)
	}
}

type resumePartialInvestigationScript struct {
	*providertest.FakeProvider
	turn int
}

func (s *resumePartialInvestigationScript) ID() string { return "openai" }
func (s *resumePartialInvestigationScript) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	turn := s.turn
	s.turn++
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("resume-status", "git_status", `{}`), toolCall("resume-full", "read_file", `{"path":"recovery.go"}`))
	case 1:
		return fakeEvents(ctx, request, toolCall("resume-record", "task_criteria", `{"action":"record","revision":0,"criterion":"located_target","operation_id":"legacy-read","reason":"o batman está aqui"}`))
	case 2:
		return fakeEvents(ctx, request, toolCall("resume-done", "task_complete", `{"id":"investigate"}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "A fonte foi localizada; a cobertura é parcial."})
	}
}

func TestPreInvestigationCriteriaCheckpointResumesWithLegacyRecordArguments(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "recovery.go"), []byte("package fixture\n\n// o batman está aqui\n"), 0600); err != nil {
		t.Fatal(err)
	}
	firstScript := &unfinishedPointInvestigationScript{FakeProvider: providertest.NewFakeProvider()}
	firstRuntime, err := core.Open(ctx, cfg, core.Options{Profile: core.ProfileHeadless, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return firstScript, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := executeLegacyWork(t, ctx, firstRuntime, "Encontre a flag principal no codebase", "investigation.point.v1", false)
	if err == nil || first.State != "recoverable" || first.Completion == nil || first.Completion.Contract != appPointInvestigationContract {
		closeRuntime(t, firstRuntime)
		t.Fatalf("initial checkpoint = %+v, %v", first, err)
	}
	metadata, err := firstRuntime.Service.Metadata(ctx, first.ID)
	if err != nil {
		closeRuntime(t, firstRuntime)
		t.Fatal(err)
	}
	legacyGeneration := firstRuntime.Extensions.PreWorkCriteriaGeneration()
	if legacyGeneration == "" || legacyGeneration == metadata.ToolGeneration {
		closeRuntime(t, firstRuntime)
		t.Fatalf("historical work criteria generation = %q, current = %q", legacyGeneration, metadata.ToolGeneration)
	}
	metadata.ToolGeneration = legacyGeneration
	raw, err := json.Marshal(metadata)
	if err == nil {
		err = firstRuntime.Service.Store.PutMetadata(ctx, "run:"+first.ID, raw)
	}
	if err != nil {
		closeRuntime(t, firstRuntime)
		t.Fatal(err)
	}
	closeRuntime(t, firstRuntime)

	resumeScript := &legacyRecordInvestigationScript{FakeProvider: providertest.NewFakeProvider()}
	resumed, err := core.Open(ctx, cfg, core.Options{Profile: core.ProfileHeadless, ResumeID: first.ID, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return resumeScript, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, resumed)
	result, err := resumed.Service.Execute(ctx, app.Request{ID: first.ID}, nil)
	if err != nil || result.State != "completed" || result.Completion == nil || result.Completion.VerifiedCount() != 1 {
		t.Fatalf("legacy work criteria checkpoint did not resume: %+v, %v", result, err)
	}
	if !resumeScript.usedLegacyArguments {
		t.Fatal("resumed checkpoint did not accept the legacy operation_id and reason fields")
	}
}

func TestPreCriteriaBroadCheckpointRetainsGitTools(t *testing.T) {
	ctx := t.Context()
	cfg := configuration(t)
	cmd := exec.CommandContext(ctx, "git", "init", "-q")
	cmd.Dir = cfg.Paths.Workspace
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	firstScript := &unfinishedPointInvestigationScript{FakeProvider: providertest.NewFakeProvider()}
	firstRuntime, err := core.Open(ctx, cfg, core.Options{Profile: core.ProfileHeadless, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return firstScript, nil }})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := executeLegacyWork(t, ctx, firstRuntime, "Find batman in codebase", "investigation.v1", false)
	metadata, err := firstRuntime.Service.Metadata(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.WorkContract != "investigation.v1" {
		t.Fatalf("contract = %q", metadata.WorkContract)
	}
	metadata.ToolGeneration = firstRuntime.Extensions.PreWorkCriteriaGeneration()
	raw, err := json.Marshal(metadata)
	if err == nil {
		err = firstRuntime.Service.Store.PutMetadata(ctx, "run:"+first.ID, raw)
	}
	if err != nil {
		t.Fatal(err)
	}
	closeRuntime(t, firstRuntime)
	script := &resumeGitInvestigationScript{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{Profile: core.ProfileHeadless, ResumeID: first.ID, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return script, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	_, _ = runtime.Service.Execute(ctx, app.Request{ID: first.ID}, nil)
	if !script.sawTools || !script.calledTools || !script.sawContext {
		t.Fatalf("resumed tools: Git visible=%v called=%v context visible=%v", script.sawTools, script.calledTools, script.sawContext)
	}
}

type resumeGitInvestigationScript struct {
	*providertest.FakeProvider
	turn                              int
	sawTools, calledTools, sawContext bool
}

func (s *resumeGitInvestigationScript) ID() string { return "openai" }
func (s *resumeGitInvestigationScript) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	if s.turn == 0 {
		s.turn++
		var status, diff, note, read bool
		for _, tool := range request.Context.Tools {
			if tool.Name == "git_status" {
				status = true
			}
			if tool.Name == "git_diff" {
				diff = true
			}
			note = note || tool.Name == "session_context_note"
			read = read || tool.Name == "session_context_read"
		}
		s.sawTools = status && diff
		s.sawContext = note && read
		return fakeEvents(ctx, request, toolCall("resume-status", "git_status", `{}`), toolCall("resume-diff", "git_diff", `{}`))
	}
	var statusOK, diffOK bool
	for _, message := range request.Context.Messages {
		if result := message.ToolResult; result != nil && !result.IsError {
			statusOK = statusOK || result.ToolName == "git_status"
			diffOK = diffOK || result.ToolName == "git_diff"
		}
	}
	s.calledTools = statusOK && diffOK
	return fakeEvents(ctx, request, ai.TextDelta{Text: "Incomplete investigation."})
}

const appPointInvestigationContract = "investigation.point.v1"

type investigationScript struct {
	*providertest.FakeProvider
	turn  int
	found bool
	local bool
}

type pointInvestigationScript struct {
	*providertest.FakeProvider
	turn       int
	targetLine int
}

func (s *pointInvestigationScript) ID() string { return "openai" }

func (s *pointInvestigationScript) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	turn := s.turn
	s.turn++
	switch turn {
	case 0:
		if strings.Contains(requestText(request), "workspace_changes") {
			return nil, fmt.Errorf("point lookup unexpectedly requires workspace Git coverage")
		}
		return fakeEvents(ctx, request, toolCall("read-target", "read_file", fmt.Sprintf(`{"path":"recovery.go","start_line":%d,"end_line":%d}`, s.targetLine, s.targetLine)))
	case 1:
		return fakeEvents(ctx, request, toolCall("list-observations", "task_criteria", `{"action":"list"}`))
	case 2:
		observation := investigationObservationID(request)
		if observation == "" || !auditToolResultContains(request, "task_criteria", `"observation_id":"`+observation+`"`) {
			return nil, fmt.Errorf("direct read was not exposed as a concise positive observation")
		}
		return fakeEvents(ctx, request, toolCall("record-target", "task_criteria", fmt.Sprintf(`{"action":"record","revision":0,"criterion":"located_target","observation_id":%q,"reason":"A linha identifica o easter egg no arquivo encontrado."}`, observation)))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: fmt.Sprintf("Encontrei o easter egg em recovery.go:%d.", s.targetLine)})
	}
}

func investigationObservationID(request providers.StreamRequest) string {
	var text strings.Builder
	for _, message := range request.Context.Messages {
		if result := message.ToolResult; result != nil && result.ToolName == "task_criteria" {
			for _, block := range result.Content {
				text.WriteString(block.Text)
			}
		}
	}
	const prefix = `"observation_id":"obs_`
	index := strings.Index(text.String(), prefix)
	if index < 0 {
		return ""
	}
	start := index + len(`"observation_id":"`)
	end := strings.IndexByte(text.String()[start:], '"')
	if end < 0 {
		return ""
	}
	return text.String()[start : start+end]
}

type unfinishedPointInvestigationScript struct {
	*providertest.FakeProvider
	turn int
}

func (s *unfinishedPointInvestigationScript) ID() string { return "openai" }

func (s *unfinishedPointInvestigationScript) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	s.turn++
	if s.turn == 1 {
		return fakeEvents(ctx, request, toolCall("legacy-read", "read_file", `{"path":"recovery.go","start_line":3,"end_line":3}`))
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: "A fonte ainda precisa ser registrada."})
}

type legacyRecordInvestigationScript struct {
	*providertest.FakeProvider
	turn                int
	usedLegacyArguments bool
}

func (s *legacyRecordInvestigationScript) ID() string { return "openai" }

func (s *legacyRecordInvestigationScript) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	if s.turn == 0 {
		s.turn++
		if !auditToolResultContains(request, "read_file", "o batman está aqui") {
			return nil, fmt.Errorf("resumed provider request omitted the preserved operation")
		}
		var sawCriteria bool
		for _, tool := range request.Context.Tools {
			if tool.Name == "task_criteria" {
				sawCriteria = true
				if strings.Contains(string(tool.InputSchema), "observation_id") {
					return nil, fmt.Errorf("resumed legacy checkpoint advertised current observation_id schema: %s", tool.InputSchema)
				}
			}
		}
		if !sawCriteria {
			return nil, fmt.Errorf("resumed legacy work criteria checkpoint omitted task_criteria from advertised tools")
		}
		s.usedLegacyArguments = true
		return fakeEvents(ctx, request, toolCall("legacy-record", "task_criteria", `{"action":"record","revision":0,"criterion":"located_target","operation_id":"legacy-read","reason":"o batman está aqui"}`))
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: "A fonte foi confirmada."})
}

func (s *investigationScript) ID() string { return "openai" }

func (s *investigationScript) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	turn := s.turn
	s.turn++
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("tasks", "task_list", `{}`), toolCall("hero-search", "search_text", `{"query":"hero","path":"."}`))
	case 1:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "A busca por hero não encontrou nada."})
	case 2:
		if !strings.Contains(requestText(request), "workspace_changes") {
			return nil, fmt.Errorf("keyword-only result did not expose missing changes")
		}
		return fakeEvents(ctx, request, toolCall("status", "git_status", `{}`))
	case 3:
		return fakeEvents(ctx, request, toolCall("local-diff", "git_diff", `{}`), toolCall("staged-diff", "git_diff", `{"cached":true}`))
	case 4:
		if s.local && !auditToolResultContains(request, "git_diff", "batman") {
			return nil, fmt.Errorf("local diff did not expose identifying comment")
		}
		if s.found {
			return fakeEvents(ctx, request, toolCall("read-all", "read_file", `{"path":"recovery.go"}`), toolCall("read-target", "read_file", `{"path":"recovery.go","start_line":3,"end_line":3}`))
		}
		return fakeEvents(ctx, request, toolCall("read-all", "read_file", `{"path":"recovery.go"}`), toolCall("unavailable-target", "read_file", `{"path":"missing.go","start_line":3,"end_line":3}`))
	case 5:
		if s.found {
			return fakeEvents(ctx, request, toolCall("locate", "task_criteria", `{"action":"record","revision":0,"criterion":"located_target","operation_id":"read-target","reason":"o batman está aqui"}`))
		}
		return fakeEvents(ctx, request, toolCall("locate-unavailable", "task_criteria", `{"action":"record","revision":0,"criterion":"located_target","operation_id":"unavailable-target","reason":"o batman está aqui"}`))
	case 6:
		return fakeEvents(ctx, request, toolCall("done", "task_complete", `{"id":"investigate"}`))
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: "Resultado da investigação."})
}
