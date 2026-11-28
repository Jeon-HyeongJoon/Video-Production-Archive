package archiveintakeworkspace

import (
	"io/fs"
	"path"
	"slices"
	"strings"

	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

// WorkPublicationEvidence describes the last verified publication recorded for
// a package. A staging subtitle or a timeline plan alone cannot populate it.
type WorkPublicationEvidence struct {
	OriginalAssetID          string  `json:"original_asset_id,omitempty"`
	SubtitleState            string  `json:"subtitle_state"`
	SubtitleReason           string  `json:"subtitle_reason,omitempty"`
	RelativeSubtitle         string  `json:"relative_subtitle,omitempty"`
	SubtitleReference        string  `json:"subtitle_reference,omitempty"`
	PackageRevision          uint64  `json:"package_revision,omitempty"`
	RelativeMetadata         string  `json:"relative_metadata,omitempty"`
	MetadataSHA256           string  `json:"metadata_sha256,omitempty"`
	CutMarkersState          string  `json:"cut_markers_state"`
	CutMarkerCount           int     `json:"cut_marker_count,omitempty"`
	CutMarkerPositionsMillis []int64 `json:"cut_marker_positions_millis,omitempty"`
	CutMarkersReference      string  `json:"cut_markers_reference,omitempty"`
}

// Find the persisted success receipt for this operation in the selected run.
// Validate once per Step, independently of how many packages it published.
func verifiedWorkStep(state job.State, run string, d organization.OrganizationDecision, op execution.Operation) *job.Step {
	for i := range state.Steps {
		step := &state.Steps[i]
		s := step.ExecutionSpec
		if step.Workflow.State != workflow.Completed || s == nil || s.JobID != state.ID || s.StepID != step.Workflow.ID || s.Operation != op ||
			s.Parameters.ArchiveRunID != run || s.Parameters.OrganizationDecisionID != d.ID ||
			s.Parameters.MediaFolder != d.Folder || s.Parameters.InputRevision != d.InputRevision || s.Parameters.WorkspaceDriveID != d.WorkspaceDriveID ||
			step.OutputRecord == nil || step.OutputRecord.ValidateFor(*s) != nil {
			continue
		}
		return step
	}
	return nil
}

func workPublicationEvidence(run string, d organization.OrganizationDecision, first job.State, second []job.State) map[string]WorkPublicationEvidence {
	pub := verifiedWorkStep(first, run, d, execution.OperationOrganizeMedia)
	if pub == nil {
		return nil
	}
	spec := pub.ExecutionSpec
	sources := make(map[string]execution.InputReference, len(spec.Parameters.SourceInputs))
	for _, source := range spec.Parameters.SourceInputs {
		sources[source.OriginalAssetID] = source
	}
	proofs := make(map[string]WorkPublicationEvidence, len(spec.Outputs))
	originals := make(map[string]organization.Input, len(d.Inputs))
	for _, in := range d.Inputs {
		originals[in.OriginalAssetID] = in
	}
	verification := outputVerification(pub.OutputRecord, spec.Operation)
	for i, output := range pub.OutputRecord.Outputs {
		if output.Kind != execution.OutputOrganizedMedia || output.StorageID != spec.Parameters.ArchiveStorageID ||
			!fs.ValidPath(output.RelativePath) || strings.ContainsAny(output.RelativePath, "\\:\r\n\x00") ||
			!slices.Contains(verification[output.ID], output.VerificationReference(spec.Operation)) {
			continue
		}
		p := WorkPublicationEvidence{SubtitleState: "UNVERIFIED", CutMarkersState: "UNVERIFIED", RelativeMetadata: output.RelativePath,
			PackageRevision: 1, MetadataSHA256: output.Checksum}
		p.OriginalAssetID = spec.Outputs[i].OriginalAssetID
		original := originals[spec.Outputs[i].OriginalAssetID]
		if d.Disposition == vocabulary.OrganizationCompileSourceSequence && spec.Parameters.SourceTimeline != nil {
			p.SubtitleState, p.SubtitleReason = sequenceSubtitleState(d)
			if spec.Parameters.OccasionID != "" && len(spec.Outputs) == 1 {
				recordVerifiedCutMarkers(&p, spec, verifiedWorkStep(first, run, d, execution.OperationQCRendition))
			}
		} else if original.OriginalAssetID != "" && original.Inspection.ID != "" {
			p.CutMarkersState = "NOT_APPLICABLE"
			assessment := original.Inspection.SpeechAssessment
			switch {
			case assessment != nil:
				switch assessment.Decision {
				case mediaanalysis.SpeechSkip:
					p.SubtitleState, p.SubtitleReason = "NOT_APPLICABLE", assessment.Reason
				case mediaanalysis.SpeechReview:
					p.SubtitleState, p.SubtitleReason = "REVIEW_REQUIRED", assessment.Reason
				}
			case len(original.Inspection.AudioStreams) == 0:
				p.SubtitleState, p.SubtitleReason = "NOT_APPLICABLE", "NO_SOURCE_AUDIO"
			case spec.Parameters.OccasionID != "" && original.RenderSelection != nil && original.RenderSelection.Role == organization.RoleSource:
				p.SubtitleState, p.SubtitleReason = "NOT_APPLICABLE", "VJ_SOURCE"
			}
		}
		proofs[output.ID] = p
	}
	for _, state := range second {
		step := verifiedWorkStep(state, run, d, execution.OperationReviseArchivePackage)
		if step == nil || len(step.OutputRecord.Outputs) != 1 {
			continue
		}
		revision := step.ExecutionSpec
		params := revision.Parameters
		output := step.OutputRecord.Outputs[0]
		p, found := proofs[output.ID]
		originalID := p.OriginalAssetID
		if !found || params.ArchivePackageID != output.ID || output.Kind != execution.OutputArchiveRevision ||
			!sameRevisionSources(originalID, spec.Parameters, params, sources) ||
			output.StorageID != spec.Parameters.ArchiveStorageID || params.OccasionID != spec.Parameters.OccasionID ||
			p.RelativeMetadata != params.ArchivePackageMetadataPath || p.RelativeMetadata != output.RelativePath ||
			params.ArchivePackageRevision == 0 || params.ArchivePackageRevision+1 <= p.PackageRevision ||
			!slices.Contains(step.OutputRecord.VerificationReferences, output.VerificationReference(revision.Operation)) {
			continue
		}
		if !slices.ContainsFunc(revision.Inputs, func(in execution.InputReference) bool {
			return in.Kind == execution.OutputSubtitle && in.OriginalAssetID == originalID && in.ArtifactID != "" && in.StorageID == output.StorageID
		}) {
			continue
		}
		switch {
		case params.OccasionID != "":
			video, ok := archive.OccasionVideoPath(output.RelativePath)
			if !ok {
				continue
			}
			p.RelativeSubtitle = strings.TrimSuffix(video, ".mp4") + ".srt"
		case path.Base(output.RelativePath) == ".archive-package.json" || path.Base(output.RelativePath) == "metadata.json":
			p.RelativeSubtitle = path.Join(path.Dir(output.RelativePath), "subtitle.srt")
		default:
			continue
		}
		p.SubtitleState, p.SubtitleReason = "PUBLISHED", ""
		p.SubtitleReference = output.VerificationReference(revision.Operation)
		p.PackageRevision, p.MetadataSHA256 = params.ArchivePackageRevision+1, output.Checksum
		proofs[output.ID] = p
	}
	return proofs
}

func sequenceSubtitleState(d organization.OrganizationDecision) (string, string) {
	state, reason := "NOT_APPLICABLE", "SOURCE_SEQUENCE"
	for _, source := range d.Inputs {
		if d.TranscribesInput(source) {
			return "UNVERIFIED", ""
		}
		if assessment := source.Inspection.SpeechAssessment; assessment != nil {
			if assessment.Decision == mediaanalysis.SpeechReview {
				state, reason = "REVIEW_REQUIRED", "SOURCE_SPEECH_REVIEW"
			} else if state != "REVIEW_REQUIRED" {
				reason = "NO_ELIGIBLE_SPEECH"
			}
		}
	}
	return state, reason
}

func sameRevisionSources(originalID string, first, revision execution.StepExecutionParameters, sources map[string]execution.InputReference) bool {
	if originalID != "" {
		return len(revision.SourceInputs) == 1 && revision.SourceInputs[0].OriginalAssetID == originalID &&
			revision.SourceInputs[0].Checksum == sources[originalID].Checksum
	}
	timeline := first.SourceTimeline
	if first.Disposition != vocabulary.OrganizationCompileSourceSequence || revision.Disposition != first.Disposition ||
		!sameTimeline(timeline, revision.SourceTimeline) || timeline.DecisionID != first.OrganizationDecisionID ||
		len(sources) != len(timeline.Clips) || len(revision.SourceInputs) != len(timeline.Clips) {
		return false
	}
	for i, clip := range timeline.Clips {
		pub, found := sources[clip.OriginalAssetID]
		source := revision.SourceInputs[i]
		if !found || source.OriginalAssetID != clip.OriginalAssetID || source.Checksum != pub.Checksum ||
			source.StorageID != pub.StorageID || source.RelativePath != pub.RelativePath {
			return false
		}
	}
	return true
}

func sameTimeline(a, b *organization.SourceTimeline) bool {
	return a != nil && b != nil && a.ID == b.ID && a.Revision == b.Revision && a.DecisionID == b.DecisionID &&
		slices.Equal(a.Clips, b.Clips) && slices.Equal(a.Markers, b.Markers)
}

func recordVerifiedCutMarkers(p *WorkPublicationEvidence, publication *execution.StepExecutionSpec, checked *job.Step) {
	if checked == nil || len(checked.ExecutionSpec.Inputs) != 1 || len(checked.OutputRecord.Outputs) != 1 || len(publication.Inputs) != 1 {
		return
	}
	q := checked.ExecutionSpec
	video, published := q.Inputs[0], publication.Inputs[0]
	if video.Kind != execution.OutputRendition || published.Kind != execution.OutputRendition || video.Checksum != published.Checksum ||
		video.ArtifactID != published.ArtifactID || video.StorageID != published.StorageID || video.RelativePath != published.RelativePath ||
		q.Parameters.OccasionID != publication.Parameters.OccasionID {
		return
	}
	a, b := q.Parameters.SourceTimeline, publication.Parameters.SourceTimeline
	if !sameTimeline(a, b) || b.DecisionID != publication.Parameters.OrganizationDecisionID {
		return
	}
	output := checked.OutputRecord.Outputs[0]
	ref := execution.VerifiedCutMarkersReference(output.ID, video.Checksum)
	if output.Kind != execution.OutputQCAssessment || !slices.Contains(checked.OutputRecord.VerificationReferences, output.VerificationReference(q.Operation)) ||
		!slices.Contains(checked.OutputRecord.VerificationReferences, ref) {
		return
	}
	p.CutMarkersState, p.CutMarkersReference, p.CutMarkerCount = "VERIFIED", ref, len(b.Markers)
	for _, marker := range b.Markers[:min(len(b.Markers), 8)] {
		p.CutMarkerPositionsMillis = append(p.CutMarkerPositionsMillis, marker.AtMillis)
	}
}
