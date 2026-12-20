package execution

import (
	"testing"
)

func TestPendingApprovalChildIndexTargetsTheRunNamedByDecision(t *testing.T) {
	children := []Child{
		{ID: "first", Outcome: Result{Approval: &Approval{ID: "approval-first"}}},
		{ID: "second", Outcome: Result{Approval: &Approval{ID: "approval-second"}}},
		{ID: "completed", Status: ChildCompleted, Outcome: Result{Approval: &Approval{ID: "approval-completed"}}},
	}
	if got := pendingApprovalChildIndex(children, "approval-second"); got != 1 {
		t.Fatalf("matching approval selected child index %d, want 1", got)
	}
	if got := pendingApprovalChildIndex(children, "unknown-approval"); got != 0 {
		t.Fatalf("unknown approval selected child index %d, want the first pending child", got)
	}
	if got := pendingApprovalChildIndex(children, ""); got != 0 {
		t.Fatalf("missing decision selected child index %d, want the first pending child", got)
	}
	if got := pendingApprovalChildIndex(children, "approval-completed"); got != 0 {
		t.Fatalf("completed child's stale approval selected child index %d, want the first pending child", got)
	}
}
