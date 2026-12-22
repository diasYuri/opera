package execution

import (
	"strings"
	"testing"
)

func TestDelegationPromptFollowsRunAccess(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)
	for _, tc := range []struct {
		name       string
		delegation delegationAccess
		want       string
		avoid      string
	}{
		{name: "enabled", delegation: delegationPlanned, want: "delegation-plan", avoid: "When subagent_spawn is advertised"},
		{name: "legacy", delegation: delegationLegacy, want: "delegation", avoid: "Plan independent assignments"},
		{name: "off", delegation: delegationRestricted, avoid: "delegation-plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			built := BuildPrompt(PromptInput{RuntimeMode: mode, AgentProfile: profile, DelegationMode: tc.delegation})
			var sections []string
			for _, section := range built.Sections {
				sections = append(sections, section.ID)
			}
			joined := strings.Join(sections, ",")
			if tc.want != "" && !strings.Contains(joined, tc.want) {
				t.Fatalf("sections %q do not contain %q", joined, tc.want)
			}
			if tc.avoid != "" && strings.Contains(built.SystemPrompt, tc.avoid) {
				t.Fatalf("prompt unexpectedly contains %q", tc.avoid)
			}
			if tc.name == "enabled" && (!strings.Contains(built.SystemPrompt, "subagent_review") || !strings.Contains(built.SystemPrompt, "scoped assignments and dependencies")) {
				t.Fatal("enabled prompt does not require planned work and explicit review")
			}
		})
	}
}

func TestDelegationRequiresCompatibleToolGeneration(t *testing.T) {
	service := &Service{ToolGenerationSource: func() string { return "tools-v2" }}
	work := NewWork(nil, 2, 1)
	service.Work = work
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)
	for _, generation := range []string{"", "tools-v1"} {
		got := service.delegationModeFor(Metadata{ToolGeneration: generation}, mode, profile)
		if got != delegationRestricted {
			t.Errorf("legacy generation %q activated delegation access %d", generation, got)
		}
	}
	if got := service.delegationModeFor(Metadata{ToolGeneration: "tools-v2"}, mode, profile); got != delegationPlanned {
		t.Fatalf("current generation access = %d", got)
	}
}

func TestDelegationPromptKeepsObligationsAndLinksProcedure(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)
	for _, access := range []delegationAccess{delegationPlanned, delegationLegacy} {
		prompt := BuildPrompt(PromptInput{RuntimeMode: mode, AgentProfile: profile, DelegationMode: access}).SystemPrompt
		if !strings.Contains(prompt, "load work-coordination references/delegation.md") || !strings.Contains(prompt, "split work into independent assignments") || strings.Contains(prompt, "| Situation | Action |") {
			t.Fatal("expected delegation procedure to be discoverable and loaded on demand")
		}
		if access == delegationPlanned {
			for _, want := range []string{"subagent_review", "pending or uncertain effects", "## Delegation recovery"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("missing supervision obligation %q", want)
				}
			}
		}
	}
}

func TestTaskRecoveryPromptFollowsOpenPlan(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)
	input := PromptInput{RuntimeMode: mode, AgentProfile: profile}
	idle := BuildPrompt(input)
	input.HasOpenTasks = true
	active := BuildPrompt(input)
	if idle.StaticPrefix != active.StaticPrefix || strings.Contains(idle.SystemPrompt, "# Active task plan") {
		t.Fatal("task recovery should be specific to an active run")
	}
	if !strings.Contains(active.DynamicSuffix, "Read task_list to recover") ||
		!strings.Contains(idle.SystemPrompt, "work-coordination references/tasks.md") ||
		strings.Contains(active.SystemPrompt, "task_refine") {
		t.Fatal("expected recovery guidance in the prompt and task procedures in the skill")
	}
}
