package summarizer

import (
	"strings"
	"testing"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
)

func TestLocalCounterSpecAndModelSwitchInvalidation(t *testing.T) {
	policy := DefaultBudgetPolicy()
	if policy.TailTargetTokens != 20_000 || policy.PreventiveNum != 3 || policy.PreventiveDen != 5 || policy.ImageTokens != 1024 || policy.SafetyMarginPct <= 0 {
		t.Fatalf("unexpected DefaultBudgetPolicy: %+v", policy)
	}

	c1 := NewLocalCounter("claude-sonnet-4-5", policy)
	c2 := NewLocalCounter("claude-sonnet-4-5", policy)
	c3 := NewLocalCounter("gpt-5", policy)

	spec1 := c1.Spec()
	if spec1.Exact {
		t.Fatal("local heuristic counter must declare Exact=false")
	}
	if spec1.Method != LocalCounterMethod || spec1.Version != LocalCounterVersion || spec1.ModelID != "claude-sonnet-4-5" {
		t.Fatalf("unexpected CounterSpec: %+v", spec1)
	}
	if !spec1.Compatible(c2.Spec()) {
		t.Fatal("identical counter specs should be compatible")
	}
	if spec1.Compatible(c3.Spec()) {
		t.Fatal("model switch must invalidate counter spec compatibility")
	}
}

func TestLocalCounterImagesCodeAndUnicodeCalibration(t *testing.T) {
	policy := DefaultBudgetPolicy()
	c := NewLocalCounter("gpt-5", policy)

	// Unresolved ImageReference and hydrated ContentImage both carry full 1024-token cost.
	refMsg := ai.Message{
		Role:    ai.RoleUser,
		Content: []ai.ContentBlock{contextdata.ImageReference("docs/arch.png")},
	}
	imgMsg := ai.Message{
		Role:    ai.RoleUser,
		Content: []ai.ContentBlock{{Type: ai.ContentImage, ImageData: []byte{1, 2, 3}, ImageMIMEType: "image/png"}},
	}
	refTokens := c.CountMessage(refMsg)
	imgTokens := c.CountMessage(imgMsg)
	if refTokens < policy.ImageTokens || refTokens != imgTokens {
		t.Fatalf("expected unresolved ImageReference (%d) and ContentImage (%d) to both cost >= %d and match", refTokens, imgTokens, policy.ImageTokens)
	}

	// Code-dense text and Unicode/CJK text must be counted more conservatively than plain ASCII prose of the same rune length.
	prose := strings.Repeat("hello world ", 100)    // 1200 runes
	code := strings.Repeat("fn(a[i]){x+=1;}\n", 75) // 1200 runes
	accented := strings.Repeat("ação revisão ", 92) // ~1196 runes
	cjk := strings.Repeat("データベース接続エラー確認", 100)     // 1200 runes

	proseToks := c.CountText(prose)
	codeToks := c.CountText(code)
	accentedToks := c.CountText(accented)
	cjkToks := c.CountText(cjk)

	// Conservative margin: ASCII prose must be >= chars/4.
	if proseToks <= int64(len(prose)/4) {
		t.Fatalf("expected conservative margin above chars/4 for prose: got %d vs %d", proseToks, len(prose)/4)
	}
	if codeToks <= proseToks {
		t.Fatalf("expected code (%d) > prose (%d)", codeToks, proseToks)
	}
	if accentedToks <= proseToks {
		t.Fatalf("expected accented Unicode (%d) > prose (%d)", accentedToks, proseToks)
	}
	if cjkToks <= accentedToks || cjkToks < 1200 {
		t.Fatalf("expected CJK (%d) > accented (%d) and >= 1 token/rune", cjkToks, accentedToks)
	}
}

func TestBudgetPolicyEffectiveTailTarget(t *testing.T) {
	policy := DefaultBudgetPolicy()
	cases := []struct {
		window int64
		want   int64
	}{
		{0, 20_000},
		{-1, 20_000},
		{64_000, 20_000},
		{128_000, 20_000},
		{200_000, 20_000},
		{300_000, 30_000},
		{400_000, 40_000},
		{1_000_000, 100_000},
	}
	for _, tc := range cases {
		if got := policy.EffectiveTailTarget(tc.window); got != tc.want {
			t.Errorf("EffectiveTailTarget(%d) = %d, want %d", tc.window, got, tc.want)
		}
	}

	// Explicit custom small TailTargetTokens with zero ratio fields preserves the custom target.
	custom := BudgetPolicy{TailTargetTokens: 60}
	if got := custom.EffectiveTailTarget(400_000); got != 60 {
		t.Fatalf("custom BudgetPolicy{TailTargetTokens: 60}.EffectiveTailTarget(400k) = %d, want 60", got)
	}
	// Invalid ratio normalizes back to default 1/10.
	invalidRatio := BudgetPolicy{TailTargetTokens: 20_000, TailWindowNum: 2, TailWindowDen: 1}
	if got := invalidRatio.EffectiveTailTarget(400_000); got != 40_000 {
		t.Fatalf("invalid ratio EffectiveTailTarget(400k) = %d, want 40000", got)
	}
}
