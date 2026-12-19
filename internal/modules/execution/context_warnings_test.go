package execution

import (
	"context"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
)

func TestContextWarningFromSelectionMessageIsConciseAndNonDuplicated(t *testing.T) {
	sel := summarizer.TailSelection{
		PrefixCount:    4,
		TailStart:      4,
		TargetTokens:   20_000,
		RetainedTokens: 19_764,
		Reason:         summarizer.CutWindowConstrained,
		Reduced:        true,
		Warning:        "Context tail reduced to fit effective input window: target=20000 estimated tokens, retained=19764 estimated tokens, limit=64000, reason=window_constrained. Action: switch to a model with a larger context window, raise limits.context_tokens, or reduce fixed instructions/tools/attachments.",
		Counter:        summarizer.CounterSpec{Exact: false},
	}

	warn := ContextWarningFromSelection(sel, 64_000)
	if warn == nil {
		t.Fatal("expected ContextWarning for reduced tail")
	}
	if warn.Code != ContextWarningCodeTailReduced {
		t.Fatalf("Code = %q, want %q", warn.Code, ContextWarningCodeTailReduced)
	}
	for _, forbidden := range []string{"target=", "retained=", "limit=", "reason=", "Action:"} {
		if strings.Contains(warn.Message, forbidden) {
			t.Fatalf("ContextWarning.Message must not duplicate structured field %q: %q", forbidden, warn.Message)
		}
	}
	if warn.TargetTokens != 20_000 || warn.RetainedTokens != 19_764 || warn.InputLimit != 64_000 || warn.Reason != "window_constrained" || warn.Action == "" {
		t.Fatalf("structured fields missing from ContextWarning: %+v", warn)
	}
}

func TestActualProjectionWarningMeasuresActualOutgoingTail(t *testing.T) {
	counter := summarizer.NewLocalCounter("gpt-5", summarizer.DefaultBudgetPolicy())
	mkMsg := func(role ai.Role, size int) ai.Message {
		return ai.Message{Role: role, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("x", size)}}}
	}
	// 4 messages of ~400 tokens each (1600 chars -> ~400 tokens).
	durable := []ai.Message{
		mkMsg(ai.RoleUser, 1600),
		mkMsg(ai.RoleAssistant, 1600),
		mkMsg(ai.RoleUser, 1600),
		mkMsg(ai.RoleAssistant, 1600),
	}
	classCtx := summarizer.ClassificationContext{}

	// No prefix omitted -> no warning.
	if w := actualProjectionWarning(durable, classCtx, counter, 1000, 0, 0, -1, 64_000); w != nil {
		t.Fatalf("expected nil warning when prefixCount=0, got %+v", w)
	}

	// Prefix omitted (2 messages), actual tail retains 2 messages (~800 tokens), target is 700 -> satisfied, no warning!
	if w := actualProjectionWarning(durable, classCtx, counter, 700, 2, 2, -1, 64_000); w != nil {
		t.Fatalf("expected nil warning when actual outgoing tail satisfies target, got %+v", w)
	}

	// Prefix omitted (2 messages), actual tail retains 2 messages (~800 tokens), target is 1200 -> reduced!
	w := actualProjectionWarning(durable, classCtx, counter, 1200, 2, 2, -1, 64_000)
	if w == nil {
		t.Fatal("expected tail_reduced warning when actual outgoing tail is below target")
	}
	if w.Code != ContextWarningCodeTailReduced || w.TargetTokens != 1200 || w.InputLimit != 64_000 {
		t.Fatalf("unexpected warning: %+v", w)
	}
	if w.RetainedTokens <= 0 || w.RetainedTokens >= 1200 {
		t.Fatalf("expected retained tokens measured from actual tail (0 < retained < 1200), got %d", w.RetainedTokens)
	}

	// Emergency archive (all eligible prefix archived, pinned request at index 3).
	em := actualProjectionWarning(durable, classCtx, counter, 1200, 4, 4, 3, 64_000)
	if em == nil || em.Code != ContextWarningCodeEmergencyArchive || em.Reason != string(summarizer.CutEmergencyArchive) {
		t.Fatalf("expected emergency_archive warning, got %+v", em)
	}
}

func TestEmitRunContextWarningChildPolicyAndDeduplication(t *testing.T) {
	svc := &Service{}
	ch := make(chan ContextWarning, 16)
	ctx := WithContextWarnings(context.Background(), ch)

	tailWarn := ContextWarning{
		Message:        "Context tail reduced to fit effective input window",
		Code:           ContextWarningCodeTailReduced,
		TargetTokens:   20_000,
		RetainedTokens: 18_000,
		InputLimit:     64_000,
		Reason:         "window_constrained",
	}
	emergencyWarn := ContextWarning{
		Message:    "Completed exchange moved to archive in emergency mode to preserve the active request",
		Code:       ContextWarningCodeEmergencyArchive,
		InputLimit: 64_000,
		Reason:     "emergency_archive",
	}
	blockedWarn := ContextWarning{
		Message:    "Active request exceeds effective input window",
		Code:       ContextWarningCodeWindowBlocked,
		InputLimit: 64_000,
		Reason:     "active_request_exceeds_window",
	}

	// 1. Non-blocking child degradations are suppressed.
	svc.emitRunContextWarning(ctx, "child-1", true, tailWarn, 4)
	svc.emitRunContextWarning(ctx, "child-1", true, emergencyWarn, 4)
	if len(ch) != 0 {
		t.Fatalf("expected non-blocking child warnings to be suppressed, got %d", len(ch))
	}

	// 2. Blocking/failure child warnings are emitted with child_run_id attribution.
	svc.emitRunContextWarning(ctx, "child-1", true, blockedWarn, 4)
	if len(ch) != 1 {
		t.Fatalf("expected blocking child warning to be emitted, got %d", len(ch))
	}
	gotChild := <-ch
	if gotChild.Key != "child_run_id" || gotChild.ID != "child-1" || gotChild.Code != ContextWarningCodeWindowBlocked {
		t.Fatalf("unexpected child warning attribution: %+v", gotChild)
	}

	// 3. Root run deduplicates unchanged repeated warnings within the same run.
	svc.emitRunContextWarning(ctx, "root-1", false, tailWarn, 4)
	svc.emitRunContextWarning(ctx, "root-1", false, tailWarn, 4)
	if len(ch) != 1 {
		t.Fatalf("expected duplicate root warning to be deduplicated, got %d", len(ch))
	}
	<-ch

	// 4. Changing prefix boundary emits again.
	svc.emitRunContextWarning(ctx, "root-1", false, tailWarn, 6)
	if len(ch) != 1 {
		t.Fatalf("expected warning with changed prefix boundary to be emitted, got %d", len(ch))
	}
	<-ch

	// 5. Clearing run state allows emission again if condition re-enters.
	svc.clearRunContextWarning("root-1")
	svc.emitRunContextWarning(ctx, "root-1", false, tailWarn, 6)
	if len(ch) != 1 {
		t.Fatalf("expected warning after clearRunContextWarning to be emitted, got %d", len(ch))
	}
	<-ch
}

func TestEffectiveConfiguredLimit(t *testing.T) {
	// Default limit (256k) + known model (400k) -> returns 0 so real 400k window governs.
	svcDefault := &Service{MaxTokens: 256_000, ContextLimitDefault: true}
	if got := svcDefault.effectiveConfiguredLimit(ai.Model{ID: "gpt-5", ContextWindow: 400_000}); got != 0 {
		t.Fatalf("default limit with known 400k model: got %d, want 0", got)
	}

	// Default limit (256k) + unknown model (0) -> returns 256k fallback.
	if got := svcDefault.effectiveConfiguredLimit(ai.Model{ID: "unknown-model"}); got != 256_000 {
		t.Fatalf("default limit with unknown model: got %d, want 256000", got)
	}

	// Explicit user limit (64k) + known model (400k) -> respects explicit 64k cap.
	svcExplicit := &Service{MaxTokens: 64_000, ContextLimitDefault: false}
	if got := svcExplicit.effectiveConfiguredLimit(ai.Model{ID: "gpt-5", ContextWindow: 400_000}); got != 64_000 {
		t.Fatalf("explicit 64k limit with known 400k model: got %d, want 64000", got)
	}
}
