package archivetranscription

import (
	"context"
	"errors"
	"path"
	"strings"

	"videoarchive/internal/application/archiveorganization"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

var ErrStageOneProjection = errors.New("archive run stage-one projection is incomplete")

type OrganizationRuns interface {
	Receipts(context.Context) ([]organization.ArchiveOrganizationReceipt, error)
	LatestDecisionForArchiveRun(context.Context, string, string) (organization.OrganizationDecision, error)
}

type JobSnapshots interface {
	Load(string) (command.Snapshot, error)
}

// JobStageOneProjection rebuilds the trusted stage-one gate and package
// references from the organization receipt and immutable Job outputs. Browser
// input is deliberately not accepted at this boundary.
type JobStageOneProjection struct {
	runs OrganizationRuns
	jobs JobSnapshots
}

func NewJobStageOneProjection(runs OrganizationRuns, jobs JobSnapshots) (*JobStageOneProjection, error) {
	if runs == nil || jobs == nil {
		return nil, ErrStageOneProjection
	}
	return &JobStageOneProjection{runs: runs, jobs: jobs}, nil
}

func (projection *JobStageOneProjection) StageOne(ctx context.Context, archiveRun archiverun.State) ([]archiverun.FolderProgress, []StoredRecording, error) {
	receipts, err := projection.runs.Receipts(ctx)
	if err != nil {
		return nil, nil, err
	}
	var receipt organization.ArchiveOrganizationReceipt
	for _, candidate := range receipts {
		if candidate.ID == archiveRun.ID {
			receipt = candidate
			break
		}
	}
	if receipt.ID == "" || receipt.WorkerID != archiveRun.WorkerID || receipt.InputRevision != archiveRun.FolderDiscoveryRevision {
		return nil, nil, ErrStageOneProjection
	}
	owned := make(map[string]bool, len(archiveRun.FolderIDs))
	for _, folderID := range archiveRun.FolderIDs {
		owned[folderID] = true
	}
	progress := make([]archiverun.FolderProgress, 0, len(receipt.Folders))
	recordings := make([]StoredRecording, 0, len(receipt.Folders))
	seen := make(map[string]bool, len(receipt.Folders))
	for _, folder := range receipt.Folders {
		if !owned[folder.Folder] || seen[folder.Folder] {
			return nil, nil, ErrStageOneProjection
		}
		seen[folder.Folder] = true
		decision, err := projection.runs.LatestDecisionForArchiveRun(ctx, receipt.ID, folder.Folder)
		if err != nil {
			return nil, nil, err
		}
		folder.Decision = decision
		folder.JobID = archiveorganization.FolderJobID(receipt.ID, receipt.SessionID, receipt.InputRevision, folder.Folder)
		if decision.Disposition == vocabulary.OrganizationExcludeFromRun {
			progress = append(progress, archiverun.FolderProgress{FolderID: folder.Folder, Disposition: decision.Disposition, StageOne: workflow.Completed})
			continue
		}
		if decision.Disposition == vocabulary.OrganizationHold {
			progress = append(progress, archiverun.FolderProgress{
				FolderID: folder.Folder, Disposition: decision.Disposition, StageOne: workflow.Waiting,
			})
			continue
		}
		if strings.TrimSpace(folder.JobID) == "" {
			return nil, nil, ErrStageOneProjection
		}
		snapshot, err := projection.jobs.Load(folder.JobID)
		if err != nil {
			return nil, nil, err
		}
		state, err := job.Decode(snapshot)
		if err != nil {
			return nil, nil, err
		}
		stageState := stageOneState(state)
		stored := completedStep(state, "organize") != nil
		progress = append(progress, archiverun.FolderProgress{
			FolderID: folder.Folder, Disposition: folder.Decision.Disposition, StageOne: stageState, Stored: stored,
		})
		if !stored || stageState != workflow.Completed || !organization.TranscriptionEligible(folder.Decision, true) {
			continue
		}
		folderRecordings, err := storedRecordingsFromJob(archiveRun, folder, state)
		if err != nil {
			return nil, nil, err
		}
		progress[len(progress)-1].TranscriptionEligible = len(folderRecordings) > 0
		recordings = append(recordings, folderRecordings...)
	}
	if len(seen) != len(owned) {
		return nil, nil, ErrStageOneProjection
	}
	return progress, recordings, nil
}

func stageOneState(state job.State) workflow.StepState {
	allCompleted := true
	for _, step := range state.Steps {
		if step.Workflow.State != workflow.Completed {
			allCompleted = false
		}
	}
	if allCompleted {
		return workflow.Completed
	}
	for _, step := range state.Steps {
		if step.Workflow.ID == state.CurrentStepID {
			return step.Workflow.State
		}
	}
	return workflow.Failed
}

func completedStep(state job.State, stepID string) *job.Step {
	for index := range state.Steps {
		step := &state.Steps[index]
		if step.Workflow.ID == stepID && step.Workflow.State == workflow.Completed && step.ExecutionSpec != nil && step.OutputRecord != nil {
			return step
		}
	}
	return nil
}

func storedRecordingsFromJob(archiveRun archiverun.State, folder organization.CoordinatedFolder, state job.State) ([]StoredRecording, error) {
	organized := completedStep(state, "organize")
	if organized == nil || len(organized.OutputRecord.Outputs) == 0 ||
		len(organized.OutputRecord.Outputs) != len(organized.ExecutionSpec.Outputs) {
		return nil, ErrStageOneProjection
	}
	parameters := organized.ExecutionSpec.Parameters
	if parameters.OrganizationDecisionID != folder.Decision.ID || parameters.Disposition != folder.Decision.Disposition || !parameters.Disposition.ProducesMedia() {
		return nil, ErrStageOneProjection
	}
	sources := make(map[string]execution.InputReference, len(parameters.SourceInputs))
	for _, source := range parameters.SourceInputs {
		if source.OriginalAssetID == "" || sources[source.OriginalAssetID].OriginalAssetID != "" {
			return nil, ErrStageOneProjection
		}
		sources[source.OriginalAssetID] = source
	}
	decisionInputs := make(map[string]organization.Input, len(folder.Decision.Inputs))
	for _, input := range folder.Decision.Inputs {
		decisionInputs[input.OriginalAssetID] = input
	}
	// Organize verified these exact bytes when publishing the video. Sequence
	// renditions use the empty original ID and one timeline for all originals.
	videos := make(map[string]execution.InputReference, len(organized.ExecutionSpec.Inputs))
	for _, video := range organized.ExecutionSpec.Inputs {
		if videos[video.OriginalAssetID].Checksum != "" || video.Checksum == "" {
			return nil, ErrStageOneProjection
		}
		videos[video.OriginalAssetID] = video
	}
	var sequence []execution.InputReference
	timeline := parameters.SourceTimeline
	if parameters.Disposition == vocabulary.OrganizationCompileSourceSequence {
		if timeline == nil || timeline.Validate() != nil || timeline.DecisionID != folder.Decision.ID ||
			len(timeline.Clips) != len(sources) || len(organized.OutputRecord.Outputs) != 1 {
			return nil, ErrStageOneProjection
		}
		for _, clip := range timeline.Clips {
			source, exists := sources[clip.OriginalAssetID]
			if !exists {
				return nil, ErrStageOneProjection
			}
			sequence = append(sequence, source)
		}
	} else if timeline != nil {
		return nil, ErrStageOneProjection
	}
	var result []StoredRecording
	for i, pkg := range organized.OutputRecord.Outputs {
		target := organized.ExecutionSpec.Outputs[i]
		originalID := target.OriginalAssetID
		video, found := videos[originalID]
		if !found || pkg.Kind != execution.OutputOrganizedMedia || target.Kind != pkg.Kind || pkg.ID != target.ID ||
			pkg.RelativePath != target.RelativePath || pkg.StorageID != archiveRun.ArchiveStorageID ||
			(sequence != nil) != (originalID == "") {
			return nil, ErrStageOneProjection
		}
		inputs := sequence
		if inputs == nil {
			source, found := sources[originalID]
			if !found {
				return nil, ErrStageOneProjection
			}
			inputs = []execution.InputReference{source}
		}
		var eligible bool
		var videoArtifactID string
		names := make([]string, 0, len(inputs))
		for i, source := range inputs {
			input, ok := decisionInputs[source.OriginalAssetID]
			if !ok || (input.Inspection.OriginalChecksum != "" && input.Inspection.OriginalChecksum != source.Checksum) {
				return nil, ErrStageOneProjection
			}
			if a := input.Inspection.SpeechAssessment; a != nil {
				// The organized input identifies the rendition whose verified bytes
				// were copied to this package. Historical jobs keep their previous ID.
				videoArtifactID = video.ArtifactID
				inputs[i].SpeechAssessment = a
			}
			eligible = eligible || (source.HasAudio && folder.Decision.TranscribesInput(input))
			names = append(names, source.OriginalName)
		}
		if !eligible {
			continue
		}
		profileReference := parameters.SelectedProfileReference
		var stream *int
		if sequence != nil {
			// The sequence muxer publishes one video followed by the merged audio track.
			index := 1
			stream = &index
		} else {
			source := inputs[0]
			if source.ProfileReference != "" && (profileReference == "" || parameters.Disposition == vocabulary.OrganizationAsIs) {
				profileReference = source.ProfileReference
			}
			inspection := decisionInputs[originalID].Inspection
			if assessment := inspection.SpeechAssessment; assessment != nil {
				for ordinal, audio := range inspection.AudioStreams {
					if audio.Index == assessment.StreamIndex {
						index := audio.Index
						if parameters.Disposition == vocabulary.OrganizationRenderRecordings {
							// Individual renders map one video, then all original audio streams.
							index = 1 + ordinal
						}
						stream = &index
						break
					}
				}
				if stream == nil {
					return nil, ErrStageOneProjection
				}
			}
		}
		var videoPath string
		if parameters.OccasionID != "" {
			var ok bool
			videoPath, ok = archive.OccasionVideoPath(pkg.RelativePath)
			if !ok {
				return nil, ErrStageOneProjection
			}
		} else {
			presentation, err := archive.PresentPackage(pkg.ID, folder.Folder, names)
			if err != nil {
				return nil, ErrStageOneProjection
			}
			name := presentation.VideoFileName
			if pkg.RelativePath == path.Join("packages", pkg.ID, "revisions", "000001", "metadata.json") {
				name = "video.mp4"
			}
			videoPath = path.Join(path.Dir(pkg.RelativePath), name)
		}
		result = append(result, StoredRecording{
			FolderID: folder.Folder, WorkspaceDriveID: parameters.WorkspaceDriveID, OccasionID: parameters.OccasionID,
			OriginalAssetID: originalID, OrganizationDecisionID: parameters.OrganizationDecisionID,
			Disposition: parameters.Disposition, ArchivePackageID: pkg.ID, ArchivePackageRevision: 1,
			ArchivePackageMetadataPath: pkg.RelativePath, VideoRelativePath: videoPath, VideoArtifactID: videoArtifactID,
			VideoChecksum: video.Checksum, SelectedProfileReference: profileReference, AudioStreamIndex: stream,
			SourceInputs: inputs, SourceTimeline: timeline, TranscriptionEligible: true,
		})
	}
	return result, nil
}

var _ StageOneProjection = (*JobStageOneProjection)(nil)
