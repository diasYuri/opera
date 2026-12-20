package execution

import (
	"strings"
	"testing"
)

func TestDelegationBriefPreservesRequiredSectionsUnderAggregateBudget(t *testing.T) {
	dependencyEvidence := "selected-evidence-marker-" + strings.Repeat("e", 8192-len("selected-evidence-marker-"))
	readScope := []string{
		"read-a-" + strings.Repeat("a", 300),
		"read-b-" + strings.Repeat("b", 300),
		"read-c-" + strings.Repeat("c", 300),
		"read-d-" + strings.Repeat("d", 300),
	}
	writeScope := []string{
		"write-a-" + strings.Repeat("e", 300),
		"write-b-" + strings.Repeat("f", 300),
		"write-c-" + strings.Repeat("g", 300),
		"write-d-" + strings.Repeat("h", 300),
	}
	objective := strings.Repeat("o", 4096)
	deliverable := strings.Repeat("d", 4096)
	plan := DelegationPlan{
		Decision: "delegate",
		Reason:   "include all approved assignment details",
		Nodes: []DelegationNode{
			{ID: "dependency", Objective: "Find relevant evidence", Deliverable: "Select useful evidence", Owner: "child", State: "accepted", Evidence: dependencyEvidence},
			{ID: "target", Objective: objective, Deliverable: deliverable, Owner: "child", DependsOn: []string{"dependency"}, ReadScope: readScope, WriteScope: writeScope},
		},
	}
	if err := ValidateDelegationPlan(plan, "/workspace"); err != nil {
		t.Fatalf("valid aggregate brief fixture was rejected: %v", err)
	}
	brief, err := delegationBrief(plan, plan.Nodes[1])
	if err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{
		"Objective: " + objective + "\n",
		"Acceptance criteria: " + deliverable + "\n",
		"Declared read scope: " + strings.Join(readScope, ", ") + "\n",
		"Declared write scope: " + strings.Join(writeScope, ", ") + "\n",
		"Parent accepted: " + dependencyEvidence,
	} {
		if !strings.Contains(brief, section) {
			t.Errorf("brief omitted or clipped required section %q", section[:min(len(section), 80)])
		}
	}
	if len(brief) > maxDelegationBriefBytes {
		t.Errorf("brief has %d bytes, exceeds budget %d", len(brief), maxDelegationBriefBytes)
	}
}
