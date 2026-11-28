package execution

import (
	"context"
	"errors"
	"math"
	"time"
)

var ErrInvalidProgress = errors.New("execution progress is invalid")

type ProgressStatus string

const (
	ProgressCheckingInputs  ProgressStatus = "CHECKING_INPUTS"
	ProgressExecuting       ProgressStatus = "EXECUTING"
	ProgressCheckingOutputs ProgressStatus = "CHECKING_OUTPUTS"
	ProgressProcessing      ProgressStatus = "PROCESSING"
	ProgressInspecting      ProgressStatus = "INSPECTING"
	ProgressPosition        ProgressStatus = "OUTPUT_POSITION"
	ProgressPlanned         ProgressStatus = "PLANNED"
	ProgressStarted         ProgressStatus = "STARTED"
	ProgressCompleted       ProgressStatus = "COMPLETED"
	ProgressFailed          ProgressStatus = "FAILED"
)

const (
	InspectionOriginalCheck    = "ORIGINAL_CHECK"
	InspectionSpeechAssessment = "SPEECH_ASSESSMENT"
	InspectionFileComplete     = "FILE_COMPLETE"
)

// ProgressUpdate is a transport-safe observation emitted by an executing
// operation. It deliberately contains no command line, process output, host
// path, media content, credential, or free-form text.
type ProgressUpdate struct {
	Operation         Operation      `json:"operation"`
	Status            ProgressStatus `json:"status"`
	WorkerObservedAt  time.Time      `json:"worker_observed_at,omitzero"`
	OutputMillis      int64          `json:"output_millis,omitempty"`
	ProcessPercent    uint32         `json:"process_percent,omitempty"`
	InputIndex        uint32         `json:"input_index,omitempty"`
	InputCount        uint32         `json:"input_count,omitempty"`
	InspectionPhase   string         `json:"inspection_phase,omitempty"`
	SpeechRequired    uint32         `json:"speech_required,omitempty"`
	SpeechSkipped     uint32         `json:"speech_skipped,omitempty"`
	SpeechReview      uint32         `json:"speech_review,omitempty"`
	ChunkIndex        uint32         `json:"chunk_index"`
	ChunkCount        uint32         `json:"chunk_count"`
	SourceStartMillis int64          `json:"source_start_millis"`
	SourceEndMillis   int64          `json:"source_end_millis"`
	Progress          float64        `json:"progress"`
}

func (status ProgressStatus) IsPhase() bool {
	return status == ProgressCheckingInputs || status == ProgressExecuting || status == ProgressCheckingOutputs
}

// StepFraction weights each input equally. The reported fraction itself remains local to its input.
func (update ProgressUpdate) StepFraction() float64 {
	if update.InputCount == 0 {
		return update.Progress
	}
	if update.Status == ProgressInspecting {
		return float64(update.InspectionCompleted()) / float64(update.InputCount)
	}
	return (float64(update.InputIndex-1) + update.Progress) / float64(update.InputCount)
}

// InspectionCompleted sums in a wider type so invalid wire counts cannot wrap.
func (update ProgressUpdate) InspectionCompleted() uint64 {
	return uint64(update.SpeechRequired) + uint64(update.SpeechSkipped) + uint64(update.SpeechReview)
}

func (update ProgressUpdate) Validate() error {
	if !update.Operation.Valid() || math.IsNaN(update.Progress) || update.Progress < 0 || update.Progress > 1 {
		return ErrInvalidProgress
	}
	if update.Status.IsPhase() {
		if update != (ProgressUpdate{Operation: update.Operation, Status: update.Status, WorkerObservedAt: update.WorkerObservedAt}) {
			return ErrInvalidProgress
		}
		return nil
	}
	if (update.InputIndex == 0) != (update.InputCount == 0) || update.InputIndex > update.InputCount {
		return ErrInvalidProgress
	}
	if update.Status == ProgressInspecting {
		if update.Operation != OperationInspectMedia || update.InputIndex == 0 || update.Progress != 0 ||
			update.OutputMillis != 0 || update.ProcessPercent != 0 || update.ChunkIndex != 0 || update.ChunkCount != 0 ||
			update.SourceStartMillis != 0 || update.SourceEndMillis != 0 {
			return ErrInvalidProgress
		}
		completed := update.InspectionCompleted()
		switch update.InspectionPhase {
		case InspectionOriginalCheck, InspectionSpeechAssessment:
			if completed != uint64(update.InputIndex-1) {
				return ErrInvalidProgress
			}
		case InspectionFileComplete:
			if completed != uint64(update.InputIndex) {
				return ErrInvalidProgress
			}
		default:
			return ErrInvalidProgress
		}
		return nil
	}
	if update.InspectionPhase != "" || update.InspectionCompleted() != 0 {
		return ErrInvalidProgress
	}
	if update.Status == ProgressPosition {
		switch update.Operation {
		case OperationRenderRecording, OperationRenderSourceSequence, OperationExtractSpeechAudio:
		default:
			return ErrInvalidProgress
		}
		if update.OutputMillis <= 0 || update.ChunkIndex != 0 || update.ChunkCount != 0 || update.SourceStartMillis != 0 || update.SourceEndMillis != 0 || update.ProcessPercent != 0 {
			return ErrInvalidProgress
		}
		return nil
	}
	if update.OutputMillis != 0 || update.ChunkCount == 0 || update.SourceStartMillis < 0 || update.SourceEndMillis < update.SourceStartMillis {
		return ErrInvalidProgress
	}
	if update.Status == ProgressProcessing && (update.Operation != OperationTranscribeAudio || update.ProcessPercent == 0) {
		return ErrInvalidProgress
	}
	if update.ProcessPercent > 100 || (update.ProcessPercent != 0 && update.Status != ProgressProcessing && update.Status != ProgressFailed) {
		return ErrInvalidProgress
	}
	switch update.Status {
	case ProgressPlanned:
		if update.ChunkIndex != 0 || update.SourceStartMillis != 0 || update.Progress != 0 {
			return ErrInvalidProgress
		}
	case ProgressProcessing, ProgressStarted, ProgressCompleted, ProgressFailed:
		if update.ChunkIndex == 0 || update.ChunkIndex > update.ChunkCount || update.SourceEndMillis <= update.SourceStartMillis {
			return ErrInvalidProgress
		}
	default:
		return ErrInvalidProgress
	}
	return nil
}

type ProgressReporter func(context.Context, ProgressUpdate) error

type progressReporterKey struct{}

func WithProgressReporter(ctx context.Context, reporter ProgressReporter) context.Context {
	if ctx == nil || reporter == nil {
		return ctx
	}
	return context.WithValue(ctx, progressReporterKey{}, reporter)
}

func ReportProgress(ctx context.Context, update ProgressUpdate) error {
	if update.Validate() != nil {
		return ErrInvalidProgress
	}
	if ctx == nil {
		return nil
	}
	reporter, _ := ctx.Value(progressReporterKey{}).(ProgressReporter)
	if reporter == nil {
		return nil
	}
	return reporter(ctx, update)
}
