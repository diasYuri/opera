package execution

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

type structuredDelivery struct {
	Status   string   `json:"status"`
	Summary  string   `json:"summary"`
	Findings []string `json:"findings"`
	Evidence []string `json:"evidence"`
}

type structuredRefusalSignal interface {
	StructuredRefusal() bool
}

func classifyDelivery(result Result, status ChildStatus, runErr error, contractVersion uint8) string {
	if status == ChildCanceled {
		return "canceled"
	}
	if signal := new(structuredRefusalSignal); errors.As(runErr, signal) && (*signal).StructuredRefusal() {
		return "refused"
	}
	switch status {
	case ChildWaitingApproval:
		return "blocked"
	case ChildFailed:
		return "failure"
	case ChildInterrupted:
		return "blocked"
	case ChildCompleted:
		return classifyCompletedDelivery(result, contractVersion)
	default:
		return "in_progress"
	}
}

func classifyChildDelivery(child Child, contractVersion uint8) string {
	if child.DeliveryState == "refused" {
		return "refused"
	}
	if child.DeliveryContractVersion > contractVersion {
		contractVersion = child.DeliveryContractVersion
	}
	if contractVersion == 0 && child.DeliveryState != "" {
		return child.DeliveryState
	}
	return classifyDelivery(child.Outcome, child.Status, nil, contractVersion)
}

func classifyCompletedDelivery(result Result, contractVersion uint8) string {
	if contractVersion == 0 {
		if strings.TrimSpace(result.Text) != "" || len(bytes.TrimSpace(result.StructuredOutput)) != 0 {
			return "ready_for_review"
		}
		return "invalid"
	}
	raw := result.StructuredOutput
	if len(bytes.TrimSpace(raw)) == 0 && strings.HasPrefix(strings.TrimSpace(result.Text), "{") {
		raw = json.RawMessage(strings.TrimSpace(result.Text))
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return "invalid"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return "invalid"
	}
	for _, field := range []string{"status", "summary", "findings", "evidence"} {
		if len(fields[field]) == 0 {
			return "invalid"
		}
	}
	var delivery structuredDelivery
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&delivery); err != nil {
		return "invalid"
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return "invalid"
	}
	if delivery.Findings == nil || delivery.Evidence == nil || strings.TrimSpace(delivery.Summary) == "" || !validDeliveryText(delivery.Summary) || !validDeliveryTextSlice(delivery.Findings) || !validDeliveryTextSlice(delivery.Evidence) {
		return "invalid"
	}
	switch delivery.Status {
	case "ready_for_review", "partial":
		if len(delivery.Evidence) == 0 {
			return "invalid"
		}
		return delivery.Status
	case "blocked":
		return "blocked"
	default:
		return "invalid"
	}
}

func validDeliveryText(text string) bool {
	return len(text) <= 4096 && validDelegationText(text)
}

func validDeliveryTextSlice(values []string) bool {
	if len(values) > 64 {
		return false
	}
	for _, value := range values {
		if strings.TrimSpace(value) == "" || !validDeliveryText(value) {
			return false
		}
	}
	return true
}

func deliveryReviewable(state string) bool {
	return state == "ready_for_review" || state == "partial"
}
