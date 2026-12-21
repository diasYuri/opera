package providers

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/diasYuri/y/pkg/ai"
)

type eventReader struct {
	next func(context.Context) (ai.Event, error)
}

func (r eventReader) Next(ctx context.Context) (ai.Event, error) { return r.next(ctx) }
func (eventReader) Close() error                                 { return nil }

func TestIdleTimeoutStreamRenewsDeadlineAfterEachEvent(t *testing.T) {
	var first context.Context
	underlying := eventReader{next: func(ctx context.Context) (ai.Event, error) {
		if first == nil {
			first = ctx
			return ai.TextDelta{Text: "active"}, nil
		}
		if ctx == first || ctx.Err() != nil || first.Err() != context.Canceled {
			t.Fatal("next read did not receive a fresh context after releasing the previous one")
		}
		return nil, io.EOF
	}}
	stream := idleTimeoutStream{EventStream: underlying, idleTimeout: time.Second}
	if _, err := stream.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Next(t.Context()); !errors.Is(err, io.EOF) {
		t.Fatalf("terminal stream result = %v, want EOF", err)
	}
}

func TestIdleTimeoutStreamPreservesCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream := idleTimeoutStream{
		EventStream: eventReader{next: func(waitCtx context.Context) (ai.Event, error) {
			cancel()
			return nil, waitCtx.Err()
		}},
		idleTimeout: time.Second,
	}
	if _, err := stream.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stream result = %v, want context.Canceled", err)
	}
}
