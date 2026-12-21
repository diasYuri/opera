package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/diasYuri/opera/internal/core"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/ui/cli/output"
	ui "github.com/diasYuri/opera/internal/ui/tui"
)

func (a App) providerRuntimeOptions(cfg config.Resolved) core.Options {
	return core.Options{ProviderCatalog: a.ProviderCatalog, Credential: a.credentialLookup(cfg)}
}

func openInspection(ctx context.Context, cfg config.Resolved) (*core.Runtime, error) {
	return core.Open(ctx, cfg, core.Options{Profile: core.ProfileInspection})
}

func (a App) execution(command string, opts options, cfg config.Resolved, jsonl bool) (code int) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := execution.Request{Management: opts.management}
	if (opts.approve != "" || opts.deny != "") && command != "resume" && command != "retry" {
		return a.fail(2, errors.New("approval flags require resume"), jsonl)
	}
	switch command {
	case "run", "worker":
		if len(opts.args) != 2 || strings.TrimSpace(opts.args[1]) == "" {
			return a.fail(2, errors.New("usage: opera run <prompt>"), jsonl)
		}
		request.Prompt = opts.args[1]
		request.Worker = command == "worker"
		request.ContinueFrom = opts.continueFrom
	case "resume", "retry":
		if len(opts.args) < 2 || len(opts.args) > 3 {
			return a.fail(2, errors.New("usage: opera resume <run-id> [--approve <approval-id>|--deny <approval-id>]"), jsonl)
		}
		request.ID = opts.args[1]
		if len(opts.args) == 3 {
			request.Prompt = opts.args[2]
		}
		request.Approve = opts.approve
		request.Deny = opts.deny
	case "chat", "onboarding":
		if len(opts.args) != 1 {
			return a.fail(2, errors.New("usage: opera chat"), jsonl)
		}
		if !a.IsTTY {
			return a.fail(2, errors.New("chat requires a TTY; use opera run <prompt> --format jsonl"), jsonl)
		}
	case "reconcile":
		if len(opts.args) != 4 {
			return a.fail(2, errors.New("usage: opera reconcile <run-id> <operation-key> <observed-result>"), jsonl)
		}
		request.ID = opts.args[1]
	}
	if command == "onboarding" || command != "chat" && !opts.management && request.ID == "" && (cfg.String("provider") == "" || cfg.String("model") == "") {
		if !a.IsTTY || jsonl {
			return a.fail(2, errors.New("choose provider and model explicitly via flags, environment or configuration; no forms are opened without a TTY"), jsonl)
		}
		var err error
		cfg, err = a.onboard(ctx, cfg)
		if err != nil {
			return a.fail(1, err, jsonl)
		}
		if command == "onboarding" {
			return a.writeText("Workspace selection saved.\n")
		}
	}
	format, err := readResponseFormat(opts.responseFormat, opts.responseSchema)
	if err != nil {
		return a.fail(2, err, jsonl)
	}
	harnessOpts := a.providerRuntimeOptions(cfg)
	harnessOpts.ResponseFormat = format
	harnessOpts.Management = opts.management
	harnessOpts.Offline = opts.offline
	harnessOpts.Secret = a.extensionSecret(cfg)
	harnessOpts.Thinking = cfg.String("thinking")
	harnessOpts.ContextPaths = opts.attachments
	harnessOpts.ResumeID = request.ID
	if command == "chat" && !jsonl {
		return a.interactiveChat(ctx, cfg, harnessOpts, request)
	}
	harnessOpts.Profile = core.ProfileHeadless
	runtime, err := core.Open(ctx, cfg, harnessOpts)
	if err != nil {
		return a.fail(1, err, jsonl)
	}
	cleanupRuntime := runtime.Close
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if err := cleanupRuntime(cleanup); err != nil {
			if code == 0 {
				code = ExitFailure
			}
			a.fail(ExitFailure, fmt.Errorf("cleanup failed: %w", err), jsonl)
		}
	}()
	if command == "reconcile" {
		metadata, err := runtime.Service.Metadata(ctx, request.ID)
		if err != nil || metadata.Workspace != cfg.Paths.Workspace {
			return a.fail(2, errors.New("run does not belong to this workspace"), jsonl)
		}
		operations, err := runtime.Service.Store.Operations(ctx, request.ID)
		if err != nil {
			return a.fail(1, err, jsonl)
		}
		found := false
		for _, operation := range operations {
			if operation.IdempotencyKey == opts.args[2] {
				found = true
			}
		}
		if !found {
			return a.fail(2, errors.New("operation does not belong to this run"), jsonl)
		}
		if err := execution.RecordObservedOperation(ctx, runtime.Service.Store, opts.args[2], opts.args[3]); err != nil {
			return a.fail(1, err, jsonl)
		}
		if jsonl {
			return a.emit("operation.reconciled", map[string]string{"run_id": request.ID, "operation_key": opts.args[2]})
		}
		return a.writeText("Observed operation result recorded. Resume explicitly; no effect was repeated.\n")
	}
	if (command == "chat" || command == "resume" && a.IsTTY) && !jsonl && !cfg.Bool("ui.accessible") {
		session := newChatSession(a, cfg, harnessOpts, runtime)
		cleanupRuntime = session.Close
		code, err := ui.Chat(ctx, session, a.In, a.Out, request, ui.ChatOptions{Version: a.Version, NoMotion: cfg.Bool("ui.no_motion")})
		if err != nil {
			return a.fail(1, err, false)
		}
		return code
	}
	if command == "chat" && jsonl {
		return a.fail(2, errors.New("JSONL chat input is unsupported; use opera run <prompt> --format=jsonl"), true)
	}
	if command == "chat" {
		return a.accessibleChat(ctx, cfg.String("ui.activity"), runtime)
	}
	signalCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	var outMu sync.Mutex
	var obsWriteErr error
	var obsSeq int
	writeWarning := func(w execution.ContextWarning) {
		outMu.Lock()
		defer outMu.Unlock()
		var writeErr error
		if jsonl {
			obsSeq++
			writeErr = output.WriteWarningSeq(a.Out, obsSeq, warningData(w))
		} else {
			_, writeErr = fmt.Fprintln(a.Err, output.FormatWarning(warningData(w)))
		}
		if writeErr != nil && obsWriteErr == nil {
			obsWriteErr = writeErr
		}
	}
	writeUsage := func(u execution.ContextUsage) {
		if !jsonl {
			return
		}
		outMu.Lock()
		defer outMu.Unlock()
		obsSeq++
		if writeErr := output.WriteUsageSeq(a.Out, obsSeq, usageData(u)); writeErr != nil && obsWriteErr == nil {
			obsWriteErr = writeErr
		}
	}
	// Never close warnings/usages: Backstage jobs may outlive the run.
	warnings := make(chan execution.ContextWarning, 64)
	usages := make(chan execution.ContextUsage, 64)
	stopObs := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			select {
			case w := <-warnings:
				writeWarning(w)
			case u := <-usages:
				writeUsage(u)
			case <-stopObs:
				for {
					select {
					case w := <-warnings:
						writeWarning(w)
					case u := <-usages:
						writeUsage(u)
					default:
						return
					}
				}
			}
		}
	}()
	execCtx := execution.WithContextWarnings(signalCtx, warnings)
	execCtx = execution.WithContextUsage(execCtx, func(u execution.ContextUsage) {
		select {
		case usages <- u:
		default:
		}
	})
	lastAgent := ""
	result, err := runtime.Service.Execute(execCtx, request, func(event execution.Event) error {
		outMu.Lock()
		defer outMu.Unlock()
		if jsonl {
			return json.NewEncoder(a.Out).Encode(event)
		}
		if event.Text != "" {
			agent := ""
			if event.ParentRunID != "" {
				agent = event.RunID
			}
			if agent != lastAgent {
				label := "Opera"
				if agent != "" {
					label = "Agent " + agent
				}
				if _, err := fmt.Fprintln(a.Out, "\n"+label); err != nil {
					return err
				}
				lastAgent = agent
			}
			_, err := fmt.Fprint(a.Out, event.Text)
			return err
		}
		return nil
	})
	close(stopObs)
	<-drainDone
	if jsonl {
		if writeErr := json.NewEncoder(a.Out).Encode(struct {
			SchemaVersion int              `json:"schema_version"`
			Type          string           `json:"type"`
			Data          execution.Result `json:"data"`
		}{1, "execution.result", result}); writeErr != nil {
			return 1
		}
	} else {
		if _, writeErr := fmt.Fprintf(a.Out, "\n%s · run %s · checkpoint %d\n", result.State, result.ID, result.Checkpoint); writeErr != nil {
			return 1
		}
		if text := completionSummary(result); text != "" {
			if err := a.writeText(text); err != 0 {
				return err
			}
		}
		if result.Approval != nil {
			if _, writeErr := fmt.Fprintf(a.Out, "Agent: %s · task %s\nTool: %s\nArguments: %s\n%s\nResume: opera resume %s --approve %s\nDeny: opera resume %s --deny %s\n", result.Approval.Agent, result.Approval.TaskID, result.Approval.Tool, result.Approval.Arguments, result.Approval.Diff, result.ID, result.Approval.ID, result.ID, result.Approval.ID); writeErr != nil {
				return 1
			}
		}
	}
	if err != nil {
		return a.fail(result.ExitCode, err, jsonl)
	}
	if obsWriteErr != nil {
		return 1
	}
	return result.ExitCode
}

func completionSummary(result execution.Result) string {
	if result.Completion == nil || len(result.Completion.Criteria) == 0 {
		return ""
	}
	text := fmt.Sprintf("Verified criteria: %d/%d\n", result.Completion.VerifiedCount(), len(result.Completion.Criteria))
	if len(result.Completion.Findings) > 0 {
		verified, hypotheses, limitations := result.Completion.FindingCounts()
		text += fmt.Sprintf("Audit findings: %d verified · %d hypotheses · %d documented limitations\n", verified, hypotheses, limitations)
	}
	if result.State == "recoverable" {
		text += fmt.Sprintf("Work incomplete · Resume: opera resume %s\n", result.ID)
	}
	return text
}

func warningData(w execution.ContextWarning) output.WarningData {
	return output.WarningData{
		Message:        w.Message,
		Key:            w.Key,
		ID:             w.ID,
		Code:           w.Code,
		TargetTokens:   w.TargetTokens,
		RetainedTokens: w.RetainedTokens,
		InputLimit:     w.InputLimit,
		Reason:         w.Reason,
		Action:         w.Action,
		Estimated:      w.Estimated,
	}
}

func usageData(u execution.ContextUsage) output.UsageData {
	return output.UsageData{
		InputTokens:    u.InputTokens,
		ContextTokens:  u.ContextTokens,
		Estimated:      u.Estimated,
		CounterVersion: u.CounterVersion,
	}
}
