package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"regexp"
	"sort"
)

const sizingEvaluationSchemaVersion = 1

const (
	sizingAnswerCorrect     = "correct"
	sizingAnswerNoCorrect   = "no_correct_answer"
	sizingAnswerUnannotated = "unannotated"
)

var sizingCaseIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

type sizingRunRecord struct {
	SchemaVersion           int                   `json:"schema_version"`
	CaseID                  string                `json:"case_id"`
	Variant                 string                `json:"variant"`
	AnswerOutcome           string                `json:"answer_outcome"`
	EvidenceSufficientTurn  *int                  `json:"evidence_sufficient_turn"`
	FirstCorrectCall        *int                  `json:"first_correct_call"`
	Calls                   []sizingInferenceCall `json:"calls"`
	AdministrativeToolCalls *int64                `json:"administrative_tool_calls"`
	TaskToolCalls           *int64                `json:"task_tool_calls"`
}

type sizingInferenceCall struct {
	Turn  int               `json:"turn"`
	Usage *sizingTokenUsage `json:"usage"`
}

type sizingTokenUsage struct {
	InputTokens  *int64 `json:"input_tokens"`
	OutputTokens *int64 `json:"output_tokens"`
}

type sizingEvaluationReport struct {
	SchemaVersion int                     `json:"schema_version"`
	Cases         []sizingCaseComparison  `json:"cases"`
	Summary       sizingEvaluationSummary `json:"summary"`
}

type sizingCaseComparison struct {
	CaseID                   string                  `json:"case_id"`
	BaselineAnswerOutcome    string                  `json:"baseline_answer_outcome"`
	CandidateAnswerOutcome   string                  `json:"candidate_answer_outcome"`
	TurnsAfterEvidence       sizingIntegerDifference `json:"turns_after_evidence"`
	TokensAfterCorrectAnswer sizingIntegerDifference `json:"tokens_after_correct_answer"`
	AdministrativeToolRatio  sizingRatioDifference   `json:"administrative_tool_ratio"`
}

type sizingIntegerDifference struct {
	Baseline        *int64 `json:"baseline"`
	Candidate       *int64 `json:"candidate"`
	Delta           *int64 `json:"delta"`
	BaselineReason  string `json:"baseline_reason,omitempty"`
	CandidateReason string `json:"candidate_reason,omitempty"`
}

type sizingRatioDifference struct {
	Baseline        *float64 `json:"baseline"`
	Candidate       *float64 `json:"candidate"`
	Delta           *float64 `json:"delta"`
	BaselineReason  string   `json:"baseline_reason,omitempty"`
	CandidateReason string   `json:"candidate_reason,omitempty"`
}

type sizingEvaluationSummary struct {
	PairedCases              int                   `json:"paired_cases"`
	TurnsAfterEvidence       sizingIntegerSummary  `json:"turns_after_evidence"`
	TokensAfterCorrectAnswer sizingIntegerSummary  `json:"tokens_after_correct_answer"`
	AdministrativeToolRatio  sizingRatioSummary    `json:"administrative_tool_ratio"`
	BaselineAnswerOutcomes   sizingOutcomeCoverage `json:"baseline_answer_outcomes"`
	CandidateAnswerOutcomes  sizingOutcomeCoverage `json:"candidate_answer_outcomes"`
}

type sizingIntegerSummary struct {
	MeasuredBaselineCases  int      `json:"measured_baseline_cases"`
	MeasuredCandidateCases int      `json:"measured_candidate_cases"`
	MeasuredPairs          int      `json:"measured_pairs"`
	BaselineMean           *float64 `json:"baseline_mean"`
	CandidateMean          *float64 `json:"candidate_mean"`
	MeanDelta              *float64 `json:"mean_delta"`
}

type sizingRatioSummary struct {
	MeasuredBaselineCases  int      `json:"measured_baseline_cases"`
	MeasuredCandidateCases int      `json:"measured_candidate_cases"`
	PairedMeasuredCases    int      `json:"paired_measured_cases"`
	BaselineAdminCalls     int64    `json:"baseline_administrative_calls"`
	BaselineToolCalls      int64    `json:"baseline_tool_calls"`
	CandidateAdminCalls    int64    `json:"candidate_administrative_calls"`
	CandidateToolCalls     int64    `json:"candidate_tool_calls"`
	BaselineRatio          *float64 `json:"baseline_ratio"`
	CandidateRatio         *float64 `json:"candidate_ratio"`
	Delta                  *float64 `json:"delta"`
	BaselineReason         string   `json:"baseline_reason,omitempty"`
	CandidateReason        string   `json:"candidate_reason,omitempty"`
	DeltaReason            string   `json:"delta_reason,omitempty"`
}

type sizingOutcomeCoverage struct {
	Correct     int `json:"correct"`
	NoCorrect   int `json:"no_correct_answer"`
	Unannotated int `json:"unannotated"`
}

type sizingRunPair struct {
	baseline  *sizingRunRecord
	candidate *sizingRunRecord
}

func sizingEvaluation(args []string) error {
	flags := flag.NewFlagSet("sizing-eval", flag.ContinueOnError)
	inputPath := flags.String("input", "-", "JSONL file to evaluate; use - for stdin")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("sizing-eval accepts only -input")
	}

	if *inputPath == "-" {
		return writeSizingEvaluation(os.Stdin, os.Stdout)
	}
	file, err := os.Open(*inputPath)
	if err != nil {
		return fmt.Errorf("open sizing evaluation input: %w", err)
	}
	writeErr := writeSizingEvaluation(file, os.Stdout)
	closeErr := file.Close()
	return errors.Join(writeErr, closeErr)
}

func writeSizingEvaluation(input io.Reader, output io.Writer) error {
	report, err := evaluateSizingJSONL(input)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return fmt.Errorf("write sizing evaluation report: %w", err)
	}
	return nil
}

func evaluateSizingJSONL(input io.Reader) (sizingEvaluationReport, error) {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var records []sizingRunRecord
	line := 0
	for scanner.Scan() {
		line++
		data := bytes.TrimSpace(scanner.Bytes())
		if len(data) == 0 {
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		var record sizingRunRecord
		if err := decoder.Decode(&record); err != nil {
			return sizingEvaluationReport{}, fmt.Errorf("decode sizing evaluation line %d: %w", line, err)
		}
		var trailing any
		if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
			if err == nil {
				return sizingEvaluationReport{}, fmt.Errorf("decode sizing evaluation line %d: expected one JSON object", line)
			}
			return sizingEvaluationReport{}, fmt.Errorf("decode sizing evaluation line %d: %w", line, err)
		}
		if err := validateSizingRun(record); err != nil {
			return sizingEvaluationReport{}, fmt.Errorf("invalid sizing evaluation line %d: %w", line, err)
		}
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil {
		return sizingEvaluationReport{}, fmt.Errorf("read sizing evaluation input: %w", err)
	}
	if len(records) == 0 {
		return sizingEvaluationReport{}, errors.New("sizing evaluation input contains no records")
	}
	return compareSizingRuns(records)
}

func validateSizingRun(record sizingRunRecord) error {
	if record.SchemaVersion != sizingEvaluationSchemaVersion {
		return fmt.Errorf("unsupported schema_version %d", record.SchemaVersion)
	}
	if !sizingCaseIDPattern.MatchString(record.CaseID) {
		return errors.New("case_id must use lowercase letters, digits, underscores or hyphens")
	}
	if record.Variant != "baseline" && record.Variant != "candidate" {
		return errors.New("variant must be baseline or candidate")
	}
	switch record.AnswerOutcome {
	case sizingAnswerCorrect:
		if record.FirstCorrectCall == nil {
			return errors.New("correct answer_outcome requires first_correct_call")
		}
	case sizingAnswerNoCorrect, sizingAnswerUnannotated:
		if record.FirstCorrectCall != nil {
			return errors.New("non-correct answer_outcome cannot set first_correct_call")
		}
	default:
		return errors.New("answer_outcome must be correct, no_correct_answer or unannotated")
	}
	if record.EvidenceSufficientTurn != nil && *record.EvidenceSufficientTurn < 1 {
		return errors.New("evidence_sufficient_turn must be positive")
	}
	if record.FirstCorrectCall != nil && (*record.FirstCorrectCall < 1 || *record.FirstCorrectCall > len(record.Calls)) {
		return errors.New("first_correct_call must identify a call in calls")
	}
	previousTurn := 0
	for _, call := range record.Calls {
		if call.Turn < 1 || call.Turn < previousTurn {
			return errors.New("call turns must be positive and nondecreasing")
		}
		previousTurn = call.Turn
		if call.Usage != nil {
			if call.Usage.InputTokens == nil || call.Usage.OutputTokens == nil {
				return errors.New("measured call usage must include input_tokens and output_tokens")
			}
			if *call.Usage.InputTokens < 0 || *call.Usage.OutputTokens < 0 || *call.Usage.InputTokens > math.MaxInt64-*call.Usage.OutputTokens {
				return errors.New("call token usage must be nonnegative and fit in int64")
			}
		}
	}
	if record.EvidenceSufficientTurn != nil && record.FirstCorrectCall != nil && *record.EvidenceSufficientTurn > record.Calls[*record.FirstCorrectCall-1].Turn {
		return errors.New("evidence_sufficient_turn cannot follow the first correct answer")
	}
	if record.FirstCorrectCall != nil {
		total := int64(0)
		complete := true
		for _, call := range record.Calls[*record.FirstCorrectCall:] {
			if call.Usage == nil {
				complete = false
				continue
			}
			callTotal := *call.Usage.InputTokens + *call.Usage.OutputTokens
			if complete {
				if total > math.MaxInt64-callTotal {
					return errors.New("post-answer token usage overflows int64")
				}
				total += callTotal
			}
		}
	}
	if record.AdministrativeToolCalls != nil && *record.AdministrativeToolCalls < 0 || record.TaskToolCalls != nil && *record.TaskToolCalls < 0 {
		return errors.New("tool call counts cannot be negative")
	}
	if record.AdministrativeToolCalls != nil && record.TaskToolCalls != nil && *record.AdministrativeToolCalls > math.MaxInt64-*record.TaskToolCalls {
		return errors.New("total tool call count overflows int64")
	}
	return nil
}

func compareSizingRuns(records []sizingRunRecord) (sizingEvaluationReport, error) {
	pairs := make(map[string]*sizingRunPair)
	for i := range records {
		record := &records[i]
		current := pairs[record.CaseID]
		if current == nil {
			current = &sizingRunPair{}
			pairs[record.CaseID] = current
		}
		if record.Variant == "baseline" {
			if current.baseline != nil {
				return sizingEvaluationReport{}, fmt.Errorf("case_id %q has duplicate baseline records", record.CaseID)
			}
			current.baseline = record
		} else {
			if current.candidate != nil {
				return sizingEvaluationReport{}, fmt.Errorf("case_id %q has duplicate candidate records", record.CaseID)
			}
			current.candidate = record
		}
	}

	caseIDs := make([]string, 0, len(pairs))
	for caseID := range pairs {
		caseIDs = append(caseIDs, caseID)
	}
	sort.Strings(caseIDs)
	report := sizingEvaluationReport{SchemaVersion: sizingEvaluationSchemaVersion}
	for _, caseID := range caseIDs {
		current := pairs[caseID]
		if current.baseline == nil || current.candidate == nil {
			return sizingEvaluationReport{}, fmt.Errorf("case_id %q must include baseline and candidate records", caseID)
		}
		before := measureSizingRun(*current.baseline)
		after := measureSizingRun(*current.candidate)
		comparison := sizingCaseComparison{
			CaseID:                   caseID,
			BaselineAnswerOutcome:    current.baseline.AnswerOutcome,
			CandidateAnswerOutcome:   current.candidate.AnswerOutcome,
			TurnsAfterEvidence:       integerDifference(before.turnsAfterEvidence, after.turnsAfterEvidence, before.turnsReason, after.turnsReason),
			TokensAfterCorrectAnswer: integerDifference(before.tokensAfterCorrectAnswer, after.tokensAfterCorrectAnswer, before.tokensReason, after.tokensReason),
			AdministrativeToolRatio:  ratioDifference(before.administrativeToolRatio, after.administrativeToolRatio, before.ratioReason, after.ratioReason),
		}
		report.Cases = append(report.Cases, comparison)
	}
	summary, err := summarizeSizingComparisons(report.Cases, pairs)
	if err != nil {
		return sizingEvaluationReport{}, err
	}
	report.Summary = summary
	return report, nil
}

type measuredSizingRun struct {
	turnsAfterEvidence       *int64
	turnsReason              string
	tokensAfterCorrectAnswer *int64
	tokensReason             string
	administrativeToolRatio  *float64
	ratioReason              string
	adminToolCalls           int64
	totalToolCalls           int64
}

func measureSizingRun(record sizingRunRecord) measuredSizingRun {
	var measured measuredSizingRun
	if record.AnswerOutcome == sizingAnswerCorrect {
		if record.EvidenceSufficientTurn == nil {
			measured.turnsReason = "evidence_sufficient_turn_unannotated"
		} else {
			answerTurn := record.Calls[*record.FirstCorrectCall-1].Turn
			turns := int64(answerTurn - *record.EvidenceSufficientTurn)
			measured.turnsAfterEvidence = &turns
		}
		total := int64(0)
		complete := true
		for _, call := range record.Calls[*record.FirstCorrectCall:] {
			if call.Usage == nil {
				complete = false
				measured.tokensReason = "provider_usage_missing_after_correct_answer"
				break
			}
			total += *call.Usage.InputTokens + *call.Usage.OutputTokens
		}
		if complete {
			measured.tokensAfterCorrectAnswer = &total
		}
	} else if record.AnswerOutcome == sizingAnswerNoCorrect {
		measured.turnsReason = "no_correct_answer"
		measured.tokensReason = "no_correct_answer"
	} else {
		measured.turnsReason = "answer_correctness_unannotated"
		measured.tokensReason = "answer_correctness_unannotated"
	}
	if record.AdministrativeToolCalls == nil || record.TaskToolCalls == nil {
		measured.ratioReason = "tool_counts_unannotated"
	} else {
		measured.adminToolCalls = *record.AdministrativeToolCalls
		measured.totalToolCalls = *record.AdministrativeToolCalls + *record.TaskToolCalls
		if measured.totalToolCalls > 0 {
			ratio := float64(measured.adminToolCalls) / float64(measured.totalToolCalls)
			measured.administrativeToolRatio = &ratio
		} else {
			measured.ratioReason = "no_tool_calls"
		}
	}
	return measured
}

func integerDifference(baseline, candidate *int64, baselineReason, candidateReason string) sizingIntegerDifference {
	difference := sizingIntegerDifference{Baseline: baseline, Candidate: candidate, BaselineReason: baselineReason, CandidateReason: candidateReason}
	if baseline != nil && candidate != nil {
		delta := *candidate - *baseline
		difference.Delta = &delta
	}
	return difference
}

func ratioDifference(baseline, candidate *float64, baselineReason, candidateReason string) sizingRatioDifference {
	difference := sizingRatioDifference{Baseline: baseline, Candidate: candidate, BaselineReason: baselineReason, CandidateReason: candidateReason}
	if baseline != nil && candidate != nil {
		delta := *candidate - *baseline
		difference.Delta = &delta
	}
	return difference
}

func summarizeSizingComparisons(comparisons []sizingCaseComparison, pairs map[string]*sizingRunPair) (sizingEvaluationSummary, error) {
	summary := sizingEvaluationSummary{PairedCases: len(comparisons)}
	summary.TurnsAfterEvidence = summarizeIntegerDifferences(comparisons, func(comparison sizingCaseComparison) sizingIntegerDifference {
		return comparison.TurnsAfterEvidence
	})
	summary.TokensAfterCorrectAnswer = summarizeIntegerDifferences(comparisons, func(comparison sizingCaseComparison) sizingIntegerDifference {
		return comparison.TokensAfterCorrectAnswer
	})
	for _, pair := range pairs {
		baseline := measureSizingRun(*pair.baseline)
		candidate := measureSizingRun(*pair.candidate)
		countSizingOutcome(&summary.BaselineAnswerOutcomes, pair.baseline.AnswerOutcome)
		countSizingOutcome(&summary.CandidateAnswerOutcomes, pair.candidate.AnswerOutcome)
		if baseline.administrativeToolRatio != nil {
			summary.AdministrativeToolRatio.MeasuredBaselineCases++
		}
		if candidate.administrativeToolRatio != nil {
			summary.AdministrativeToolRatio.MeasuredCandidateCases++
		}
		if baseline.administrativeToolRatio != nil && candidate.administrativeToolRatio != nil {
			summary.AdministrativeToolRatio.PairedMeasuredCases++
			if err := addSizingToolCounts(&summary.AdministrativeToolRatio.BaselineAdminCalls, pair.baseline.AdministrativeToolCalls); err != nil {
				return sizingEvaluationSummary{}, fmt.Errorf("aggregate baseline tool calls: %w", err)
			}
			if err := addSizingToolCounts(&summary.AdministrativeToolRatio.BaselineToolCalls, pair.baseline.AdministrativeToolCalls, pair.baseline.TaskToolCalls); err != nil {
				return sizingEvaluationSummary{}, fmt.Errorf("aggregate baseline tool calls: %w", err)
			}
			if err := addSizingToolCounts(&summary.AdministrativeToolRatio.CandidateAdminCalls, pair.candidate.AdministrativeToolCalls); err != nil {
				return sizingEvaluationSummary{}, fmt.Errorf("aggregate candidate tool calls: %w", err)
			}
			if err := addSizingToolCounts(&summary.AdministrativeToolRatio.CandidateToolCalls, pair.candidate.AdministrativeToolCalls, pair.candidate.TaskToolCalls); err != nil {
				return sizingEvaluationSummary{}, fmt.Errorf("aggregate candidate tool calls: %w", err)
			}
		}
	}
	if summary.AdministrativeToolRatio.PairedMeasuredCases > 0 {
		baselineRatio := float64(summary.AdministrativeToolRatio.BaselineAdminCalls) / float64(summary.AdministrativeToolRatio.BaselineToolCalls)
		candidateRatio := float64(summary.AdministrativeToolRatio.CandidateAdminCalls) / float64(summary.AdministrativeToolRatio.CandidateToolCalls)
		summary.AdministrativeToolRatio.BaselineRatio = &baselineRatio
		summary.AdministrativeToolRatio.CandidateRatio = &candidateRatio
		delta := candidateRatio - baselineRatio
		summary.AdministrativeToolRatio.Delta = &delta
	} else {
		summary.AdministrativeToolRatio.BaselineReason = "no_paired_measured_cases"
		summary.AdministrativeToolRatio.CandidateReason = "no_paired_measured_cases"
		summary.AdministrativeToolRatio.DeltaReason = "no_paired_measured_cases"
	}
	return summary, nil
}

func countSizingOutcome(coverage *sizingOutcomeCoverage, outcome string) {
	switch outcome {
	case sizingAnswerCorrect:
		coverage.Correct++
	case sizingAnswerNoCorrect:
		coverage.NoCorrect++
	case sizingAnswerUnannotated:
		coverage.Unannotated++
	}
}

func summarizeIntegerDifferences(comparisons []sizingCaseComparison, selectDifference func(sizingCaseComparison) sizingIntegerDifference) sizingIntegerSummary {
	var baselineTotal, candidateTotal, deltaTotal big.Int
	summary := sizingIntegerSummary{}
	for _, comparison := range comparisons {
		difference := selectDifference(comparison)
		if difference.Baseline != nil {
			summary.MeasuredBaselineCases++
		}
		if difference.Candidate != nil {
			summary.MeasuredCandidateCases++
		}
		if difference.Baseline != nil && difference.Candidate != nil {
			baselineValue := big.NewInt(*difference.Baseline)
			candidateValue := big.NewInt(*difference.Candidate)
			baselineTotal.Add(&baselineTotal, baselineValue)
			candidateTotal.Add(&candidateTotal, candidateValue)
			deltaTotal.Add(&deltaTotal, new(big.Int).Sub(candidateValue, baselineValue))
			summary.MeasuredPairs++
		}
	}
	if summary.MeasuredPairs == 0 {
		return summary
	}
	baselineMean := meanSizingInteger(&baselineTotal, summary.MeasuredPairs)
	candidateMean := meanSizingInteger(&candidateTotal, summary.MeasuredPairs)
	meanDelta := meanSizingInteger(&deltaTotal, summary.MeasuredPairs)
	summary.BaselineMean = &baselineMean
	summary.CandidateMean = &candidateMean
	summary.MeanDelta = &meanDelta
	return summary
}

func meanSizingInteger(total *big.Int, count int) float64 {
	mean := new(big.Rat).SetFrac(new(big.Int).Set(total), big.NewInt(int64(count)))
	value, _ := mean.Float64()
	return value
}

func addSizingToolCounts(total *int64, counts ...*int64) error {
	for _, count := range counts {
		if *total > math.MaxInt64-*count {
			return errors.New("tool call count overflows int64")
		}
		*total += *count
	}
	return nil
}
