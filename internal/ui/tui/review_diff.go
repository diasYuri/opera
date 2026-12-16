package tui

import (
	"strings"

	"github.com/aymanbagabas/go-udiff"
	"github.com/diasYuri/opera/internal/modules/execution"
)

// Only the built-in write preview contains both complete versions. Keep the
// original preview for edits, large files and unfamiliar formats.
func contextualDiff(view *execution.Approval) string {
	original := view.Diff
	if view.Tool != "write_file" || len(original) > 128*1024 || strings.Count(original, "\n") > 4000 {
		return original
	}
	body, ok := strings.CutPrefix(original, "--- "+view.Path+"\n+++ "+view.Path+"\n")
	if !ok {
		return original
	}
	var before, after []string
	for line := range strings.SplitSeq(body, "\n") {
		switch {
		case strings.HasPrefix(line, "-") && len(after) == 0:
			before = append(before, line[1:])
		case strings.HasPrefix(line, "+"):
			after = append(after, line[1:])
		default:
			return original
		}
	}
	if len(before) == 0 || len(after) == 0 {
		return original
	}
	old, next := strings.Join(before, "\n"), strings.Join(after, "\n")
	diff, err := udiff.ToUnified(view.Path, view.Path, old, udiff.Lines(old, next), 3)
	if err != nil || diff == "" {
		return original
	}
	return diff
}
