package core_test

import (
	"context"
	"testing"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

func TestOrdinaryAndNonAuditCheckpointResumeHideAuditToolsFromProvider(t *testing.T) {
	for _, tc := range []struct {
		name       string
		prompt     string
		workActive bool
	}{
		{name: "ordinary checkpoint", prompt: "Corrija uma linha de texto."},
		{name: "non-audit work checkpoint", prompt: "Corrija o defeito substancial no cálculo.", workActive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := configuration(t)
			firstProvider := agenttest.NewScriptProvider(t, agenttest.ToolTurn("write_file", `{"path":"checkpoint.txt","content":"approved change"}`))
			first, err := core.Open(ctx, cfg, core.Options{
				ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
					return namedProvider{firstProvider}, nil
				},
				Credential: func(context.Context, string) (string, error) { return "fixture-secret", nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			initial, err := first.Service.Execute(ctx, execmod.Request{Prompt: tc.prompt}, nil)
			if err != nil || initial.Approval == nil {
				t.Fatalf("initial checkpoint = %+v, %v", initial, err)
			}
			metadata, err := first.Service.Metadata(ctx, initial.ID)
			if err != nil || (metadata.WorkContract != "") != tc.workActive {
				t.Fatalf("checkpoint work contract = %q, error = %v", metadata.WorkContract, err)
			}
			assertNoAuditToolsInProviderRequest(t, firstProvider.Requests())
			if tc.workActive {
				assertProviderRequestHasTool(t, firstProvider.Requests(), "task_criteria")
			}
			closeRuntime(t, first)

			resumeProvider := &visibilityCapturingProvider{FakeProvider: providertest.NewFakeProvider()}
			resumed, err := core.Open(ctx, cfg, core.Options{
				ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
					return resumeProvider, nil
				},
				Credential: func(context.Context, string) (string, error) { return "fixture-secret", nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer closeRuntime(t, resumed)
			result, err := resumed.Service.Execute(ctx, execmod.Request{ID: initial.ID, Approve: initial.Approval.ID}, nil)
			if result.ID != initial.ID || err != nil && result.State != "recoverable" {
				t.Fatalf("resume = %+v, %v", result, err)
			}
			assertNoAuditToolsInProviderRequest(t, resumeProvider.requests)
			if tc.workActive {
				assertProviderRequestHasTool(t, resumeProvider.requests, "task_criteria")
			}
		})
	}
}

type visibilityCapturingProvider struct {
	*providertest.FakeProvider
	requests []providers.StreamRequest
}

func (*visibilityCapturingProvider) ID() string { return "openai" }

func (p *visibilityCapturingProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.requests = append(p.requests, request)
	return fakeEvents(ctx, request, ai.TextDelta{Text: "A alteração aprovada foi concluída."})
}

func assertProviderRequestHasTool(t *testing.T, requests []providers.StreamRequest, name string) {
	t.Helper()
	for _, request := range requests {
		for _, tool := range request.Context.Tools {
			if tool.Name == name {
				return
			}
		}
	}
	t.Fatalf("provider did not receive required tool %q", name)
}

func assertNoAuditToolsInProviderRequest(t *testing.T, requests []providers.StreamRequest) {
	t.Helper()
	if len(requests) == 0 {
		t.Fatal("provider received no request")
	}
	for _, request := range requests {
		for _, tool := range request.Context.Tools {
			switch tool.Name {
			case "task_audit_inventory", "task_audit_read", "task_audit_findings":
				t.Errorf("provider received audit-only tool %q for a non-audit checkpoint", tool.Name)
			}
		}
	}
}
