package providers

import (
	"context"
	"errors"
	"time"

	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

func WithStreamIdleTimeout(provider providers.Provider, idleTimeout time.Duration) providers.Provider {
	return idleTimeoutProvider{Provider: provider, idleTimeout: idleTimeout}
}

type idleTimeoutProvider struct {
	providers.Provider
	idleTimeout time.Duration
}

func (p idleTimeoutProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	stream, err := p.Provider.Stream(ctx, request)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, providerTimeout("provider request deadline exceeded")
		}
		return nil, err
	}
	return idleTimeoutStream{EventStream: stream, idleTimeout: p.idleTimeout}, nil
}

type idleTimeoutStream struct {
	providers.EventStream
	idleTimeout time.Duration
}

func (s idleTimeoutStream) Next(ctx context.Context) (ai.Event, error) {
	waitCtx, cancel := context.WithTimeout(ctx, s.idleTimeout)
	defer cancel()
	event, err := s.EventStream.Next(waitCtx)
	if callerErr := ctx.Err(); callerErr != nil {
		return nil, callerErr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if waitCtx.Err() == context.DeadlineExceeded {
			return nil, providerTimeout("provider stream idle timeout after " + s.idleTimeout.String() + " without an event")
		}
		return nil, providerTimeout("provider stream deadline exceeded")
	}
	return event, err
}

type providerTimeout string

func (e providerTimeout) Error() string { return string(e) }
func (providerTimeout) Temporary() bool { return true }
