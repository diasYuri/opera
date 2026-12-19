package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	providercatalog "github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

type accessibleActivityChat struct{ *chatSession }

func (accessibleActivityChat) Start(context.Context, execution.Request) *execution.Execution {
	events := []execution.Event{
		{Type: "message_delta", Text: "Intermediate comment"},
		{Type: "message_completed", Data: []byte(`{"message":{"role":"assistant","tool_calls":[{}]}}`)},
		{Type: "tool_started"},
		{Type: "message_started"},
		{Type: "message_delta", Text: "\x1b[2JFinal answer"},
		{Type: "message_completed", Data: []byte(`{"message":{"role":"assistant"}}`)},
	}
	updates := make(chan execution.Update, len(events)+1)
	for _, event := range events {
		updates <- execution.Update{Event: &event}
	}
	updates <- execution.Update{Result: &execution.Result{ID: "fixture", State: "completed"}}
	close(updates)
	return execution.NewExecution("fixture", updates, func() {})
}

func TestAccessibleActivityDisplayUsesConfirmedResponses(t *testing.T) {
	for _, mode := range []string{"full", "auto", "hidden"} {
		t.Run(mode, func(t *testing.T) {
			var out strings.Builder
			app := App{In: strings.NewReader("/activity " + mode + "\nTest prompt\n"), Out: &out}
			cfg := sessionConfig(t)
			chat := accessibleActivityChat{newChatSession(app, cfg, core.Options{}, nil)}
			if code := app.accessibleChat(context.Background(), "full", chat); code != 0 {
				t.Fatalf("accessible chat exited %d", code)
			}
			text := out.String()
			if strings.Count(text, "Final answer") != 1 || strings.ContainsRune(text, '\x1b') {
				t.Fatalf("expected one plain-text answer in %q", text)
			}
			if strings.Contains(text, "Intermediate comment") != (mode != "hidden") {
				t.Fatalf("%s showed the wrong commentary in %q", mode, text)
			}
			if !strings.Contains(text, "Activity display set to "+mode+" for this workspace.") {
				t.Fatalf("configuration was not saved: %q", text)
			}
		})
	}
}

type accessibleScriptProvider struct{}

func (accessibleScriptProvider) ID() string { return "accessible-script" }
func (accessibleScriptProvider) Models(context.Context) ([]ai.Model, error) {
	return nil, nil
}
func (accessibleScriptProvider) Stream(context.Context, providers.StreamRequest) (providers.EventStream, error) {
	return nil, errors.New("unexpected provider call on window_blocked test")
}
func (accessibleScriptProvider) Capabilities(string) providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (accessibleScriptProvider) CountTokens(context.Context, string, ai.Context) (int64, error) {
	return 0, errors.New("not implemented")
}
func (accessibleScriptProvider) Close() error { return nil }

func TestAccessibleStructuredContextWarning(t *testing.T) {
	cat, err := providercatalog.New(providercatalog.Entry{
		ID: "accessible-script",
		Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
			return accessibleScriptProvider{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := sessionConfig(t)
	cfg.Values["provider"] = config.Value{Value: "accessible-script", Source: "test"}
	cfg.Values["model"] = config.Value{Value: "scripted", Source: "test"}
	cfg.Values["limits.context_tokens"] = config.Value{Value: 4000, Source: "test"}
	var out strings.Builder
	app := App{
		In:              strings.NewReader(strings.Repeat("hello ", 1500) + "\n"),
		Out:             &out,
		ProviderCatalog: cat,
	}
	opts := core.Options{
		ProviderCatalog: cat,
		Credential: func(context.Context, string) (string, error) {
			return "fixture-credential", nil
		},
	}
	chat := newChatSession(app, cfg, opts, nil)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = chat.Close(cleanup)
	}()
	_ = app.accessibleChat(context.Background(), "auto", chat)
	text := out.String()
	if strings.ContainsRune(text, '\x1b') {
		t.Fatalf("accessible warning leaked ANSI escapes: %q", text)
	}
	for _, want := range []string{"Warning:", "code=window_blocked", "retained=", "limit=", "reason=", "(estimated)", "action="} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in accessible output:\n%s", want, text)
		}
	}
}
