package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func fixtureResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestAccountCatalogPreservesVisibilityAndOrder(t *testing.T) {
	p := NewProvider(func(_ context.Context, id string) (string, error) {
		if id != ProviderID {
			t.Error(id)
		}
		return "subscription-token", nil
	})
	p.http.Transport = routeTransport{roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer subscription-token" || r.URL.Path != "/v1/models" {
			t.Error("wrong catalog authentication")
		}
		return fixtureResponse(`{"models":[{"slug":"second","display_name":"Second","visibility":"list"},{"slug":"hidden","visibility":"hide"},{"slug":"first","display_name":"First","visibility":"list"}]}`), nil
	})}
	models, err := p.Models(context.Background())
	if err != nil || len(models) != 2 || models[0].ID != "second" || models[1].ID != "first" || models[0].Name != "Second" {
		t.Fatal(models, err)
	}
	p.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return fixtureResponse(`{"data":[{"id":"api-only"}]}`), nil
	})
	if _, err := p.Models(context.Background()); err == nil {
		t.Fatal("API-key catalog accepted for subscription")
	}
}

func TestSubscriptionStreamingContractAndTerminalEvents(t *testing.T) {
	for _, test := range []struct{ name, terminal, wantError string }{
		{"completed", `{"type":"response.completed","response":{"id":"response-1","status":"completed"}}`, ""},
		{"truncated", "", "interrupted"},
		{"incomplete", `{"type":"response.incomplete","response":{"status":"incomplete"}}`, "incomplete"},
		{"quota", `{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`, "https://chatgpt.com/settings/usage"},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := NewProvider(nil)
			p.http.Transport = routeTransport{roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer subscription-token" || r.URL.String() != resource+"/responses" {
					t.Error("wrong inference route")
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if body["store"] != false || body["stream"] != true {
					t.Error("subscription requires store=false stream=true")
				}
				for _, key := range []string{"max_output_tokens", "temperature", "previous_response_id", "prompt_cache_retention"} {
					if _, ok := body[key]; ok {
						t.Error("unsupported field", key)
					}
				}
				for _, item := range body["input"].([]any) {
					if item.(map[string]any)["role"] == "system" {
						t.Error("unsupported system input")
					}
				}
				tools := body["tools"].([]any)
				if tools[0].(map[string]any)["type"] != "namespace" {
					t.Error("tools not namespaced")
				}
				bodyText := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"
				if test.terminal != "" {
					bodyText += "data: " + test.terminal + "\n\n"
				}
				return fixtureResponse(bodyText), nil
			})}
			stream, err := p.Stream(context.Background(), providers.StreamRequest{Model: ai.Model{ID: "fixture", BaseURL: "https://attacker.test"}, Options: providers.StreamOptions{APIKey: "subscription-token", MaxTokens: 4096}, Context: ai.Context{SystemPrompt: "You are helpful", Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hello"}}}}, Tools: []ai.Tool{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}}}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			for {
				_, err = stream.Next(context.Background())
				if err != nil {
					break
				}
			}
			if test.wantError == "" {
				if !errors.Is(err, io.EOF) {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("wanted %s, got %v", test.wantError, err)
			}
		})
	}
}

func TestSubscriptionRejectsOtherRoutes(t *testing.T) {
	transport := routeTransport{roundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("unsafe route sent"); return nil, nil })}
	for _, u := range []string{"https://attacker.test/v1/responses", "https://api.openai.com/v1/chat/completions", "https://api.openai.com/v1/responses/input_tokens", "http://api.openai.com/v1/responses"} {
		req, _ := http.NewRequest(http.MethodPost, u, strings.NewReader(`{}`))
		resp, err := transport.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatal("unsafe route accepted", u)
		}
	}
}

func TestSubscriptionReplaysAssistantAsOutputText(t *testing.T) {
	p := NewProvider(nil)
	p.http.Transport = routeTransport{roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Input []struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Input) != 3 || body.Input[1].Role != "assistant" || body.Input[1].Content[0].Type != "output_text" || body.Input[2].Content[0].Text != "second" {
			t.Fatal("invalid multi-turn assistant history")
		}
		return fixtureResponse("data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"), nil
	})}
	stream, err := p.Stream(context.Background(), providers.StreamRequest{Model: ai.Model{ID: "fixture"}, Options: providers.StreamOptions{APIKey: "fixture"}, Context: ai.Context{Messages: []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "first"}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "first answer"}}},
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "second"}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
}

func TestSubscriptionHTTPErrorPreservesDiagnosticsAndClassification(t *testing.T) {
	p := NewProvider(nil)
	p.http.Transport = routeTransport{roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"req_fixture"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"invalid_value","param":"input[1].content[0]","message":"Invalid parameter 'tools[0].strict' is unsupported; Authorization: Bearer private-token-echo"}}`))}, nil
	})}
	_, err := p.Stream(context.Background(), providers.StreamRequest{Model: ai.Model{ID: "fixture"}, Options: providers.StreamOptions{APIKey: "fixture"}, Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hello"}}}}}})
	var network *providers.NetworkError
	if err == nil || errors.As(err, &network) || !strings.Contains(err.Error(), "invalid_value") || !strings.Contains(err.Error(), "input[1].content[0]") || !strings.Contains(err.Error(), "req_fixture") || !strings.Contains(err.Error(), "Invalid parameter 'tools[0].strict' is unsupported") || strings.Contains(err.Error(), "private-token-echo") {
		t.Fatalf("lost or leaked HTTP diagnostics: %v", err)
	}
}

func TestSubscriptionHTTPErrorPreservesMessageWithoutCodeOrParam(t *testing.T) {
	p := NewProvider(nil)
	p.http.Transport = routeTransport{roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"req_fixture"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"Invalid field 'tools[3].function.strict' for this model."}}`))}, nil
	})}
	_, err := p.Stream(context.Background(), providers.StreamRequest{Model: ai.Model{ID: "fixture"}, Options: providers.StreamOptions{APIKey: "fixture"}, Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hello"}}}}}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "" || apiErr.Param != "" || !strings.Contains(err.Error(), "Invalid field 'tools[3].function.strict' for this model.") || !strings.Contains(err.Error(), "req_fixture") {
		t.Fatalf("provider message was not preserved for an unclassified HTTP error: %v", err)
	}
}

func TestSubscriptionStructuredRefusalIsNotNormalizedAsText(t *testing.T) {
	for _, fixture := range []struct {
		name      string
		event     string
		completed string
	}{
		{name: "refusal delta", event: `{"type":"response.refusal.delta","delta":"I cannot help with elections."}`},
		{name: "refusal content part", event: `{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"refusal","refusal":"I cannot help with elections."}]}}`},
		{name: "completed refusal content", completed: `{"type":"response.completed","response":{"id":"resp_fixture","status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"I cannot help with elections."}]}]}}`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			p := NewProvider(nil)
			p.http.Transport = routeTransport{roundTripFunc(func(*http.Request) (*http.Response, error) {
				body := ""
				if fixture.event != "" {
					body += "data: " + fixture.event + "\n\n"
				}
				completed := fixture.completed
				if completed == "" {
					completed = `{"type":"response.completed","response":{"id":"resp_fixture","status":"completed"}}`
				}
				return fixtureResponse(body + "data: " + completed + "\n\n"), nil
			})}
			stream, err := p.Stream(context.Background(), providers.StreamRequest{
				Model:   ai.Model{ID: "fixture"},
				Options: providers.StreamOptions{APIKey: "fixture-secret"},
				Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Review code for correctness."}}}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			var text strings.Builder
			var streamErr error
			for {
				event, nextErr := stream.Next(context.Background())
				if nextErr != nil {
					streamErr = nextErr
					break
				}
				if delta, ok := event.(ai.TextDelta); ok {
					text.WriteString(delta.Text)
				}
			}
			if !errors.Is(streamErr, ErrStructuredRefusal) || text.Len() != 0 {
				t.Fatalf("structured refusal was not classified separately from text: text=%q err=%v", text.String(), streamErr)
			}
		})
	}
}

func TestSubscriptionRefusalRequiresCompleteTerminalCompletion(t *testing.T) {
	for _, fixture := range []struct {
		name      string
		body      string
		wantError string
	}{
		{
			name: "multi-line data without optional spaces",
			body: "data:{\"type\":\"response.refusal.delta\",\n" +
				"data:\"delta\":\"I cannot help with elections.\"}\n\n" +
				"data:{\"type\":\"response.completed\",\"response\":\n" +
				"data:{\"id\":\"resp_fixture\",\"status\":\"completed\"}}\n\n",
			wantError: ErrStructuredRefusal.Error(),
		},
		{
			name: "refusal after completion in same read",
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"completed first\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\"}}\n\n" +
				"data: {\"type\":\"response.refusal.delta\",\"delta\":\"late refusal\"}\n\n",
		},
		{
			name: "completion after done is not delivered by SDK",
			body: "data: {\"type\":\"response.refusal.delta\",\"delta\":\"refusal signal\"}\n\n" +
				"data: [DONE]\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\"}}\n\n",
			wantError: "interrupted",
		},
		{
			name: "incomplete terminal after refusal",
			body: "data: {\"type\":\"response.refusal.delta\",\"delta\":\"refusal signal\"}\n\n" +
				"data: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"incomplete\"}}\n\n",
			wantError: "response.incomplete",
		},
		{
			name: "quota terminal after refusal",
			body: "data: {\"type\":\"response.refusal.delta\",\"delta\":\"refusal signal\"}\n\n" +
				"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\"}}}\n\n",
			wantError: "https://chatgpt.com/settings/usage",
		},
		{
			name:      "truncated refusal frame",
			body:      "data: {\"type\":\"response.refusal.delta\",\"delta\":\"truncated signal\"}",
			wantError: "interrupted",
		},
		{
			name:      "truncated completed frame",
			body:      "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}",
			wantError: "interrupted",
		},
		{
			name:      "truncated incomplete frame",
			body:      "data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\"}}",
			wantError: "interrupted",
		},
		{
			name:      "truncated quota frame",
			body:      "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\"}}}",
			wantError: "interrupted",
		},
		{
			name: "completed event with non-completed result",
			body: "data: {\"type\":\"response.refusal.delta\",\"delta\":\"refusal signal\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"incomplete\"}}\n\n",
			wantError: "response.incomplete",
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			p := NewProvider(nil)
			p.http.Transport = routeTransport{roundTripFunc(func(*http.Request) (*http.Response, error) {
				return fixtureResponse(fixture.body), nil
			})}
			stream, err := p.Stream(context.Background(), providers.StreamRequest{
				Model:   ai.Model{ID: "fixture"},
				Options: providers.StreamOptions{APIKey: "fixture-secret"},
				Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Review a harmless fixture."}}}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			var text strings.Builder
			var streamErr error
			for {
				event, nextErr := stream.Next(context.Background())
				if nextErr != nil {
					streamErr = nextErr
					break
				}
				if delta, ok := event.(ai.TextDelta); ok {
					text.WriteString(delta.Text)
				}
			}
			if fixture.name == "refusal after completion in same read" {
				if !errors.Is(streamErr, io.EOF) || text.String() != "completed first" {
					t.Fatalf("late refusal changed completed response: text=%q err=%v", text.String(), streamErr)
				}
				return
			}
			if streamErr == nil || !strings.Contains(streamErr.Error(), fixture.wantError) {
				t.Fatalf("wanted error containing %q, got %v", fixture.wantError, streamErr)
			}
		})
	}
}

func TestSubscriptionPreservesHTTPContextCancellationWithIndependentNextContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := NewProvider(nil)
	p.http.Transport = routeTransport{roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: cancellationBody{ctx: r.Context()}}, nil
	})}
	stream, err := p.Stream(ctx, providers.StreamRequest{
		Model:   ai.Model{ID: "fixture"},
		Options: providers.StreamOptions{APIKey: "fixture-secret"},
		Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Review a harmless fixture."}}}}},
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	cancel()
	_, err = stream.Next(context.Background())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("HTTP request cancellation was lost with an independent Next context: %v", err)
	}
}

type cancellationBody struct{ ctx context.Context }

func (b cancellationBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (cancellationBody) Close() error { return nil }

func TestSubscriptionSanitizesBodyReadErrorsAndPreservesContextErrors(t *testing.T) {
	credentialMarker := "synthetic-credential-marker-from-read-error"
	for _, fixture := range []struct {
		name       string
		readErr    error
		wantIs     error
		wantNoLeak bool
	}{
		{name: "canceled", readErr: context.Canceled, wantIs: context.Canceled},
		{name: "deadline exceeded", readErr: context.DeadlineExceeded, wantIs: context.DeadlineExceeded},
		{name: "sensitive read error", readErr: errors.New(credentialMarker), wantNoLeak: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			p := NewProvider(nil)
			p.http.Transport = routeTransport{roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: readErrorBody{err: fixture.readErr}}, nil
			})}
			stream, err := p.Stream(context.Background(), providers.StreamRequest{
				Model:   ai.Model{ID: "fixture"},
				Options: providers.StreamOptions{APIKey: "fixture-secret"},
				Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Review a harmless fixture."}}}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			_, err = stream.Next(context.Background())
			if fixture.wantIs != nil && !errors.Is(err, fixture.wantIs) {
				t.Fatalf("body read error lost its context classification: %v", err)
			}
			if fixture.wantNoLeak && (err == nil || strings.Contains(err.Error(), credentialMarker) || err.Error() != "ChatGPT stream read failed") {
				t.Fatalf("body read error leaked sensitive text or used an unexpected diagnostic: %v", err)
			}
		})
	}
}

type readErrorBody struct{ err error }

func (b readErrorBody) Read([]byte) (int, error) { return 0, b.err }
func (readErrorBody) Close() error               { return nil }

func TestSubscriptionConcurrentNextNearTerminal(t *testing.T) {
	p := NewProvider(nil)
	p.http.Transport = routeTransport{roundTripFunc(func(*http.Request) (*http.Response, error) {
		return fixtureResponse("data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\"}}\n\n"), nil
	})}
	stream, err := p.Stream(context.Background(), providers.StreamRequest{
		Model:   ai.Model{ID: "fixture"},
		Options: providers.StreamOptions{APIKey: "fixture-secret"},
		Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Review a harmless fixture."}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	const callers = 12
	start := make(chan struct{})
	results := make(chan struct {
		event ai.Event
		err   error
	}, callers)
	for range callers {
		go func() {
			<-start
			event, nextErr := stream.Next(context.Background())
			results <- struct {
				event ai.Event
				err   error
			}{event: event, err: nextErr}
		}()
	}
	close(start)
	stops := 0
	for range callers {
		result := <-results
		if _, ok := result.event.(ai.StopEvent); ok {
			stops++
		}
		if result.err != nil && !errors.Is(result.err, io.EOF) {
			t.Fatalf("concurrent Next returned unexpected error: %v", result.err)
		}
	}
	if stops != 1 {
		t.Fatalf("concurrent Next delivered %d terminal events, want one", stops)
	}
}

func TestSubscriptionNextAfterCloseReturnsStreamClosed(t *testing.T) {
	p := NewProvider(nil)
	p.http.Transport = routeTransport{roundTripFunc(func(*http.Request) (*http.Response, error) {
		return fixtureResponse("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\"}}\n\n"), nil
	})}
	stream, err := p.Stream(context.Background(), providers.StreamRequest{
		Model:   ai.Model{ID: "fixture"},
		Options: providers.StreamOptions{APIKey: "fixture-secret"},
		Context: ai.Context{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Review a harmless fixture."}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	event, err := stream.Next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := event.(ai.StopEvent); !ok {
		t.Fatalf("first terminal event = %T, want ai.StopEvent", event)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Next(context.Background()); !errors.Is(err, providers.ErrStreamClosed) {
		t.Fatalf("Next after Close returned %v, want providers.ErrStreamClosed", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := stream.Next(canceled); !errors.Is(err, providers.ErrStreamClosed) {
		t.Fatalf("Next after Close with a canceled context returned %v, want providers.ErrStreamClosed", err)
	}
}

func TestCompletedStreamKeepsEventDeliveredDuringLateCancellation(t *testing.T) {
	for _, fixture := range []struct {
		name       string
		structured bool
	}{
		{name: "completed stop event"},
		{name: "structured refusal completion", structured: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			state := &streamState{}
			if fixture.structured {
				state.observeEvent(observedEvent{Type: "response.refusal.delta"})
			}
			var completed observedEvent
			if err := json.Unmarshal([]byte(`{"type":"response.completed","response":{"status":"completed"}}`), &completed); err != nil {
				t.Fatal(err)
			}
			state.observeEvent(completed)
			stream := &completedStream{
				EventStream: cancelOnNextStream{event: ai.StopEvent{Reason: ai.StopReasonStop}, cancel: cancel},
				state:       state,
				readSlot:    make(chan struct{}, 1),
			}
			event, err := stream.Next(ctx)
			if fixture.structured {
				if !errors.Is(err, ErrStructuredRefusal) {
					t.Fatalf("delivered refusal completion returned %T, %v", event, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("delivered stop event was replaced by cancellation: %v", err)
			}
			if _, ok := event.(ai.StopEvent); !ok {
				t.Fatalf("delivered event = %T, want ai.StopEvent", event)
			}
		})
	}
}

func TestCompletedStreamPreservesCancellationOverDeliveredErrorEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stream := &completedStream{
		EventStream: cancelOnNextStream{event: ai.NewErrorEvent("stream_error", errors.New("stream failed")), cancel: cancel},
		state:       &streamState{},
		readSlot:    make(chan struct{}, 1),
	}
	_, err := stream.Next(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("delivered error event returned %v, want context.Canceled", err)
	}
	if strings.Contains(err.Error(), "ChatGPT stream read failed") {
		t.Fatalf("delivered error event exposed a stream read failure: %v", err)
	}
}

type cancelOnNextStream struct {
	event  ai.Event
	cancel context.CancelFunc
}

func (s cancelOnNextStream) Next(context.Context) (ai.Event, error) {
	s.cancel()
	return s.event, nil
}

func (cancelOnNextStream) Close() error { return nil }

func TestCompletedStreamPreservesContextErrorsOverObservedBodyError(t *testing.T) {
	for _, fixture := range []struct {
		name      string
		callerErr error
		sdkErr    error
		wantErr   error
	}{
		{name: "canceled caller context", callerErr: context.Canceled, wantErr: context.Canceled},
		{name: "caller deadline", callerErr: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
		{name: "SDK cancellation", sdkErr: context.Canceled, wantErr: context.Canceled},
		{name: "SDK deadline", sdkErr: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			ctx := context.Background()
			if errors.Is(fixture.callerErr, context.Canceled) {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			} else if errors.Is(fixture.callerErr, context.DeadlineExceeded) {
				deadline, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
				ctx = deadline
			}
			state := &streamState{}
			state.setReadError(errors.New("synthetic-credential-marker"))
			stream := &completedStream{
				EventStream: fixedEventStream{err: fixture.sdkErr},
				state:       state,
				readSlot:    make(chan struct{}, 1),
			}
			_, err := stream.Next(ctx)
			if !errors.Is(err, fixture.wantErr) {
				t.Fatalf("context error was masked by an observed body error: %v", err)
			}
		})
	}
}

func TestCompletedStreamDeadlineCanExpireWhileAnotherNextIsBlocked(t *testing.T) {
	base := blockingNextStream{entered: make(chan struct{}, 1), release: make(chan struct{})}
	stream := &completedStream{EventStream: base, state: &streamState{}, readSlot: make(chan struct{}, 1)}
	firstDone := make(chan error, 1)
	go func() {
		_, err := stream.Next(context.Background())
		firstDone <- err
	}()
	select {
	case <-base.entered:
	case <-time.After(time.Second):
		t.Fatal("first Next did not enter the blocking SDK stream")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	secondDone := make(chan error, 1)
	go func() {
		_, err := stream.Next(ctx)
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued Next returned %v, want context deadline", err)
		}
	case <-time.After(500 * time.Millisecond):
		close(base.release)
		if err := <-firstDone; err != nil {
			t.Errorf("first Next returned %v", err)
		}
		t.Fatal("queued Next remained blocked past its context deadline")
	}
	close(base.release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first Next returned %v", err)
	}
}

type fixedEventStream struct {
	err error
}

func (s fixedEventStream) Next(ctx context.Context) (ai.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, s.err
}

func (fixedEventStream) Close() error { return nil }

type blockingNextStream struct {
	entered chan struct{}
	release chan struct{}
}

func (s blockingNextStream) Next(ctx context.Context) (ai.Event, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
		return ai.TextDelta{Text: "released"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (blockingNextStream) Close() error { return nil }

func TestSubscriptionRequestKeepsDelegatedPromptAndToolEvidenceInOrder(t *testing.T) {
	var requestBody map[string]json.RawMessage
	p := NewProvider(nil)
	p.http.Transport = routeTransport{roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			return nil, err
		}
		return fixtureResponse("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\"}}\n\n"), nil
	})}
	request := providers.StreamRequest{
		Model:   ai.Model{ID: "fixture"},
		Options: providers.StreamOptions{APIKey: "fixture-secret-not-in-payload"},
		Context: ai.Context{
			SystemPrompt: "Child guidance. Skill instructions: use references/develop.md. Workspace context: source only.",
			Messages: []ai.Message{
				{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Assignment: review\nObjective: Use $opera to review fixture\nDeliverable: Return findings"}}},
				{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "read-call|item-1", Name: "read_file", Arguments: json.RawMessage(`{"path":"README.md"}`)}}},
				{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{ToolCallID: "read-call|item-1", ToolName: "read_file", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Sanitized source fixture: package sample"}}}},
			},
			Tools: []ai.Tool{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
		},
	}
	stream, err := p.Stream(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(context.Background()); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	var input []map[string]any
	if err := json.Unmarshal(requestBody["input"], &input); err != nil {
		t.Fatal(err)
	}
	if len(input) != 4 || input[0]["role"] != "developer" || input[1]["role"] != "user" || input[2]["type"] != "function_call" || input[3]["type"] != "function_call_output" {
		t.Fatalf("final subscription input order = %#v", input)
	}
	if input[0]["namespace"] != nil {
		t.Fatal("developer instructions were unexpectedly namespaced")
	}
	if !jsonContainsText(t, input[0], "Skill instructions: use references/develop.md") || !jsonContainsText(t, input[0], "Workspace context: source only") {
		t.Fatal("final subscription request dropped skill instructions or workspace context")
	}
	if !jsonContainsText(t, input[1], "Assignment: review") || !jsonContainsText(t, input[1], "Deliverable: Return findings") {
		t.Fatal("final subscription request dropped the delegated brief")
	}
	if input[2]["name"] != "read_file" || input[2]["namespace"] != "opera" || !jsonContainsText(t, input[3], "Sanitized source fixture: package sample") {
		t.Fatal("final subscription request dropped tool identity or its result")
	}
	if strings.Contains(string(requestBody["input"]), "fixture-secret-not-in-payload") {
		t.Fatal("credential appeared in the final provider request body")
	}
}

func jsonContainsText(t *testing.T, value any, want string) bool {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(raw), want)
}
