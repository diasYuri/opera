package core_test

import (
	"context"
	"testing"

	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent/agenttest"
)

func TestAgentRunsPastPreviousMaxTurnsLimit(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)

	turns := make([]agenttest.ScriptedTurn, 0, 71)
	for range 70 {
		turns = append(turns, agenttest.ToolTurn("list_directory", `{"path":"."}`))
	}
	turns = append(turns, agenttest.TextTurn("completed after 71 turns"))

	r := open(t, cfg, turns...)
	defer closeRuntime(t, r)

	result, err := r.Service.Execute(ctx, execmod.Request{Prompt: "run many tool iterations"}, nil)
	if err != nil {
		t.Fatalf("expected unbounded turns to succeed, got error: %v (result=%#v)", err, result)
	}
	if result.ExitCode != 0 || result.Text != "completed after 71 turns" {
		t.Fatalf("unexpected result: %#v", result)
	}
	snapshot, err := r.Service.Store.Load(ctx, result.ID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if snapshot.Agent.MaxTurns != execmod.UnlimitedMaxTurns {
		t.Fatalf("snapshot MaxTurns = %d, want %d", snapshot.Agent.MaxTurns, execmod.UnlimitedMaxTurns)
	}
}

func TestResumeIgnoresLegacyCheckpointMaxTurnsCap(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)

	one := open(t, cfg, agenttest.ToolTurn("write_file", `{"path":"result.txt","content":"ok"}`))
	paused, err := one.Service.Execute(ctx, execmod.Request{Prompt: "write then continue"}, nil)
	if err != nil {
		t.Fatalf("initial execute error: %v", err)
	}
	if paused.ExitCode != 3 {
		t.Fatalf("expected approval pause (exit 3), got %#v", paused)
	}
	snapshot, err := one.Service.Store.Load(ctx, paused.ID)
	if err != nil {
		t.Fatalf("load paused snapshot: %v", err)
	}
	snapshot.Agent.MaxTurns = 64
	if err := one.Service.Store.Save(ctx, paused.ID, snapshot.Version, snapshot); err != nil {
		t.Fatalf("save legacy max_turns snapshot: %v", err)
	}
	closeRuntime(t, one)

	turns := make([]agenttest.ScriptedTurn, 0, 71)
	for range 70 {
		turns = append(turns, agenttest.ToolTurn("list_directory", `{"path":"."}`))
	}
	turns = append(turns, agenttest.TextTurn("resumed past 64 turns"))

	two := open(t, cfg, turns...)
	defer closeRuntime(t, two)

	resumed, err := two.Service.Execute(ctx, execmod.Request{ID: paused.ID, Approve: paused.Approval.ID}, nil)
	if err != nil {
		t.Fatalf("expected resumed run to ignore legacy 64-turn cap, got error: %v (result=%#v)", err, resumed)
	}
	if resumed.ExitCode != 0 || resumed.Text != "resumed past 64 turns" {
		t.Fatalf("unexpected resumed result: %#v", resumed)
	}
}
