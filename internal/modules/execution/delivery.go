package execution

import (
	"bytes"
	"encoding/json"
	"errors"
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
	delivery, diagnostic := validateStructuredDelivery(result)
	if diagnostic != "" {
		return "invalid"
	}
	return delivery.Status
}

func validateStructuredDelivery(result Result) (structuredDelivery, string) {
	var delivery structuredDelivery
	raw := result.StructuredOutput
	if len(bytes.TrimSpace(raw)) == 0 && strings.HasPrefix(strings.TrimSpace(result.Text), "{") {
		raw = json.RawMessage(strings.TrimSpace(result.Text))
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return delivery, "Return one JSON object with status, summary, findings and evidence."
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return delivery, "Return one valid JSON object with status, summary, findings and evidence."
	}
	for _, field := range []string{"status", "summary", "findings", "evidence"} {
		if len(fields[field]) == 0 {
			return delivery, "Include the required field " + field + "."
		}
	}
	if len(fields) != 4 {
		return delivery, "Use only status, summary, findings and evidence. Put other details in summary or evidence."
	}
	if json.Unmarshal(fields["status"], &delivery.Status) != nil || delivery.Status != "ready_for_review" && delivery.Status != "partial" && delivery.Status != "blocked" {
		return delivery, "Set status to ready_for_review, partial or blocked."
	}
	if json.Unmarshal(fields["summary"], &delivery.Summary) != nil || strings.TrimSpace(delivery.Summary) == "" || !validDeliveryText(delivery.Summary) {
		return delivery, "Set summary to a non-empty string of at most 4096 bytes without unsupported control characters."
	}
	if json.Unmarshal(fields["findings"], &delivery.Findings) != nil || delivery.Findings == nil || !validDeliveryTextSlice(delivery.Findings) {
		return delivery, "Set findings to an array of up to 64 non-empty strings of at most 4096 bytes each. Use [] when there are no findings."
	}
	if json.Unmarshal(fields["evidence"], &delivery.Evidence) != nil || delivery.Evidence == nil || !validDeliveryTextSlice(delivery.Evidence) {
		return delivery, "Set evidence to an array of up to 64 non-empty strings of at most 4096 bytes each. Describe each item as text."
	}
	if delivery.Status != "blocked" && len(delivery.Evidence) == 0 {
		return delivery, "Include at least one evidence string for ready_for_review or partial."
	}
	return delivery, ""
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
