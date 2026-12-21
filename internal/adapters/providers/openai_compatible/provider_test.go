package openai_compatible

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	provideradapters "github.com/diasYuri/opera/internal/adapters/providers"
)

type providerRoundTripFunc func(*http.Request) (*http.Response, error)

func (f providerRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestCompatibleProviderModelDiscoveryIncludesSafeHTTPDetails(t *testing.T) {
	client := provideradapters.WithErrorDiagnosticsClient(&http.Client{Transport: providerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/v1/models" || request.Header.Get("Authorization") != "Bearer fixture-api-key" {
			t.Fatalf("unexpected discovery request: %s %s", request.Method, request.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"X-Request-Id": {"req_model_catalog"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"invalid_value","param":"model","message":"Unknown model 'fixture-model'; Authorization: Bearer private-token-echo"}}`)),
		}, nil
	})})
	provider := compatibleProvider{
		id:         "fixture",
		baseURL:    "https://provider.example/v1",
		httpClient: client,
		lookup:     func(context.Context, string) (string, error) { return "fixture-api-key", nil },
	}
	_, err := provider.Models(context.Background())
	if err == nil {
		t.Fatal("Models() returned no error for an HTTP failure")
	}
	for _, detail := range []string{"HTTP 400", "req_model_catalog", "invalid_value", "param=model", "Unknown model 'fixture-model'"} {
		if !strings.Contains(err.Error(), detail) {
			t.Errorf("model discovery error omitted %q: %v", detail, err)
		}
	}
	if strings.Contains(err.Error(), "private-token-echo") || strings.Contains(err.Error(), "fixture-api-key") {
		t.Fatalf("model discovery error leaked a credential: %v", err)
	}
}
