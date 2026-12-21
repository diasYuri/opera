package execution

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/agent"
)

type WorkCheckReplacement struct {
	Original     string `json:"original_operation_id"`
	Alternative  string `json:"alternative_operation_id"`
	Reason       string `json:"reason"`
	Property     string `json:"property"`
	Demonstrates string `json:"demonstrates,omitempty"`
	Outcome      string `json:"outcome"`
}

type workCheckAlternative struct {
	Original    string
	Alternative string
	Reason      string
}

type workCommand struct {
	Command  string   `json:"command"`
	Args     []string `json:"args"`
	CWD      string   `json:"cwd"`
	Shell    bool     `json:"shell"`
	TimedOut bool     `json:"timed_out"`
	ExitCode *int     `json:"exit_code"`
}

func readWorkCommand(op agent.OperationRecord) (workCommand, bool) {
	var cmd workCommand
	if op.ToolName != "bash" || op.Response == nil || json.Unmarshal(op.Response.Details, &cmd) != nil || cmd.ExitCode == nil || cmd.Shell || cmd.CWD == "" {
		return cmd, false
	}
	return cmd, true
}

func classifyWorkCheck(cmd workCommand) string {
	executable := filepath.Base(cmd.Command)
	if executable == "env" {
		args := cmd.Args
		for len(args) > 0 && (strings.HasPrefix(args[0], "GOOS=") || strings.HasPrefix(args[0], "GOARCH=")) {
			args = args[1:]
		}
		if len(args) >= 2 && len(args) != len(cmd.Args) && filepath.Base(args[0]) == "go" && args[1] == "build" {
			return "compilation"
		}
	}
	if testInvocation(executable, cmd.Args) {
		return "native_test_behavior"
	}
	if len(cmd.Args) > 0 && (executable == "go" && cmd.Args[0] == "build" || executable == "cargo" && (cmd.Args[0] == "build" || cmd.Args[0] == "check")) {
		return "compilation"
	}
	return "unknown"
}

func replacementObservation(id string, ops []agent.OperationRecord) (agent.OperationRecord, bool) {
	counts := operationCallCounts(ops)
	index := slices.IndexFunc(ops, func(op agent.OperationRecord) bool { return workRefMatches(op, counts, id) && op.ToolName == "bash" })
	if index < 0 || id == "" {
		return agent.OperationRecord{}, false
	}
	return ops[index], true
}

func observeWorkReplacement(input workCheckAlternative, work *WorkCompletion, ops []agent.OperationRecord) (WorkCheckReplacement, error) {
	result := WorkCheckReplacement{Original: input.Original, Alternative: input.Alternative, Reason: contextdata.RedactText(sanitizeBoardText(strings.TrimSpace(input.Reason))), Outcome: "insufficient"}
	a, aOK := replacementObservation(input.Original, ops)
	b, bOK := replacementObservation(input.Alternative, ops)
	if !aOK || !bOK || workOperationRef(a) == workOperationRef(b) || result.Reason == "" || len(result.Reason) > 512 || !a.CompletedAt.Before(b.StartedAt) {
		return result, errors.New("a replacement requires two observed checks in order and a reason the original did not verify the property")
	}
	original, ok := readWorkCommand(a)
	if !ok || *original.ExitCode == 0 && !original.TimedOut {
		return result, errors.New("the original check has no observed failed or unavailable outcome")
	}
	result.Property = classifyWorkCheck(original)
	alternative, ok := readWorkCommand(b)
	if !ok || b.State != agent.OperationCompleted || b.Error != nil || b.Response.IsError || alternative.TimedOut || *alternative.ExitCode != 0 {
		return result, nil
	}
	result.Demonstrates = classifyWorkCheck(alternative)
	if result.Property != "native_test_behavior" || result.Demonstrates != result.Property || original.Command != alternative.Command || original.CWD != alternative.CWD {
		return result, nil
	}
	aArgs, bArgs := original.Args, alternative.Args
	if filepath.Base(original.Command) == "go" {
		aArgs, bArgs = normalizeGoTestCheck(aArgs), normalizeGoTestCheck(bArgs)
	}
	if slices.Equal(aArgs, bArgs) {
		if work.evidence[input.Alternative] == "verify" {
			result.Outcome = "equivalent"
		} else {
			result.Outcome = "stale_or_unverified"
		}
	}
	return result, nil
}
