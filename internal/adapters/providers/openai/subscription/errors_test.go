package subscription

import (
	"strings"
	"testing"
)

func TestSanitizeProviderErrorMessageRedactsSensitiveTextAndBoundsOutput(t *testing.T) {
	message := "\x1b[31mInvalid input for \"" + strings.Repeat("private prompt ", 5) + "\"; Authorization: Bearer private-token-echo; api_key=sk-proj-0123456789abcdef; user=agent@example.com\x1b[0m " + strings.Repeat("x", maxProviderErrorDetail+80)
	got := sanitizeProviderErrorMessage(message)
	for _, value := range []string{"private prompt", "private-token-echo", "sk-proj-0123456789abcdef", "agent@example.com", "\x1b"} {
		if strings.Contains(got, value) {
			t.Errorf("sanitized provider detail contains %q: %q", value, got)
		}
	}
	if !strings.Contains(got, "[truncated]") || len(got) > maxProviderErrorDetail {
		t.Fatalf("provider detail was not bounded: length=%d message=%q", len(got), got)
	}
}

func TestObservedEventPreservesSanitizedMessageWithoutCode(t *testing.T) {
	event := observedEvent{Type: "response.failed"}
	event.Response.Error = apiFailure{Message: "Unsupported field 'tools[0].strict'; api_key=private-token-echo"}

	got := failureMessage(event.failure(), 0, "")
	if !strings.Contains(got, "Unsupported field 'tools[0].strict'") || strings.Contains(got, "private-token-echo") {
		t.Fatalf("stream failure lost diagnostics or leaked a credential: %q", got)
	}
}
