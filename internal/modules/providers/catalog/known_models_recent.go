package providercatalog

import "strings"

var recentHostedModels = map[string]map[string]modelWindowSpec{
	"openai-subscription": {
		"gpt-6.3-astra": {contextWindow: 272_000},
		"gpt-6.2-astra": {contextWindow: 272_000},
		"gpt-6.2-sol":   {contextWindow: 500_000},
		"gpt-6.1-sol":   {contextWindow: 500_000},
	},
	"groq": {
		"meta-models/muse-spark-open": {contextWindow: 131_072, maxTokens: 131_072},
	},
	"openrouter": {
		"deepseek/deepseek-v4.1-flash-1017": {contextWindow: 1_048_576, maxTokens: 943_718},
		"deepseek/deepseek-v4.1-flash-1214": {contextWindow: 1_048_576, maxTokens: 943_718},
		"google/gemini-4-argon":             {contextWindow: 1_048_576, maxTokens: 943_718},
		"google/gemini-4-carbon":            {contextWindow: 1_048_576, maxTokens: 943_718},
		"google/gemini-4-hydrogen":          {contextWindow: 1_048_576, maxTokens: 943_718},
		"google/gemini-4-neon":              {contextWindow: 1_048_576, maxTokens: 943_718},
		"meta/muse-ember":                   {contextWindow: 1_048_576, maxTokens: 524_288},
		"meta/muse-ember-1.1":               {contextWindow: 1_048_576, maxTokens: 943_718},
		"meta/muse-glimmer-1.5":             {contextWindow: 1_048_576, maxTokens: 943_718},
		"meta/muse-spark-open":              {contextWindow: 1_048_576, maxTokens: 943_718},
		"minimax/minimax-m3.1-flash":        {contextWindow: 1_048_576, maxTokens: 524_288},
		"minimax/minimax-m4":                {contextWindow: 1_048_576, maxTokens: 524_288},
		"mistralai/mistral-large-4-0":       {contextWindow: 1_048_576, maxTokens: 262_144},
		"moonshotai/kimi-k3.1-pro":          {contextWindow: 1_048_576, maxTokens: 693_000},
		"openai/gpt-6.2-astra-pro":          {contextWindow: 1_050_000, maxTokens: 128_000},
		"openai/gpt-6.2-sol-pro":            {contextWindow: 1_050_000, maxTokens: 128_000},
		"qwen/qwen3.8-max-prime":            {contextWindow: 1_000_000, maxTokens: 131_072},
		"qwen/qwen4-35b-a3b":                {contextWindow: 1_048_576, maxTokens: 65_536},
		"qwen/qwen4-max":                    {contextWindow: 1_000_000, maxTokens: 131_072},
		"x-ai/grok-4.7":                     {contextWindow: 500_000, maxTokens: 450_000},
		"z-ai/glm-5.3-prime":                {contextWindow: 1_000_000, maxTokens: 131_072},
		"z-ai/glm-5.4":                      {contextWindow: 1_048_576, maxTokens: 943_718},
	},
}

type publishedModelSpec struct {
	vendor string
	window modelWindowSpec
}

var recentPublishedModels = map[string]publishedModelSpec{
	"claude-fable-5-2":             {"anthropic", modelWindowSpec{contextWindow: 1_000_000, maxTokens: 128_000}},
	"claude-haiku-5-5":             {"anthropic", modelWindowSpec{contextWindow: 1_000_000, maxTokens: 128_000}},
	"claude-opus-5-5":              {"anthropic", modelWindowSpec{contextWindow: 1_000_000, maxTokens: 128_000}},
	"claude-sonnet-5-5":            {"anthropic", modelWindowSpec{contextWindow: 1_000_000, maxTokens: 128_000}},
	"deepseek-flash":               {"deepseek", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 393_216}},
	"deepseek-v4-flash":            {"deepseek", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 393_216}},
	"deepseek-v4-flash-vision-exp": {"deepseek", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 393_216}},
	"deepseek-v4-pro":              {"deepseek", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 393_216}},
	"gemini-4-argon":               {"google", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 65_536}},
	"gemini-4-carbon":              {"google", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 65_536}},
	"gemini-4-hydrogen":            {"google", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 65_536}},
	"gemini-4-neon":                {"google", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 65_536}},
	"gemini-helium":                {"google", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 65_536}},
	"glm-5.4":                      {"z-ai", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 131_072}},
	"gpt-6-luna":                   {"openai", modelWindowSpec{contextWindow: 1_050_000, maxTokens: 128_000}},
	"gpt-6-sol":                    {"openai", modelWindowSpec{contextWindow: 1_050_000, maxTokens: 128_000}},
	"gpt-6.1-sol":                  {"openai", modelWindowSpec{contextWindow: 1_050_000, maxTokens: 128_000}},
	"gpt-6.1-terra":                {"openai", modelWindowSpec{contextWindow: 1_050_000, maxTokens: 128_000}},
	"gpt-6.2-astra":                {"openai", modelWindowSpec{contextWindow: 1_050_000, maxTokens: 128_000}},
	"gpt-6.2-sol":                  {"openai", modelWindowSpec{contextWindow: 1_050_000, maxTokens: 128_000}},
	"gpt-6.3-astra":                {"openai", modelWindowSpec{contextWindow: 1_050_000, maxTokens: 128_000}},
	"grok-4.7":                     {"x-ai", modelWindowSpec{contextWindow: 500_000}},
	"kimi-k3.1-pro":                {"moonshotai", modelWindowSpec{contextWindow: 1_048_576}},
	"mistral-5-flash":              {"mistralai", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 262_144}},
	"mistral-5-nano":               {"mistralai", modelWindowSpec{contextWindow: 1_048_576, maxTokens: 262_144}},
	"mistral-large":                {"mistralai", modelWindowSpec{contextWindow: 1_048_576}},
	"mistral-large-4-0":            {"mistralai", modelWindowSpec{contextWindow: 1_048_576}},
	"qwen4-max":                    {"qwen", modelWindowSpec{contextWindow: 1_000_000, maxTokens: 262_144}},
}

func lookupRecentModelSpec(provider, id string) (modelWindowSpec, bool) {
	if spec, ok := recentHostedModels[provider][id]; ok {
		return spec, true
	}
	id = trailingDatePattern.ReplaceAllString(id, "")
	if spec, ok := recentHostedModels[provider][id]; ok {
		return spec, true
	}
	vendor, model, qualified := strings.Cut(id, "/")
	if !qualified {
		model = id
	}
	switch {
	case strings.HasPrefix(model, "claude-"):
		model = strings.ReplaceAll(model, ".", "-")
	case model == "mistral-5-0-flash":
		model = "mistral-5-flash"
	case model == "mistral-5-0-nano":
		model = "mistral-5-nano"
	}
	spec, ok := recentPublishedModels[model]
	if !ok || qualified && vendor != spec.vendor {
		return modelWindowSpec{}, false
	}
	if provider == "openai-subscription" || provider == "groq" {
		return modelWindowSpec{}, true
	}
	return spec.window, true
}
