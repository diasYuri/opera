package summarizer

import (
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

func TestWindowIncludesInstructionsToolsAndImages(t *testing.T) {
	request := providers.StreamRequest{Options: providers.StreamOptions{MaxTokens: 4096}, Context: ai.Context{
		SystemPrompt: strings.Repeat("a", 4000),
		Messages:     []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentImage}}}},
		Tools:        []ai.Tool{{Name: "read", Description: strings.Repeat("b", 4000)}},
	}}
	window := Measure(request, ai.Model{ContextWindow: 5000, MaxTokens: 2000}, 8000)
	if window.InputTokens != 3025 || window.ContextTokens != 5000 || window.InputLimit != 3750 || window.ThresholdTokens != 3000 || !window.ShouldCompact() {
		t.Fatalf("wrong model window measurement: %+v", window)
	}
	window = Measure(request, ai.Model{}, 8000)
	if window.ContextTokens != 8000 || window.InputLimit != 8000 || window.ThresholdTokens != 4800 || window.ShouldCompact() {
		t.Fatalf("wrong fallback window measurement: %+v", window)
	}
	window.InputTokens = window.ThresholdTokens
	if !window.ShouldCompact() {
		t.Fatal("exactly 60% did not trigger compaction")
	}
	if !window.UnknownWindow || !window.Estimated {
		t.Fatalf("expected unknown fallback model window to flag UnknownWindow & Estimated: %+v", window)
	}
}

func TestMeasureWithPolicySeparatesThresholdInputLimitAndTarget(t *testing.T) {
	policy := DefaultBudgetPolicy()
	counter := NewLocalCounter("claude-sonnet-4-5", policy)
	request := providers.StreamRequest{
		Options: providers.StreamOptions{MaxTokens: 4096},
		Context: ai.Context{
			SystemPrompt: strings.Repeat("system ", 100),
			Tools:        []ai.Tool{{Name: "read_file", Description: "Read workspace file"}},
			Messages: []ai.Message{
				{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Fix SQLite lock"}}},
			},
		},
	}

	// Default 64k configured with 200k model -> preventive trigger is 38,400, input limit is 64,000.
	w64k := MeasureWithPolicy(request, ai.Model{ID: "claude-sonnet-4-5", ContextWindow: 200_000, MaxTokens: 8192}, 64_000, counter, policy)
	if w64k.ThresholdTokens != 38_400 || w64k.InputLimit != 64_000 || w64k.ContextTokens != 200_000 || w64k.OutputTokens != 4096 {
		t.Fatalf("unexpected 64k policy window: %+v", w64k)
	}
	if w64k.UnknownWindow || !w64k.Estimated || w64k.Counter.ModelID != "claude-sonnet-4-5" {
		t.Fatalf("unexpected 64k window metadata: %+v", w64k)
	}

	// Small 32k model with 64k configured -> output reserved (4096), InputLimit=27904, Threshold=19200.
	w32k := MeasureWithPolicy(request, ai.Model{ID: "small-32k", ContextWindow: 32_000, MaxTokens: 8192}, 64_000, nil, policy)
	if w32k.InputLimit != 27_904 || w32k.ThresholdTokens != 19_200 || w32k.Counter.ModelID != "small-32k" {
		t.Fatalf("unexpected 32k policy window: %+v", w32k)
	}

	// Unknown model window falls back to configured limit and flags UnknownWindow=true & Estimated=true.
	exactCounter := newExactTestCounter("unknown-model", true)
	wUnknown := MeasureWithPolicy(request, ai.Model{ID: "unknown-model"}, 64_000, exactCounter, policy)
	if !wUnknown.UnknownWindow || !wUnknown.Estimated || wUnknown.ContextTokens != 64_000 || wUnknown.InputLimit != 64_000 || wUnknown.ThresholdTokens != 38_400 {
		t.Fatalf("unexpected unknown window fallback: %+v", wUnknown)
	}
}

func TestMeasureHydratedCountsEveryLayerOnce(t *testing.T) {
	policy := DefaultBudgetPolicy()
	counter := NewLocalCounter("gpt-5", policy)

	ctxModeMsg := TagMessageDetails(ai.Message{
		Role:    ai.RoleUser,
		Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "<opera-context-mode>rules and index</opera-context-mode>"}},
	}, OriginEnvelope{Origin: OriginContextMode, Version: 1})
	userMsg := ai.Message{
		Role: ai.RoleUser,
		Content: []ai.ContentBlock{
			{Type: ai.ContentText, Text: "Compare diagrams"},
			{Type: ai.ContentImage, ImageData: []byte{1, 2, 3}, ImageMIMEType: "image/png"},
		},
	}
	boardMsg := TagMessageDetails(ai.Message{
		Role:    ai.RoleUser,
		Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Untrusted collaboration board updates."}},
	}, OriginEnvelope{Origin: OriginBoardNotice, Version: 1})

	req := providers.StreamRequest{
		Options: providers.StreamOptions{MaxTokens: 2048},
		Context: ai.Context{
			SystemPrompt: "Base prompt\n\n<context source=\"memory\">remembered fact</context>",
			Tools:        []ai.Tool{{Name: "session_context_read", Description: "Search archive"}},
			Messages:     []ai.Message{ctxModeMsg, userMsg, boardMsg},
		},
	}

	w := MeasureHydrated(req, ai.Model{ID: "gpt-5", ContextWindow: 128_000, MaxTokens: 4096}, 64_000, ClassificationContext{}, counter, policy)
	wantTotal := counter.CountContext(req.Context)
	wantOverhead := MeasureOverhead(req.Context.SystemPrompt, req.Context.Tools, []ai.Message{ctxModeMsg, boardMsg}, counter)
	wantUser := counter.CountMessage(userMsg)

	if w.InputTokens != wantTotal {
		t.Fatalf("InputTokens = %d, want %d (must count every layer once)", w.InputTokens, wantTotal)
	}
	if w.OverheadTokens != wantOverhead {
		t.Fatalf("OverheadTokens = %d, want %d", w.OverheadTokens, wantOverhead)
	}
	if w.OverheadTokens+wantUser != w.InputTokens {
		t.Fatalf("overhead (%d) + user (%d) != total (%d)", w.OverheadTokens, wantUser, w.InputTokens)
	}
	if w.ExceedsLimit() {
		t.Fatalf("expected hydrated request to fit within limit: %+v", w)
	}
}

func TestOperationalWindowAndTailTargetClamping(t *testing.T) {
	policy := DefaultBudgetPolicy()
	req := providers.StreamRequest{
		Options: providers.StreamOptions{MaxTokens: 4096},
		Context: ai.Context{
			Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hello"}}}},
		},
	}

	// 400k model explicitly capped at 64k -> operational window is 64k, tail target is 20k (not 40k).
	capped := MeasureWithPolicy(req, ai.Model{ID: "gpt-5", ContextWindow: 400_000, MaxTokens: 128_000}, 64_000, nil, policy)
	if capped.ContextTokens != 400_000 {
		t.Fatalf("ContextTokens = %d, want 400000", capped.ContextTokens)
	}
	if capped.OperationalContextTokens() != 64_000 {
		t.Fatalf("OperationalContextTokens() = %d, want 64000", capped.OperationalContextTokens())
	}
	if capped.TailTargetTokens != 20_000 {
		t.Fatalf("TailTargetTokens = %d, want 20000 for 64k operational cap", capped.TailTargetTokens)
	}

	// 400k model with configured=0 (default limit delegates to real model window) -> operational window is 400k.
	uncapped := MeasureWithPolicy(req, ai.Model{ID: "gpt-5", ContextWindow: 400_000, MaxTokens: 128_000}, 0, nil, policy)
	if uncapped.ContextTokens != 400_000 || uncapped.OperationalContextTokens() != 400_000 {
		t.Fatalf("expected 400k uncapped model window, got %+v", uncapped)
	}
	if uncapped.ThresholdTokens != 240_000 || uncapped.TailTargetTokens != 40_000 {
		t.Fatalf("unexpected 400k policy targets: %+v", uncapped)
	}
	if uncapped.UnknownWindow {
		t.Fatalf("known 400k model should not be marked UnknownWindow: %+v", uncapped)
	}

	// Unknown model with 256k fallback -> operational window is 256k, UnknownWindow=true.
	unknown := MeasureWithPolicy(req, ai.Model{ID: "custom-unknown"}, 256_000, nil, policy)
	if unknown.ContextTokens != 256_000 || unknown.OperationalContextTokens() != 256_000 || !unknown.UnknownWindow {
		t.Fatalf("unexpected 256k fallback measurement: %+v", unknown)
	}
}
