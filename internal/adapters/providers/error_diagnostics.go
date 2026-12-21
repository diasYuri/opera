package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/diasYuri/y/pkg/ai"
	yproviders "github.com/diasYuri/y/pkg/providers"
)

const (
	maxProviderErrorDetail = 768
	maxProviderErrorBody   = 64 << 10
)

var (
	providerANSISequence    = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]")
	providerCredentialValue = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:api[_-]?key|password|secret|token|authorization)[a-z0-9_.-]*\s*[:=]\s*)(?:"[^"]*"|'[^']*'|[^\s,;]+)`)
	providerBearerToken     = regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/-]+=*`)
	providerAccessToken     = regexp.MustCompile(`(?i)\b(?:sk-(?:proj-)?|sk_live_|gh[pousr]_|github_pat_|xox[baprs]-|AIza)[a-z0-9_-]{8,}\b`)
	providerJWT             = regexp.MustCompile(`\beyJ[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}(?:\.[a-zA-Z0-9_-]{8,})?\b`)
	providerEmail           = regexp.MustCompile(`(?i)\b[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}\b`)
	providerQuotedText      = regexp.MustCompile(`"[^"\r\n]{48,}"|'[^'\r\n]{48,}'`)
)

func SanitizeProviderErrorDetail(message string) string {
	if detail, ok := extractProviderErrorDetail(message); ok {
		message = detail
	}
	message = strings.ToValidUTF8(message, "\uFFFD")
	message = providerANSISequence.ReplaceAllString(message, "")
	message = providerQuotedText.ReplaceAllString(message, `[redacted text]`)
	message = providerBearerToken.ReplaceAllString(message, "Bearer [REDACTED]")
	message = providerAccessToken.ReplaceAllString(message, "[REDACTED]")
	message = providerJWT.ReplaceAllString(message, "[REDACTED]")
	message = providerEmail.ReplaceAllString(message, "[REDACTED_EMAIL]")
	message = providerCredentialValue.ReplaceAllString(message, "${1}[REDACTED]")
	message = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, message)
	message = strings.Join(strings.Fields(message), " ")
	if len(message) > maxProviderErrorDetail {
		const suffix = " [truncated]"
		limit := maxProviderErrorDetail - len(suffix)
		for limit > 0 && !utf8.RuneStart(message[limit]) {
			limit--
		}
		message = message[:limit] + suffix
	}
	return strings.TrimSpace(message)
}

func WithErrorDiagnosticsClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	base := copy.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	if _, ok := base.(errorDiagnosticsTransport); !ok {
		copy.Transport = errorDiagnosticsTransport{base: base}
	}
	return &copy
}

func WithErrorDiagnostics(provider yproviders.Provider) yproviders.Provider {
	if provider == nil {
		return nil
	}
	if _, ok := provider.(errorDiagnosticsProvider); ok {
		return provider
	}
	return errorDiagnosticsProvider{Provider: provider}
}

type errorDiagnosticsTransport struct {
	base http.RoundTripper
}

func (t errorDiagnosticsTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil || response == nil || response.StatusCode < http.StatusBadRequest {
		return response, err
	}
	if response.Body == nil {
		response.Body = http.NoBody
	}
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, maxProviderErrorBody+1))
	_ = response.Body.Close()
	requestID := providerRequestID(response.Header)
	body := providerErrorResponseBody(response.StatusCode, requestID, raw, readErr)
	response.Body = io.NopCloser(bytes.NewReader(body))
	response.ContentLength = int64(len(body))
	if response.Header == nil {
		response.Header = make(http.Header)
	}
	response.Header.Del("Content-Encoding")
	response.Header.Set("Content-Length", fmt.Sprint(len(body)))
	response.Header.Set("Content-Type", "application/json")
	return response, nil
}

func (t errorDiagnosticsTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func providerErrorResponseBody(status int, requestID string, raw []byte, readErr error) []byte {
	root := map[string]any{}
	parsed := readErr == nil && len(raw) <= maxProviderErrorBody && json.Unmarshal(raw, &root) == nil
	fields := providerErrorFields{}
	if parsed {
		fields = findProviderErrorFields(root)
	}
	if !parsed {
		detail := ""
		switch {
		case readErr != nil:
			detail = "provider error response could not be read"
		case len(raw) > maxProviderErrorBody:
			detail = "provider error response exceeded 64 KiB"
		default:
			detail = SanitizeProviderErrorDetail(string(raw))
		}
		fields.message = detail
		root = map[string]any{"error": map[string]any{"message": detail}}
	}
	if requestID != "" {
		fields.requestID = requestID
	}
	message := formatProviderErrorMessage(status, fields)
	if parsed {
		safe := safeProviderErrorJSON(root, status, requestID)
		if safeRoot, ok := safe.(map[string]any); ok {
			ensureProviderErrorMessage(safeRoot, message)
			if encoded, err := json.Marshal(safeRoot); err == nil {
				return encoded
			}
		}
	}
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"message": message}})
	return encoded
}

func ensureProviderErrorMessage(root map[string]any, message string) {
	errorValue, ok := root["error"].(map[string]any)
	if !ok {
		errorValue = map[string]any{}
		root["error"] = errorValue
	}
	errorValue["message"] = message
}

func safeProviderErrorJSON(value any, status int, requestID string) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any)
		for key, child := range typed {
			switch key {
			case "error":
				out[key] = safeProviderErrorJSON(child, status, requestID)
			case "type", "code", "param", "status", "request_id", "requestId":
				if safe, ok := safeProviderErrorScalar(child); ok {
					out[key] = safe
				}
			case "message", "detail", "description", "reason":
				if text, ok := child.(string); ok {
					out[key] = formatProviderErrorMessage(status, providerErrorFields{message: text, requestID: requestID})
				}
			}
		}
		return out
	case string:
		return map[string]any{"message": formatProviderErrorMessage(status, providerErrorFields{message: typed, requestID: requestID})}
	default:
		return map[string]any{}
	}
}

func safeProviderErrorScalar(value any) (any, bool) {
	switch typed := value.(type) {
	case string:
		if field := providerDiagnosticField(typed); field != "" {
			return field, true
		}
	case float64, json.Number, bool:
		return typed, true
	}
	return nil, false
}

func providerRequestID(header http.Header) string {
	for _, name := range []string{"x-request-id", "openai-request-id", "request-id", "anthropic-request-id", "x-goog-request-id"} {
		if id := providerDiagnosticField(header.Get(name)); id != "" {
			return id
		}
	}
	return ""
}

type providerErrorFields struct {
	typeName  string
	code      string
	param     string
	status    string
	message   string
	requestID string
}

func findProviderErrorFields(root map[string]any) providerErrorFields {
	value := any(root)
	if errValue, ok := root["error"]; ok {
		value = errValue
	}
	fields := providerErrorFields{}
	if object, ok := value.(map[string]any); ok {
		fields.typeName, _ = object["type"].(string)
		fields.code = providerErrorString(object["code"])
		fields.param, _ = object["param"].(string)
		fields.status = providerErrorString(object["status"])
		fields.message, _ = object["message"].(string)
		if fields.message == "" {
			fields.message, _ = object["detail"].(string)
		}
		if fields.message == "" {
			fields.message, _ = object["description"].(string)
		}
		fields.requestID = providerErrorString(object["request_id"])
		if fields.requestID == "" {
			fields.requestID = providerErrorString(object["requestId"])
		}
	} else if message, ok := value.(string); ok {
		fields.message = message
	}
	if fields.message == "" {
		fields.message, _ = root["message"].(string)
	}
	if fields.typeName == "" {
		fields.typeName, _ = root["type"].(string)
	}
	if fields.requestID == "" {
		fields.requestID = providerErrorString(root["request_id"])
	}
	if fields.requestID == "" {
		fields.requestID = providerErrorString(root["requestId"])
	}
	return fields
}

func providerErrorString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		return fmt.Sprint(typed)
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}

func formatProviderErrorMessage(status int, fields providerErrorFields) string {
	parts := []string{fmt.Sprintf("HTTP %d", status)}
	if id := providerDiagnosticField(fields.requestID); id != "" {
		parts = append(parts, "request="+id)
	}
	if value := providerDiagnosticField(fields.typeName); value != "" {
		parts = append(parts, "type="+value)
	}
	if value := providerDiagnosticField(fields.code); value != "" {
		parts = append(parts, "code="+value)
	}
	if value := providerDiagnosticField(fields.param); value != "" {
		parts = append(parts, "param="+value)
	}
	if value := providerDiagnosticField(fields.status); value != "" {
		parts = append(parts, "status="+value)
	}
	if detail := sanitizeProviderErrorText(fields.message); detail != "" {
		parts = append(parts, "detail="+detail)
	}
	return SanitizeProviderErrorDetail(strings.Join(parts, "; "))
}

func providerDiagnosticField(value string) string {
	if len(value) == 0 || len(value) > 160 {
		return ""
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-.[]:/", r) {
			continue
		}
		return ""
	}
	return value
}

func sanitizeProviderErrorText(message string) string {
	if detail, ok := extractProviderErrorDetail(message); ok {
		message = detail
	}
	return SanitizeProviderErrorDetail(message)
}

func extractProviderErrorDetail(message string) (string, bool) {
	start, end := strings.IndexByte(message, '{'), strings.LastIndexByte(message, '}')
	if start < 0 || end <= start {
		return "", false
	}
	var root map[string]any
	if json.Unmarshal([]byte(message[start:end+1]), &root) != nil {
		return "", false
	}
	fields := findProviderErrorFields(root)
	parts := make([]string, 0, 5)
	if value := providerDiagnosticField(fields.typeName); value != "" {
		parts = append(parts, "type="+value)
	}
	if value := providerDiagnosticField(fields.code); value != "" {
		parts = append(parts, "code="+value)
	}
	if value := providerDiagnosticField(fields.param); value != "" {
		parts = append(parts, "param="+value)
	}
	if value := providerDiagnosticField(fields.status); value != "" {
		parts = append(parts, "status="+value)
	}
	if detail := strings.TrimSpace(fields.message); detail != "" {
		parts = append(parts, "detail="+detail)
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "; "), true
}

type errorDiagnosticsProvider struct {
	yproviders.Provider
}

func (p errorDiagnosticsProvider) Unwrap() yproviders.Provider { return p.Provider }

func (p errorDiagnosticsProvider) Models(ctx context.Context) ([]ai.Model, error) {
	models, err := p.Provider.Models(ctx)
	return models, sanitizeProviderError(err)
}

func (p errorDiagnosticsProvider) Stream(ctx context.Context, request yproviders.StreamRequest) (yproviders.EventStream, error) {
	stream, err := p.Provider.Stream(ctx, request)
	if err != nil {
		return nil, sanitizeProviderError(err)
	}
	if stream == nil {
		return nil, nil
	}
	return errorDiagnosticsStream{EventStream: stream}, nil
}

func (p errorDiagnosticsProvider) CountTokens(ctx context.Context, model string, input ai.Context) (int64, error) {
	tokens, err := p.Provider.CountTokens(ctx, model, input)
	return tokens, sanitizeProviderError(err)
}

func (p errorDiagnosticsProvider) Close() error {
	return sanitizeProviderError(p.Provider.Close())
}

type errorDiagnosticsStream struct {
	yproviders.EventStream
}

func (s errorDiagnosticsStream) Next(ctx context.Context) (ai.Event, error) {
	event, err := s.EventStream.Next(ctx)
	if err != nil {
		return nil, sanitizeProviderError(err)
	}
	switch typed := event.(type) {
	case ai.ErrorEvent:
		typed.Code = SanitizeProviderErrorDetail(typed.Code)
		typed.Err = sanitizeProviderError(typed.Err)
		typed.Message = SanitizeProviderErrorDetail(typed.Message)
		if typed.Message == "" && typed.Err != nil {
			typed.Message = typed.Err.Error()
		}
		return typed, nil
	case *ai.ErrorEvent:
		if typed == nil {
			return event, nil
		}
		copy := *typed
		copy.Code = SanitizeProviderErrorDetail(copy.Code)
		copy.Err = sanitizeProviderError(copy.Err)
		copy.Message = SanitizeProviderErrorDetail(copy.Message)
		if copy.Message == "" && copy.Err != nil {
			copy.Message = copy.Err.Error()
		}
		return &copy, nil
	default:
		return event, nil
	}
}

func (s errorDiagnosticsStream) Close() error {
	return sanitizeProviderError(s.EventStream.Close())
}

func sanitizeProviderError(err error) error {
	if err == nil {
		return nil
	}
	message := SanitizeProviderErrorDetail(err.Error())
	if message == err.Error() {
		return err
	}
	return sanitizedProviderError{message: message, cause: err}
}

type sanitizedProviderError struct {
	message string
	cause   error
}

func (e sanitizedProviderError) Error() string { return e.message }
func (e sanitizedProviderError) Unwrap() error { return e.cause }

var _ yproviders.Provider = errorDiagnosticsProvider{}
var _ yproviders.EventStream = errorDiagnosticsStream{}
