package main

import (
	"bytes"
	"math"
	"os"
	"strings"
	"testing"
)

func TestEvaluateSizingSyntheticFixture(t *testing.T) {
	data, err := os.ReadFile("../testdata/sizing-eval/synthetic.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluateSizingJSONL(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if report.SchemaVersion != sizingEvaluationSchemaVersion || len(report.Cases) != 3 {
		t.Fatalf("unexpected report shape: %+v", report)
	}
	cases := make(map[string]sizingCaseComparison, len(report.Cases))
	for _, comparison := range report.Cases {
		cases[comparison.CaseID] = comparison
	}

	first := cases["evidence-followup"]
	if first.CaseID != "evidence-followup" || *first.TurnsAfterEvidence.Baseline != 2 || *first.TurnsAfterEvidence.Candidate != 1 || *first.TurnsAfterEvidence.Delta != -1 {
		t.Fatalf("unexpected turn comparison: %+v", first.TurnsAfterEvidence)
	}
	if *first.TokensAfterCorrectAnswer.Baseline != 120 || *first.TokensAfterCorrectAnswer.Candidate != 35 || *first.TokensAfterCorrectAnswer.Delta != -85 {
		t.Fatalf("unexpected token comparison: %+v", first.TokensAfterCorrectAnswer)
	}
	if math.Abs(*first.AdministrativeToolRatio.Baseline-4.0/7.0) > 1e-12 || *first.AdministrativeToolRatio.Candidate != 0.25 {
		t.Fatalf("unexpected administrative tool ratio: %+v", first.AdministrativeToolRatio)
	}

	second := cases["partial-usage"]
	if second.TokensAfterCorrectAnswer.Baseline != nil || second.TokensAfterCorrectAnswer.Candidate == nil || *second.TokensAfterCorrectAnswer.Candidate != 0 || second.TokensAfterCorrectAnswer.Delta != nil {
		t.Fatalf("missing usage should make the paired token delta unavailable: %+v", second.TokensAfterCorrectAnswer)
	}
	if second.TokensAfterCorrectAnswer.BaselineReason != "provider_usage_missing_after_correct_answer" {
		t.Fatalf("missing usage reason was not preserved: %+v", second.TokensAfterCorrectAnswer)
	}
	if second.AdministrativeToolRatio.Baseline != nil || second.AdministrativeToolRatio.Candidate == nil || *second.AdministrativeToolRatio.Candidate != 2.0/3.0 {
		t.Fatalf("zero tool calls should leave the baseline ratio unavailable: %+v", second.AdministrativeToolRatio)
	}

	third := cases["answer-outcomes"]
	if third.BaselineAnswerOutcome != sizingAnswerNoCorrect || third.CandidateAnswerOutcome != sizingAnswerUnannotated {
		t.Fatalf("answer status was lost: %+v", third)
	}
	if third.TurnsAfterEvidence.BaselineReason != "no_correct_answer" || third.TurnsAfterEvidence.CandidateReason != "answer_correctness_unannotated" {
		t.Fatalf("unavailable turn metric should retain its reason: %+v", third.TurnsAfterEvidence)
	}

	if report.Summary.TurnsAfterEvidence.MeasuredBaselineCases != 2 || report.Summary.TurnsAfterEvidence.MeasuredCandidateCases != 2 || report.Summary.TurnsAfterEvidence.MeasuredPairs != 2 || *report.Summary.TurnsAfterEvidence.MeanDelta != 0 {
		t.Fatalf("unexpected turn summary: %+v", report.Summary.TurnsAfterEvidence)
	}
	if report.Summary.TokensAfterCorrectAnswer.MeasuredBaselineCases != 1 || report.Summary.TokensAfterCorrectAnswer.MeasuredCandidateCases != 2 || report.Summary.TokensAfterCorrectAnswer.MeasuredPairs != 1 || *report.Summary.TokensAfterCorrectAnswer.MeanDelta != -85 {
		t.Fatalf("unexpected token summary: %+v", report.Summary.TokensAfterCorrectAnswer)
	}
	if report.Summary.BaselineAnswerOutcomes.Correct != 2 || report.Summary.BaselineAnswerOutcomes.NoCorrect != 1 || report.Summary.CandidateAnswerOutcomes.Correct != 2 || report.Summary.CandidateAnswerOutcomes.Unannotated != 1 {
		t.Fatalf("answer outcome coverage is incomplete: baseline=%+v candidate=%+v", report.Summary.BaselineAnswerOutcomes, report.Summary.CandidateAnswerOutcomes)
	}
	if report.Summary.AdministrativeToolRatio.MeasuredBaselineCases != 2 || report.Summary.AdministrativeToolRatio.MeasuredCandidateCases != 3 || report.Summary.AdministrativeToolRatio.PairedMeasuredCases != 2 || report.Summary.AdministrativeToolRatio.BaselineAdminCalls != 5 || report.Summary.AdministrativeToolRatio.BaselineToolCalls != 9 || report.Summary.AdministrativeToolRatio.CandidateAdminCalls != 2 || report.Summary.AdministrativeToolRatio.CandidateToolCalls != 6 {
		t.Fatalf("unexpected aggregate tool counts: %+v", report.Summary.AdministrativeToolRatio)
	}
	if math.Abs(*report.Summary.AdministrativeToolRatio.BaselineRatio-5.0/9.0) > 1e-12 || math.Abs(*report.Summary.AdministrativeToolRatio.CandidateRatio-2.0/6.0) > 1e-12 {
		t.Fatalf("tool ratio summary should be weighted by call count: %+v", report.Summary.AdministrativeToolRatio)
	}
}

func TestSizingRatioDeltaRequiresSameMeasuredCases(t *testing.T) {
	zero := int64(0)
	one := int64(1)
	records := []sizingRunRecord{
		{CaseID: "left", Variant: "baseline", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &one, TaskToolCalls: &one},
		{CaseID: "left", Variant: "candidate", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &zero, TaskToolCalls: &zero},
		{CaseID: "right", Variant: "baseline", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &zero, TaskToolCalls: &zero},
		{CaseID: "right", Variant: "candidate", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &one, TaskToolCalls: &one},
	}
	report, err := compareSizingRuns(records)
	if err != nil {
		t.Fatal(err)
	}
	ratio := report.Summary.AdministrativeToolRatio
	if ratio.MeasuredBaselineCases != 1 || ratio.MeasuredCandidateCases != 1 || ratio.PairedMeasuredCases != 0 || ratio.BaselineRatio != nil || ratio.CandidateRatio != nil || ratio.Delta != nil {
		t.Fatalf("unpaired cases must not produce an aggregate ratio delta: %+v", ratio)
	}
}

func TestSizingRatioAggregateOverflowIsReported(t *testing.T) {
	maximum := int64(math.MaxInt64)
	one := int64(1)
	zero := int64(0)
	records := []sizingRunRecord{
		{CaseID: "large", Variant: "baseline", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &maximum, TaskToolCalls: &zero},
		{CaseID: "large", Variant: "candidate", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &maximum, TaskToolCalls: &zero},
		{CaseID: "overflow", Variant: "baseline", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &one, TaskToolCalls: &zero},
		{CaseID: "overflow", Variant: "candidate", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &one, TaskToolCalls: &zero},
	}
	if _, err := compareSizingRuns(records); err == nil || !strings.Contains(err.Error(), "overflows int64") {
		t.Fatalf("expected aggregate overflow error, got %v", err)
	}
}

func TestSizingMeanDeltaPreservesSmallDifferenceAtInt64Limit(t *testing.T) {
	baseline := int64(math.MaxInt64)
	candidate := baseline - 1
	comparison := sizingCaseComparison{TurnsAfterEvidence: sizingIntegerDifference{Baseline: &baseline, Candidate: &candidate}}
	summary := summarizeIntegerDifferences([]sizingCaseComparison{comparison}, func(item sizingCaseComparison) sizingIntegerDifference {
		return item.TurnsAfterEvidence
	})
	if summary.MeanDelta == nil || *summary.MeanDelta != -1 {
		t.Fatalf("mean delta lost a one-token difference near MaxInt64: %+v", summary)
	}
}

func TestSizingRatioUnavailableReasonsDistinguishMissingCountsAndNoCalls(t *testing.T) {
	zero := int64(0)
	report, err := compareSizingRuns([]sizingRunRecord{
		{CaseID: "ratio-reasons", Variant: "baseline", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &zero},
		{CaseID: "ratio-reasons", Variant: "candidate", AnswerOutcome: sizingAnswerUnannotated, AdministrativeToolCalls: &zero, TaskToolCalls: &zero},
	})
	if err != nil {
		t.Fatal(err)
	}
	comparison := report.Cases[0].AdministrativeToolRatio
	if comparison.BaselineReason != "tool_counts_unannotated" || comparison.CandidateReason != "no_tool_calls" {
		t.Fatalf("ratio reasons should distinguish missing counts from a zero denominator: %+v", comparison)
	}
	summary := report.Summary.AdministrativeToolRatio
	if summary.PairedMeasuredCases != 0 || summary.Delta != nil || summary.DeltaReason != "no_paired_measured_cases" {
		t.Fatalf("summary should report why paired ratio delta is unavailable: %+v", summary)
	}
}

func TestEvaluateSizingRejectsTranscriptFieldsAndUnpairedCases(t *testing.T) {
	valid := `{"schema_version":1,"case_id":"safe-case","variant":"baseline","answer_outcome":"correct","evidence_sufficient_turn":1,"first_correct_call":1,"calls":[{"turn":1,"usage":{"input_tokens":1,"output_tokens":1}}],"administrative_tool_calls":0,"task_tool_calls":1}`
	for _, input := range []string{
		valid + "\n" + `{"schema_version":1,"case_id":"safe-case","variant":"candidate","answer_outcome":"correct","evidence_sufficient_turn":1,"first_correct_call":1,"calls":[{"turn":1,"usage":{"input_tokens":1,"output_tokens":1}}],"administrative_tool_calls":0,"task_tool_calls":1,"prompt":"private"}`,
		valid,
		strings.Replace(valid, `,"output_tokens":1`, ``, 1),
		strings.Replace(valid, `"answer_outcome":"correct"`, `"answer_outcome":"no_correct_answer"`, 1),
	} {
		if _, err := evaluateSizingJSONL(strings.NewReader(input)); err == nil {
			t.Fatalf("expected input rejection for %s", input)
		}
	}
}

func TestWriteSizingEvaluationOutputsOnlyReport(t *testing.T) {
	input := strings.Join([]string{
		`{"schema_version":1,"case_id":"safe-case","variant":"baseline","answer_outcome":"correct","evidence_sufficient_turn":1,"first_correct_call":1,"calls":[{"turn":1,"usage":{"input_tokens":1,"output_tokens":1}}],"administrative_tool_calls":0,"task_tool_calls":1}`,
		`{"schema_version":1,"case_id":"safe-case","variant":"candidate","answer_outcome":"correct","evidence_sufficient_turn":1,"first_correct_call":1,"calls":[{"turn":1,"usage":{"input_tokens":1,"output_tokens":1}}],"administrative_tool_calls":1,"task_tool_calls":1}`,
	}, "\n")
	var output bytes.Buffer
	if err := writeSizingEvaluation(strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"administrative_tool_ratio"`) || strings.Contains(output.String(), "input_tokens") {
		t.Fatalf("unexpected output fields: %s", output.String())
	}
}
