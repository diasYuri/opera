package execution

import (
	"reflect"
	"strings"
	"testing"
)

func TestValidateDelegationPlanRejectsCyclesAndEscapingScopes(t *testing.T) {
	base := DelegationPlan{
		Decision: "delegate",
		Reason:   "split independent inspection work",
		Nodes: []DelegationNode{
			{ID: "inspect-a", Objective: "Inspect A", Deliverable: "Findings", Owner: "child", WriteScope: []string{"internal/a.go"}},
			{ID: "inspect-b", Objective: "Inspect B", Deliverable: "Findings", Owner: "child", DependsOn: []string{"inspect-a"}, ReadScope: []string{"internal/b.go"}},
		},
	}

	cyclic := base
	cyclic.Nodes = append([]DelegationNode(nil), base.Nodes...)
	cyclic.Nodes[0].DependsOn = []string{"inspect-b"}
	if err := ValidateDelegationPlan(cyclic, "/workspace"); err == nil {
		t.Fatal("cyclic dependency graph was accepted")
	}

	unsafe := base
	unsafe.Nodes = append([]DelegationNode(nil), base.Nodes...)
	unsafe.Nodes[0].WriteScope = []string{"../outside.go"}
	if err := ValidateDelegationPlan(unsafe, "/workspace"); err == nil {
		t.Fatal("scope escaping the workspace was accepted")
	}
}

func TestDelegationPlanRequiresSafeReasonAndWorkspaceRelativeScopes(t *testing.T) {
	plan := DelegationPlan{
		Decision: "local",
		Reason:   "the task is small and self-contained",
	}
	if err := ValidateDelegationPlan(plan, "/workspace"); err != nil {
		t.Fatalf("valid local decision was rejected: %v", err)
	}
	plan.Reason = "escape\x1b[2J"
	if err := ValidateDelegationPlan(plan, "/workspace"); err == nil {
		t.Fatal("ANSI control sequence in the decision reason was accepted")
	}
	for _, scope := range []string{`C:\outside`, "../outside", "folder\x00name"} {
		if _, err := normalizeDelegationScope("/workspace", scope); err == nil {
			t.Errorf("unsafe scope %q was accepted", scope)
		}
	}
}

func TestDelegationScopesSerializeOverlappingWritesAndAllowReadPairs(t *testing.T) {
	read := DelegationNode{ID: "read", Owner: "child", ReadScope: []string{"internal"}}
	writeChild := DelegationNode{ID: "write-child", Owner: "child", WriteScope: []string{"internal/cli"}}
	writeSibling := DelegationNode{ID: "write-sibling", Owner: "child", WriteScope: []string{"internal/cli/help.go"}}
	otherWrite := DelegationNode{ID: "other-write", Owner: "child", WriteScope: []string{"docs"}}

	if delegationScopesConflict(read, writeChild) != true {
		t.Fatal("write overlapping a declared read was not serialized")
	}
	if delegationScopesConflict(writeChild, writeSibling) != true {
		t.Fatal("ancestor/descendant writes were not serialized")
	}
	if delegationScopesConflict(read, otherWrite) {
		t.Fatal("disjoint scopes conflicted")
	}
	if !reflect.DeepEqual(readyDelegationNodes(DelegationPlan{
		Decision: "delegate",
		Nodes:    []DelegationNode{read, writeChild, otherWrite},
	}, 2), []string{"read", "other-write"}) {
		t.Fatal("ready nodes were not emitted in stable, conflict-free order")
	}
}

func TestValidateDelegationPlanRejectsContextReadGrant(t *testing.T) {
	plan := DelegationPlan{
		Decision: "delegate",
		Reason:   "attempt privilege escalation",
		Nodes: []DelegationNode{
			{
				ID:               "child-1",
				Objective:        "Inspect root archive",
				Deliverable:      "Summary",
				Owner:            "child",
				ReadScope:        []string{"internal"},
				ContextReadGrant: &ContextReadRootGrant{MaxOrdinal: 10},
			},
		},
	}
	if err := ValidateDelegationPlan(plan, "/workspace"); err == nil {
		t.Fatal("expected ValidateDelegationPlan to reject non-nil ContextReadGrant")
	}
}

func TestValidateDelegationPlanBoundsAggregateScopeText(t *testing.T) {
	plan := DelegationPlan{
		Decision: "delegate",
		Reason:   "keep all declared paths visible in the child brief",
		Nodes: []DelegationNode{{
			ID:          "many-scopes",
			Objective:   "Inspect scoped paths",
			Deliverable: "Report the findings",
			Owner:       "child",
			ReadScope: []string{
				"read-a-" + strings.Repeat("r", 500),
				"read-b-" + strings.Repeat("s", 500),
				"read-c-" + strings.Repeat("t", 500),
				"read-d-" + strings.Repeat("u", 500),
				"read-e-" + strings.Repeat("v", 500),
			},
			WriteScope: []string{
				"write-a-" + strings.Repeat("w", 500),
				"write-b-" + strings.Repeat("x", 500),
				"write-c-" + strings.Repeat("y", 500),
				"write-d-" + strings.Repeat("z", 500),
				"write-e-" + strings.Repeat("q", 500),
			},
		}},
	}
	if err := ValidateDelegationPlan(plan, "/workspace"); err == nil {
		t.Fatal("scope text larger than the complete brief scope budget was accepted")
	}
}
