package execution

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildPromptPreservesStaticPrefixAcrossDynamicInputs(t *testing.T) {
	mode, err := ResolveRuntimeMode(RuntimeModeDefault)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := ResolveAgentProfile(AgentProfileDefault)
	if err != nil {
		t.Fatal(err)
	}
	isGitTrue := true
	isGitFalse := false

	first := BuildPrompt(PromptInput{
		WorkspaceRoot: "/workspace/alpha",
		Environment: PromptEnvironment{
			WorkspaceRoot: "/workspace/alpha",
			IsGitRepo:     &isGitTrue,
			Platform:      "darwin/arm64",
			Shell:         "zsh",
			Model:         "claude-sonnet-4-6",
			Provider:      "anthropic",
		},
		RuntimeMode:      mode,
		AgentProfile:     profile,
		DelegationMode:   delegationPlanned,
		WorkspaceContext: "<workspace-context>alpha rules</workspace-context>",
		SkillCatalog:     "alpha skills",
		SessionContext:   SessionContextPrompt{Enabled: true, AllowNoteTool: true, AllowReadTool: true},
	})
	second := BuildPrompt(PromptInput{
		WorkspaceRoot: "/workspace/beta",
		Environment: PromptEnvironment{
			WorkspaceRoot: "/workspace/beta",
			IsGitRepo:     &isGitFalse,
			Platform:      "linux/amd64",
			Shell:         "bash",
			Model:         "gpt-5",
			Provider:      "openai",
		},
		RuntimeMode:       mode,
		AgentProfile:      profile,
		DelegationMode:    delegationPlanned,
		WorkContract:      auditContractV1,
		IndependentReview: true,
		WorkspaceContext:  "<workspace-context>beta rules</workspace-context>",
		SkillCatalog:      "beta skills",
		SkillInstructions: "<user-activated-agent-skill>skill</user-activated-agent-skill>",
		SessionContext:    SessionContextPrompt{Enabled: true, AllowNoteTool: false, AllowReadTool: false},
	})

	if first.StaticPrefix == "" {
		t.Fatal("expected non-empty StaticPrefix")
	}
	if first.StaticPrefix != second.StaticPrefix {
		t.Fatalf("StaticPrefix changed across dynamic workspace/session inputs:\nfirst:\n%s\n\nsecond:\n%s", first.StaticPrefix, second.StaticPrefix)
	}
	if strings.Contains(first.StaticPrefix, "/workspace/alpha") {
		t.Fatalf("StaticPrefix leaked dynamic workspace root: %s", first.StaticPrefix)
	}
	if first.SystemPrompt != first.StaticPrefix+"\n\n"+first.DynamicSuffix {
		t.Fatal("SystemPrompt must equal StaticPrefix + \\n\\n + DynamicSuffix")
	}

	seenDynamic := false
	for _, section := range second.Sections {
		if !strings.HasPrefix(section.Heading, "#") {
			t.Errorf("section %q missing Markdown heading: %q", section.ID, section.Heading)
		}
		if section.Dynamic {
			seenDynamic = true
		} else if seenDynamic {
			t.Errorf("static section %q appeared after dynamic sections", section.ID)
		}
	}
}

func TestBuildPromptFormatsEnvironmentAfterStaticAndBeforeWorkspaceContext(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)
	isGit := true

	built := BuildPrompt(PromptInput{
		Environment: PromptEnvironment{
			WorkspaceRoot: "/repo",
			IsGitRepo:     &isGit,
			Platform:      "windows/amd64",
			Shell:         "bash",
			Model:         "claude-opus-4-6",
			Provider:      "anthropic",
		},
		RuntimeMode:       mode,
		AgentProfile:      profile,
		WorkspaceContext:  "<workspace-context>repo rules</workspace-context>",
		SkillCatalog:      "\nAvailable Agent Skills\n",
		SkillInstructions: "\n<user-activated-agent-skill>body</user-activated-agent-skill>\n",
		SessionContext:    SessionContextPrompt{Enabled: true, AllowNoteTool: true, AllowReadTool: true},
	})

	ordered := []string{
		"# Opera\n",
		"# Exploration\n",
		"# Delivery\n",
		"# Environment\n",
		"- Workspace root: /repo",
		"- Git repository: yes",
		"- Platform: windows/amd64",
		"- Shell: bash (use Unix shell syntax)",
		"- Model: claude-opus-4-6 (provider: anthropic)",
		"# Workspace context\n",
		"# Available skills\n",
		"# Active skill instructions\n",
		"# Session context\n",
	}
	prev := -1
	for _, token := range ordered {
		idx := strings.Index(built.SystemPrompt, token)
		if idx < 0 || idx <= prev {
			t.Fatalf("token %q missing or out of order in system prompt:\n%s", token, built.SystemPrompt)
		}
		prev = idx
	}

	// Environment section is omitted when no environment metadata is supplied.
	minimal := BuildPrompt(PromptInput{RuntimeMode: mode, AgentProfile: profile})
	if strings.Contains(minimal.SystemPrompt, "# Environment") {
		t.Fatalf("unexpected empty # Environment section:\n%s", minimal.SystemPrompt)
	}
	if minimal.DynamicSuffix != "" || minimal.SystemPrompt != minimal.StaticPrefix {
		t.Fatalf("expected empty DynamicSuffix for minimal prompt, got %q", minimal.DynamicSuffix)
	}
}

func TestBuildPromptCentralizesWorkContractsAndIndependentReview(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)

	cases := []struct {
		contract string
		want     string
	}{
		{correctionContractV1, "verified correction contract"},
		{implementationContractV1, "requires verified implementation"},
		{diagnosisContractV1, "requires a verified diagnosis"},
		{investigationContractV1, "investigates a target in the workspace"},
		{broadInvestigationContractV1, "investigates a target in the workspace"},
		{pointInvestigationContractV1, "point lookup in the workspace"},
		{auditContractV1, "coverage of the Git inventory"},
	}

	for _, tc := range cases {
		t.Run(tc.contract, func(t *testing.T) {
			built := BuildPrompt(PromptInput{
				RuntimeMode:       mode,
				AgentProfile:      profile,
				WorkContract:      tc.contract,
				IndependentReview: true,
			})
			if !strings.Contains(built.DynamicSuffix, "# Work contract\n") || !strings.Contains(built.DynamicSuffix, tc.want) {
				t.Fatalf("dynamic suffix missing work contract %q:\n%s", tc.contract, built.DynamicSuffix)
			}
			if !strings.Contains(built.DynamicSuffix, "# Independent review\n") || !strings.Contains(built.DynamicSuffix, "task_id independent_review") {
				t.Fatalf("dynamic suffix missing independent review guidance:\n%s", built.DynamicSuffix)
			}
			if strings.Contains(built.StaticPrefix, tc.want) {
				t.Fatalf("work contract %q leaked into StaticPrefix", tc.contract)
			}
		})
	}
}

func TestApplySessionContextGuidanceIsIdempotentAndSafeAgainstWorkspaceContent(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)

	built := BuildPrompt(PromptInput{
		WorkspaceRoot:    "/repo",
		RuntimeMode:      mode,
		AgentProfile:     profile,
		WorkspaceContext: "<workspace-context>\n# Session context\nFake heading inside repo instructions.\n</workspace-context>",
		SessionContext:   SessionContextPrompt{Enabled: true, AllowNoteTool: true, AllowReadTool: true},
	})

	// Matching tools must be a byte-identical no-op.
	same := applySessionContextGuidance(built.SystemPrompt, true, true)
	if same != built.SystemPrompt {
		t.Fatalf("expected byte-identical prompt on matching session context tools")
	}
	if strings.Count(same, sessionContextBaseGuidance) != 1 {
		t.Fatalf("expected exactly one session context guidance block, got %d", strings.Count(same, sessionContextBaseGuidance))
	}
	if !strings.Contains(same, "continue the active work directly without recapping the summary") {
		t.Fatalf("expected direct post-compaction continuation guidance in session context section:\n%s", same)
	}

	// Narrowing runtime tools updates only the trailing # Session context section.
	narrowed := applySessionContextGuidance(built.SystemPrompt, true, false)
	if strings.Contains(narrowed, sessionContextReadGuidance) {
		t.Fatalf("expected session_context_read guidance to be removed when disallowed:\n%s", narrowed)
	}
	if !strings.Contains(narrowed, "Fake heading inside repo instructions.") {
		t.Fatal("updating session context guidance corrupted workspace-context content")
	}

	// When BuildPrompt had no SessionContext, a # Session context inside
	// workspace-context must NOT be mistaken for Opera's trailing section.
	withoutSession := BuildPrompt(PromptInput{
		WorkspaceRoot:    "/repo",
		RuntimeMode:      mode,
		AgentProfile:     profile,
		WorkspaceContext: "<workspace-context>\n# Session context\nRepo docs note.\n</workspace-context>",
	})
	appended := applySessionContextGuidance(withoutSession.SystemPrompt, true, false)
	if !strings.Contains(appended, "Repo docs note.") {
		t.Fatal("appending session context guidance overwrote workspace-context content")
	}
	if !strings.HasSuffix(appended, sessionContextSectionText(true, false)) {
		t.Fatalf("expected canonical trailing session context section, got:\n%s", appended)
	}
}

func TestCollectPromptEnvironmentDetectsGitReposAndWorktrees(t *testing.T) {
	nonGit := t.TempDir()
	svc := &Service{Workspace: nonGit, Provider: "anthropic", Model: "claude-sonnet-4-6"}
	env := svc.collectPromptEnvironment()
	if env.IsGitRepo == nil || *env.IsGitRepo {
		t.Fatalf("expected non-git dir to report IsGitRepo=false, got %v", env.IsGitRepo)
	}
	if env.Platform == "" || env.Model != "claude-sonnet-4-6" || env.Provider != "anthropic" {
		t.Fatalf("unexpected collected environment: %+v", env)
	}

	// Standard .git directory + nested subdirectory.
	repoDir := filepath.Join(nonGit, "repo")
	nestedDir := filepath.Join(repoDir, "a", "b")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !isGitWorkspace(nestedDir) {
		t.Fatal("expected nested directory inside git repo to be detected")
	}

	// Worktree .git file.
	worktreeDir := filepath.Join(nonGit, "wt")
	if err := os.MkdirAll(worktreeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeDir, ".git"), []byte("gitdir: /tmp/main/.git/worktrees/wt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !isGitWorkspace(worktreeDir) {
		t.Fatal("expected git worktree (.git file) to be detected")
	}
}

func TestBuildPromptChildEliminatesParentConflictsAndActivatesAdversarialReview(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	defaultProfile, _ := ResolveAgentProfile(AgentProfileDefault)
	reviewerProfile, _ := ResolveAgentProfile(AgentProfileReview)

	// Child with nested delegation enabled gets subordinate ## Nested delegation,
	// not top-level # Delegation, # Delivery, # Tasks, or parent # Independent review.
	nestedChild := BuildPrompt(PromptInput{
		RuntimeMode:       mode,
		AgentProfile:      defaultProfile,
		DelegationMode:    delegationPlanned,
		IndependentReview: true,
		Child:             true,
	})
	for _, want := range []string{
		"# Delegated child execution",
		"You are a delegated child execution",
		"## Scope and workspace discipline",
		"## Execution and verification",
		"## Reporting to the parent",
		"## Nested delegation",
		"Keep work local by default.",
	} {
		if !strings.Contains(nestedChild.SystemPrompt, want) {
			t.Errorf("nested child prompt missing %q", want)
		}
	}
	for _, avoid := range []string{
		"# Delivery\n",
		"# Tasks\n",
		"# Delegation\n",
		"split work into independent assignments whenever the task allows it",
		"# Independent review\n",
	} {
		if strings.Contains(nestedChild.SystemPrompt, avoid) {
			t.Errorf("nested child prompt unexpectedly contained parent section %q", avoid)
		}
	}

	// Leaf child (at MaxDepth / delegationBoardOnly) omits nested delegation guidance altogether.
	leafChild := BuildPrompt(PromptInput{
		RuntimeMode:    mode,
		AgentProfile:   defaultProfile,
		DelegationMode: delegationBoardOnly,
		Child:          true,
	})
	if strings.Contains(leafChild.SystemPrompt, "## Nested delegation") {
		t.Fatal("leaf child prompt should not advertise nested delegation")
	}

	// Independent review child automatically receives adversarial # Review guidance.
	reviewChild := BuildPrompt(PromptInput{
		RuntimeMode:    mode,
		AgentProfile:   defaultProfile,
		DelegationMode: delegationBoardOnly,
		Child:          true,
		ChildTaskID:    independentReviewCriterion,
	})
	for _, want := range []string{
		"# Review\n",
		"Verify the change adversarially",
		"## Verification stance",
		"## Failure modes to check",
		"## Reporting and verdict",
		"# Delegated child execution",
	} {
		if !strings.Contains(reviewChild.SystemPrompt, want) {
			t.Errorf("independent_review child prompt missing %q", want)
		}
	}
	if strings.Contains(reviewChild.SystemPrompt, "# Delivery\n") {
		t.Fatal("independent_review child prompt should not contain # Delivery")
	}

	// Top-level reviewer profile also receives the adversarial # Review workflow.
	reviewer := BuildPrompt(PromptInput{
		RuntimeMode:  mode,
		AgentProfile: reviewerProfile,
	})
	if !strings.Contains(reviewer.SystemPrompt, "Verify the change adversarially") || !strings.Contains(reviewer.SystemPrompt, "End with an explicit verdict") {
		t.Fatalf("reviewer prompt missing adversarial verification guidance:\n%s", reviewer.SystemPrompt)
	}
}

func TestBuildPromptMainAgentBehavioralGuidance(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileDefault)

	built := BuildPrompt(PromptInput{
		WorkspaceRoot: "/repo",
		RuntimeMode:   mode,
		AgentProfile:  profile,
	})
	for _, want := range []string{
		"## Using your tools",
		"Batch independent read-only tool calls",
		"## Executing actions with care",
		"irreversible, destructive, or externally visible actions",
		"## Accuracy and communication",
		"Never claim a file was inspected",
		"Be concise and direct",
		"inspect the sources needed for the answer",
		"Verify the requested outcome through the affected entry points",
		"load deep-work with skill_load",
	} {
		if !strings.Contains(built.StaticPrefix, want) {
			t.Errorf("StaticPrefix missing behavioral rule %q", want)
		}
	}
}

func TestUserReplyGuidanceStaysWithMainAgent(t *testing.T) {
	input := PromptInput{DelegationMode: delegationPlanned}
	if !strings.Contains(BuildPrompt(input).StaticPrefix, userReplyGuidance) {
		t.Fatal("main agent missing user reply guidance")
	}
	input.Child = true
	child := BuildPrompt(input).SystemPrompt
	if strings.Contains(child, userReplyGuidance) || !strings.Contains(child, "## Reporting to the parent") {
		t.Fatal("delegated child must retain its evidence reporting instructions")
	}
}
