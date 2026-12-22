package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/diasYuri/opera/internal/adapters/credentials"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/providers"
)

func TestHeadlessHTTPProviderApprovalAndResume(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("credential was not passed to provider")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			call := map[string]any{"id": "fixture", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "write-1", "type": "function", "function": map[string]string{"name": "write_file", "arguments": `{"path": "proof.txt", "content": "durable"}`}}}}}}}
			raw, _ := json.Marshal(call)
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", raw)
		} else {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"verified\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	}))
	defer server.Close()
	f := newFixture(t)
	environment := map[string]string{"OPERA_PROVIDER": "openai-compatible", "OPERA_MODEL": "fixture", "OPERA_POLICY": "ask", "OPERA_BASE_URL": server.URL, "OPENAI_COMPATIBLE_API_KEY": "fixture-key"}
	f.app.Env = func(key string) (string, bool) { value, ok := environment[key]; return value, ok }
	if code := f.app.Run([]string{"run", "create proof", "--format=jsonl"}); code != 3 {
		t.Fatalf("headless approval code %d: %s", code, &f.err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "proof.txt")); !os.IsNotExist(err) {
		t.Fatal("headless tool executed without approval")
	}
	var first execution.Result
	for _, line := range strings.Split(strings.TrimSpace(f.out.String()), "\n") {
		var event struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal("invalid JSONL", err)
		}
		if event.Type == "execution.result" {
			if err := json.Unmarshal(event.Data, &first); err != nil {
				t.Fatal(err)
			}
		}
	}
	if first.Approval == nil || first.Checkpoint == 0 {
		t.Fatal("missing durable approval/checkpoint")
	}
	f.out.Reset()
	f.err.Reset()
	if code := f.app.Run([]string{"resume", first.ID, "--approve", first.Approval.ID, "--format=jsonl"}); code != 0 {
		t.Fatalf("resume code %d: %s", code, &f.err)
	}
	content, err := os.ReadFile(filepath.Join(f.root, "proof.txt"))
	if err != nil || string(content) != "durable" {
		t.Fatal("approved effect missing", err)
	}
	if calls.Load() != 2 {
		t.Fatal("unexpected provider calls")
	}
	if strings.Contains(f.out.String()+f.err.String(), "fixture-key") {
		t.Fatal("credential leaked into output")
	}
}

type customCLIProvider struct{ *agenttest.ScriptProvider }

func (customCLIProvider) ID() string { return "custom-cli" }

func TestHeadlessRunLoadsDeepWorkWithoutCoverageCriteria(t *testing.T) {
	f := newFixture(t)
	providersCatalog, err := providercatalog.New(providercatalog.Entry{ID: "custom-cli", Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
		return customCLIProvider{agenttest.NewScriptProvider(t,
			agenttest.ToolTurn("skill_load", `{"name":"deep-work"}`),
			agenttest.TextTurn("Mapa dos componentes e fluxos."),
		)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.app.ProviderCatalog = providersCatalog
	f.app.OpenStore = func(string, string) (credentials.Store, error) {
		return &extensionSecrets{value: "fixture-credential"}, nil
	}
	code := f.app.Run([]string{"run", "Analise o codebase e me dê o desenho da arquitetura de código completa", "--provider=custom-cli", "--model=scripted"})
	if output := f.out.String(); code != 0 || !strings.Contains(output, "Mapa dos componentes e fluxos.") || strings.Contains(output, "Verified criteria:") {
		t.Fatalf("unexpected headless deep-work output: code %d, stdout %q, stderr %q", code, output, f.err.String())
	}
}

func TestHeadlessRunUsesInjectedProviderCatalog(t *testing.T) {
	f := newFixture(t)
	catalog, err := providercatalog.New(providercatalog.Entry{ID: "custom-cli", Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
		return customCLIProvider{agenttest.NewScriptProvider(t, agenttest.ToolTurn("write_file", `{"path":"default.txt","content":"trusted"}`), agenttest.TextTurn("custom CLI answer"))}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.app.ProviderCatalog = catalog
	f.app.OpenStore = func(string, string) (credentials.Store, error) {
		return &extensionSecrets{value: "fixture-credential"}, nil
	}
	if code := f.app.Run([]string{"run", "hello", "--provider=custom-cli", "--model=scripted", "--format=jsonl"}); code != 0 {
		t.Fatalf("custom catalog run code %d: %s", code, &f.err)
	}
	if content, err := os.ReadFile(filepath.Join(f.root, "default.txt")); err != nil || string(content) != "trusted" {
		t.Fatalf("default policy write = %q, %v", content, err)
	}
	if !strings.Contains(f.out.String(), "custom CLI answer") {
		t.Fatalf("custom provider answer missing: %s", &f.out)
	}
}

func TestHeadlessContextWarningAndUsageJSONLAndText(t *testing.T) {
	newScripted := func(t *testing.T, f *fixture, turns ...agenttest.ScriptedTurn) {
		t.Helper()
		cat, err := providercatalog.New(providercatalog.Entry{ID: "custom-cli", Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
			return customCLIProvider{agenttest.NewScriptProvider(t, turns...)}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		f.app.ProviderCatalog = cat
		f.app.OpenStore = func(string, string) (credentials.Store, error) {
			return &extensionSecrets{value: "fixture-credential"}, nil
		}
	}

	t.Run("jsonl emits additive context.warning on window_blocked", func(t *testing.T) {
		f := newFixture(t)
		newScripted(t, f)
		code := f.app.Run([]string{"run", strings.Repeat("hello ", 1500), "--provider=custom-cli", "--model=scripted", "--set=limits.context_tokens=4000", "--format=jsonl"})
		if code == 0 {
			t.Fatalf("expected tiny window to fail with window_blocked, stdout=%s stderr=%s", f.out.String(), f.err.String())
		}
		var sawWarning, sawResult bool
		lastObsSeq := 0
		for _, line := range strings.Split(strings.TrimSpace(f.out.String()), "\n") {
			if line == "" {
				continue
			}
			var evt struct {
				SchemaVersion int             `json:"schema_version"`
				Sequence      int             `json:"sequence"`
				Type          string          `json:"type"`
				Data          json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal([]byte(line), &evt); err != nil {
				t.Fatalf("invalid JSONL line %q: %v", line, err)
			}
			if evt.SchemaVersion != 1 {
				t.Fatalf("unexpected schema_version %d in %q", evt.SchemaVersion, line)
			}
			switch evt.Type {
			case "context.warning":
				if evt.Sequence <= lastObsSeq {
					t.Fatalf("non-monotonic additive sequence: got %d after %d", evt.Sequence, lastObsSeq)
				}
				lastObsSeq = evt.Sequence
				var w execution.ContextWarning
				if err := json.Unmarshal(evt.Data, &w); err != nil {
					t.Fatal(err)
				}
				if w.Code != execution.ContextWarningCodeWindowBlocked || !w.Estimated || w.InputLimit <= 0 || w.Action == "" || w.Reason == "" {
					t.Fatalf("unexpected context.warning payload: %+v", w)
				}
				sawWarning = true
			case "execution.result":
				sawResult = true
			}
		}
		if !sawWarning || !sawResult {
			t.Fatalf("expected warning=%v result=%v\nstdout=%s\nstderr=%s", sawWarning, sawResult, f.out.String(), f.err.String())
		}
	})

	t.Run("jsonl emits additive context.usage with estimated and counter_version", func(t *testing.T) {
		f := newFixture(t)
		newScripted(t, f, agenttest.TextTurn("ok"))
		code := f.app.Run([]string{"run", "hello", "--provider=custom-cli", "--model=scripted", "--set=limits.context_tokens=64000", "--format=jsonl"})
		if code != 0 {
			t.Fatalf("expected run to succeed, code=%d stdout=%s stderr=%s", code, f.out.String(), f.err.String())
		}
		var sawUsage, sawResult bool
		lastObsSeq := 0
		for _, line := range strings.Split(strings.TrimSpace(f.out.String()), "\n") {
			if line == "" {
				continue
			}
			var evt struct {
				SchemaVersion int             `json:"schema_version"`
				Sequence      int             `json:"sequence"`
				Type          string          `json:"type"`
				Data          json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal([]byte(line), &evt); err != nil {
				t.Fatalf("invalid JSONL line %q: %v", line, err)
			}
			switch evt.Type {
			case "context.usage":
				if evt.Sequence <= lastObsSeq {
					t.Fatalf("non-monotonic additive sequence: got %d after %d", evt.Sequence, lastObsSeq)
				}
				lastObsSeq = evt.Sequence
				var u execution.ContextUsage
				if err := json.Unmarshal(evt.Data, &u); err != nil {
					t.Fatal(err)
				}
				if !u.Estimated || u.CounterVersion == "" || u.InputTokens <= 0 {
					t.Fatalf("unexpected context.usage payload: %+v", u)
				}
				sawUsage = true
			case "execution.result":
				sawResult = true
			}
		}
		if !sawUsage || !sawResult {
			t.Fatalf("expected usage=%v result=%v\nstdout=%s\nstderr=%s", sawUsage, sawResult, f.out.String(), f.err.String())
		}
	})

	t.Run("text prints structured warning to stderr", func(t *testing.T) {
		f := newFixture(t)
		newScripted(t, f)
		code := f.app.Run([]string{"run", strings.Repeat("hello ", 1500), "--provider=custom-cli", "--model=scripted", "--set=limits.context_tokens=4000"})
		if code == 0 {
			t.Fatalf("expected tiny window to fail with window_blocked, stdout=%s stderr=%s", f.out.String(), f.err.String())
		}
		stderr := f.err.String()
		for _, want := range []string{"Warning:", "code=window_blocked", "retained=", "limit=", "reason=", "(estimated)", "action="} {
			if !strings.Contains(stderr, want) {
				t.Fatalf("missing %q in text stderr: %q", want, stderr)
			}
		}
		if strings.ContainsRune(stderr, '\x1b') {
			t.Fatalf("unexpected ANSI escape in stderr: %q", stderr)
		}
	})

	t.Run("text returns exit code 1 when warning write to stderr fails", func(t *testing.T) {
		const summaryTurn = "## Decisions and evidence\nSeed context archived.\n## Outcomes and open questions\nReady to continue."
		runContinuation := func(t *testing.T, errWriter io.Writer) (int, string, string) {
			t.Helper()
			f := newFixture(t)
			var factoryCalls atomic.Int32
			cat, err := providercatalog.New(providercatalog.Entry{ID: "custom-cli", Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
				switch factoryCalls.Add(1) {
				case 1:
					return customCLIProvider{agenttest.NewScriptProvider(t, agenttest.TextTurn(strings.Repeat("earlier context ", 1800)))}, nil
				case 2:
					return customCLIProvider{agenttest.NewScriptProvider(t, agenttest.TextTurn(strings.Repeat("recent context ", 500)))}, nil
				default:
					return customCLIProvider{agenttest.NewScriptProvider(t, agenttest.TextTurn(summaryTurn), agenttest.TextTurn("ok"))}, nil
				}
			}})
			if err != nil {
				t.Fatal(err)
			}
			f.app.ProviderCatalog = cat
			f.app.OpenStore = func(string, string) (credentials.Store, error) {
				return &extensionSecrets{value: "fixture-credential"}, nil
			}
			parseResult := func(stdout string) execution.Result {
				var res execution.Result
				for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
					var evt struct {
						Type string          `json:"type"`
						Data json.RawMessage `json:"data"`
					}
					if json.Unmarshal([]byte(line), &evt) == nil && evt.Type == "execution.result" {
						if err := json.Unmarshal(evt.Data, &res); err != nil {
							t.Fatal(err)
						}
					}
				}
				if res.ID == "" {
					t.Fatalf("missing run ID in stdout: %s", stdout)
				}
				return res
			}
			if code := f.app.Run([]string{"run", "seed one", "--provider=custom-cli", "--model=scripted", "--set=limits.context_tokens=64000", "--format=jsonl"}); code != 0 {
				t.Fatalf("seed 1 failed: code=%d stderr=%s", code, f.err.String())
			}
			seed1 := parseResult(f.out.String())
			f.out.Reset()
			f.err.Reset()
			if code := f.app.Run([]string{"run", "seed two", "--continue", seed1.ID, "--provider=custom-cli", "--model=scripted", "--set=limits.context_tokens=64000", "--format=jsonl"}); code != 0 {
				t.Fatalf("seed 2 failed: code=%d stderr=%s", code, f.err.String())
			}
			seed2 := parseResult(f.out.String())
			f.out.Reset()
			f.err.Reset()
			if errWriter != nil {
				f.app.Err = errWriter
			}
			code := f.app.Run([]string{"run", "hi", "--continue", seed2.ID, "--provider=custom-cli", "--model=scripted", "--set=limits.context_tokens=20000"})
			return code, f.out.String(), f.err.String()
		}

		// Control: healthy stderr completes with exit 0 and emits tail_reduced.
		code, stdout, stderr := runContinuation(t, nil)
		if code != 0 {
			t.Fatalf("control continuation failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "completed · run ") {
			t.Fatalf("expected control continuation to complete, stdout=%q", stdout)
		}
		if !strings.Contains(stderr, "code=tail_reduced") {
			t.Fatalf("expected control continuation to emit tail_reduced warning, stderr=%q", stderr)
		}

		// Under failing stderr writer, the run itself completes, and obsWriteErr must turn exit code into 1.
		code, stdout, _ = runContinuation(t, failingWriter{})
		if !strings.Contains(stdout, "completed · run ") {
			t.Fatalf("expected failing-stderr continuation run itself to complete, stdout=%q", stdout)
		}
		if code != 1 {
			t.Fatalf("expected exit code 1 on failed warning write, got %d (stdout=%s)", code, stdout)
		}
	})
}
