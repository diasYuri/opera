package core_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

type silentStreamProvider struct {
	*providertest.FakeProvider
	calls  int
	stream *silentEventStream
}

func (p *silentStreamProvider) ID() string { return "openai" }

func (p *silentStreamProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.calls++
	switch p.calls {
	case 1:
		return fakeEvents(ctx, request, toolCall("write-once", "write_file", `{"path":"stream-checkpoint.txt","content":"written before the stall"}`))
	case 2:
		return p.stream, nil
	case 3:
		if !toolResultContains(request, "write_file", "stream-checkpoint.txt") {
			return nil, errors.New("resumed request lost the completed tool result")
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Resumed after the stream timeout."})
	default:
		return nil, errors.New("unexpected provider request")
	}
}

type silentEventStream struct {
	emitted bool
	closed  bool
}

func (s *silentEventStream) Next(ctx context.Context) (ai.Event, error) {
	if !s.emitted {
		s.emitted = true
		return ai.ThinkingDelta{Thinking: "Starting the response."}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *silentEventStream) Close() error {
	s.closed = true
	return nil
}

func TestSilentProviderStreamLeavesRecoverableCheckpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	cfg := configuration(t)
	cfg.Values["policy"] = config.Value{Value: "trusted", Source: "test"}
	cfg.Values["limits.stream_idle_timeout"] = config.Value{Value: "25ms", Source: "test"}
	provider := &silentStreamProvider{FakeProvider: providertest.NewFakeProvider(), stream: &silentEventStream{}}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Write the fixture and summarize it."}, nil)
	if err == nil || !strings.Contains(err.Error(), "provider stream idle timeout") || result.State != string(agent.RunRecoverable) || result.ExitCode != 1 || ctx.Err() != nil {
		t.Fatalf("silent stream result=%+v error=%v caller=%v", result, err, ctx.Err())
	}
	if !provider.stream.closed || provider.calls != 2 {
		t.Fatalf("silent stream was not closed or the request was retried: closed=%t calls=%d", provider.stream.closed, provider.calls)
	}
	file := filepath.Join(cfg.Paths.Workspace, "stream-checkpoint.txt")
	if err := os.WriteFile(file, []byte("changed after checkpoint"), 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := runtime.Service.Execute(ctx, execmod.Request{ID: result.ID}, nil)
	if err != nil || resumed.State != string(agent.RunCompleted) {
		t.Fatalf("resume result=%+v error=%v", resumed, err)
	}
	if contents, err := os.ReadFile(file); err != nil || string(contents) != "changed after checkpoint" {
		t.Fatalf("resume replayed the earlier effect: content=%q error=%v", contents, err)
	}
}
