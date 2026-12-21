package core_test

import (
	"context"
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
			result, err := runtime.Service.Execute(t.Context(), app.Request{Prompt: "Dispare subagentes para encontrar o easter egg de heroi no codebase"}, nil)
			if result.Completion == nil || result.Completion.Contract != "investigation.v1" {
				t.Fatalf("request did not activate investigation: %+v, %v", result, err)
			}
			if !tc.found {
				if err == nil || result.State != "recoverable" || result.Completion.Located != nil || !strings.Contains(err.Error(), "located_target") {
					t.Fatalf("absence was treated as established: %+v, %v", result, err)
				}
				return
			}
			hit := result.Completion.Located
			if err != nil || result.State != "completed" || hit == nil || hit.Path != "recovery.go" || hit.Line != 3 || result.Completion.VerifiedCount() != 2 {
				t.Fatalf("investigation evidence: %+v, %v, tool outcomes: %s", result, err, runToolErrors(t.Context(), runtime, result.ID))
			}
		})
	}
}

type investigationScript struct {
	*providertest.FakeProvider
	turn  int
	found bool
	local bool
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
			return fakeEvents(ctx, request, toolCall("read-target", "read_file", `{"path":"recovery.go","start_line":3,"end_line":3}`))
		}
		return fakeEvents(ctx, request, toolCall("unavailable-target", "read_file", `{"path":"missing.go","start_line":3,"end_line":3}`))
	case 5:
		if s.found {
			return fakeEvents(ctx, request, toolCall("locate", "task_criteria", `{"action":"record","revision":0,"criterion":"located_target","operation_id":"read-target","reason":"o batman está aqui"}`))
		}
		return fakeEvents(ctx, request, toolCall("locate-unavailable", "task_criteria", `{"action":"record","revision":0,"criterion":"located_target","operation_id":"unavailable-target","reason":"o batman está aqui"}`))
	case 6:
		if s.found {
			return fakeEvents(ctx, request, toolCall("done", "task_complete", `{"id":"investigate"}`))
		}
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: "Resultado da investigação."})
}
