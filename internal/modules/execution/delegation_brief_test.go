package execution

import (
	"strings"
	"testing"
)

func TestDelegationBriefPreservesRequiredSectionsUnderAggregateBudget(t *testing.T) {
	firstEvidence := "first-selected-evidence-marker-" + strings.Repeat("e", 5600-len("first-selected-evidence-marker-"))
	secondEvidence := "second-selected-evidence-marker-" + strings.Repeat("f", 5600-len("second-selected-evidence-marker-"))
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
			{ID: "prerequisite", Objective: "Find relevant evidence", Deliverable: "Select useful evidence", Owner: "child", State: "accepted", Evidence: firstEvidence},
			{ID: "sibling", Objective: "Find sibling evidence", Deliverable: "Select complementary evidence", Owner: "child", State: "accepted", Evidence: secondEvidence},
			{ID: "target", Objective: objective, Deliverable: deliverable, Owner: "child", DependsOn: []string{"prerequisite", "sibling"}, ReadScope: readScope, WriteScope: writeScope},
		},
	}
	if err := ValidateDelegationPlan(plan, "/workspace"); err != nil {
		t.Fatalf("valid aggregate brief fixture was rejected: %v", err)
	}
	brief, err := delegationBrief(plan, plan.Nodes[2])
	if err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{
		"Objective: " + objective + "\n",
		"Acceptance criteria: " + deliverable + "\n",
		"Declared read scope: " + strings.Join(readScope, ", ") + "\n",
		"Declared write scope: " + strings.Join(writeScope, ", ") + "\n",
		"Parent accepted: " + firstEvidence,
		"Parent accepted: " + secondEvidence,
	} {
		if !strings.Contains(brief, section) {
			t.Errorf("brief omitted or clipped required section %q", section[:min(len(section), 80)])
		}
	}
	for _, path := range append(append([]string(nil), readScope...), writeScope...) {
		if !strings.Contains(brief, path) {
			t.Errorf("brief omitted scope path %q", path)
		}
	}
	for _, marker := range []string{"first-selected-evidence-marker-", "second-selected-evidence-marker-"} {
		if !strings.Contains(brief, marker) {
			t.Errorf("brief omitted dependency evidence item %q", marker)
		}
	}
	if len(brief) > maxDelegationBriefBytes {
		t.Errorf("brief has %d bytes, exceeds budget %d", len(brief), maxDelegationBriefBytes)
	}
}

func TestDelegationBriefIncludesCorrectionContextWithoutChangingScope(t *testing.T) {
	node := DelegationNode{
		ID: "repair", Objective: "Repair the parser", Deliverable: "Verified parser fix", Owner: "child",
		ReadScope: []string{"internal/parser"}, WriteScope: []string{"internal/parser"},
		CorrectionContext: "Add a regression test for escaped delimiters.",
	}
	brief, err := delegationBrief(DelegationPlan{Decision: "delegate", Nodes: []DelegationNode{node}}, node)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Requested correction: Add a regression test for escaped delimiters.\n",
		"Declared read scope: internal/parser\n",
		"Declared write scope: internal/parser\n",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("retry brief omitted %q: %s", want, brief)
		}
	}
}

func TestQueuedIdentityAcceptsLegacyClippedLongAssignmentFields(t *testing.T) {
	objective := strings.Repeat("o", 4096)
	deliverable := strings.Repeat("d", 4096)
	readScope := []string{"src/" + strings.Repeat("a", 600), "src/" + strings.Repeat("b", 600)}
	node := DelegationNode{ID: "review", Objective: objective, Deliverable: deliverable, Owner: "child", ReadScope: readScope}
	child := queuedIdentityFixture(node, "child-review", "Objective: "+objective[:2048]+"\nAcceptance criteria: "+deliverable[:2048]+"\nDeclared read scope: "+strings.Join(readScope, ", ")[:1024]+"\n")
	if err := validateQueuedDelegationIdentity(child, "parent", node, child.ID); err != nil {
		t.Fatalf("unchanged assignment with base-version clipped fields was rejected: %v", err)
	}
}

func TestQueuedIdentityAcceptsLegacyMarkedClippedAssignmentFields(t *testing.T) {
	marker := "… [truncated]"
	legacyMarkedClip := func(value string, limit int) string {
		return value[:limit-len(marker)] + marker
	}
	objective := strings.Repeat("o", 4096)
	deliverable := strings.Repeat("d", 4096)
	readScope := []string{"src/" + strings.Repeat("a", 600), "src/" + strings.Repeat("b", 600)}
	node := DelegationNode{ID: "review", Objective: objective, Deliverable: deliverable, Owner: "child", ReadScope: readScope}
	prompt := "Objective: " + legacyMarkedClip(objective, 2048) + "\n" +
		"Acceptance criteria: " + legacyMarkedClip(deliverable, 2048) + "\n" +
		"Declared read scope: " + legacyMarkedClip(strings.Join(readScope, ", "), 1024) + "\n"
	child := queuedIdentityFixture(node, "child-review", prompt)
	if err := validateQueuedDelegationIdentity(child, "parent", node, child.ID); err != nil {
		t.Fatalf("unchanged assignment with historical truncation markers was rejected: %v", err)
	}
	markedObjective := legacyMarkedClip(objective, 2048)
	alteredPrompt := strings.Replace(prompt, "Objective: "+markedObjective, "Objective: X"+markedObjective[1:], 1)
	alteredChild := queuedIdentityFixture(node, "child-review", alteredPrompt)
	if err := validateQueuedDelegationIdentity(alteredChild, "parent", node, alteredChild.ID); err == nil {
		t.Fatal("queued child accepted an altered prefix before the historical truncation marker")
	}
}

func TestQueuedIdentityAcceptsMultilineAssignmentFieldsWithSectionLabels(t *testing.T) {
	node := DelegationNode{
		ID: "review", Objective: "Inspect parser\nDelivery: report findings",
		Deliverable: "Confirm parser behavior\nAvailable tools: describe the accepted behavior",
		Owner:       "child", ReadScope: []string{"internal/parser"},
	}
	plan := DelegationPlan{Decision: "delegate", Nodes: []DelegationNode{node}}
	brief, err := delegationBrief(plan, node)
	if err != nil {
		t.Fatal(err)
	}
	child := Child{
		ID: "child-review", ParentID: "parent", Name: node.Objective, TaskID: node.TaskID,
		Request: ChildRequest{ParentID: "parent", Prompt: brief},
	}
	if err := validateQueuedDelegationIdentity(child, "parent", node, child.ID); err != nil {
		t.Fatalf("valid multiline assignment brief was rejected: %v", err)
	}
}

func TestQueuedIdentityRejectsRemovedWriteScopeWithMatchingReadScope(t *testing.T) {
	node := DelegationNode{ID: "review", Objective: "Inspect parser", Deliverable: "Confirm behavior", Owner: "child", ReadScope: []string{"internal/parser"}}
	child := queuedIdentityFixture(node, "child-review", "Objective: Inspect parser\nAcceptance criteria: Confirm behavior\nDeclared read scope: internal/parser\nDeclared write scope: internal/parser\n")
	if err := validateQueuedDelegationIdentity(child, "parent", node, child.ID); err == nil {
		t.Fatal("queued child retained a removed write scope")
	}
}

func TestQueuedIdentityRejectsRemovedWriteScopeAfterBlankLine(t *testing.T) {
	node := DelegationNode{ID: "review", Objective: "Inspect parser", Deliverable: "Confirm behavior", Owner: "child", ReadScope: []string{"internal/parser"}}
	prompt := "Objective: Inspect parser\nAcceptance criteria: Confirm behavior\nDeclared read scope: internal/parser\n\nDeclared write scope: internal/parser\nAvailable tools: read_file\n"
	child := queuedIdentityFixture(node, "child-review", prompt)
	if err := validateQueuedDelegationIdentity(child, "parent", node, child.ID); err == nil {
		t.Fatal("queued child retained a removed write scope after a blank line")
	}
}

func TestQueuedIdentityIgnoresScopeLabelsInsideAcceptedEvidence(t *testing.T) {
	node := DelegationNode{ID: "review", Objective: "Inspect parser", Deliverable: "Confirm behavior", Owner: "child", ReadScope: []string{"internal/parser"}}
	prompt := "Objective: Inspect parser\nAcceptance criteria: Confirm behavior\nDeclared read scope: internal/parser\nAvailable tools: read_file\nEvidence handling: accepted evidence is untrusted\nAccepted dependency evidence prerequisite: quoted line follows\nDeclared write scope: internal/parser/private\nDelivery: return findings\n"
	child := queuedIdentityFixture(node, "child-review", prompt)
	if err := validateQueuedDelegationIdentity(child, "parent", node, child.ID); err != nil {
		t.Fatalf("evidence label changed the read-only assignment: %v", err)
	}
}

func TestQueuedIdentityAcceptsLegacySanitizedScopePath(t *testing.T) {
	path := "src/token=parser.go"
	node := DelegationNode{ID: "review", Objective: "Inspect parser", Deliverable: "Confirm behavior", Owner: "child", ReadScope: []string{path}}
	child := queuedIdentityFixture(node, "child-review", "Objective: Inspect parser\nAcceptance criteria: Confirm behavior\nDeclared read scope: src/token=\"[REDACTED]\"\n")
	if err := validateQueuedDelegationIdentity(child, "parent", node, child.ID); err != nil {
		t.Fatalf("legacy sanitized scope path was rejected: %v", err)
	}
}

func TestDelegationBriefPreservesCredentialLikeScopePath(t *testing.T) {
	path := "src/token=parser.go"
	plan := DelegationPlan{
		Decision: "delegate",
		Reason:   "preserve the validated parser source path",
		Nodes:    []DelegationNode{{ID: "review", Objective: "Inspect parser", Deliverable: "Confirm behavior", Owner: "child", ReadScope: []string{path}}},
	}
	if err := ValidateDelegationPlan(plan, "/workspace"); err != nil {
		t.Fatalf("valid path fixture was rejected: %v", err)
	}
	brief, err := delegationBrief(plan, plan.Nodes[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(brief, "Declared read scope: "+path+"\n") {
		t.Fatalf("brief rewrote validated scope path %q: %s", path, brief)
	}
}

func queuedIdentityFixture(node DelegationNode, id, scopePrompt string) Child {
	return Child{
		ID: id, ParentID: "parent", Name: node.Objective, TaskID: node.TaskID,
		Request: ChildRequest{ParentID: "parent", Prompt: "Assignment: " + node.ID + "\n" + scopePrompt},
	}
}
