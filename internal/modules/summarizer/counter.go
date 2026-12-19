package summarizer

import (
	"unicode"
	"unicode/utf8"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
)

const (
	LocalCounterMethod  = "opera_local_heuristic"
	LocalCounterVersion = "v1"

	defaultTailTargetTokens int64 = 20_000
	defaultTailWindowNum    int64 = 1
	defaultTailWindowDen    int64 = 10
	defaultPreventiveNum    int64 = 3
	defaultPreventiveDen    int64 = 5
	defaultImageTokens      int64 = 1024
	defaultSafetyMarginPct  int64 = 15

	messageFramingTokens  int64 = 4
	toolCallFramingTokens int64 = 4
	toolDescFramingTokens int64 = 8
)

// CounterSpec identifies the token-counting method, version, target model, and
// whether measurements are exact or estimated. Switching models or versions
// invalidates cached measurements.
type CounterSpec struct {
	Method  string `json:"method"`  // e.g. "opera_local_heuristic"
	Version string `json:"version"` // e.g. "v1"
	ModelID string `json:"model_id"`
	Exact   bool   `json:"exact"` // false for local heuristic
}

// Compatible reports whether two counter specs represent the same method,
// version, model, and precision level.
func (s CounterSpec) Compatible(other CounterSpec) bool {
	return s.Method != "" &&
		s.Method == other.Method &&
		s.Version == other.Version &&
		s.ModelID == other.ModelID &&
		s.Exact == other.Exact
}

// Counter measures tokens for text, messages, and complete provider contexts.
type Counter interface {
	Spec() CounterSpec
	CountText(text string) int64
	CountMessage(msg ai.Message) int64
	CountContext(c ai.Context) int64
}

// BudgetPolicy defines the retention target, preventive trigger ratio, media
// token cost, and conservative estimation margin.
type BudgetPolicy struct {
	TailTargetTokens int64 // default: 20_000 (minimum protected tail floor)
	TailWindowNum    int64 // default: 1 (10% = 1/10 of operational context window)
	TailWindowDen    int64 // default: 10
	PreventiveNum    int64 // default: 3 (60% = 3/5)
	PreventiveDen    int64 // default: 5
	ImageTokens      int64 // default: 1024 (aligned with providers.EstimateTokens)
	SafetyMarginPct  int64 // conservative margin for non-ASCII/code/framing
}

// DefaultBudgetPolicy returns Opera's default Context Mode budget policy.
func DefaultBudgetPolicy() BudgetPolicy {
	return BudgetPolicy{
		TailTargetTokens: defaultTailTargetTokens,
		TailWindowNum:    defaultTailWindowNum,
		TailWindowDen:    defaultTailWindowDen,
		PreventiveNum:    defaultPreventiveNum,
		PreventiveDen:    defaultPreventiveDen,
		ImageTokens:      defaultImageTokens,
		SafetyMarginPct:  defaultSafetyMarginPct,
	}
}

func (p BudgetPolicy) normalized() BudgetPolicy {
	if p.TailTargetTokens <= 0 {
		p.TailTargetTokens = defaultTailTargetTokens
		if p.TailWindowNum == 0 && p.TailWindowDen == 0 {
			p.TailWindowNum = defaultTailWindowNum
			p.TailWindowDen = defaultTailWindowDen
		}
	}
	if p.TailWindowNum != 0 || p.TailWindowDen != 0 {
		if p.TailWindowNum <= 0 || p.TailWindowDen <= 0 || p.TailWindowNum > p.TailWindowDen {
			p.TailWindowNum = defaultTailWindowNum
			p.TailWindowDen = defaultTailWindowDen
		}
	}
	if p.PreventiveNum <= 0 || p.PreventiveDen <= 0 || p.PreventiveNum > p.PreventiveDen {
		p.PreventiveNum = defaultPreventiveNum
		p.PreventiveDen = defaultPreventiveDen
	}
	if p.ImageTokens <= 0 {
		p.ImageTokens = defaultImageTokens
	}
	if p.SafetyMarginPct < 0 {
		p.SafetyMarginPct = 0
	}
	return p
}

// EffectiveTailTarget returns the protected recent tail target for an
// operational context window: max(TailTargetTokens, contextTokens * num / den).
// When contextTokens <= 0 or no window ratio is configured (e.g. explicit small
// custom TailTargetTokens in tests), it returns the normalized TailTargetTokens.
func (p BudgetPolicy) EffectiveTailTarget(contextTokens int64) int64 {
	norm := p.normalized()
	target := norm.TailTargetTokens
	if contextTokens > 0 && norm.TailWindowNum > 0 && norm.TailWindowDen > 0 {
		if scaled := (contextTokens * norm.TailWindowNum) / norm.TailWindowDen; scaled > target {
			target = scaled
		}
	}
	return target
}

type localCounter struct {
	spec   CounterSpec
	policy BudgetPolicy
}

// NewLocalCounter returns Opera's default versioned local heuristic token
// counter. It declares Exact: false and applies a conservative safety margin
// calibrated for non-ASCII/Unicode text, code density, JSON framing, and
// resolved or unresolved image attachments.
func NewLocalCounter(modelID string, policy BudgetPolicy) Counter {
	norm := policy.normalized()
	return &localCounter{
		spec: CounterSpec{
			Method:  LocalCounterMethod,
			Version: LocalCounterVersion,
			ModelID: modelID,
			Exact:   false,
		},
		policy: norm,
	}
}

func (c *localCounter) Spec() CounterSpec {
	return c.spec
}

func (c *localCounter) CountText(text string) int64 {
	if text == "" {
		return 0
	}
	var units int64
	for _, r := range text {
		units += runeWeight(r)
	}
	raw := (units + 3) / 4
	if c.policy.SafetyMarginPct == 0 {
		return raw
	}
	return (raw*(100+c.policy.SafetyMarginPct) + 99) / 100
}

func runeWeight(r rune) int64 {
	if r < utf8.RuneSelf {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == ' ':
			return 1
		default:
			// Digits, punctuation, brackets, operators, and control/newlines
			// tokenize more densely in code and JSON than plain prose.
			return 2
		}
	}
	// CJK ideographs, Kana, Hangul, and 4-byte runes (e.g. emoji) often expand
	// to >= 1 token per rune in byte-level BPE tokenizers.
	if utf8.RuneLen(r) >= 4 || isDenseScript(r) {
		return 5
	}
	// Accented Latin, Cyrillic, Greek, Arabic, etc.
	return 3
}

func isDenseScript(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func (c *localCounter) countContentBlocks(blocks []ai.ContentBlock) int64 {
	var total int64
	for _, block := range blocks {
		switch block.Type {
		case ai.ContentThinking:
			// Private thinking is not sent as durable conversation text.
			continue
		case ai.ContentText:
			if contextdata.ImageReferencePath(block) != "" {
				// Count unresolved ImageReference with the full media cost so
				// pre-hydration tail selection never underestimates images.
				total += c.policy.ImageTokens
				continue
			}
			total += c.CountText(block.Text)
		case ai.ContentImage, ai.ContentAudio:
			total += c.policy.ImageTokens
		default:
			total += c.CountText(block.Text)
		}
	}
	return total
}

func (c *localCounter) CountMessage(msg ai.Message) int64 {
	var total int64
	total += c.countContentBlocks(msg.Content)

	for _, call := range msg.ToolCalls {
		total += toolCallFramingTokens
		total += c.CountText(call.ID)
		total += c.CountText(call.Name)
		total += c.CountText(string(call.Arguments))
	}

	if r := msg.ToolResult; r != nil {
		total += toolCallFramingTokens
		total += c.CountText(r.ToolCallID)
		total += c.CountText(r.ToolName)
		total += c.countContentBlocks(r.Content)
	}

	if len(msg.StructuredOutput) > 0 {
		total += c.CountText(string(msg.StructuredOutput))
	}

	if total > 0 || msg.Role != "" {
		total += messageFramingTokens
	}
	return total
}

func (c *localCounter) CountContext(ctx ai.Context) int64 {
	var total int64
	total += c.CountText(ctx.SystemPrompt)
	for _, tool := range ctx.Tools {
		total += toolDescFramingTokens
		total += c.CountText(tool.Name)
		total += c.CountText(tool.Description)
		total += c.CountText(string(tool.InputSchema))
	}
	for _, msg := range ctx.Messages {
		total += c.CountMessage(msg)
	}
	return total
}
