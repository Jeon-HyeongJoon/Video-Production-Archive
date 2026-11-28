package workdiagnostics

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

type EvidenceGap struct {
	Kind           string `json:"kind"`
	StepID         string `json:"step_id"`
	FencingToken   uint64 `json:"fencing_token,omitempty"`
	First          uint64 `json:"first_missing_sequence,omitempty"`
	Last           uint64 `json:"last_missing_sequence,omitempty"`
	HistoryOmitted uint64 `json:"history_omitted,omitempty"`
	LastKnown      *Fact  `json:"last_known_fact,omitempty"`
	Unobserved     bool   `json:"unobserved,omitempty"`
}

func stepStateFact(jobID string, revision uint64, stepID string, state workflow.StepState, at time.Time) Fact {
	return diagnosticFact("STEP_STATE_OBSERVED", "Step "+stepID+" is "+string(state), at,
		jobID, strconv.FormatUint(revision, 10), stepID, string(state))
}

func attemptGaps(jobID string, revision uint64, step archiveworkspace.StepStatus) []EvidenceGap {
	if step.ExecutorKind != "" && step.ExecutorKind != vocabulary.ExecutorWorker {
		return nil
	}
	var gaps []EvidenceGap
	state := stepStateFact(jobID, revision, step.ID, step.State, step.LastEventAt)
	var lastState *Fact
	if !state.ObservedAt.IsZero() {
		lastState = &state
	}
	if (len(step.Intervals) == 0 && step.State != workflow.Queued) ||
		(len(step.Intervals) > 0 && step.Intervals[0].Event != "StepReady") {
		gaps = append(gaps, EvidenceGap{Kind: "ATTEMPT_TIMING", StepID: step.ID, Unobserved: true, LastKnown: lastState})
	}
	foundTerminal := false
	for _, failure := range step.FailureEvidence {
		foundTerminal = foundTerminal || failure.ResultingState == workflow.Failed
		cause := safeDiagnosticCode(failure.CauseCode, "CAUSE_UNOBSERVED")
		if cause == "CAUSE_UNOBSERVED" || cause == string(failure.Operation)+"_FAILED" ||
			cause == "STEP_EXECUTION_FAILED" || cause == "WORKER_REPORTED_FAILURE" || cause == "MEDIA_OPERATION_FAILED" {
			gaps = append(gaps, EvidenceGap{Kind: "FAILURE_CAUSE", StepID: step.ID, FencingToken: failure.FencingToken, Unobserved: true,
				LastKnown: &Fact{EvidenceID: safeEvidenceID(failure.EvidenceID, step.ID), Code: "WORKER_FAILURE_RECORDED",
					Summary: "Worker reported " + string(failure.Operation), ObservedAt: failure.ObservedAt}})
		}
	}
	if step.State == workflow.Failed && !foundTerminal {
		gaps = append(gaps, EvidenceGap{Kind: "FAILURE_DETAIL", StepID: step.ID, Unobserved: true, LastKnown: lastState})
	}
	return gaps
}

func progressFact(evidence job.StepProgressEvidence) Fact {
	u := evidence.Update
	summary := string(u.Operation) + " " + string(u.Status)
	if u.InputCount != 0 {
		summary += fmt.Sprintf(" input %d of %d", u.InputIndex, u.InputCount)
	}
	switch {
	case u.Status.IsPhase():
	case u.Status == execution.ProgressPosition:
		summary += fmt.Sprintf(" at output millisecond %d", u.OutputMillis)
	default:
		summary += fmt.Sprintf(" chunk %d of %d, source milliseconds %d-%d", u.ChunkIndex, u.ChunkCount, u.SourceStartMillis, u.SourceEndMillis)
		if u.ProcessPercent != 0 {
			summary += fmt.Sprintf(", engine %d%%", u.ProcessPercent)
		}
	}
	observedAt := evidence.ObservedAt
	if !u.WorkerObservedAt.IsZero() {
		observedAt = u.WorkerObservedAt
	}
	return Fact{EvidenceID: evidence.EvidenceID, Code: "WORKER_PROGRESS_RECORDED", Summary: summary, ObservedAt: observedAt}
}

func evidenceGaps(step archiveworkspace.StepStatus) []EvidenceGap {
	var gaps []EvidenceGap
	if step.State == workflow.Completed && (step.ExecutorKind == vocabulary.ExecutorWorker || step.ExecutorKind == "") && !step.HasVerificationReferences {
		gaps = append(gaps, EvidenceGap{Kind: "RESULT_VERIFICATION", StepID: step.ID, Unobserved: true})
	}
	if step.ProgressHistoryOmitted > 0 {
		gaps = append(gaps, EvidenceGap{Kind: "PROGRESS_WINDOW", StepID: step.ID, HistoryOmitted: step.ProgressHistoryOmitted})
	}
	last := make(map[uint64]job.StepProgressEvidence)
	for i, e := range step.ProgressEvidence {
		previous := last[e.FencingToken].ReportSequence
		if e.ReportSequence > previous && e.ReportSequence-previous > 1 && (i != 0 || step.ProgressHistoryOmitted == 0) {
			gaps = append(gaps, EvidenceGap{Kind: "PROGRESS_SEQUENCE", StepID: step.ID, FencingToken: e.FencingToken, First: previous + 1, Last: e.ReportSequence - 1})
		}
		last[e.FencingToken] = e
	}
	var tokens []uint64
	for token := range step.ProgressReportCounts {
		tokens = append(tokens, token)
	}
	slices.Sort(tokens)
	for _, token := range tokens {
		if step.ProgressHistoryOmitted > 0 && len(step.ProgressEvidence) > 0 && token < step.ProgressEvidence[0].FencingToken {
			continue
		}
		previous := last[token].ReportSequence
		if total := step.ProgressReportCounts[token]; total > previous {
			gaps = append(gaps, EvidenceGap{Kind: "PROGRESS_SEQUENCE", StepID: step.ID, FencingToken: token, First: previous + 1, Last: total})
		}
	}
	for i := range gaps {
		gap := &gaps[i]
		if gap.Kind != "PROGRESS_SEQUENCE" {
			continue
		}
		if e, ok := last[gap.FencingToken]; ok {
			fact := progressFact(e)
			gap.LastKnown = &fact
		} else {
			gap.Unobserved = true
		}
	}
	return gaps
}
