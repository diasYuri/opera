package providers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/ai"
	yproviders "github.com/diasYuri/y/pkg/providers"
)

type diagnosticsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f diagnosticsRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestErrorDiagnosticsClientPreservesProviderErrorDetails(t *testing.T) {
	for _, fixture := range []struct {
		name string
		body string
		want []string
	}{
		{
			name: "openai",
			body: `{"error":{"type":"invalid_request_error","code":"invalid_value","param":"input[1].content[0]","message":"Invalid parameter 'tools[0].strict' is unsupported; Authorization: Bearer private-token-echo"}}`,
			want: []string{"invalid_request_error", "invalid_value", "input[1].content[0]", "Invalid parameter 'tools[0].strict' is unsupported"},
		},
		{
			name: "anthropic",
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"Unsupported field 'tools[2].strict' for this model."}}`,
			want: []string{"invalid_request_error", "Unsupported field 'tools[2].strict' for this model."},
		},
		{
			name: "google",
			body: `{"error":{"code":400,"message":"Unsupported generation setting 'tools[0].strict'.","status":"INVALID_ARGUMENT"}}`,
			want: []string{"INVALID_ARGUMENT", "Unsupported generation setting 'tools[0].strict'."},
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			client := WithErrorDiagnosticsClient(&http.Client{Transport: diagnosticsRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"X-Request-Id": {"req_fixture"}}, Body: io.NopCloser(strings.NewReader(fixture.body))}, nil
			})})
			request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://provider.example/v1/generate", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "HTTP 400") || !strings.Contains(string(body), "req_fixture") || strings.Contains(string(body), "private-token-echo") {
				t.Fatalf("HTTP error detail was not safely preserved: status=%d body=%s", response.StatusCode, body)
			}
			for _, want := range fixture.want {
				if !strings.Contains(string(body), want) {
					t.Errorf("sanitized %s response omitted %q: %s", fixture.name, want, body)
				}
			}
		})
	}
}

func TestSanitizeProviderErrorDetailRedactsSensitiveTextAndBoundsOutput(t *testing.T) {
	message := "\x1b[31mInvalid input for \"" + strings.Repeat("private prompt ", 5) + "\"; Authorization: Bearer private-token-echo; api_key=sk-proj-0123456789abcdef; user=agent@example.com\x1b[0m " + strings.Repeat("x", maxProviderErrorDetail+80)
	got := SanitizeProviderErrorDetail(message)
	for _, value := range []string{"private prompt", "private-token-echo", "sk-proj-0123456789abcdef", "agent@example.com", "\x1b"} {
		if strings.Contains(got, value) {
			t.Errorf("sanitized provider detail contains %q: %q", value, got)
		}
	}
	if !strings.Contains(got, "[truncated]") || len(got) > maxProviderErrorDetail {
		t.Fatalf("provider detail was not bounded: length=%d message=%q", len(got), got)
	}
}

type diagnosticsFixtureProvider struct {
	streamError error
	nextError   error
	nextEvent   ai.Event
}

func (p diagnosticsFixtureProvider) ID() string { return "diagnostics-fixture" }
func (p diagnosticsFixtureProvider) Models(context.Context) ([]ai.Model, error) {
	return nil, nil
}
func (p diagnosticsFixtureProvider) Stream(context.Context, yproviders.StreamRequest) (yproviders.EventStream, error) {
	return diagnosticsFixtureStream{err: p.nextError, event: p.nextEvent}, p.streamError
}
func (diagnosticsFixtureProvider) CountTokens(context.Context, string, ai.Context) (int64, error) {
	return 0, nil
}
func (diagnosticsFixtureProvider) Capabilities(string) yproviders.Capabilities {
	return yproviders.Capabilities{}
}
func (diagnosticsFixtureProvider) Close() error { return nil }

type diagnosticsFixtureStream struct {
	err   error
	event ai.Event
}

func (s diagnosticsFixtureStream) Next(context.Context) (ai.Event, error) {
	if s.event != nil {
		return s.event, nil
	}
	return nil, s.err
}
func (diagnosticsFixtureStream) Close() error { return nil }

func TestErrorDiagnosticsProviderSanitizesStreamErrorsAndPreservesCauses(t *testing.T) {
	cause := errors.New("provider rejected request; Authorization: Bearer private-token-echo")
	provider := WithErrorDiagnostics(diagnosticsFixtureProvider{streamError: cause})
	_, err := provider.Stream(context.Background(), yproviders.StreamRequest{})
	if !errors.Is(err, cause) || strings.Contains(err.Error(), "private-token-echo") || !strings.Contains(err.Error(), "provider rejected request") {
		t.Fatalf("provider error was not sanitized or lost its cause: %v", err)
	}

	cause = errors.New("stream rejected request; Authorization: Bearer private-token-echo")
	provider = WithErrorDiagnostics(diagnosticsFixtureProvider{nextError: cause})
	stream, err := provider.Stream(context.Background(), yproviders.StreamRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Next(context.Background())
	if !errors.Is(err, cause) || strings.Contains(err.Error(), "private-token-echo") || !strings.Contains(err.Error(), "stream rejected request") {
		t.Fatalf("stream error was not sanitized or lost its cause: %v", err)
	}

	cause = errors.New("stream event rejected request; Authorization: Bearer private-token-echo")
	provider = WithErrorDiagnostics(diagnosticsFixtureProvider{nextEvent: ai.NewErrorEvent("invalid_request", cause)})
	stream, err = provider.Stream(context.Background(), yproviders.StreamRequest{})
	if err != nil {
		t.Fatal(err)
	}
	event, err := stream.Next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	streamError, ok := event.(ai.ErrorEvent)
	if !ok || !errors.Is(streamError, cause) || strings.Contains(streamError.Error(), "private-token-echo") || !strings.Contains(streamError.Error(), "stream event rejected request") {
		t.Fatalf("provider error event was not sanitized or lost its cause: %#v", event)
	}
}
