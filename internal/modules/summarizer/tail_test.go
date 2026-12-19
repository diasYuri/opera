package summarizer

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/ai"
)

// exactTestCounter assigns deterministic token counts encoded in message text
// ("tok:<N>") or falls back to a fixed 1-token-per-rune count for precise
// boundary testing (19,999 / 20,000 / 20,001).
type exactTestCounter struct {
	spec CounterSpec
}

func newExactTestCounter(modelID string, exact bool) exactTestCounter {
	return exactTestCounter{
		spec: CounterSpec{
			Method:  "test_exact",
			Version: "v1",
			ModelID: modelID,
			Exact:   exact,
		},
	}
}

func (c exactTestCounter) Spec() CounterSpec { return c.spec }

func (c exactTestCounter) CountText(text string) int64 {
	if rest, ok := strings.CutPrefix(text, "tok:"); ok {
		parts := strings.SplitN(rest, ":", 2)
		if n, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
			return n
		}
	}
	return int64(len([]rune(text)))
}

func (c exactTestCounter) CountMessage(msg ai.Message) int64 {
	var total int64
	for _, b := range msg.Content {
		if b.Type == ai.ContentImage {
			total += 1024
		} else {
			total += c.CountText(b.Text)
		}
	}
	for _, call := range msg.ToolCalls {
		total += c.CountText(call.Name) + c.CountText(string(call.Arguments))
	}
	if msg.ToolResult != nil {
		for _, b := range msg.ToolResult.Content {
			total += c.CountText(b.Text)
		}
	}
	return total
}

func (c exactTestCounter) CountContext(ctx ai.Context) int64 {
	total := c.CountText(ctx.SystemPrompt)
	for _, m := range ctx.Messages {
		total += c.CountMessage(m)
	}
	return total
}

func tokMsg(role ai.Role, id string, tokens int64, label string) ai.Message {
	return ai.Message{
		ID:      id,
		Role:    role,
		Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:" + strconv.FormatInt(tokens, 10) + ":" + label}},
	}
}

func TestSelectTailExactBoundaries19999_20000_20001(t *testing.T) {
	counter := newExactTestCounter("claude-sonnet-4-5", false)

	t.Run("19999 tokens retains all with CutNone", func(t *testing.T) {
		msgs := []ai.Message{
			tokMsg(ai.RoleUser, "u1", 9999, "q1"),
			tokMsg(ai.RoleAssistant, "", 10000, "a1"),
		}
		sel, err := SelectTail(TailSelectionInput{
			Messages:   msgs,
			Counter:    counter,
			Policy:     DefaultBudgetPolicy(),
			InputLimit: 64_000,
			Completed:  true,
		})
		if err != nil {
			t.Fatalf("SelectTail error: %v", err)
		}
		if sel.Reason != CutNone || sel.PrefixCount != 0 || sel.TailStart != 0 || sel.RetainedTokens != 19_999 || sel.Reduced || sel.Warning != "" {
			t.Fatalf("unexpected selection for 19999: %+v", sel)
		}
	})

	t.Run("20000 tokens exact with no preceding prefix is CutNone", func(t *testing.T) {
		msgs := []ai.Message{
			tokMsg(ai.RoleUser, "u1", 10_000, "q1"),
			tokMsg(ai.RoleAssistant, "", 10_000, "a1"),
		}
		sel, err := SelectTail(TailSelectionInput{
			Messages:   msgs,
			Counter:    counter,
			Policy:     DefaultBudgetPolicy(),
			InputLimit: 64_000,
			Completed:  true,
		})
		if err != nil {
			t.Fatalf("SelectTail error: %v", err)
		}
		if sel.Reason != CutNone || sel.PrefixCount != 0 || sel.TailStart != 0 || sel.RetainedTokens != 20_000 || sel.Reduced || sel.Warning != "" {
			t.Fatalf("unexpected selection for 20000: %+v", sel)
		}
	})

	t.Run("20001 tokens with 1-token prefix cuts cleanly at 20000 tail", func(t *testing.T) {
		msgs := []ai.Message{
			tokMsg(ai.RoleUser, "u0", 1, "old"),
			tokMsg(ai.RoleUser, "u1", 10_000, "q1"),
			tokMsg(ai.RoleAssistant, "", 10_000, "a1"),
		}
		sel, err := SelectTail(TailSelectionInput{
			Messages:          msgs,
			Counter:           counter,
			Policy:            DefaultBudgetPolicy(),
			InputLimit:        64_000,
			ProjectedOverhead: 1000,
			MinimumOverhead:   300,
			Completed:         true,
		})
		if err != nil {
			t.Fatalf("SelectTail error: %v", err)
		}
		if sel.Reason != CutTargetSatisfied || sel.PrefixCount != 1 || sel.TailStart != 1 || sel.PrefixTokens != 1 || sel.TailTokens != 20_000 || sel.RetainedTokens != 20_000 || sel.Reduced || sel.Warning != "" {
			t.Fatalf("unexpected selection for 20001: %+v", sel)
		}
		if sel.PrefixDigest != PrefixDigest(msgs, 1) || sel.TailDigest != TailDigest(msgs, 1) {
			t.Fatalf("digest mismatch: prefix=%s tail=%s", sel.PrefixDigest, sel.TailDigest)
		}
		// Literal equality of protected tail sequence (messages, order, IDs).
		wantTail := msgs[1:]
		gotTail := msgs[sel.TailStart:]
		if !reflect.DeepEqual(gotTail, wantTail) {
			t.Fatalf("protected tail does not literally match original suffix")
		}
	})

	t.Run("20001 tokens where first message crosses boundary retains all with CutNone", func(t *testing.T) {
		msgs := []ai.Message{
			tokMsg(ai.RoleUser, "u0", 500, "q0"),
			tokMsg(ai.RoleAssistant, "", 19_501, "a0"),
		}
		sel, err := SelectTail(TailSelectionInput{
			Messages:   msgs,
			Counter:    counter,
			Policy:     DefaultBudgetPolicy(),
			InputLimit: 64_000,
			Completed:  true,
		})
		if err != nil {
			t.Fatalf("SelectTail error: %v", err)
		}
		if sel.Reason != CutNone || sel.PrefixCount != 0 || sel.RetainedTokens != 20_001 || sel.Reduced {
			t.Fatalf("unexpected selection when group 0 crosses boundary: %+v", sel)
		}
	})
}

func TestSelectTailParallelToolGroupCrossing20kBoundaryKeptIntact(t *testing.T) {
	counter := newExactTestCounter("claude-sonnet-4-5", false)

	// Spec example: 3,000 old prefix + 3,200 parallel tool group crossing boundary + 18,500 recent = 21,700 intact tail.
	msgs := []ai.Message{
		tokMsg(ai.RoleUser, "u0", 1500, "old-q"),
		tokMsg(ai.RoleAssistant, "", 1500, "old-a"),
		{
			ID:   "asst-par",
			Role: ai.RoleAssistant,
			Content: []ai.ContentBlock{
				{Type: ai.ContentText, Text: "tok:200:calling tools"},
			},
			ToolCalls: []ai.ToolCall{
				{ID: "call_1", Name: "tok:0:read", Arguments: []byte("tok:0:")},
				{ID: "call_2", Name: "tok:0:grep", Arguments: []byte("tok:0:")},
			},
		},
		{
			ID:         "tr-1",
			Role:       ai.RoleToolResult,
			ToolResult: &ai.ToolResult{ToolCallID: "call_1", ToolName: "read", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:1500:file1"}}},
		},
		{
			ID:         "tr-2",
			Role:       ai.RoleToolResult,
			ToolResult: &ai.ToolResult{ToolCallID: "call_2", ToolName: "grep", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:1500:file2"}}},
		},
		tokMsg(ai.RoleUser, "u2", 8500, "recent-q"),
		tokMsg(ai.RoleAssistant, "", 10_000, "recent-a"),
	}

	sel, err := SelectTail(TailSelectionInput{
		Messages:          msgs,
		Counter:           counter,
		Policy:            DefaultBudgetPolicy(),
		InputLimit:        64_000,
		FixedOverhead:     5000,
		ProjectedOverhead: 2000,
		MinimumOverhead:   500,
		Completed:         true,
	})
	if err != nil {
		t.Fatalf("SelectTail error: %v", err)
	}
	if sel.Reason != CutTargetSatisfied || sel.PrefixCount != 2 || sel.TailStart != 2 || sel.TailTokens != 21_700 || sel.RetainedTokens != 21_700 || sel.Reduced {
		t.Fatalf("expected intact 21700 tail keeping parallel group whole, got: %+v", sel)
	}

	// Verify literal equality of protected tail messages, IDs, and tool call/result pairs.
	protected := msgs[sel.TailStart:]
	if len(protected) != 5 || protected[0].ID != "asst-par" || protected[1].ToolResult.ToolCallID != "call_1" || protected[2].ToolResult.ToolCallID != "call_2" {
		t.Fatalf("parallel tool group was split or altered: %+v", protected)
	}
	if !Settled(msgs[:sel.PrefixCount]) || !Settled(protected) {
		t.Fatal("prefix and tail must both be settled")
	}
}

func TestSelectTailRejectsOrphanToolResult(t *testing.T) {
	msgs := []ai.Message{
		tokMsg(ai.RoleUser, "u0", 5000, "q"),
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "ghost", ToolName: "read"}},
	}
	_, err := SelectTail(TailSelectionInput{
		Messages:   msgs,
		Counter:    newExactTestCounter("gpt-5", false),
		Policy:     DefaultBudgetPolicy(),
		InputLimit: 64_000,
	})
	if !errors.Is(err, ErrOrphanToolResult) {
		t.Fatalf("expected ErrOrphanToolResult, got %v", err)
	}
}

func TestSelectTailNeverCrossesPendingToolCall(t *testing.T) {
	counter := newExactTestCounter("claude-sonnet-4-5", false)
	msgs := []ai.Message{
		tokMsg(ai.RoleUser, "u0", 4000, "old"),
		{
			Role:      ai.RoleAssistant,
			Content:   []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:500:running"}},
			ToolCalls: []ai.ToolCall{{ID: "pending_call", Name: "tok:0:bash", Arguments: []byte("tok:0:")}},
		},
		tokMsg(ai.RoleUser, "u1", 21_000, "steer-after-pending"),
	}

	sel, err := SelectTail(TailSelectionInput{
		Messages:          msgs,
		Counter:           counter,
		Policy:            DefaultBudgetPolicy(),
		InputLimit:        64_000,
		ProjectedOverhead: 1000,
		MinimumOverhead:   300,
		Completed:         false,
	})
	if err != nil {
		t.Fatalf("SelectTail error: %v", err)
	}
	// Natural cut would be index 2 (leaving 21k), but index 1 is unsettled so cut stops at index 1.
	if sel.Reason != CutTargetSatisfied || sel.PrefixCount != 1 || sel.TailStart != 1 {
		t.Fatalf("pending tool call must stay in tail (cut at 1), got: %+v", sel)
	}
	if sel.TailTokens != 21_500 {
		t.Fatalf("expected 21500 tail tokens including pending call, got %d", sel.TailTokens)
	}
}

func TestSelectTailPinsActiveRequestWhenPushedBeforeTail(t *testing.T) {
	counter := newExactTestCounter("claude-sonnet-4-5", false)

	// Long active turn: active user prompt at index 2 (3,000 tokens) is followed
	// by 22,000 tokens of settled tool calls and runtime steer (NOT human input).
	msgs := []ai.Message{
		tokMsg(ai.RoleUser, "u0", 5000, "earlier-turn"),
		tokMsg(ai.RoleAssistant, "", 5000, "earlier-reply"),
		tokMsg(ai.RoleUser, "u_active", 3000, "active-request"),
		{
			Role:      ai.RoleAssistant,
			Content:   []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:1000:step1"}},
			ToolCalls: []ai.ToolCall{{ID: "c1", Name: "tok:0:read", Arguments: []byte("tok:0:")}},
		},
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "c1", ToolName: "read", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:10000:big1"}}}},
		TagMessageDetails(tokMsg(ai.RoleUser, "", 1000, "runtime-steer"), OriginEnvelope{Origin: OriginRuntimeSteer, Version: 1, Kind: "task_plan"}),
		{
			Role:      ai.RoleAssistant,
			Content:   []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:1000:step2"}},
			ToolCalls: []ai.ToolCall{{ID: "c2", Name: "tok:0:read", Arguments: []byte("tok:0:")}},
		},
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "c2", ToolName: "read", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:10000:big2"}}}},
	}

	sel, err := SelectTail(TailSelectionInput{
		Messages:          msgs,
		Counter:           counter,
		Policy:            DefaultBudgetPolicy(),
		InputLimit:        64_000,
		FixedOverhead:     5000,
		ProjectedOverhead: 2000,
		MinimumOverhead:   500,
		Completed:         false,
	})
	if err != nil {
		t.Fatalf("SelectTail error: %v", err)
	}
	// Groups from end: [c2+tr2=11000] + [runtime_steer=1000] + [c1+tr1=11000] = 23000 >= 20000 -> TailStart = 3!
	// Active request is at index 2 (< TailStart=3) -> must be pinned once (PinnedRequestIndex == 2).
	if sel.Reason != CutTargetSatisfied || sel.PrefixCount != 3 || sel.TailStart != 3 || sel.PinnedRequestIndex != 2 {
		t.Fatalf("expected active request at index 2 to be pinned with TailStart=3, got: %+v", sel)
	}
	if sel.RetainedTokens != 23_000 || sel.Reduced {
		t.Fatalf("expected 23000 retained tail without reduction, got: %+v", sel)
	}

	// Verify pinned request tokens are accounted for in budget enforcement:
	// fixed(5000) + minOverhead(500) + pinned(3000) + tail(23000) = 31500.
	// With InputLimit = 30000, full tail + pinned request exceeds limit -> window constrained!
	tightSel, err := SelectTail(TailSelectionInput{
		Messages:          msgs,
		Counter:           counter,
		Policy:            DefaultBudgetPolicy(),
		InputLimit:        30_000,
		FixedOverhead:     5000,
		ProjectedOverhead: 2000,
		MinimumOverhead:   500,
		Completed:         false,
	})
	if err != nil {
		t.Fatalf("SelectTail tight error: %v", err)
	}
	if tightSel.Reason != CutWindowConstrained || !tightSel.Reduced || tightSel.PinnedRequestIndex != 2 || tightSel.Warning == "" {
		t.Fatalf("expected window-constrained reduction accounting for pinned request once, got: %+v", tightSel)
	}
	// Largest fitting suffix after index 3 is [runtime_steer(1000) + c2+tr2(11000) = 12000], total = 5000+500+3000+12000 = 20500 <= 30000.
	if tightSel.TailStart != 5 || tightSel.RetainedTokens != 12_000 {
		t.Fatalf("expected TailStart=5 and RetainedTokens=12000, got: %+v", tightSel)
	}
}

func TestSelectTailReducesOptionalOverheadBeforeTouchingTail(t *testing.T) {
	counter := newExactTestCounter("claude-sonnet-4-5", false)
	msgs := []ai.Message{
		tokMsg(ai.RoleUser, "u0", 10_000, "old"),
		tokMsg(ai.RoleUser, "u1", 20_500, "recent"),
	}

	// With ProjectedOverhead(4000): 10000 + 4000 + 20500 = 34500 > 32000.
	// With MinimumOverhead(1000):   10000 + 1000 + 20500 = 31500 <= 32000 -> full tail preserved!
	sel, err := SelectTail(TailSelectionInput{
		Messages:          msgs,
		Counter:           counter,
		Policy:            DefaultBudgetPolicy(),
		InputLimit:        32_000,
		FixedOverhead:     10_000,
		ProjectedOverhead: 4_000,
		MinimumOverhead:   1_000,
		Completed:         true,
	})
	if err != nil {
		t.Fatalf("SelectTail error: %v", err)
	}
	if sel.Reason != CutTargetSatisfied || sel.Reduced || sel.Warning != "" || sel.RetainedTokens != 20_500 {
		t.Fatalf("expected optional overhead reduction to preserve full tail without warning, got: %+v", sel)
	}
}

func TestSelectTailWindowConstrainedEmitsStructuredWarning(t *testing.T) {
	counter := newExactTestCounter("small-window-model", false)
	msgs := []ai.Message{
		tokMsg(ai.RoleUser, "u0", 4000, "m0"),
		tokMsg(ai.RoleAssistant, "", 5000, "m1"),
		tokMsg(ai.RoleUser, "u1", 3000, "m2"),
		tokMsg(ai.RoleAssistant, "", 3000, "m3"),
	}
	// Total eligible = 15000 (< 20000 target), but InputLimit = 10000, FixedOverhead = 1000, MinimumOverhead = 500.
	// Largest fitting suffix is [m2, m3] = 6000 (1000 + 500 + 6000 = 7500 <= 10000).
	sel, err := SelectTail(TailSelectionInput{
		Messages:          msgs,
		Counter:           counter,
		Policy:            DefaultBudgetPolicy(),
		InputLimit:        10_000,
		FixedOverhead:     1_000,
		ProjectedOverhead: 1_000,
		MinimumOverhead:   500,
		Completed:         false,
	})
	if err != nil {
		t.Fatalf("SelectTail error: %v", err)
	}
	if sel.Reason != CutWindowConstrained || !sel.Reduced || sel.PrefixCount != 2 || sel.TailStart != 2 || sel.RetainedTokens != 6000 {
		t.Fatalf("unexpected window-constrained selection: %+v", sel)
	}
	for _, token := range []string{"target=20000", "retained=6000", "limit=10000", "reason=window_constrained", "Action:"} {
		if !strings.Contains(sel.Warning, token) {
			t.Fatalf("warning missing required diagnostic field %q: %s", token, sel.Warning)
		}
	}
}

func TestSelectTailEmergencyArchiveAndBlocked(t *testing.T) {
	counter := newExactTestCounter("small-window-model", false)

	t.Run("emergency archive moves massive completed exchange while pinning active request", func(t *testing.T) {
		msgs := []ai.Message{
			tokMsg(ai.RoleUser, "u0", 500, "active-prompt"),
			{
				Role:      ai.RoleAssistant,
				Content:   []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:500:run"}},
				ToolCalls: []ai.ToolCall{{ID: "c1", Name: "tok:0:read", Arguments: []byte("tok:0:")}},
			},
			{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "c1", ToolName: "read", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:12000:huge"}}}},
		}

		sel, err := SelectTail(TailSelectionInput{
			Messages:           msgs,
			Counter:            counter,
			Policy:             DefaultBudgetPolicy(),
			InputLimit:         10_000,
			FixedOverhead:      1_000,
			MinimumOverhead:    500,
			Completed:          false,
			AllowEmergencyMove: true,
		})
		if err != nil {
			t.Fatalf("SelectTail error: %v", err)
		}
		if sel.Reason != CutEmergencyArchive || sel.PrefixCount != 3 || sel.TailStart != 3 || sel.PinnedRequestIndex != 0 || !sel.Reduced || sel.Warning == "" {
			t.Fatalf("expected CutEmergencyArchive with pinned active request 0, got: %+v", sel)
		}

		// With AllowEmergencyMove=false, must block instead.
		blocked, err := SelectTail(TailSelectionInput{
			Messages:           msgs,
			Counter:            counter,
			Policy:             DefaultBudgetPolicy(),
			InputLimit:         10_000,
			FixedOverhead:      1_000,
			MinimumOverhead:    500,
			Completed:          false,
			AllowEmergencyMove: false,
		})
		if err != nil {
			t.Fatalf("SelectTail blocked error: %v", err)
		}
		if blocked.Reason != CutBlocked || blocked.Warning == "" {
			t.Fatalf("expected CutBlocked when AllowEmergencyMove=false, got: %+v", blocked)
		}
	})

	t.Run("emergency archive refuses to move pending tool call", func(t *testing.T) {
		msgs := []ai.Message{
			tokMsg(ai.RoleUser, "u0", 500, "active-prompt"),
			{
				Role:      ai.RoleAssistant,
				Content:   []ai.ContentBlock{{Type: ai.ContentText, Text: "tok:12000:pending"}},
				ToolCalls: []ai.ToolCall{{ID: "c_pending", Name: "tok:0:read", Arguments: []byte("tok:0:")}},
			},
		}
		sel, err := SelectTail(TailSelectionInput{
			Messages:           msgs,
			Counter:            counter,
			Policy:             DefaultBudgetPolicy(),
			InputLimit:         10_000,
			FixedOverhead:      1_000,
			MinimumOverhead:    500,
			Completed:          false,
			AllowEmergencyMove: true,
		})
		if err != nil {
			t.Fatalf("SelectTail error: %v", err)
		}
		if sel.Reason != CutBlocked || sel.PrefixCount != 0 || !strings.Contains(sel.Warning, "pending tool call") {
			t.Fatalf("expected CutBlocked protecting pending tool call, got: %+v", sel)
		}
	})

	t.Run("blocked when active request plus mandatory overhead exceeds limit", func(t *testing.T) {
		msgs := []ai.Message{
			tokMsg(ai.RoleUser, "u0", 8500, "huge-active-request"),
			tokMsg(ai.RoleAssistant, "", 2000, "reply"),
		}
		sel, err := SelectTail(TailSelectionInput{
			Messages:           msgs,
			Counter:            counter,
			Policy:             DefaultBudgetPolicy(),
			InputLimit:         9000,
			FixedOverhead:      1000,
			MinimumOverhead:    500,
			Completed:          false,
			AllowEmergencyMove: true,
		})
		if err != nil {
			t.Fatalf("SelectTail error: %v", err)
		}
		if sel.Reason != CutBlocked || sel.PrefixCount != 0 || sel.Warning == "" {
			t.Fatalf("expected CutBlocked without truncating active request, got: %+v", sel)
		}
	})
}

func TestSelectTailExcludesNonEligibleMessagesFromTailBudget(t *testing.T) {
	counter := newExactTestCounter("claude-sonnet-4-5", false)
	msgs := []ai.Message{
		SummaryMessage("tok:15000:legacy-summary"),
		tokMsg(ai.RoleUser, "u1", 5000, "q1"),
		tokMsg(ai.RoleAssistant, "", 5000, "a1"),
		TagMessageDetails(tokMsg(ai.RoleUser, "", 8000, "board-notice"), OriginEnvelope{Origin: OriginBoardNotice}),
	}
	sel, err := SelectTail(TailSelectionInput{
		Messages:   msgs,
		Counter:    counter,
		Policy:     DefaultBudgetPolicy(),
		InputLimit: 64_000,
		Completed:  true,
	})
	if err != nil {
		t.Fatalf("SelectTail error: %v", err)
	}
	// Only 10,000 eligible tokens (u1 + a1); legacy summary and board notice do not count toward 20k.
	if sel.Reason != CutNone || sel.PrefixCount != 0 || sel.TailStart != 1 || sel.RetainedTokens != 10_000 {
		t.Fatalf("expected CutNone with 10000 eligible tokens starting at index 1, got: %+v", sel)
	}
	if sel.TailDigest != DigestMessages(msgs[1:3]) {
		t.Fatalf("tail digest should cover eligible conversation slice [1:3] only")
	}
}

func TestHasNetGain(t *testing.T) {
	if !HasNetGain(10_000, 9_999) {
		t.Fatal("expected genuine reduction to report net gain")
	}
	if HasNetGain(10_000, 10_000) {
		t.Fatal("equal tokens must not report net gain")
	}
	if HasNetGain(10_000, 10_500) {
		t.Fatal("increased tokens must not report net gain")
	}
	if HasNetGain(0, 0) || HasNetGain(100, -1) {
		t.Fatal("non-positive before or negative after must not report net gain")
	}
}

func TestSelectTailDynamicWindowTarget400k(t *testing.T) {
	counter := newExactTestCounter("gpt-5", false)
	policy := DefaultBudgetPolicy()

	// 35,000 tokens fits inside the 40,000-token dynamic tail (10% of 400k) -> CutNone.
	msgs35 := []ai.Message{
		tokMsg(ai.RoleUser, "u1", 15_000, "q1"),
		tokMsg(ai.RoleAssistant, "", 20_000, "a1"),
	}
	sel35, err := SelectTail(TailSelectionInput{
		Messages:      msgs35,
		Counter:       counter,
		Policy:        policy,
		ContextTokens: 400_000,
		InputLimit:    380_000,
		Completed:     true,
	})
	if err != nil {
		t.Fatalf("SelectTail(35k on 400k): %v", err)
	}
	if sel35.TargetTokens != 40_000 || sel35.Reason != CutNone || sel35.PrefixCount != 0 || sel35.RetainedTokens != 35_000 {
		t.Fatalf("expected CutNone with target 40000 and 35000 retained, got %+v", sel35)
	}

	// 55,000 tokens cuts prefix while retaining >= 40,000 intact tokens.
	msgs55 := []ai.Message{
		tokMsg(ai.RoleUser, "u0", 15_000, "old-q"),
		tokMsg(ai.RoleUser, "u1", 20_000, "mid-q"),
		tokMsg(ai.RoleAssistant, "", 20_000, "recent-a"),
	}
	sel55, err := SelectTail(TailSelectionInput{
		Messages:      msgs55,
		Counter:       counter,
		Policy:        policy,
		ContextTokens: 400_000,
		InputLimit:    380_000,
		Completed:     true,
	})
	if err != nil {
		t.Fatalf("SelectTail(55k on 400k): %v", err)
	}
	if sel55.TargetTokens != 40_000 || sel55.Reason != CutTargetSatisfied || sel55.PrefixCount != 1 || sel55.RetainedTokens != 40_000 || sel55.Reduced {
		t.Fatalf("expected CutTargetSatisfied prefix=1 retained=40000, got %+v", sel55)
	}
}
