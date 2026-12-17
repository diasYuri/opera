package custom

import (
	"errors"
	"net/http"
	"strings"

	"github.com/diasYuri/y/pkg/providers"
)

func requestHeaderMiddleware(apiKeyHeader string, headers map[string]string) providers.Middleware {
	if apiKeyHeader == "" && len(headers) == 0 {
		return nil
	}
	staticHeaders := make(map[string]string, len(headers))
	for name, value := range headers {
		staticHeaders[name] = value
	}
	return func(next http.RoundTripper) http.RoundTripper {
		return requestHeaderTransport{next: next, apiKeyHeader: apiKeyHeader, headers: staticHeaders}
	}
}

type requestHeaderTransport struct {
	next         http.RoundTripper
	apiKeyHeader string
	headers      map[string]string
}

func (t requestHeaderTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header = request.Header.Clone()
	if request.Header == nil {
		request.Header = make(http.Header)
	}

	if t.apiKeyHeader != "" {
		apiKey, err := apiKeyFromRequestHeaders(request.Header)
		if err != nil {
			return nil, err
		}
		request.Header.Del("Authorization")
		request.Header.Del("X-API-Key")
		request.Header.Set(t.apiKeyHeader, apiKey)
	}
	for name, value := range t.headers {
		request.Header.Set(name, value)
	}
	return t.next.RoundTrip(request)
}

func apiKeyFromRequestHeaders(headers http.Header) (string, error) {
	authorization := headers.Get("Authorization")
	apiKey := headers.Get("X-API-Key")
	if authorization != "" && apiKey != "" {
		return "", errors.New("custom provider request has multiple API key headers")
	}
	if authorization != "" {
		const bearerPrefix = "Bearer "
		if !strings.HasPrefix(authorization, bearerPrefix) {
			return "", errors.New("custom provider request uses an unsupported authorization scheme")
		}
		apiKey = strings.TrimPrefix(authorization, bearerPrefix)
	}
	if apiKey == "" {
		return "", errors.New("custom provider request has no API key")
	}
	return apiKey, nil
}
