package execution

import (
	"errors"
	"sort"
	"strconv"
	"time"
)

type DelegationMeasurementInterval struct {
	NodeID       string        `json:"node_id"`
	Attempt      uint64        `json:"attempt"`
	Start        time.Duration `json:"start"`
	End          time.Duration `json:"end"`
	InputTokens  int64         `json:"input_tokens"`
	OutputTokens int64         `json:"output_tokens"`
	Accepted     bool          `json:"accepted"`
}

type DelegationMeasurementScenario struct {
	Elapsed      time.Duration                   `json:"elapsed"`
	Wait         time.Duration                   `json:"wait"`
	InputTokens  int64                           `json:"input_tokens,omitempty"`
	OutputTokens int64                           `json:"output_tokens,omitempty"`
	Assignments  []DelegationMeasurementInterval `json:"assignments"`
}

type DelegationScenarioMetrics struct {
	Elapsed             time.Duration `json:"elapsed"`
	Wait                time.Duration `json:"wait"`
	WorkSpan            time.Duration `json:"work_span"`
	Overlap             time.Duration `json:"overlap"`
	InputTokens         int64         `json:"input_tokens"`
	OutputTokens        int64         `json:"output_tokens"`
	TotalTokens         int64         `json:"total_tokens"`
	Assignments         int           `json:"assignments"`
	AcceptedAssignments int           `json:"accepted_assignments"`
	AcceptanceRate      float64       `json:"acceptance_rate"`
	Rework              int           `json:"rework"`
	MaxConcurrent       int           `json:"max_concurrent"`
}

type DelegationMeasurementComparison struct {
	Local            DelegationScenarioMetrics `json:"local"`
	Delegated        DelegationScenarioMetrics `json:"delegated"`
	ElapsedDelta     time.Duration             `json:"elapsed_delta"`
	WaitDelta        time.Duration             `json:"wait_delta"`
	OverlapDelta     time.Duration             `json:"overlap_delta"`
	TotalTokensDelta int64                     `json:"total_tokens_delta"`
	AcceptanceDelta  float64                   `json:"acceptance_delta"`
	ReworkDelta      int                       `json:"rework_delta"`
}

func CompareDelegationMeasurements(local, delegated DelegationMeasurementScenario) (DelegationMeasurementComparison, error) {
	localMetrics, err := measureDelegationScenario(local)
	if err != nil {
		return DelegationMeasurementComparison{}, err
	}
	delegatedMetrics, err := measureDelegationScenario(delegated)
	if err != nil {
		return DelegationMeasurementComparison{}, err
	}
	return DelegationMeasurementComparison{
		Local:            localMetrics,
		Delegated:        delegatedMetrics,
		ElapsedDelta:     delegatedMetrics.Elapsed - localMetrics.Elapsed,
		WaitDelta:        delegatedMetrics.Wait - localMetrics.Wait,
		OverlapDelta:     delegatedMetrics.Overlap - localMetrics.Overlap,
		TotalTokensDelta: delegatedMetrics.TotalTokens - localMetrics.TotalTokens,
		AcceptanceDelta:  delegatedMetrics.AcceptanceRate - localMetrics.AcceptanceRate,
		ReworkDelta:      delegatedMetrics.Rework - localMetrics.Rework,
	}, nil
}

func measureDelegationScenario(scenario DelegationMeasurementScenario) (DelegationScenarioMetrics, error) {
	if scenario.Elapsed < 0 || scenario.Wait < 0 || scenario.InputTokens < 0 || scenario.OutputTokens < 0 {
		return DelegationScenarioMetrics{}, errors.New("delegation measurement durations and token totals cannot be negative")
	}
	metrics := DelegationScenarioMetrics{Elapsed: scenario.Elapsed, Wait: scenario.Wait}
	assignments := make(map[string]bool)
	accepted := make(map[string]bool)
	latestAttempt := make(map[string]uint64)
	seenAttempts := make(map[string]bool)
	type intervalPoint struct {
		at    time.Duration
		delta int
	}
	points := make([]intervalPoint, 0, len(scenario.Assignments)*2)
	var first, last time.Duration
	for i, assignment := range scenario.Assignments {
		if assignment.NodeID == "" || assignment.Attempt == 0 || assignment.Start < 0 || assignment.End < assignment.Start || assignment.End > scenario.Elapsed {
			return DelegationScenarioMetrics{}, errors.New("delegation measurement interval has invalid identity or bounds")
		}
		if assignment.InputTokens < 0 || assignment.OutputTokens < 0 {
			return DelegationScenarioMetrics{}, errors.New("delegation measurement token counts cannot be negative")
		}
		assignments[assignment.NodeID] = true
		if assignment.Attempt >= latestAttempt[assignment.NodeID] {
			latestAttempt[assignment.NodeID] = assignment.Attempt
			accepted[assignment.NodeID] = assignment.Accepted
		}
		attemptKey := assignment.NodeID + ":" + strconv.FormatUint(assignment.Attempt, 10)
		if assignment.Attempt > 1 && !seenAttempts[attemptKey] {
			metrics.Rework++
		}
		seenAttempts[attemptKey] = true
		metrics.InputTokens += assignment.InputTokens
		metrics.OutputTokens += assignment.OutputTokens
		points = append(points, intervalPoint{at: assignment.Start, delta: 1}, intervalPoint{at: assignment.End, delta: -1})
		if i == 0 || assignment.Start < first {
			first = assignment.Start
		}
		if i == 0 || assignment.End > last {
			last = assignment.End
		}
	}
	metrics.TotalTokens = metrics.InputTokens + metrics.OutputTokens
	if scenario.InputTokens > 0 || scenario.OutputTokens > 0 {
		metrics.InputTokens = scenario.InputTokens
		metrics.OutputTokens = scenario.OutputTokens
		metrics.TotalTokens = metrics.InputTokens + metrics.OutputTokens
	}
	metrics.Assignments = len(assignments)
	for _, didAccept := range accepted {
		if didAccept {
			metrics.AcceptedAssignments++
		}
	}
	if metrics.Assignments > 0 {
		metrics.AcceptanceRate = float64(metrics.AcceptedAssignments) / float64(metrics.Assignments)
	}
	if len(points) == 0 {
		return metrics, nil
	}
	metrics.WorkSpan = last - first
	sort.Slice(points, func(i, j int) bool {
		if points[i].at == points[j].at {
			return points[i].delta < points[j].delta
		}
		return points[i].at < points[j].at
	})
	active := 0
	previous := points[0].at
	for i := 0; i < len(points); {
		at := points[i].at
		if at > previous && active > 1 {
			metrics.Overlap += at - previous
		}
		for i < len(points) && points[i].at == at {
			active += points[i].delta
			i++
		}
		if active > metrics.MaxConcurrent {
			metrics.MaxConcurrent = active
		}
		previous = at
	}
	return metrics, nil
}
