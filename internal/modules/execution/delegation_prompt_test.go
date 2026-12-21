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
			if tc.name == "enabled" && (!strings.Contains(built.SystemPrompt, "subagent_review") || !strings.Contains(built.SystemPrompt, "complete DAG")) {
				t.Fatal("enabled prompt does not require planned work and explicit review")
			}
		})
	}
}

func TestDelegationPromptTakeoverRulesIncludeFullReadiness(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)
	prompt := BuildPrompt(PromptInput{RuntimeMode: mode, AgentProfile: profile, DelegationMode: delegationPlanned}).SystemPrompt
	for _, start := range []string{"After two invalid deliveries", "To assume an assignment with subagent_takeover"} {
		startIndex := strings.Index(prompt, start)
		if startIndex < 0 {
			t.Fatalf("prompt omitted takeover rule starting with %q", start)
		}
		endOffset := strings.Index(prompt[startIndex:], ".")
		if endOffset < 0 {
			t.Fatalf("takeover rule %q has no ending punctuation", start)
		}
		rule := prompt[startIndex : startIndex+endOffset]
		requirements := []string{"child-owned", "blocked or rejected", "settled", "pending or uncertain durable effects"}
		if strings.HasPrefix(start, "After two invalid deliveries") {
			requirements = append(requirements, "for the same assignment")
		}
		for _, requirement := range requirements {
			if !strings.Contains(rule, requirement) {
				t.Errorf("takeover rule %q omitted %q: %q", start, requirement, rule)
			}
		}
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
