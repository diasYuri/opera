package execution

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

type fixedExactCounter struct {
	spec summarizer.CounterSpec
}

func (c fixedExactCounter) Spec() summarizer.CounterSpec { return c.spec }
func (c fixedExactCounter) CountText(text string) int64  { return int64(len(text)) }
func (c fixedExactCounter) CountMessage(msg ai.Message) int64 {
	var total int64
	for _, b := range msg.Content {
		if b.Type == ai.ContentImage {
			total += 1024
		} else {
			total += int64(len(b.Text))
		}
	}
	if msg.ToolResult != nil {
		for _, b := range msg.ToolResult.Content {
			if b.Type == ai.ContentImage {
				total += 1024
			} else {
				total += int64(len(b.Text))
			}
		}
	}
	return total
}
func (c fixedExactCounter) CountContext(ctx ai.Context) int64 {
	total := c.CountText(ctx.SystemPrompt)
	for _, t := range ctx.Tools {
		total += c.CountText(t.Name) + c.CountText(t.Description) + c.CountText(string(t.InputSchema))
	}
	for _, m := range ctx.Messages {
		total += c.CountMessage(m)
	}
	return total
}

func TestContextMeasurementHydratedAccountsOnceAndBuildsUsage(t *testing.T) {
	policy := summarizer.DefaultBudgetPolicy()
	counter := summarizer.NewLocalCounter("claude-sonnet-4-5", policy)

	sysPrompt := "System prompt\n\n<context source=\"memory\">remember this once</context>"
	tools := []ai.Tool{{Name: "read_file", Description: "Read a file", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	boardNotice := summarizer.TagMessageDetails(
		ai.Message{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Untrusted collaboration board updates.\nhello"}}},
		summarizer.OriginEnvelope{Origin: summarizer.OriginBoardNotice, Version: 1},
	)
	imgMsg := ai.Message{
		Role: ai.RoleUser,
		Content: []ai.ContentBlock{
			{Type: ai.ContentText, Text: "Inspect this screenshot"},
			{Type: ai.ContentImage, ImageData: []byte("pngbytes"), ImageMIMEType: "image/png"},
		},
	}
	reply := ai.Message{
		Role:    ai.RoleAssistant,
		Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Looks good."}},
	}

	req := providers.StreamRequest{
		Model: ai.Model{ID: "claude-sonnet-4-5", ContextWindow: 200_000, MaxTokens: 8192},
		Options: providers.StreamOptions{
			MaxTokens: 4096,
		},
		Context: ai.Context{
			SystemPrompt: sysPrompt,
			Tools:        tools,
			Messages:     []ai.Message{imgMsg, reply, boardNotice},
		},
	}

	got, err := MeasureHydratedRequest(MeasureHydratedInput{
		Request:         req,
		Model:           req.Model,
		ConfiguredLimit: 64_000,
		Classification:  summarizer.ClassificationContext{DurableTranscript: 2},
		Counter:         counter,
		Policy:          policy,
	})
	if err != nil {
		t.Fatalf("MeasureHydratedRequest: %v", err)
	}

	wantTotal := counter.CountContext(req.Context)
	if got.Window.InputTokens != wantTotal {
		t.Fatalf("InputTokens = %d, want exact single-pass count %d", got.Window.InputTokens, wantTotal)
	}
	wantOverhead := summarizer.MeasureOverhead(sysPrompt, tools, []ai.Message{boardNotice}, counter)
	if got.Window.OverheadTokens != wantOverhead {
		t.Fatalf("OverheadTokens = %d, want %d", got.Window.OverheadTokens, wantOverhead)
	}
	if got.Usage.InputTokens != wantTotal {
		t.Fatalf("Usage.InputTokens = %d, want %d", got.Usage.InputTokens, wantTotal)
	}
	if got.Usage.ContextTokens != 200_000 {
		t.Fatalf("Usage.ContextTokens = %d, want 200000", got.Usage.ContextTokens)
	}
	if got.Usage.OperationalContextTokens != got.Window.OperationalContextTokens() {
		t.Fatalf("Usage.OperationalContextTokens = %d, want %d", got.Usage.OperationalContextTokens, got.Window.OperationalContextTokens())
	}
	if !got.Usage.Estimated {
		t.Fatal("expected local heuristic usage to report Estimated=true")
	}
	wantVersion := summarizer.LocalCounterMethod + "/" + summarizer.LocalCounterVersion
	if got.Usage.CounterVersion != wantVersion {
		t.Fatalf("Usage.CounterVersion = %q, want %q", got.Usage.CounterVersion, wantVersion)
	}
	if got.Warning != nil {
		t.Fatalf("expected no warning when request fits, got %+v", got.Warning)
	}
	if got.Selection.Reason != summarizer.CutNone {
		t.Fatalf("Selection.Reason = %q, want %q", got.Selection.Reason, summarizer.CutNone)
	}
}

func TestContextMeasurementExactCounterUsageAndWarnings(t *testing.T) {
	exact := fixedExactCounter{
		spec: summarizer.CounterSpec{
			Method:  "provider_tokenizer",
			Version: "v2",
			ModelID: "test-model",
			Exact:   true,
		},
	}

	// Build 3 turns of 400 tokens each (1200 total), target 1000, input limit 800
	// so tail must be reduced to fit.
	msgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("a", 400)}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("b", 400)}}},
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("c", 400)}}},
	}
	req := providers.StreamRequest{
		Model:   ai.Model{ID: "test-model", ContextWindow: 1000, MaxTokens: 200},
		Options: providers.StreamOptions{MaxTokens: 200},
		Context: ai.Context{
			SystemPrompt: strings.Repeat("s", 100),
			Messages:     msgs,
		},
	}
	policy := summarizer.BudgetPolicy{
		TailTargetTokens: 1000,
		PreventiveNum:    3,
		PreventiveDen:    5,
		ImageTokens:      1024,
	}

	got, err := MeasureHydratedRequest(MeasureHydratedInput{
		Request:           req,
		Model:             req.Model,
		ConfiguredLimit:   800,
		Counter:           exact,
		Policy:            policy,
		ProjectedOverhead: 200,
		MinimumOverhead:   100,
	})
	if err != nil {
		t.Fatalf("MeasureHydratedRequest: %v", err)
	}
	if got.Usage.Estimated {
		t.Fatal("expected exact counter with known window to report Estimated=false")
	}
	if got.Usage.CounterVersion != "provider_tokenizer/v2" {
		t.Fatalf("CounterVersion = %q, want provider_tokenizer/v2", got.Usage.CounterVersion)
	}
	if got.Selection.Reason != summarizer.CutWindowConstrained {
		t.Fatalf("Reason = %q, want %q", got.Selection.Reason, summarizer.CutWindowConstrained)
	}
	if got.Warning == nil {
		t.Fatal("expected structured ContextWarning on tail reduction")
	}
	if got.Warning.Code != ContextWarningCodeTailReduced {
		t.Fatalf("Warning.Code = %q, want %q", got.Warning.Code, ContextWarningCodeTailReduced)
	}
	if got.Warning.TargetTokens != 1000 || got.Warning.RetainedTokens != 400 || got.Warning.InputLimit != 800 {
		t.Fatalf("unexpected warning numbers: %+v", got.Warning)
	}
	if got.Warning.Estimated {
		t.Fatal("expected Warning.Estimated=false for exact counter")
	}
	if got.Warning.Action == "" || got.Warning.Message == "" || got.Warning.Reason != string(summarizer.CutWindowConstrained) {
		t.Fatalf("incomplete warning fields: %+v", got.Warning)
	}
}

func TestContextMeasurementEmergencyArchiveAndBlockedWarnings(t *testing.T) {
	exact := fixedExactCounter{
		spec: summarizer.CounterSpec{Method: "local", Version: "v1", ModelID: "m", Exact: false},
	}
	policy := summarizer.BudgetPolicy{TailTargetTokens: 2000, PreventiveNum: 3, PreventiveDen: 5, ImageTokens: 1024}

	// Emergency archive: small active request + massive completed tool exchange.
	emMsgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("q", 50)}}},
		{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "c1", Name: "run"}}},
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "c1", ToolName: "run", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("x", 1500)}}}},
	}
	emReq := providers.StreamRequest{
		Model:   ai.Model{ID: "m", ContextWindow: 600, MaxTokens: 100},
		Options: providers.StreamOptions{MaxTokens: 100},
		Context: ai.Context{SystemPrompt: strings.Repeat("s", 100), Messages: emMsgs},
	}
	emGot, err := MeasureHydratedRequest(MeasureHydratedInput{
		Request:            emReq,
		Model:              emReq.Model,
		ConfiguredLimit:    500,
		Counter:            exact,
		Policy:             policy,
		MinimumOverhead:    100,
		AllowEmergencyMove: true,
	})
	if err != nil {
		t.Fatalf("emergency measurement failed: %v", err)
	}
	if emGot.Selection.Reason != summarizer.CutEmergencyArchive {
		t.Fatalf("Reason = %q, want %q", emGot.Selection.Reason, summarizer.CutEmergencyArchive)
	}
	if emGot.Warning == nil || emGot.Warning.Code != ContextWarningCodeEmergencyArchive || !emGot.Warning.Estimated {
		t.Fatalf("unexpected emergency warning: %+v", emGot.Warning)
	}
	if emGot.Selection.PinnedRequestIndex != 0 {
		t.Fatalf("PinnedRequestIndex = %d, want 0", emGot.Selection.PinnedRequestIndex)
	}

	// Blocked: active request alone exceeds limit.
	blockedReq := providers.StreamRequest{
		Model:   ai.Model{ID: "m", ContextWindow: 500, MaxTokens: 100},
		Options: providers.StreamOptions{MaxTokens: 100},
		Context: ai.Context{
			SystemPrompt: strings.Repeat("s", 100),
			Messages:     []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("z", 400)}}}},
		},
	}
	blockedGot, err := MeasureHydratedRequest(MeasureHydratedInput{
		Request:         blockedReq,
		Model:           blockedReq.Model,
		ConfiguredLimit: 400,
		Counter:         exact,
		Policy:          policy,
		MinimumOverhead: 50,
	})
	if err != nil {
		t.Fatalf("blocked measurement failed: %v", err)
	}
	if blockedGot.Selection.Reason != summarizer.CutBlocked {
		t.Fatalf("Reason = %q, want %q", blockedGot.Selection.Reason, summarizer.CutBlocked)
	}
	if blockedGot.Warning == nil || blockedGot.Warning.Code != ContextWarningCodeWindowBlocked {
		t.Fatalf("unexpected blocked warning: %+v", blockedGot.Warning)
	}
}

func TestContextMeasurementDynamicTailTarget(t *testing.T) {
	policy := summarizer.DefaultBudgetPolicy()
	counter := summarizer.NewLocalCounter("test-model", policy)

	req64 := providers.StreamRequest{
		Model:   ai.Model{ID: "test-model", ContextWindow: 64_000, MaxTokens: 4096},
		Options: providers.StreamOptions{MaxTokens: 4096},
		Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hi"}}}}},
	}
	got64, err := MeasureHydratedRequest(MeasureHydratedInput{
		Request: req64, Model: req64.Model, ConfiguredLimit: 64_000, Counter: counter, Policy: policy,
	})
	if err != nil {
		t.Fatalf("MeasureHydratedRequest 64k: %v", err)
	}
	if got64.Window.TailTargetTokens != 20_000 || got64.Selection.TargetTokens != 20_000 {
		t.Fatalf("64k window target = window:%d sel:%d, want 20000", got64.Window.TailTargetTokens, got64.Selection.TargetTokens)
	}

	req400 := providers.StreamRequest{
		Model:   ai.Model{ID: "test-model", ContextWindow: 400_000, MaxTokens: 4096},
		Options: providers.StreamOptions{MaxTokens: 4096},
		Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hi"}}}}},
	}
	got400, err := MeasureHydratedRequest(MeasureHydratedInput{
		Request: req400, Model: req400.Model, ConfiguredLimit: 400_000, Counter: counter, Policy: policy,
	})
	if err != nil {
		t.Fatalf("MeasureHydratedRequest 400k: %v", err)
	}
	if got400.Window.TailTargetTokens != 40_000 || got400.Selection.TargetTokens != 40_000 {
		t.Fatalf("400k window target = window:%d sel:%d, want 40000", got400.Window.TailTargetTokens, got400.Selection.TargetTokens)
	}
}
