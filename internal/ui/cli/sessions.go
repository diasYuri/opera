package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/diasYuri/opera/internal/core"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func (a App) sessions(opts options, cfg config.Resolved, jsonl bool) (code int) {
	ctx := context.Background()
	var runtime *core.Runtime
	var err error
	if len(opts.args) > 1 && opts.args[1] == "branch" {
		harnessOpts := a.providerRuntimeOptions(cfg)
		harnessOpts.Profile = core.ProfileHeadless
		harnessOpts.Management = true
		harnessOpts.Offline = true
		runtime, err = core.Open(ctx, cfg, harnessOpts)
	} else {
		runtime, err = openInspection(ctx, cfg)
	}
	if err != nil {
		return a.fail(1, err, jsonl)
	}
	closed := false
	defer func() {
		if !closed {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = runtime.Close(cleanup)
		}
	}()
	closeRuntime := func() error {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		closed = true
		if closeErr := runtime.Close(cleanup); closeErr != nil {
			return fmt.Errorf("cleanup failed: %w", closeErr)
		}
		return nil
	}
	args := opts.args[1:]
	if len(args) == 0 {
		args = []string{"list"}
	}
	var value any
	switch args[0] {
	case "list":
		offset, limit := 0, 20
		if len(args) > 3 {
			return a.fail(2, errors.New("usage: opera sessions list [offset] [limit]"), jsonl)
		}
		if len(args) > 1 {
			offset, err = strconv.Atoi(args[1])
			if err != nil {
				return a.fail(2, err, jsonl)
			}
		}
		if len(args) > 2 {
			limit, err = strconv.Atoi(args[2])
			if err != nil {
				return a.fail(2, err, jsonl)
			}
		}
		value, err = runtime.Service.Sessions(ctx, offset, limit)
	case "events", "operations", "decisions", "output", "supervision", "plan", "delegation-events":
		if len(args) != 2 {
			return a.fail(2, errors.New("record inspection requires a run ID"), jsonl)
		}
		filter := execution.InspectFilter{Type: opts.eventType, Tool: opts.tool, ID: opts.operationID, Limit: 100}
		if opts.limit != "" {
			filter.Limit, err = strconv.Atoi(opts.limit)
			if err != nil {
				return a.fail(2, err, jsonl)
			}
		}
		if opts.after != "" {
			filter.After, err = strconv.ParseUint(opts.after, 10, 64)
			if err != nil {
				return a.fail(2, err, jsonl)
			}
		}
		value, err = runtime.Service.InspectRecords(ctx, args[1], args[0], filter)
	case "inspect", "export":
		if len(args) != 2 {
			return a.fail(2, errors.New("usage: opera sessions inspect|export <run-id>"), jsonl)
		}
		value, err = runtime.Service.Export(ctx, args[1])
	case "branch":
		if len(args) < 2 || len(args) > 3 {
			return a.fail(2, errors.New("usage: opera sessions branch <run-id> [checkpoint-version]"), jsonl)
		}
		var version uint64
		if len(args) == 3 {
			version, err = strconv.ParseUint(args[2], 10, 64)
			if err != nil {
				return a.fail(2, err, jsonl)
			}
		}
		id, e := runtime.Service.Fork(ctx, args[1], version)
		value = map[string]string{"run_id": id}
		err = e
	default:
		return a.fail(2, errors.New("usage: opera sessions list|events|operations|decisions|output|supervision|delegation-events|inspect|export|branch"), jsonl)
	}
	closeErr := closeRuntime()
	if joined := errors.Join(err, closeErr); joined != nil {
		return a.fail(1, joined, jsonl)
	}
	if jsonl {
		return a.emit("sessions."+args[0], value)
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return a.fail(1, err, false)
	}
	return a.writeText(string(raw) + "\n")
}
func (a App) compact(opts options, cfg config.Resolved, jsonl bool) (code int) {
	if len(opts.args) != 2 {
		return a.fail(2, errors.New("usage: opera compact <run-id>"), jsonl)
	}
	ctx := context.Background()
	harnessOpts := a.providerRuntimeOptions(cfg)
	harnessOpts.Profile = core.ProfileHeadless
	harnessOpts.ResumeID = opts.args[1]
	runtime, err := core.Open(ctx, cfg, harnessOpts)
	if err != nil {
		return a.fail(1, err, jsonl)
	}
	closed := false
	defer func() {
		if !closed {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = runtime.Close(cleanup)
		}
	}()
	res, compactErr := runtime.Service.CompactWithResult(ctx, opts.args[1])
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	closeErr := runtime.Close(cleanup)
	cancel()
	closed = true
	if closeErr != nil {
		closeErr = fmt.Errorf("cleanup failed: %w", closeErr)
	}
	if joined := errors.Join(compactErr, closeErr); joined != nil {
		return a.fail(1, joined, jsonl)
	}
	if jsonl {
		return a.emit("session.compacted", res)
	}
	return a.writeText(res.Message + "\n")
}
