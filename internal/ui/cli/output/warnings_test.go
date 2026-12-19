package output

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestWriteWarningAndUsageAdditiveJSONL(t *testing.T) {
	var buf bytes.Buffer
	wantWarning := WarningData{
		Message:        "Tail reduced to fit context window",
		Key:            "run_id",
		ID:             "run-1",
		Code:           "tail_reduced",
		TargetTokens:   20000,
		RetainedTokens: 12000,
		InputLimit:     16000,
		Reason:         "window_constrained",
		Action:         "switch to a larger model",
		Estimated:      true,
	}
	if err := WriteWarning(&buf, wantWarning); err != nil {
		t.Fatal(err)
	}
	wantUsage := UsageData{
		InputTokens:    12400,
		ContextTokens:  128000,
		Estimated:      true,
		CounterVersion: "y-estimate/v1",
	}
	if err := WriteUsage(&buf, wantUsage); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSONL lines, got %d: %s", len(lines), buf.String())
	}

	var wEvt struct {
		SchemaVersion int         `json:"schema_version"`
		Sequence      int         `json:"sequence"`
		Type          string      `json:"type"`
		Data          WarningData `json:"data"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &wEvt); err != nil {
		t.Fatal(err)
	}
	if wEvt.SchemaVersion != SchemaVersion || wEvt.Sequence != 1 || wEvt.Type != "context.warning" || wEvt.Data != wantWarning {
		t.Fatalf("unexpected warning event: %+v", wEvt)
	}

	var uEvt struct {
		SchemaVersion int       `json:"schema_version"`
		Sequence      int       `json:"sequence"`
		Type          string    `json:"type"`
		Data          UsageData `json:"data"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &uEvt); err != nil {
		t.Fatal(err)
	}
	if uEvt.SchemaVersion != SchemaVersion || uEvt.Sequence != 1 || uEvt.Type != "context.usage" || uEvt.Data != wantUsage {
		t.Fatalf("unexpected usage event: %+v", uEvt)
	}
}

func TestWriteWarningAndUsageSequence(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteWarningSeq(&buf, 0, WarningData{Message: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := WriteUsageSeq(&buf, 2, UsageData{InputTokens: 10, ContextTokens: 64000, Estimated: true}); err != nil {
		t.Fatal(err)
	}
	if err := WriteWarningSeq(&buf, 3, WarningData{Message: "third"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSONL lines, got %d: %s", len(lines), buf.String())
	}
	wantSeq := []int{1, 2, 3}
	wantType := []string{"context.warning", "context.usage", "context.warning"}
	for i, line := range lines {
		var evt struct {
			SchemaVersion int    `json:"schema_version"`
			Sequence      int    `json:"sequence"`
			Type          string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			t.Fatal(err)
		}
		if evt.SchemaVersion != SchemaVersion || evt.Sequence != wantSeq[i] || evt.Type != wantType[i] {
			t.Fatalf("line %d: got %+v, want seq=%d type=%s", i, evt, wantSeq[i], wantType[i])
		}
	}
}

func TestFormatWarning(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		got := FormatWarning(WarningData{Message: "automatic context compaction failed", Key: "run_id", ID: "4VDRK7R3KMU"})
		want := "Warning: automatic context compaction failed · run_id=4VDRK7R3KMU"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
	t.Run("message only", func(t *testing.T) {
		got := FormatWarning(WarningData{Message: "mirror write failed"})
		if got != "Warning: mirror write failed" {
			t.Fatalf("unexpected dangling separator: %q", got)
		}
	})
	t.Run("tail_reduced", func(t *testing.T) {
		got := FormatWarning(WarningData{
			Message:        "Tail reduced",
			Code:           "tail_reduced",
			TargetTokens:   20000,
			RetainedTokens: 12000,
			InputLimit:     16000,
			Reason:         "window_constrained",
			Action:         "raise limits.context_tokens",
			Estimated:      true,
		})
		for _, want := range []string{"Warning: Tail reduced", "code=tail_reduced", "target=20000", "retained=12000", "limit=16000", "reason=window_constrained", "(estimated)", "action=raise limits.context_tokens"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %q", want, got)
			}
		}
	})
	t.Run("window_blocked keeps zero retained and sanitizes ANSI", func(t *testing.T) {
		got := FormatWarning(WarningData{
			Message:        "\x1b[31mBlocked\r\nrequest\x1b[0m",
			Code:           "window_blocked",
			TargetTokens:   20000,
			RetainedTokens: 0,
			InputLimit:     4000,
			Reason:         "blocked",
			Action:         "shorten prompt",
			Estimated:      true,
		})
		if strings.ContainsAny(got, "\x1b\r\n") {
			t.Fatalf("unsanitized control chars in %q", got)
		}
		for _, want := range []string{"Warning: Blocked request", "code=window_blocked", "retained=0", "limit=4000", "(estimated)", "action=shorten prompt"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %q", want, got)
			}
		}
	})
}
