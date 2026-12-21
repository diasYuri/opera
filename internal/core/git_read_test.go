package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	config "github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
	yruntime "github.com/diasYuri/y/pkg/runtime"
	"github.com/diasYuri/y/pkg/tools"
)

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "internal"), 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Opera Test",
			"GIT_AUTHOR_EMAIL=test@opera.local",
			"GIT_COMMITTER_NAME=Opera Test",
			"GIT_COMMITTER_EMAIL=test@opera.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	samplePath := filepath.Join(dir, "internal", "sample.go")
	if err := os.WriteFile(samplePath, []byte("package internal\n\nfunc Value() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "internal/sample.go")
	runGit("commit", "-m", "initial commit")
	if err := os.WriteFile(samplePath, []byte("package internal\n\nfunc Value() int { return 42 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("untracked note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGitReadToolPackRegistersOnlyReadToolsAndExecutesUnderReadOnlyAndAsk(t *testing.T) {
	ctx := context.Background()
	for _, policyMode := range []string{"read-only", "ask"} {
		t.Run(policyMode, func(t *testing.T) {
			cfg := compositionConfig(t)
			cfg.Values["policy"] = config.Value{Value: policyMode, Source: "flag"}
			initTestGitRepo(t, cfg.Paths.Workspace)

			r, err := Open(ctx, cfg, Options{
				Profile: ProfileHeadless,
				Offline: true,
				ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
					return providertest.NewFakeProvider(), nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := r.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})

			registry, err := yruntime.Resolve(r.Harness, yruntime.ToolRegistryKey)
			if err != nil {
				t.Fatal(err)
			}
			descriptors := registry.List()
			for _, name := range execution.GitReadToolNames() {
				idx := slices.IndexFunc(descriptors, func(d tools.ToolDescriptor) bool { return d.Name == name })
				if idx < 0 {
					t.Fatalf("read-only git tool %q not registered", name)
				}
				if descriptors[idx].Sensitive {
					t.Fatalf("read-only git tool %q must not be marked sensitive", name)
				}
				if !slices.Contains(descriptors[idx].Capabilities, tools.CapabilityGitRead) {
					t.Fatalf("read-only git tool %q missing git.read capability: %v", name, descriptors[idx].Capabilities)
				}
			}
			for _, disallowed := range []string{"git_branch", "git_checkout", "git_commit"} {
				if _, _, ok := registry.Get(disallowed); ok {
					t.Fatalf("mutating git tool %q must not be mounted in default git pack", disallowed)
				}
			}

			rawDecision, err := execution.Policy(policyMode).Decide(ctx, policy.Request{ToolName: "git", Capability: "git.read", Sensitive: false})
			if err != nil {
				t.Fatal(err)
			}
			wantRaw := policy.DecisionRequireApproval
			if policyMode == "read-only" {
				wantRaw = policy.DecisionDeny
			}
			if rawDecision.Kind != wantRaw {
				t.Fatalf("Policy(%q) raw git decision = %v, want %v", policyMode, rawDecision.Kind, wantRaw)
			}

			for _, call := range []struct {
				name     string
				args     string
				contains string
			}{
				{"git_status", `{}`, "sample.go"},
				{"git_diff", `{}`, "return 42"},
				{"git_log", `{"max_count":5}`, "initial commit"},
				{"git_show", `{"commit":"HEAD"}`, "initial commit"},
				{"git_history", `{"path":"internal/sample.go"}`, "initial commit"},
				{"git_blame", `{"path":"internal/sample.go"}`, "Opera Test"},
				{"git_search_history", `{"query":"Value"}`, "initial commit"},
			} {
				resp, err := registry.Handle(ctx, tools.ToolRequest{
					ID:        "tc-" + call.name,
					RunID:     "run-git-" + policyMode,
					Name:      call.name,
					Arguments: json.RawMessage(call.args),
				})
				if err != nil {
					t.Fatalf("%s failed under %s policy: %v", call.name, policyMode, err)
				}
				var text strings.Builder
				for _, block := range resp.Content {
					text.WriteString(block.Text)
				}
				if !strings.Contains(text.String(), call.contains) {
					t.Fatalf("%s output = %q, want substring %q", call.name, text.String(), call.contains)
				}
			}
		})
	}
}

func TestPreGitReadCheckpointResumesPendingApprovalWithoutAdvertisingGitTools(t *testing.T) {
	ctx := context.Background()
	cfg := compositionConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0o700); err != nil {
		t.Fatal(err)
	}

	firstProvider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("write_file", `{"path":"pre-git.txt","content":"resumed ok"}`),
	)
	oldRuntime, err := Open(ctx, cfg, Options{
		Profile:           ProfileHeadless,
		DisabledToolPacks: []string{"git", "work"},
		ToolPacks:         []ToolPack{preSubagentSchemasWorkPack("legacy-work-pre-git-read")},
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{firstProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	oldGen := oldRuntime.Extensions.ToolGeneration()
	for _, name := range execution.GitReadToolNames() {
		if _, _, ok := oldRuntime.Extensions.Registry.Get(name); ok {
			t.Fatalf("pre-git composition unexpectedly registered %s", name)
		}
	}

	first, err := oldRuntime.Service.Execute(ctx, execution.Request{Prompt: "write pre-git file"}, nil)
	if err != nil || first.State != "waiting_approval" || first.Approval == nil {
		t.Fatalf("initial pre-git run state=%q approval=%+v err=%v", first.State, first.Approval, err)
	}
	if err := oldRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}

	resumeProvider := agenttest.NewScriptProvider(t, agenttest.TextTurn("pre-git resumed cleanly"))
	newRuntime, err := Open(ctx, cfg, Options{
		Profile:  ProfileHeadless,
		ResumeID: first.ID,
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return fixtureModelProvider{resumeProvider}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := newRuntime.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})

	if got := newRuntime.Extensions.PreGitReadGeneration(); got != oldGen {
		t.Fatalf("PreGitReadGeneration() = %q, want %q", got, oldGen)
	}
	if newRuntime.Service.PreGitReadGenerationSource == nil || newRuntime.Service.PreGitReadGenerationSource() != oldGen {
		t.Fatalf("PreGitReadGenerationSource() mismatch: want %q", oldGen)
	}

	resumed, err := newRuntime.Service.Execute(ctx, execution.Request{
		ID:      first.ID,
		Approve: first.Approval.ID,
	}, nil)
	if err != nil || resumed.State != "completed" || resumed.Text != "pre-git resumed cleanly" {
		t.Fatalf("resumed pre-git result=%+v err=%v", resumed, err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Paths.Workspace, "pre-git.txt"))
	if err != nil || string(data) != "resumed ok" {
		t.Fatalf("approved write_file did not apply on pre-git resume: %q %v", data, err)
	}
	assertScriptProviderTools(
		t,
		resumeProvider.Requests(),
		[]string{"read_file", execution.SessionContextReadToolName, "subagent_plan", "subagent_close"},
		execution.GitReadToolNames(),
	)
}

func TestParallelWorktreeReviewSubagentsUseGitReadToolsAndHideBash(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := compositionConfig(t)
	cfg.Values["agents.max_concurrent"] = config.Value{Value: 2, Source: "test"}
	cfg.Values["policy"] = config.Value{Value: "ask", Source: "flag"}
	initTestGitRepo(t, cfg.Paths.Workspace)

	driver := &gitReviewProvider{
		FakeProvider: providertest.NewFakeProvider(),
		observedDiff: map[string]bool{},
		sawBash:      map[string]bool{},
		sawWrite:     map[string]bool{},
		sawGitRead:   map[string]bool{},
	}
	r, err := Open(ctx, cfg, Options{
		Profile: ProfileHeadless,
		ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return driver, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})

	result, err := r.Service.Execute(ctx, execution.Request{Prompt: "Review the current worktree changes using parallel subagents"}, nil)
	if err != nil || result.ExitCode != 0 || result.State != "completed" {
		t.Fatalf("worktree review run failed: result=%+v err=%v", result, err)
	}

	driver.mu.Lock()
	defer driver.mu.Unlock()
	for _, actor := range []string{"child:bugs", "child:arch", "parent:scoped"} {
		if driver.sawBash[actor] {
			t.Errorf("%s unexpectedly received bash tool in constrained delegation scope", actor)
		}
		if driver.sawWrite[actor] {
			t.Errorf("%s unexpectedly received write_file tool in read-only delegation scope", actor)
		}
		if !driver.sawGitRead[actor] {
			t.Errorf("%s did not receive git_status/git_diff tools", actor)
		}
		if !driver.observedDiff[actor] {
			t.Errorf("%s did not observe uncommitted sample.go diff via git_diff", actor)
		}
	}

	plan, err := r.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range plan.Nodes {
		if node.State != "accepted" {
			t.Errorf("node %q state = %q, want accepted", node.ID, node.State)
		}
	}
}

type gitReviewProvider struct {
	*providertest.FakeProvider
	mu           sync.Mutex
	rootID       string
	parentStep   int
	childSteps   map[string]int
	childIDs     map[string]string
	observedDiff map[string]bool
	sawBash      map[string]bool
	sawWrite     map[string]bool
	sawGitRead   map[string]bool
}

func (p *gitReviewProvider) ID() string { return "openai" }

func (p *gitReviewProvider) recordTools(actor string, req providers.StreamRequest) {
	hasStatus, hasDiff := false, false
	for _, tool := range req.Context.Tools {
		switch tool.Name {
		case "bash":
			p.sawBash[actor] = true
		case "write_file":
			p.sawWrite[actor] = true
		case "git_status":
			hasStatus = true
		case "git_diff":
			hasDiff = true
		}
	}
	if hasStatus && hasDiff {
		p.sawGitRead[actor] = true
	}
}

func (p *gitReviewProvider) Stream(ctx context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	userText := ""
	lastToolText := ""
	for _, msg := range req.Context.Messages {
		if msg.Role == ai.RoleUser {
			for _, block := range msg.Content {
				if block.Type == ai.ContentText {
					userText += "\n" + block.Text
				}
			}
		}
		if msg.Role == ai.RoleToolResult && msg.ToolResult != nil {
			for _, block := range msg.ToolResult.Content {
				if block.Type == ai.ContentText {
					lastToolText = block.Text
				}
			}
		}
	}

	p.mu.Lock()
	if p.rootID == "" {
		p.rootID = req.Options.RunID
	}
	isRoot := req.Options.RunID == p.rootID
	if p.childSteps == nil {
		p.childSteps = map[string]int{}
	}
	if p.childIDs == nil {
		p.childIDs = map[string]string{}
	}

	if !isRoot {
		var childKey string
		switch {
		case strings.Contains(userText, "Assignment: bugs\n") || strings.Contains(userText, "Review bugs in current worktree"):
			childKey = "child:bugs"
			p.childIDs["bugs"] = req.Options.RunID
		case strings.Contains(userText, "Assignment: arch\n") || strings.Contains(userText, "Review architecture in current worktree"):
			childKey = "child:arch"
			p.childIDs["arch"] = req.Options.RunID
		default:
			p.mu.Unlock()
			return nil, fmt.Errorf("unexpected child prompt for run %s: %q", req.Options.RunID, userText)
		}
		p.recordTools(childKey, req)
		if strings.Contains(lastToolText, "return 42") {
			p.observedDiff[childKey] = true
		}
		step := p.childSteps[childKey]
		p.childSteps[childKey] = step + 1
		p.mu.Unlock()
		switch step {
		case 0:
			return gitReviewFakeStream(ctx, req, gitReviewToolCall(childKey+"-status", "git_status", `{}`))
		case 1:
			return gitReviewFakeStream(ctx, req, gitReviewToolCall(childKey+"-diff", "git_diff", `{}`))
		default:
			payload := fmt.Sprintf(`{"status":"ready_for_review","summary":"Reviewed worktree diff (%s)","findings":["Value changed from 1 to 42 in internal/sample.go"],"evidence":["git_status and git_diff inspected internal/sample.go"]}`, childKey)
			return gitReviewFakeStream(ctx, req, ai.TextDelta{Text: payload})
		}
	}

	if strings.Contains(lastToolText, "return 42") {
		p.observedDiff["parent:scoped"] = true
	}
	step := p.parentStep
	p.parentStep++
	var bugsID, archID string
	for _, msg := range req.Context.Messages {
		if msg.Role != ai.RoleToolResult || msg.ToolResult == nil || msg.ToolResult.ToolName != "subagent_plan" {
			continue
		}
		for _, block := range msg.ToolResult.Content {
			if block.Type != ai.ContentText {
				continue
			}
			var plan execution.DelegationPlan
			if json.Unmarshal([]byte(block.Text), &plan) == nil {
				for _, node := range plan.Nodes {
					switch node.ID {
					case "bugs":
						bugsID = node.ChildID
					case "arch":
						archID = node.ChildID
					}
				}
			}
		}
	}
	if bugsID == "" {
		bugsID = p.childIDs["bugs"]
	}
	if archID == "" {
		archID = p.childIDs["arch"]
	}
	if step == 1 || step == 2 {
		p.recordTools("parent:scoped", req)
	}
	p.mu.Unlock()

	switch step {
	case 0:
		planArgs := `{
			"decision": "delegate",
			"reason": "Run two parallel read-only worktree reviewers and synthesize",
			"nodes": [
				{"id": "bugs", "objective": "Review bugs in current worktree", "deliverable": "Bug review findings", "owner": "child", "read_scope": ["."]},
				{"id": "arch", "objective": "Review architecture in current worktree", "deliverable": "Architecture review findings", "owner": "child", "read_scope": ["."]},
				{"id": "synth", "objective": "Inspect worktree status and synthesize review", "deliverable": "Consolidated review", "owner": "parent", "read_scope": ["."]}
			]
		}`
		return gitReviewFakeStream(ctx, req, gitReviewToolCall("parent-plan", "subagent_plan", planArgs))
	case 1:
		return gitReviewFakeStream(ctx, req, gitReviewToolCall("parent-status", "git_status", `{}`))
	case 2:
		return gitReviewFakeStream(ctx, req, gitReviewToolCall("parent-diff", "git_diff", `{}`))
	case 3:
		return gitReviewFakeStream(ctx, req, gitReviewToolCall("parent-wait-bugs", "subagent_wait", fmt.Sprintf(`{"id":%q}`, bugsID)))
	case 4:
		return gitReviewFakeStream(ctx, req, gitReviewToolCall("parent-wait-arch", "subagent_wait", fmt.Sprintf(`{"id":%q}`, archID)))
	case 5:
		return gitReviewFakeStream(ctx, req,
			gitReviewToolCall("parent-review-bugs", "subagent_review", `{"node_id":"bugs","decision":"accept","evidence":"verified git_diff findings"}`),
			gitReviewToolCall("parent-review-arch", "subagent_review", `{"node_id":"arch","decision":"accept","evidence":"verified architecture findings"}`),
			gitReviewToolCall("parent-review-synth", "subagent_review", `{"node_id":"synth","decision":"accept","evidence":"synthesized git_status and git_diff"}`),
		)
	default:
		return gitReviewFakeStream(ctx, req, ai.TextDelta{Text: "Worktree review completed cleanly using read-only git tools."})
	}
}

func gitReviewToolCall(id, name, args string) ai.Event {
	return ai.ToolCallEvent{
		ContentIndex: 0,
		ToolCall: ai.ToolCall{
			ID:        id,
			Name:      name,
			Arguments: json.RawMessage(args),
		},
		Complete: true,
	}
}

func gitReviewFakeStream(ctx context.Context, req providers.StreamRequest, events ...ai.Event) (providers.EventStream, error) {
	for i, event := range events {
		if call, ok := event.(ai.ToolCallEvent); ok {
			call.ContentIndex = i
			events[i] = call
		}
	}
	events = append(events, ai.StopEvent{Reason: ai.StopReasonStop})
	fake := providertest.NewFakeProvider(providertest.WithFakeResponses(providertest.FakeResponse{Events: events}))
	return fake.Stream(ctx, req)
}
