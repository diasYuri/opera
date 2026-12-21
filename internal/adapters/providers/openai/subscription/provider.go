package subscription

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	providercatalog "github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/openai"
)

// Provider reuses Y's Responses mapping, with an account-specific catalog and
// strict endpoint routing. Subscription credentials never reach custom base URLs.
type Provider struct {
	providers.Provider
	lookup func(context.Context, string) (string, error)
	http   *http.Client
}

func NewProvider(lookup func(context.Context, string) (string, error)) *Provider {
	return NewProviderWithTransport(lookup, http.DefaultTransport)
}

func NewProviderWithTransport(lookup func(context.Context, string) (string, error), transport http.RoundTripper) *Provider {
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := &http.Client{Transport: routeTransport{transport}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Provider{Provider: openai.New(openai.WithEnvLookup(func(string) string { return "" }), openai.WithHTTPClient(client), openai.WithRetryPolicy(providers.RetryPolicy{})), lookup: lookup, http: client}
}

func (*Provider) ID() string { return ProviderID }
func (*Provider) CountTokens(ctx context.Context, _ string, input ai.Context) (int64, error) {
	return providers.EstimateTokens(input), ctx.Err()
}

func (p *Provider) Models(ctx context.Context) ([]ai.Model, error) {
	if p.lookup == nil {
		return nil, errors.New("ChatGPT model catalog requires an authenticated account")
	}
	token, err := p.lookup(ctx, ProviderID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resource+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, errors.New("ChatGPT model catalog unavailable")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("ChatGPT model catalog failed (HTTP %d); check subscription access or sign in again", resp.StatusCode)
	}
	var catalog struct {
		Models *[]struct {
			Slug             string `json:"slug"`
			DisplayName      string `json:"display_name"`
			Visibility       string `json:"visibility"`
			ContextWindow    int64  `json:"context_window"`
			MaxContextLength int64  `json:"max_context_length"`
			MaxOutputTokens  int64  `json:"max_output_tokens"`
		} `json:"models"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&catalog) != nil || catalog.Models == nil {
		return nil, errors.New("invalid ChatGPT model catalog")
	}
	models := []ai.Model{}
	for _, m := range *catalog.Models {
		if m.Visibility == "list" && m.Slug != "" {
			ctxWindow := m.ContextWindow
			if ctxWindow <= 0 {
				ctxWindow = m.MaxContextLength
			}
			maxOut := m.MaxOutputTokens
			if ctxWindow <= 0 || maxOut <= 0 {
				if known := providercatalog.LookupKnownModel(ProviderID, m.Slug); known.ContextWindow > 0 {
					if ctxWindow <= 0 {
						ctxWindow = known.ContextWindow
					}
					if maxOut <= 0 {
						maxOut = known.MaxTokens
					}
				}
			}
			models = append(models, ai.Model{
				ID:            m.Slug,
				Name:          m.DisplayName,
				Provider:      ProviderID,
				API:           "openai-responses",
				BaseURL:       resource,
				ContextWindow: ctxWindow,
				MaxTokens:     maxOut,
				Reasoning:     p.Capabilities(m.Slug).Reasoning,
				Input:         []ai.InputKind{ai.InputText, ai.InputImage},
				Capabilities:  ai.ModelCapabilities{StructuredOutput: p.Capabilities(m.Slug).StructuredOutput},
			})
		}
	}
	return models, nil
}

func (p *Provider) DiscoverModelMetadata(ctx context.Context, modelID string) (ai.Model, bool) {
	listed, err := p.Models(ctx)
	if err != nil {
		return ai.Model{}, false
	}
	return providercatalog.MatchDiscoveredModel(listed, modelID)
}

func (p *Provider) Stream(ctx context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	state := &streamState{}
	ctx = context.WithValue(ctx, streamStateKey{}, state)
	req.Model.BaseURL = resource
	if req.Options.Reasoning != "" && req.Options.Reasoning != ai.ThinkingOff {
		req.Model.Reasoning = p.Capabilities(req.Model.ID).Reasoning
	}
	if req.Options.APIKey == "" && p.lookup != nil {
		token, err := p.lookup(ctx, ProviderID)
		if err != nil {
			return nil, err
		}
		req.Options.APIKey = token
	}
	stream, err := p.Provider.Stream(ctx, req)
	if err != nil {
		if apiErr := state.httpError(); apiErr != nil {
			return nil, apiErr
		}
		return nil, err
	}
	return &completedStream{EventStream: stream, readSlot: make(chan struct{}, 1), state: state}, nil
}

type routeTransport struct{ base http.RoundTripper }

func (t routeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	allowed := req.Method == "GET" && req.URL.Path == "/v1/models" || req.Method == "POST" && req.URL.Path == "/v1/responses"
	if req.URL.Scheme != "https" || req.URL.Host != "api.openai.com" || req.URL.User != nil || !allowed {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("unsupported ChatGPT subscription route")
	}
	if req.Method == http.MethodPost {
		if err := subscriptionBody(req); err != nil {
			return nil, err
		}
	}
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp.StatusCode != http.StatusOK {
		failure := sanitizeErrorResponse(resp)
		if state, ok := req.Context().Value(streamStateKey{}).(*streamState); ok {
			requestID := resp.Header.Get("x-request-id")
			if requestID == "" {
				requestID = resp.Header.Get("openai-request-id")
			}
			state.setHTTP(failure, resp.StatusCode, requestID)
		}
	}
	if err == nil && resp.StatusCode == http.StatusOK && req.Method == http.MethodPost {
		if state, ok := req.Context().Value(streamStateKey{}).(*streamState); ok {
			requestID := resp.Header.Get("x-request-id")
			if requestID == "" {
				requestID = resp.Header.Get("openai-request-id")
			}
			state.setHTTP(apiFailure{}, resp.StatusCode, requestID)
			resp.Body = &observedBody{ReadCloser: resp.Body, state: state}
		}
	}
	return resp, err
}

type completedStream struct {
	providers.EventStream
	mu       sync.Mutex
	readSlot chan struct{}
	terminal bool
	closed   bool
	state    *streamState
}

// ErrStructuredRefusal marks a provider refusal event separately from an
// ordinary text response. The provider's refusal text is intentionally not
// copied into the error.
var ErrStructuredRefusal error = structuredRefusalError{}

type structuredRefusalError struct{}

func (structuredRefusalError) Error() string           { return "ChatGPT provider returned a structured refusal" }
func (structuredRefusalError) StructuredRefusal() bool { return true }

func (s *completedStream) Next(ctx context.Context) (ai.Event, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, providers.ErrStreamClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case s.readSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.readSlot }()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, providers.ErrStreamClosed
	}
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.terminal {
		s.mu.Unlock()
		return nil, io.EOF
	}
	s.mu.Unlock()
	event, err := s.EventStream.Next(ctx)
	s.mu.Lock()
	closed = s.closed
	s.mu.Unlock()
	if closed {
		return nil, providers.ErrStreamClosed
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, s.finish(err, false)
		}
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		outcome, _ := s.state.result()
		if outcome == streamOutcomeFailed {
			return nil, s.state.streamError()
		}
		if readErr := s.state.readError(); readErr != nil {
			return nil, readErr
		}
		return nil, err
	}
	if _, ok := event.(ai.StopEvent); ok {
		if err := s.finish(nil, true); err != nil {
			return nil, err
		}
		return event, nil
	}
	if _, ok := event.(ai.ErrorEvent); ok {
		if callerErr := ctx.Err(); callerErr != nil {
			return nil, callerErr
		}
		if !s.markTerminal() {
			return nil, providers.ErrStreamClosed
		}
		outcome, _ := s.state.result()
		switch outcome {
		case streamOutcomeFailed:
			return nil, s.state.streamError()
		case streamOutcomeIncomplete:
			return nil, errors.New("ChatGPT response.incomplete: generation did not complete")
		default:
			if readErr := s.state.readError(); readErr != nil {
				return nil, readErr
			}
			return nil, errors.New("ChatGPT stream interrupted before response.completed")
		}
	}
	return event, nil
}

func (s *completedStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	return s.EventStream.Close()
}

func (s *completedStream) finish(streamErr error, sdkDeliveredCompletion bool) error {
	outcome, refusal := s.state.result()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return providers.ErrStreamClosed
	}
	s.terminal = true
	s.mu.Unlock()
	switch outcome {
	case streamOutcomeCompleted:
		if refusal {
			if !sdkDeliveredCompletion {
				return errors.New("ChatGPT stream interrupted before response.completed")
			}
			return ErrStructuredRefusal
		}
		return streamErr
	case streamOutcomeIncomplete:
		return errors.New("ChatGPT response.incomplete: generation did not complete")
	case streamOutcomeFailed:
		return s.state.streamError()
	default:
		return errors.New("ChatGPT stream interrupted before response.completed")
	}
}

func (s *completedStream) markTerminal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.terminal = true
	return true
}

type streamStateKey struct{}

type streamOutcome uint8

const (
	streamOutcomeUnknown streamOutcome = iota
	streamOutcomeCompleted
	streamOutcomeIncomplete
	streamOutcomeFailed
	streamOutcomeUnconfirmed
)

type streamState struct {
	mu                sync.Mutex
	failure           apiFailure
	status            int
	requestID         string
	readErr           error
	outcome           streamOutcome
	structuredRefusal bool
}

func (s *streamState) setHTTP(failure apiFailure, status int, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failure, s.status, s.requestID = failure, status, id
}
func (s *streamState) httpError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status < 400 {
		return nil
	}
	message := failureMessage(s.failure, s.status, s.requestID)
	if s.status >= 400 && s.status < 500 && s.status != 401 && s.status != 403 && s.status != 413 && s.status != 429 {
		return &APIError{StatusCode: s.status, Type: s.failure.Type, Code: s.failure.Code, Param: s.failure.Param, Message: s.failure.Message, RequestID: s.requestID}
	}
	return providers.ClassifyHTTPError(ProviderID, s.status, 0, message, errors.New(message))
}

func (s *streamState) streamError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outcome == streamOutcomeFailed {
		return errors.New(failureMessage(s.failure, s.status, s.requestID))
	}
	if s.readErr != nil {
		return s.readErr
	}
	return errors.New(failureMessage(s.failure, s.status, s.requestID))
}
func (s *streamState) setReadError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readErr == nil {
		s.readErr = sanitizedStreamReadError(err)
	}
}

func sanitizedStreamReadError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errors.New("ChatGPT stream read failed")
	}
}

func (s *streamState) observeEvent(event observedEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outcome != streamOutcomeUnknown {
		return
	}
	if event.hasStructuredRefusal() {
		s.structuredRefusal = true
	}
	switch event.Type {
	case "response.completed":
		switch event.Response.Status {
		case "", "completed":
			s.outcome = streamOutcomeCompleted
		case "incomplete":
			s.outcome = streamOutcomeIncomplete
		case "failed":
			s.outcome = streamOutcomeFailed
			s.failure = event.Response.Error
		default:
			s.outcome = streamOutcomeUnconfirmed
		}
	case "response.incomplete":
		s.outcome = streamOutcomeIncomplete
	case "response.failed", "error":
		s.outcome = streamOutcomeFailed
		s.failure = event.failure()
	}
}

func (s *streamState) result() (streamOutcome, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outcome, s.structuredRefusal
}

func (s *streamState) readError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readErr
}

type observedBody struct {
	io.ReadCloser
	state   *streamState
	pending []byte
	data    []byte
	hasData bool
	done    bool
}

type observedEvent struct {
	Type    string     `json:"type"`
	Code    string     `json:"code"`
	Param   string     `json:"param"`
	Message string     `json:"message"`
	Error   apiFailure `json:"error"`
	Part    struct {
		Type string `json:"type"`
	} `json:"part"`
	Item struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
		} `json:"content"`
	} `json:"item"`
	Response struct {
		Status string     `json:"status"`
		Error  apiFailure `json:"error"`
		Output []struct {
			Content []struct {
				Type string `json:"type"`
			} `json:"content"`
		} `json:"output"`
	} `json:"response"`
}

func (e observedEvent) hasStructuredRefusal() bool {
	if e.Type == "response.refusal.delta" || e.Type == "response.refusal.done" || e.Part.Type == "refusal" || e.Item.Type == "refusal" {
		return true
	}
	for _, content := range e.Item.Content {
		if content.Type == "refusal" {
			return true
		}
	}
	for _, item := range e.Response.Output {
		for _, content := range item.Content {
			if content.Type == "refusal" {
				return true
			}
		}
	}
	return false
}

func (e observedEvent) failure() apiFailure {
	failure := e.Response.Error
	if failure.Type == "" && failure.Code == "" && failure.Param == "" && failure.Message == "" {
		failure = e.Error
	}
	if failure.Type == "" && failure.Code == "" && failure.Param == "" && failure.Message == "" {
		failure = apiFailure{Code: e.Code, Param: e.Param, Message: e.Message}
	}
	failure.Message = sanitizeProviderErrorMessage(failure.Message)
	return failure
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.pending = append(b.pending, p[:n]...)
		if observeErr := b.observeLines(); observeErr != nil {
			b.state.setReadError(observeErr)
			return n, observeErr
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		b.state.setReadError(err)
	}
	return n, err
}

func (b *observedBody) observeLines() error {
	for {
		if b.done {
			b.pending = nil
			return nil
		}
		index := bytes.IndexByte(b.pending, '\n')
		if index < 0 {
			if len(b.pending) > 1<<20 {
				return errors.New("ChatGPT stream event exceeds size limit")
			}
			return nil
		}
		line := bytes.TrimSuffix(b.pending[:index], []byte("\r"))
		b.pending = b.pending[index+1:]
		if len(line) == 0 {
			b.dispatchEvent()
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, hasColon := bytes.Cut(line, []byte(":"))
		if !hasColon {
			value = nil
		}
		value = bytes.TrimPrefix(value, []byte(" "))
		if bytes.Equal(field, []byte("data")) {
			if b.hasData {
				b.data = append(b.data, '\n')
			}
			b.data = append(b.data, value...)
			b.hasData = true
			if len(b.data) > 1<<20 {
				return errors.New("ChatGPT stream event exceeds size limit")
			}
		}
	}
}

func (b *observedBody) dispatchEvent() {
	if b.hasData {
		if bytes.Equal(bytes.TrimSpace(b.data), []byte("[DONE]")) {
			b.done = true
		} else {
			var event observedEvent
			if json.Unmarshal(b.data, &event) == nil {
				b.state.observeEvent(event)
			}
		}
	}
	b.data = b.data[:0]
	b.hasData = false
}

func subscriptionError(code string) error {
	switch code {
	case "subscription_sharing_usage_limit_exceeded":
		return errors.New("ChatGPT plan usage limit reached; review https://chatgpt.com/settings/usage")
	case "subscription_sharing_user_not_eligible":
		return errors.New("ChatGPT plan usage unavailable for this account or workspace")
	case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		return errors.New("ChatGPT plan usage temporarily unavailable; retry later")
	case "subscription_sharing_unsupported_capability":
		return errors.New("ChatGPT plan does not support a requested capability")
	default:
		return errors.New("ChatGPT inference failed")
	}
}

// Keep the compiler checking the adapter's interface as Y evolves.
var _ providers.Provider = (*Provider)(nil)
