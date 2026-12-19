package output

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// WarningData carries legacy and structured context warning fields for JSONL
// and plain-text CLI/accessible rendering.
type WarningData struct {
	Message        string `json:"message"`
	Key            string `json:"key,omitempty"`
	ID             string `json:"id,omitempty"`
	Code           string `json:"code,omitempty"`
	TargetTokens   int64  `json:"target_tokens,omitempty"`
	RetainedTokens int64  `json:"retained_tokens,omitempty"`
	InputLimit     int64  `json:"input_limit,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Action         string `json:"action,omitempty"`
	Estimated      bool   `json:"estimated,omitempty"`
}

// UsageData carries context measurement telemetry for additive JSONL events.
type UsageData struct {
	InputTokens    int64  `json:"input_tokens"`
	ContextTokens  int64  `json:"context_tokens"`
	Estimated      bool   `json:"estimated"`
	CounterVersion string `json:"counter_version,omitempty"`
}

// WriteWarning emits a versioned additive JSONL context warning event with
// sequence 1. Use WriteWarningSeq to emit a monotonic per-command sequence.
func WriteWarning(writer io.Writer, warning WarningData) error {
	return WriteWarningSeq(writer, 1, warning)
}

// WriteWarningSeq emits a versioned additive JSONL context warning event with
// the given sequence number.
func WriteWarningSeq(writer io.Writer, sequence int, warning WarningData) error {
	return writeEvent(writer, sequence, "context.warning", warning)
}

// WriteUsage emits a versioned additive JSONL context usage event with
// sequence 1. Use WriteUsageSeq to emit a monotonic per-command sequence.
func WriteUsage(writer io.Writer, usage UsageData) error {
	return WriteUsageSeq(writer, 1, usage)
}

// WriteUsageSeq emits a versioned additive JSONL context usage event with the
// given sequence number.
func WriteUsageSeq(writer io.Writer, sequence int, usage UsageData) error {
	return writeEvent(writer, sequence, "context.usage", usage)
}

func writeEvent(writer io.Writer, sequence int, kind string, data any) error {
	if sequence < 1 {
		sequence = 1
	}
	return json.NewEncoder(writer).Encode(Event{SchemaVersion, sequence, kind, data})
}

func sanitizePlain(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' {
			return ' '
		}
		if r >= 32 && r != 127 {
			return r
		}
		return -1
	}, ansi.Strip(text))
}

// FormatWarning renders a legacy or structured context warning as concise
// single-line plain text understandable without color or motion.
func FormatWarning(w WarningData) string {
	msg := strings.TrimSpace(sanitizePlain(w.Message))
	code := strings.TrimSpace(sanitizePlain(w.Code))
	if msg == "" && code != "" {
		msg = code
	}
	parts := []string{"Warning: " + msg}
	if code != "" {
		parts = append(parts, "code="+code)
	}
	if w.TargetTokens > 0 {
		parts = append(parts, fmt.Sprintf("target=%d", w.TargetTokens))
	}
	if w.RetainedTokens > 0 || code == "tail_reduced" || code == "emergency_archive" || code == "window_blocked" {
		parts = append(parts, fmt.Sprintf("retained=%d", w.RetainedTokens))
	}
	if w.InputLimit > 0 {
		parts = append(parts, fmt.Sprintf("limit=%d", w.InputLimit))
	}
	if reason := strings.TrimSpace(sanitizePlain(w.Reason)); reason != "" {
		parts = append(parts, "reason="+reason)
	}
	if w.Estimated {
		parts = append(parts, "(estimated)")
	}
	if key, id := strings.TrimSpace(sanitizePlain(w.Key)), strings.TrimSpace(sanitizePlain(w.ID)); key != "" && id != "" {
		parts = append(parts, key+"="+id)
	}
	if action := strings.TrimSpace(sanitizePlain(w.Action)); action != "" {
		parts = append(parts, "action="+action)
	}
	return strings.Join(parts, " · ")
}
