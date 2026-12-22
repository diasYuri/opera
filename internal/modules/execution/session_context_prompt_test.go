package execution

import (
	"strings"
	"testing"
)

func TestApplyRuntimeSessionContextGuidancePreservesPrompt(t *testing.T) {
	for _, input := range []PromptInput{
		{WorkspaceContext: "# Session context\nworkspace content\n# Another section\nkeep"},
		{SkillInstructions: "# Session context\nskill content"},
		{SessionContext: SessionContextPrompt{Enabled: true, AllowNoteTool: true, AllowReadTool: true}, Task: "fix typo"},
	} {
		original := BuildPrompt(input).SystemPrompt
		updated := applyRuntimeSessionContextGuidance(original, true, false)
		if !strings.HasPrefix(updated, original+"\n\n") {
			t.Fatalf("original prompt changed: %q", updated)
		}
		if !strings.Contains(updated[len(original):], "Ignore earlier guidance") {
			t.Fatal("missing current availability")
		}
	}
}
