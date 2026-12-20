package execution

import (
	"strings"
	"testing"
)

func TestPendingApprovalChildIndexTargetsTheRunNamedByDecision(t *testing.T) {
	children := []Child{
		{ID: "first", Status: ChildWaitingApproval, Outcome: Result{Approval: &Approval{ID: "approval-first"}}},
		{ID: "second", Status: ChildWaitingApproval, Outcome: Result{Approval: &Approval{ID: "approval-second"}}},
		{ID: "completed", Status: ChildCompleted, Outcome: Result{Approval: &Approval{ID: "approval-completed"}}},
	}
	if got, err := pendingApprovalChildIndex(children, "approval-second"); err != nil || got != 1 {
		t.Fatalf("matching approval selected child index %d, want 1", got)
	}
	if got, err := pendingApprovalChildIndex(children, "unknown-approval"); err != nil || got != 0 {
		t.Fatalf("unknown approval selected child index %d, want the first pending child", got)
	}
	if got, err := pendingApprovalChildIndex(children, ""); err != nil || got != 0 {
		t.Fatalf("missing decision selected child index %d, want the first pending child", got)
	}
	if got, err := pendingApprovalChildIndex(children, "approval-completed"); err != nil || got != 0 {
		t.Fatalf("completed child's stale approval selected child index %d, want the first pending child", got)
	}
}

func TestPendingApprovalChildIndexRejectsAmbiguousApprovalID(t *testing.T) {
	children := []Child{
		{ID: "first-run", Status: ChildWaitingApproval, Outcome: Result{Approval: &Approval{ID: "shared-approval"}}},
		{ID: "second-run", Status: ChildWaitingApproval, Outcome: Result{Approval: &Approval{ID: "shared-approval"}}},
	}
	_, err := pendingApprovalChildIndex(children, "shared-approval")
	if err == nil || !strings.Contains(err.Error(), "resume the intended child run by its run ID") {
		t.Fatalf("ambiguous approval error = %v, want explicit child run guidance", err)
	}
}
