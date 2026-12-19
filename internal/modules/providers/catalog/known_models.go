package providercatalog

import (
	"regexp"
	"strings"

	"github.com/diasYuri/y/pkg/ai"
)

type modelWindowSpec struct {
	contextWindow int64
	maxTokens     int64
}

var (
	trailingDatePattern = regexp.MustCompile(`(?:[-@]20\d{2}[-]?\d{2}[-]?\d{2}|-latest)$`)
)

// LookupKnownModel returns curated context-window and output-limit metadata for
// common models across built-in and OpenAI-compatible/OpenRouter providers when
// the provider's own catalog or live discovery does not supply limits.
func LookupKnownModel(provider, id string) ai.Model {
	rawID := strings.TrimSpace(id)
	if rawID == "" {
		return ai.Model{}
	}
	spec, ok := lookupModelSpec(strings.ToLower(strings.TrimSpace(provider)), rawID)
	if !ok || spec.contextWindow <= 0 {
		return ai.Model{}
	}
	return ai.Model{
		ID:            rawID,
		Provider:      ai.ProviderID(provider),
		ContextWindow: spec.contextWindow,
		MaxTokens:     spec.maxTokens,
	}
}

// EnrichKnownModels updates a provider's static curated model slice with
// up-to-date context-window and output-token specs from LookupKnownModel.
func EnrichKnownModels(provider string, models []ai.Model) []ai.Model {
	out := make([]ai.Model, len(models))
	copy(out, models)
	for i := range out {
		if spec := LookupKnownModel(provider, out[i].ID); spec.ContextWindow > 0 {
			out[i].ContextWindow = spec.ContextWindow
			if spec.MaxTokens > 0 {
				out[i].MaxTokens = spec.MaxTokens
			}
		}
	}
	return out
}

func lookupModelSpec(provider, rawID string) (modelWindowSpec, bool) {
	norm, route, _ := strings.Cut(strings.ToLower(strings.TrimSpace(rawID)), ":")
	if spec, ok := lookupRecentModelSpec(provider, strings.TrimPrefix(norm, "models/")); ok {
		switch route {
		case "", "nitro", "floor":
			return spec, spec.contextWindow > 0
		default:
			return modelWindowSpec{}, false
		}
	}
	// Provider-specific overrides where the hosted runtime enforces a different
	// window than the upstream model family (e.g. Groq or ChatGPT subscription).
	switch provider {
	case "groq":
		if spec, ok := matchGroqModel(norm); ok {
			return spec, true
		}
	case "openai-subscription":
		if spec, ok := matchOpenAISubscriptionModel(norm); ok {
			return spec, true
		}
	}

	// Split optional vendor prefix (e.g. "anthropic/claude-sonnet-4.5" on OpenRouter).
	vendor := ""
	base := norm
	if slash := strings.IndexByte(norm, '/'); slash > 0 && slash < len(norm)-1 {
		vendor = norm[:slash]
		base = norm[slash+1:]
	}

	// Try matching with and without trailing date/latest suffixes.
	candidates := []string{base}
	if trimmed := trailingDatePattern.ReplaceAllString(base, ""); trimmed != base && trimmed != "" {
		candidates = append(candidates, trimmed)
	}

	for _, candidate := range candidates {
		if spec, ok := matchKnownFamily(provider, vendor, candidate); ok {
			return spec, true
		}
	}
	return modelWindowSpec{}, false
}

func matchGroqModel(norm string) (modelWindowSpec, bool) {
	base := norm
	if slash := strings.IndexByte(norm, '/'); slash > 0 && slash < len(norm)-1 {
		base = norm[slash+1:]
	}
	switch {
	case strings.HasPrefix(base, "llama-4-scout"), strings.HasPrefix(base, "llama-4-maverick"):
		return modelWindowSpec{contextWindow: 131_072, maxTokens: 8_192}, true
	case strings.HasPrefix(base, "llama-3.3-"), strings.HasPrefix(base, "llama-3.1-"):
		return modelWindowSpec{contextWindow: 131_072, maxTokens: 32_768}, true
	case strings.HasPrefix(base, "qwen3-"), strings.HasPrefix(base, "qwen-qwq"):
		return modelWindowSpec{contextWindow: 131_072, maxTokens: 40_960}, true
	case strings.HasPrefix(base, "gpt-oss-"):
		return modelWindowSpec{contextWindow: 131_072, maxTokens: 65_536}, true
	case strings.HasPrefix(base, "kimi-k2"):
		return modelWindowSpec{contextWindow: 131_072, maxTokens: 16_384}, true
	case strings.HasPrefix(base, "deepseek-r1-distill"):
		return modelWindowSpec{contextWindow: 131_072, maxTokens: 16_384}, true
	case strings.HasPrefix(base, "mixtral-8x7b"):
		return modelWindowSpec{contextWindow: 32_768, maxTokens: 32_768}, true
	case strings.HasPrefix(base, "gemma2-"):
		return modelWindowSpec{contextWindow: 8_192, maxTokens: 8_192}, true
	}
	return modelWindowSpec{}, false
}

func matchOpenAISubscriptionModel(norm string) (modelWindowSpec, bool) {
	base := trailingDatePattern.ReplaceAllString(norm, "")
	if strings.HasPrefix(base, "gpt-5") {
		// ChatGPT/Codex subscription backend enforces a 272k input context window
		// on GPT-5 / Codex models (400k total with 128k output).
		return modelWindowSpec{contextWindow: 272_000, maxTokens: 128_000}, true
	}
	return modelWindowSpec{}, false
}

func matchKnownFamily(provider, vendor, model string) (modelWindowSpec, bool) {
	// Normalize version dots for Anthropic aliases like "claude-sonnet-4.5" -> "claude-sonnet-4-5".
	claudeNorm := strings.ReplaceAll(model, ".", "-")

	// Anthropic Claude models
	if strings.HasPrefix(claudeNorm, "claude-") {
		switch {
		case strings.HasPrefix(claudeNorm, "claude-opus-4-6"),
			strings.HasPrefix(claudeNorm, "claude-sonnet-4-6"),
			strings.HasPrefix(claudeNorm, "claude-opus-4-5"),
			strings.HasPrefix(claudeNorm, "claude-sonnet-4-5"),
			strings.HasPrefix(claudeNorm, "claude-haiku-4-5"),
			strings.HasPrefix(claudeNorm, "claude-sonnet-4"),
			strings.HasPrefix(claudeNorm, "claude-3-7-sonnet"):
			return modelWindowSpec{contextWindow: 200_000, maxTokens: 64_000}, true
		case strings.HasPrefix(claudeNorm, "claude-opus-4"):
			return modelWindowSpec{contextWindow: 200_000, maxTokens: 32_000}, true
		case strings.HasPrefix(claudeNorm, "claude-haiku-4"),
			strings.HasPrefix(claudeNorm, "claude-3-5-sonnet"),
			strings.HasPrefix(claudeNorm, "claude-3-5-haiku"):
			return modelWindowSpec{contextWindow: 200_000, maxTokens: 8_192}, true
		case strings.HasPrefix(claudeNorm, "claude-3-"):
			return modelWindowSpec{contextWindow: 200_000, maxTokens: 4_096}, true
		}
	}

	// OpenAI models
	if provider == "openai" || provider == "openai-subscription" || vendor == "openai" || vendor == "" {
		switch {
		case strings.HasPrefix(model, "gpt-5"):
			return modelWindowSpec{contextWindow: 400_000, maxTokens: 128_000}, true
		case strings.HasPrefix(model, "gpt-4.1"):
			return modelWindowSpec{contextWindow: 1_047_576, maxTokens: 32_768}, true
		case strings.HasPrefix(model, "gpt-4o"), model == "chatgpt-4o-latest":
			return modelWindowSpec{contextWindow: 128_000, maxTokens: 16_384}, true
		case strings.HasPrefix(model, "gpt-4-turbo"):
			return modelWindowSpec{contextWindow: 128_000, maxTokens: 4_096}, true
		case strings.HasPrefix(model, "o4-mini"),
			strings.HasPrefix(model, "o3"),
			model == "o1" || strings.HasPrefix(model, "o1-pro"):
			return modelWindowSpec{contextWindow: 200_000, maxTokens: 100_000}, true
		case strings.HasPrefix(model, "o1-mini"):
			return modelWindowSpec{contextWindow: 128_000, maxTokens: 65_536}, true
		case strings.HasPrefix(model, "gpt-oss-"):
			return modelWindowSpec{contextWindow: 131_072, maxTokens: 65_536}, true
		}
	}

	// Google Gemini models
	if strings.HasPrefix(model, "gemini-") {
		switch {
		case strings.HasPrefix(model, "gemini-3"),
			strings.HasPrefix(model, "gemini-2.5"):
			return modelWindowSpec{contextWindow: 1_048_576, maxTokens: 65_536}, true
		case strings.HasPrefix(model, "gemini-2.0"),
			strings.HasPrefix(model, "gemini-1.5-flash"):
			return modelWindowSpec{contextWindow: 1_048_576, maxTokens: 8_192}, true
		case strings.HasPrefix(model, "gemini-1.5-pro"):
			return modelWindowSpec{contextWindow: 2_097_152, maxTokens: 8_192}, true
		}
	}

	// DeepSeek models
	if strings.HasPrefix(model, "deepseek-") {
		switch {
		case strings.HasPrefix(model, "deepseek-reasoner"), strings.HasPrefix(model, "deepseek-r1"):
			return modelWindowSpec{contextWindow: 128_000, maxTokens: 64_000}, true
		case strings.HasPrefix(model, "deepseek-chat"), strings.HasPrefix(model, "deepseek-v3"):
			return modelWindowSpec{contextWindow: 128_000, maxTokens: 8_192}, true
		}
	}

	// xAI Grok models
	if strings.HasPrefix(model, "grok-") {
		switch {
		case strings.HasPrefix(model, "grok-4-fast"):
			return modelWindowSpec{contextWindow: 2_000_000, maxTokens: 65_536}, true
		case strings.HasPrefix(model, "grok-4"), strings.HasPrefix(model, "grok-code-fast"):
			return modelWindowSpec{contextWindow: 256_000, maxTokens: 65_536}, true
		case strings.HasPrefix(model, "grok-3"):
			return modelWindowSpec{contextWindow: 131_072, maxTokens: 32_768}, true
		}
	}

	// Qwen models
	if strings.HasPrefix(model, "qwen") {
		switch {
		case strings.HasPrefix(model, "qwen3-coder"):
			return modelWindowSpec{contextWindow: 262_144, maxTokens: 65_536}, true
		case model == "qwen3", strings.HasPrefix(model, "qwen3-"), strings.HasPrefix(model, "qwen2.5"), strings.HasPrefix(model, "qwen-"):
			return modelWindowSpec{contextWindow: 131_072, maxTokens: 32_768}, true
		}
	}

	// Meta Llama models
	if strings.HasPrefix(model, "llama-") {
		switch {
		case strings.HasPrefix(model, "llama-4-scout"):
			return modelWindowSpec{contextWindow: 1_048_576, maxTokens: 16_384}, true
		case strings.HasPrefix(model, "llama-4-maverick"):
			return modelWindowSpec{contextWindow: 1_048_576, maxTokens: 16_384}, true
		case strings.HasPrefix(model, "llama-3.3"), strings.HasPrefix(model, "llama-3.2"), strings.HasPrefix(model, "llama-3.1"):
			return modelWindowSpec{contextWindow: 131_072, maxTokens: 16_384}, true
		}
	}

	// Mistral models
	switch {
	case strings.HasPrefix(model, "codestral"), strings.HasPrefix(model, "devstral"):
		return modelWindowSpec{contextWindow: 256_000, maxTokens: 32_768}, true
	case strings.HasPrefix(model, "mistral-large"), strings.HasPrefix(model, "mistral-medium"), strings.HasPrefix(model, "mistral-small"):
		return modelWindowSpec{contextWindow: 128_000, maxTokens: 32_768}, true
	}

	// Moonshot Kimi / Zhipu GLM
	switch {
	case strings.HasPrefix(model, "kimi-k2.5"):
		return modelWindowSpec{contextWindow: 262_144, maxTokens: 32_768}, true
	case strings.HasPrefix(model, "kimi-k2"):
		return modelWindowSpec{contextWindow: 131_072, maxTokens: 16_384}, true
	case strings.HasPrefix(model, "glm-4.7"), strings.HasPrefix(model, "glm-4.6"), strings.HasPrefix(model, "glm-4.5"):
		return modelWindowSpec{contextWindow: 200_000, maxTokens: 16_384}, true
	case strings.HasPrefix(model, "glm-4"):
		return modelWindowSpec{contextWindow: 128_000, maxTokens: 16_384}, true
	}

	return modelWindowSpec{}, false
}
