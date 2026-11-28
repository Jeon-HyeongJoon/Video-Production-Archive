package archiveintakeworkspace_test

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/adapter/sqlitearchiveworkspace"
	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/application/archivework"
	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/application/jobcontrol"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/asset"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/intake"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
	"videoarchive/internal/core/workflow"
)

// Requirement: DSH-059
func TestPendingRunProjectsSelectedFoldersAndFencedInspectionProgress(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	run := archiverun.State{
		ID: "RUN", Revision: 1, WorkerID: "worker", SourceVolumeID: "volume", SourcePhysicalDeviceID: "disk",
		SourceStorageID: "source", ArchiveStorageID: "archive", FolderDiscoveryRevision: 7, FolderIDs: []string{"A", "B"},
		SelectedBy: command.Actor{Type: command.HumanActor, ID: "operator"}, CreatedAt: now,
		StageOwnerships: []archiverun.StageOwnership{{Kind: archiverun.OrganizationStage}, {Kind: archiverun.TranscriptionStage}},
	}
	ledger := workstationJobs{run.ID: archiveRunSnapshot(t, run)}
	statuses := statusInventory{{WorkerID: "worker", State: "ONLINE", Metrics: worker.Metrics{
		StorageObservations: []worker.StorageObservation{{StorageID: "source", DiscoveryState: vocabulary.FolderDiscoveryReady, DiscoveryRevision: 7,
			Folders: []worker.MediaFolderObservation{{Folder: "outside", VideoCount: 17}, {Folder: "A", VideoCount: 2}, {Folder: "B", VideoCount: 1}}}},
	}}}
	candidates := candidateInventory{{VolumeID: "volume", StorageID: "source", WorkerID: "worker", Revision: 2, Connected: true}}
	drives, err := archiveintakeworkspace.New(workstationStore{}, ledger, archiveintakeworkspace.WithInventory(candidates, storageInventory{}, statuses, func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlitearchiveworkspace.Open(filepath.Join(t.TempDir(), "dashboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	jobs, err := archiveworkspace.NewQueryService(store)
	if err != nil {
		t.Fatal(err)
	}
	work, err := archivework.New(ledger, jobs, drives)
	if err != nil {
		t.Fatal(err)
	}
	drive, err := drives.Projection(ctx)
	if err != nil || len(drive) != 1 || drive[0].FolderCount != 2 || drive[0].FileCount != 3 || drive[0].FileCountUnknown ||
		drive[0].DiscoveredFileCount != 20 || drive[0].Folders[0].VideoCount != 2 || drive[0].Folders[1].VideoCount != 1 {
		t.Fatalf("selected scope before inspection: %+v, %v", drive, err)
	}
	detail, err := work.Detail(ctx, run.ID)
	if err != nil || !reflect.DeepEqual(detail.FolderIDs, run.FolderIDs) || detail.Summary.VideoCount != 3 ||
		detail.Summary.Items != nil || detail.Summary.ResultCount != 0 || len(detail.Children) != 0 {
		t.Fatalf("persisted run before inspection assignment: %+v, %v", detail, err)
	}
	statuses[0].Metrics.StorageObservations[0].DiscoveryRevision++
	drive, err = drives.Projection(ctx)
	if err != nil || len(drive) != 1 || !drive[0].FileCountUnknown || !drive[0].Folders[0].VideoCountUnknown || !drive[0].Folders[1].VideoCountUnknown {
		t.Fatalf("new discovery revision became evidence for the pinned run: %+v, %v", drive, err)
	}
	spec, err := execution.NewStepExecutionSpec(execution.StepExecutionSpec{
		JobID: "inspect-job", StepID: "inspect", TemplateName: "archive-intake-inspection", Operation: execution.OperationInspectMedia,
		Outputs: []execution.OutputTarget{{ID: "manifest", Kind: execution.OutputMediaInspection, StorageID: "archive", RelativePath: "staging/inspection.json"}},
		Parameters: execution.StepExecutionParameters{ArchiveRunID: run.ID, ArchiveIntakeSessionID: "session", WorkspaceDriveID: "volume",
			StartIdempotencyKey: "start", SourceStorageID: "source", ArchiveStorageID: "archive", InputRevision: 7, FolderIDs: run.FolderIDs,
			RequestedBy: "operator", RequestedAt: now},
	})
	if err != nil {
		t.Fatal(err)
	}
	state := job.State{ID: spec.JobID, TemplateName: spec.TemplateName, TargetTitle: "volume", CurrentStepID: spec.StepID,
		Steps: []job.Step{{Workflow: workflow.Step{ID: spec.StepID, State: workflow.Running, LastFencingToken: 1},
			ExecutionSpec: &spec, ExecutorKind: vocabulary.ExecutorWorker, LastEventAt: now}}}
	step := &state.Steps[0]
	observe := func(phase string, index, required, skipped, review uint32) {
		step.ProgressEvidence = append(step.ProgressEvidence, job.StepProgressEvidence{FencingToken: step.Workflow.LastFencingToken,
			Update: execution.ProgressUpdate{Operation: spec.Operation, Status: execution.ProgressInspecting, InputCount: 3, InputIndex: index,
				InspectionPhase: phase, SpeechRequired: required, SpeechSkipped: skipped, SpeechReview: review}})
	}
	check := func(want *archiveworkspace.ItemProgress) {
		t.Helper()
		state.Revision++
		ledger[state.ID] = jobSnapshot(t, state)
		if err := jobcontrol.RebuildProjections(ctx, ledger, store); err != nil {
			t.Fatal(err)
		}
		list, err := work.Inbox(ctx)
		if err != nil || len(list) != 1 || list[0].ResultCount != 0 || list[0].VideoCountUnknown != (want == nil) ||
			(want != nil && list[0].VideoCount != want.Total) {
			t.Fatalf("inspection scope or publication count: %+v, %v", list, err)
		}
		d, err := work.Detail(ctx, run.ID)
		if err != nil || len(d.Children) != 1 || !reflect.DeepEqual(run.FolderIDs, d.FolderIDs) {
			t.Fatalf("pinned run detail: %+v, %v", d, err)
		}
		j, err := jobs.Detail(ctx, state.ID)
		if err != nil || len(j.Steps) != 1 {
			t.Fatalf("inspection job: %+v, %v", j, err)
		}
		for _, got := range []*archiveworkspace.ItemProgress{list[0].Items, d.Summary.Items, d.Children[0].Job.Items, j.Summary.Items, j.Steps[0].Items} {
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("inspection items: got %+v, want %+v", got, want)
			}
		}
	}
	want := func(phase string, current, completed, attempt int, required, skipped, review uint32) *archiveworkspace.ItemProgress {
		return &archiveworkspace.ItemProgress{Operation: spec.Operation, InspectionPhase: phase, Total: 3,
			Current: current, Completed: completed, Attempt: attempt, SpeechRequired: &required, SpeechSkipped: &skipped, SpeechReview: &review}
	}

	check(nil) // No current file or assessment has been reported.
	observe(execution.InspectionSpeechAssessment, 3, 1, 1, 0)
	check(want(execution.InspectionSpeechAssessment, 3, 2, 1, 1, 1, 0))
	step.Workflow.State, step.Workflow.Attempt = workflow.Queued, 1
	check(nil)
	step.Workflow.State, step.Workflow.LastFencingToken = workflow.Running, 2
	check(nil)
	observe(execution.InspectionOriginalCheck, 1, 0, 0, 0)
	check(want(execution.InspectionOriginalCheck, 1, 0, 2, 0, 0, 0))
	observe(execution.InspectionFileComplete, 1, 0, 0, 1)
	check(want(execution.InspectionFileComplete, 1, 1, 2, 0, 0, 1))

	step.Workflow.State, step.ProgressEvidence = workflow.Completed, nil
	record := inspectionProgressRecord(t, spec, now)
	step.OutputRecord = &record
	check(want(execution.InspectionFileComplete, 0, 3, 2, 1, 1, 1))
	step.Workflow.LastFencingToken++
	check(nil)
	step.Workflow.LastFencingToken = 0 // Legacy snapshot retains the verified output record.
	for i := range record.InspectedMedia {
		record.InspectedMedia[i].Inspection.SpeechAssessment = nil
	}
	old := want(execution.InspectionFileComplete, 0, 3, 2, 0, 0, 0)
	old.SpeechRequired, old.SpeechSkipped, old.SpeechReview = nil, nil, nil
	check(old)
	record.VerificationReferences = nil
	check(nil)
}

func inspectionProgressRecord(t *testing.T, spec execution.StepExecutionSpec, now time.Time) execution.StepOutputRecord {
	t.Helper()
	checksum := strings.Repeat("c", 64)
	var files []execution.InspectedMedia
	for i, decision := range []string{mediaanalysis.SpeechTranscribe, mediaanalysis.SpeechSkip, mediaanalysis.SpeechReview} {
		folder := spec.Parameters.FolderIDs[i/2]
		name := fmt.Sprintf("%d.mp4", i)
		observation := intake.InputFileObservation{ID: "observation-" + name, StorageID: "source", WorkspaceDriveID: "volume",
			RelativePath: folder + "/" + name, OriginalName: name, SizeBytes: 2000, Checksum: checksum, ObservedBy: "worker", ObservedAt: now}
		original, err := asset.RegisterOriginalAsset("asset-"+name, observation, "operator", now)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, execution.InspectedMedia{Folder: folder, Observation: observation, Original: original,
			Inspection: mediaanalysis.MediaInspection{ID: "inspection-" + name, OriginalAssetID: original.ID, OriginalChecksum: checksum,
				Containers: []string{"mp4"}, DurationMillis: 1000, SizeBytes: 2000, ProcessorVersion: "fixture", ObservedBy: "worker", InspectedAt: now,
				VideoStreams: []mediaanalysis.VideoStream{{Codec: "h264", Width: 16, Height: 16, FrameRate: mediaanalysis.Rational{Numerator: 30, Denominator: 1}}},
				AudioStreams: []mediaanalysis.AudioStream{{Index: 1, Codec: "aac", SampleRateHz: 48000, Channels: 2}},
				SpeechAssessment: &mediaanalysis.SpeechAssessment{Decision: decision, Method: "fixture", Reason: "test", StreamIndex: 1,
					AnalyzedMillis: 1000, SpeechMillis: 500, Windows: 1, ModelSHA256: checksum}}})
	}
	target := spec.Outputs[0]
	output := execution.StepOutput{ID: target.ID, Kind: target.Kind, StorageID: target.StorageID, RelativePath: target.RelativePath, Checksum: checksum}
	record, err := execution.NewStepOutputRecordWithInspections(spec, 2, "worker", now, []execution.StepOutput{output}, []string{output.VerificationReference(spec.Operation)}, files)
	if err != nil {
		t.Fatal(err)
	}
	return record
}
