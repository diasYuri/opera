package cli_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/diasYuri/opera/internal/adapters/credentials"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	providercatalog "github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/providers"
)

func TestSessionsInspectionDoesNotLoadProviderOrCredentials(t *testing.T) {
	f := newFixture(t)
	f.app.OpenStore = func(string, string) (credentials.Store, error) {
		t.Fatal("sessions opened credential store")
		return nil, nil
	}
	if code := f.app.Run([]string{"sessions", "list", "0", "1", "--format=jsonl"}); code != 0 {
		t.Fatal(code, f.err.String())
	}
	if !strings.Contains(f.out.String(), "sessions.list") {
		t.Fatal(f.out.String())
	}
	f.out.Reset()
	if code := f.app.Run([]string{"sessions", "inspect", "missing", "--format=jsonl"}); code == 0 {
		t.Fatal("unknown session accepted")
	}
	if strings.Contains(f.err.String(), "provider") {
		t.Fatal("inspection tried to configure a provider", f.err.String())
	}
}

func TestCompactMissingRunIDIsUsageError(t *testing.T) {
	f := newFixture(t)
	if code := f.app.Run([]string{"compact", "--format=jsonl"}); code != 2 {
		t.Fatalf("expected usage error exit code 2, got %d (%s)", code, f.err.String())
	}
}

type countingCLIProvider struct {
	*agenttest.ScriptProvider
	calls *atomic.Int32
}

func (countingCLIProvider) ID() string { return "custom-cli" }

func (p countingCLIProvider) Stream(ctx context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	p.calls.Add(1)
	return p.ScriptProvider.Stream(ctx, req)
}

func TestCompactShortConversationIsInformativeNoOp(t *testing.T) {
	f := newFixture(t)
	var calls atomic.Int32
	var factoryCalls atomic.Int32
	cat, err := providercatalog.New(providercatalog.Entry{ID: "custom-cli", Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
		turns := []agenttest.ScriptedTurn{}
		if factoryCalls.Add(1) == 1 {
			turns = append(turns, agenttest.TextTurn("short reply"))
		}
		return countingCLIProvider{
			ScriptProvider: agenttest.NewScriptProvider(t, turns...),
			calls:          &calls,
		}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.app.ProviderCatalog = cat
	f.app.OpenStore = func(string, string) (credentials.Store, error) {
		return &extensionSecrets{value: "fixture-credential"}, nil
	}

	if code := f.app.Run([]string{"run", "hello", "--provider=custom-cli", "--model=scripted", "--format=jsonl"}); code != 0 {
		t.Fatalf("seed run failed with code %d: %s", code, f.err.String())
	}
	var runResult execution.Result
	for _, line := range strings.Split(strings.TrimSpace(f.out.String()), "\n") {
		if line == "" {
			continue
		}
		var evt struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			t.Fatalf("invalid JSONL %q: %v", line, err)
		}
		if evt.Type == "execution.result" {
			if err := json.Unmarshal(evt.Data, &runResult); err != nil {
				t.Fatal(err)
			}
		}
	}
	if runResult.ID == "" {
		t.Fatalf("missing run ID from seed run: %s", f.out.String())
	}
	callsAfterRun := calls.Load()

	// JSONL mode
	f.out.Reset()
	f.err.Reset()
	if code := f.app.Run([]string{"compact", runResult.ID, "--format=jsonl"}); code != 0 {
		t.Fatalf("compact jsonl failed with code %d: stdout=%s stderr=%s", code, f.out.String(), f.err.String())
	}
	var evt struct {
		SchemaVersion int                     `json:"schema_version"`
		Type          string                  `json:"type"`
		Data          execution.CompactResult `json:"data"`
	}
	lines := strings.Split(strings.TrimSpace(f.out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 JSONL line from compact, got %d: %s", len(lines), f.out.String())
	}
	if err := json.Unmarshal([]byte(lines[0]), &evt); err != nil {
		t.Fatalf("invalid compact JSONL %q: %v", lines[0], err)
	}
	if evt.SchemaVersion != 1 || evt.Type != "session.compacted" {
		t.Fatalf("unexpected compact event envelope: %+v", evt)
	}
	if evt.Data.Compacted || !evt.Data.NoEligiblePrefix || strings.TrimSpace(evt.Data.Message) == "" {
		t.Fatalf("expected informative no-op compact result, got %+v", evt.Data)
	}
	if calls.Load() != callsAfterRun {
		t.Fatalf("compact jsonl triggered extra inference calls: before=%d after=%d", callsAfterRun, calls.Load())
	}

	// Text mode
	f.out.Reset()
	f.err.Reset()
	if code := f.app.Run([]string{"compact", runResult.ID}); code != 0 {
		t.Fatalf("compact text failed with code %d: stdout=%s stderr=%s", code, f.out.String(), f.err.String())
	}
	if strings.TrimSpace(f.out.String()) == "" {
		t.Fatalf("expected informative message in compact text stdout, got empty")
	}
	if calls.Load() != callsAfterRun {
		t.Fatalf("compact text triggered extra inference calls: before=%d after=%d", callsAfterRun, calls.Load())
	}
}
