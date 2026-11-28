package archiveworkspace

import (
	"path"
	"strings"

	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/workflow"
)

// ItemProgress counts sequential files in a single execution attempt.
// A clock at the end of a video is still provisional until the output verifies.
type ItemProgress struct {
	Operation       execution.Operation `json:"operation"`
	Total           int                 `json:"total"`
	Completed       int                 `json:"completed"`
	Current         int                 `json:"current"`
	InspectionPhase string              `json:"inspection_phase,omitempty"`
	SpeechRequired  *uint32             `json:"speech_required,omitempty"`
	SpeechSkipped   *uint32             `json:"speech_skipped,omitempty"`
	SpeechReview    *uint32             `json:"speech_review,omitempty"`
	Name            string              `json:"name,omitempty"`
	PositionMillis  int64               `json:"position_millis,omitempty"`
	DurationMillis  int64               `json:"duration_millis,omitempty"`
	Attempt         int                 `json:"attempt,omitempty"`
}

func ObservedItems(s job.Step) *ItemProgress {
	spec := s.ExecutionSpec
	if spec == nil || len(spec.Outputs) == 0 {
		return nil
	}
	p := ItemProgress{Operation: spec.Operation, Total: len(spec.Outputs), Attempt: s.Workflow.Attempt}
	switch s.Workflow.State {
	case workflow.Running, workflow.Verifying, workflow.Completed:
		p.Attempt++ // Workflow.Attempt counts failed attempts.
	}
	switch spec.Operation {
	case execution.OperationInspectMedia:
		return observedInspection(s, p)
	case execution.OperationRenderSourceSequence:
		p.Total = 1 // The second output is a marker artifact.
	case execution.OperationRenderRecording, execution.OperationExtractSpeechAudio, execution.OperationTranscribeAudio:
	default:
		return nil
	}
	if s.Workflow.State == workflow.Completed {
		p.Completed = p.Total
		return &p
	}
	if s.Workflow.State == workflow.Queued || s.Workflow.State == workflow.Waiting || s.Workflow.State == workflow.Reserved {
		return &p
	}
	for i := len(s.ProgressEvidence) - 1; i >= 0; i-- {
		e := s.ProgressEvidence[i]
		u := e.Update
		if e.FencingToken != s.Workflow.LastFencingToken || u.Operation != spec.Operation {
			continue
		}
		if u.Status == execution.ProgressCheckingOutputs {
			p.Completed = p.Total
			return &p
		}
		if u.InputIndex < 1 || int(u.InputCount) != p.Total || u.InputIndex > u.InputCount {
			continue
		}
		// A cancelled attempt can retain its last observed file even though it did not record another failure.
		if s.Workflow.State == workflow.Cancelled {
			p.Attempt = s.Workflow.Attempt + 1
		}
		p.Current, p.Completed, p.PositionMillis = int(u.InputIndex), int(u.InputIndex)-1, u.OutputMillis
		if spec.Operation == execution.OperationRenderSourceSequence {
			if timeline := spec.Parameters.SourceTimeline; timeline != nil {
				p.DurationMillis = timeline.DurationMillis()
			}
			break
		}
		id := spec.Outputs[p.Current-1].OriginalAssetID
		for _, input := range spec.Inputs {
			if id != "" && input.OriginalAssetID == id {
				name := input.OriginalName
				if name == "" && input.Kind == "" {
					name = input.RelativePath
				}
				p.Name = path.Base(strings.ReplaceAll(name, "\\", "/"))
				if p.Name == "." {
					p.Name = ""
				}
				p.DurationMillis = input.DurationMillis
				break
			}
		}
		break
	}
	return &p
}

func observedInspection(s job.Step, p ItemProgress) *ItemProgress {
	switch s.Workflow.State {
	case workflow.Completed:
		record := s.OutputRecord
		if record == nil || len(record.InspectedMedia) == 0 ||
			(s.Workflow.LastFencingToken != 0 && record.FencingToken != s.Workflow.LastFencingToken) ||
			record.ValidateFor(*s.ExecutionSpec) != nil {
			return nil
		}
		p.Total = len(record.InspectedMedia)
		p.Completed = p.Total
		p.InspectionPhase = execution.InspectionFileComplete
		var required, skipped, review uint32
		for _, file := range record.InspectedMedia {
			if assessment := file.Inspection.SpeechAssessment; assessment != nil {
				switch assessment.Decision {
				case mediaanalysis.SpeechTranscribe:
					required++
				case mediaanalysis.SpeechSkip:
					skipped++
				case mediaanalysis.SpeechReview:
					review++
				}
			}
		}
		if required+skipped+review > 0 {
			p.SpeechRequired, p.SpeechSkipped, p.SpeechReview = &required, &skipped, &review
		}
		return &p
	case workflow.Queued, workflow.Waiting, workflow.Reserved:
		return nil
	}
	if s.Workflow.LastFencingToken == 0 {
		return nil
	}
	for i := len(s.ProgressEvidence) - 1; i >= 0; i-- {
		e := &s.ProgressEvidence[i]
		u := e.Update
		if e.FencingToken != s.Workflow.LastFencingToken || u.Operation != p.Operation || u.Status != execution.ProgressInspecting || u.Validate() != nil {
			continue
		}
		p.Total, p.Current = int(u.InputCount), int(u.InputIndex)
		p.Completed = int(u.InspectionCompleted())
		p.InspectionPhase = u.InspectionPhase
		p.SpeechRequired, p.SpeechSkipped, p.SpeechReview = &u.SpeechRequired, &u.SpeechSkipped, &u.SpeechReview
		if s.Workflow.State == workflow.Cancelled || s.Workflow.State == workflow.Paused {
			p.Attempt = s.Workflow.Attempt + 1
		}
		return &p
	}
	return nil
}
