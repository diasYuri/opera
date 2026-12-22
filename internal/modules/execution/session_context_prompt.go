package execution

import "strings"

func applyRuntimeSessionContextGuidance(systemPrompt string, allowNote, allowRead bool) string {
	guidance := "# Current session context tools\n" + sessionContextBaseGuidance + " Only the tools listed in the current request are available. Ignore earlier guidance to use tools absent from that list."
	if allowNote {
		guidance += " " + sessionContextNoteGuidance
	}
	if allowRead {
		guidance += " " + sessionContextReadGuidance
	}
	trimmed := strings.TrimRight(systemPrompt, "\n")
	if trimmed == "" {
		return guidance
	}
	return trimmed + "\n\n" + guidance
}
