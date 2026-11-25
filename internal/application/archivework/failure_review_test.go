package archivework_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"videoarchive/internal/adapter/sqlitearchiveorganization"
	"videoarchive/internal/adapter/sqlitearchiveworkspace"
	"videoarchive/internal/adapter/sqlitebase"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/application/archivework"
	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/application/jobcontrol"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/transcription"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

type reviewDrives []archiveintakeworkspace.DriveView

func (d reviewDrives) Projection(context.Context) ([]archiveintakeworkspace.DriveView, error) {
	return d, nil
}

// Place a Job revision change directly between validation and the SQL commit.
type reviewLedger struct {
	*sqlitecommand.Store
	beforeCommit func()
}

func (l *reviewLedger) Commit(key string, commit command.Commit) error {
	if l.beforeCommit != nil && commit.CreateTarget {
		f := l.beforeCommit
		l.beforeCommit = nil
		f()
	}
	return l.Store.Commit(key, commit)
}

func storedReviewResult(t *testing.T, output archiveintakeworkspace.CompletedWorkView) func() {
	t.Helper()
	root, err := archive.OpenStorageRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	media, err := os.ReadFile(filepath.Join("..", "workerexecutor", "testdata", "recovery.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := root.MkdirAll("A", 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		output.ArchiveRelativePath: media,
		"archive-catalog.csv":      []byte("package_id,video_path\n" + output.ArchivePackageID + "," + output.ArchiveRelativePath + "\n"),
	}
	sums := make(map[string]string)
	for name, data := range files {
		if err := root.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, sums[name], err = root.FileSHA256(name)
		if err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		t.Helper()
		for name, before := range sums {
			_, after, err := root.FileSHA256(name)
			if err != nil || before != after {
				t.Fatalf("%s: %s -> %s: %v", name, before, after, err)
			}
		}
	}
}

// Requirement: DSH-057
func TestFailureAcknowledgmentSurvivesRestartAndAppliesOnlyToReviewedJobs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 25, 4, 0, 0, 0, time.UTC)
	human := command.Actor{Type: command.HumanActor, ID: "operator-1"}
	archivist := command.Actor{Type: command.ArchivistActor, ID: "archivist:SESSION-1"}
	run := archiverun.State{
		ID: "RUN-A", Revision: 1, WorkerID: "worker", SourceStorageID: "source", SourceVolumeID: "drive", SourcePhysicalDeviceID: "disk",
		ArchiveStorageID: "destination", StartIdempotencyKey: "run-a", FolderDiscoveryRevision: 1, FolderIDs: []string{"A"},
		SelectedBy: human, StageOwnerships: []archiverun.StageOwnership{{Kind: archiverun.OrganizationStage}, {Kind: archiverun.TranscriptionStage}}, CreatedAt: now,
	}
	drives := reviewDrives{{ArchiveRunID: run.ID, CompletedWork: []archiveintakeworkspace.CompletedWorkView{{ArchiveRunID: run.ID, ArchivePackageID: "PKG-1", ArchiveRelativePath: "A/result.mp4"}}}}
	checkStoredResult := storedReviewResult(t, drives[0].CompletedWork[0])
	dbPath := filepath.Join(t.TempDir(), "control.db")
	var ledger *reviewLedger
	var projections *sqlitearchiveworkspace.Store
	var service *archivework.Service
	open := func() {
		store, err := sqlitecommand.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		ledger = &reviewLedger{Store: store}
		projections, err = sqlitearchiveworkspace.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		queries, err := archiveworkspace.NewQueryService(projections)
		if err != nil {
			t.Fatal(err)
		}
		service, err = archivework.NewWithFailureAcknowledgments(ledger, queries, drives, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
	}
	closeDB := func() {
		if err := projections.Close(); err != nil {
			t.Fatal(err)
		}
		if err := ledger.Close(); err != nil {
			t.Fatal(err)
		}
	}
	open()
	defer closeDB()
	write := func(id string, revision uint64, value any) {
		t.Helper()
		state, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		idempotencyKey := fmt.Sprintf("fixture:%s:%d", id, revision)
		executor := command.NewAuthorizedCreatingExecutor(ledger.Store, nil, func(command.Envelope, command.Snapshot) (command.Change, error) {
			return command.Change{Revision: revision, State: state, Events: []command.Event{{EventID: idempotencyKey, EventType: "FixtureRecorded"}}}, nil
		})
		_, err = executor.Execute(command.Envelope{CommandID: idempotencyKey, CommandType: "fixture.record", IdempotencyKey: idempotencyKey,
			Actor: human, RequestedVia: "test", Reason: "record fixture", TargetID: id, ExpectedRevision: revision - 1})
		if err != nil {
			t.Fatal(err)
		}
	}
	makeJob := func(id, runID string, state workflow.StepState) job.State {
		step := job.Step{Workflow: workflow.Step{ID: "publish", State: state}, ExecutorKind: vocabulary.ExecutorWorker, LastEventAt: now}
		if state == workflow.Failed {
			step.ErrorClass = "OUTPUT_FAILURE"
			step.FailureEvidence = []job.StepFailureEvidence{{EvidenceID: id + "-failure-1", StepID: "publish", FailureSequence: 1, ResultingState: state}}
		}
		if runID != "" {
			step.ExecutionSpec = &execution.StepExecutionSpec{Parameters: execution.StepExecutionParameters{ArchiveRunID: runID, MediaFolder: "A"}}
		}
		return job.State{ID: id, Revision: 1, CurrentStepID: "publish", TemplateName: "archive-intake-as-is", TargetTitle: "A", Steps: []job.Step{step}}
	}
	rebuild := func() {
		t.Helper()
		if err := jobcontrol.RebuildProjections(ctx, ledger, projections); err != nil {
			t.Fatal(err)
		}
	}
	view := func(id string) archivework.View {
		t.Helper()
		v, err := service.Detail(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	ack := func(id, token string, actor command.Actor, request string, want error) {
		t.Helper()
		if err := service.AcknowledgeFailure(ctx, id, token, actor, request); !errors.Is(err, want) {
			t.Fatalf("acknowledge %s, request %s: got %v, want %v", id, request, err, want)
		}
	}
	child := makeJob("JOB-A", run.ID, workflow.Failed)
	standalone := makeJob("JOB-B", "", workflow.Failed)
	// Older failed Jobs have the persisted step and revision without a
	// separate Worker failure-evidence record.
	standalone.Steps[0].FailureEvidence = nil
	standalone.Steps = append(standalone.Steps, job.Step{Workflow: workflow.Step{ID: "catalog", State: workflow.Queued, Dependencies: []string{standalone.CurrentStepID}}, ExecutorKind: vocabulary.ExecutorWorker, LastEventAt: now})
	complete := makeJob("JOB-DONE", "", workflow.Completed)
	write(run.ID, 1, run)
	for _, j := range []job.State{child, standalone, complete} {
		write(j.ID, 1, j)
	}
	rebuild()
	before, separate := view(run.ID), view(standalone.ID)
	token, standaloneToken := before.Summary.FailureReviewToken, separate.Summary.FailureReviewToken
	if token == "" || token == standaloneToken || standaloneToken == "" || before.Summary.FailureAcknowledged || before.Summary.ResultCount != 1 ||
		view(complete.ID).Summary.FailureReviewToken != "" {
		t.Fatal("incorrect failure scope or published result")
	}
	ack(run.ID, standaloneToken, human, "wrong-work", archivework.ErrFailureReviewChanged)
	ack(complete.ID, "", archivist, "completed", archivework.ErrFailureReviewChanged)
	ack(run.ID, token, command.Actor{Type: command.SystemActor, ID: "system"}, "automatic", command.ErrInvalidEnvelope)

	original, err := ledger.ListSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	ack(run.ID, token, archivist, "TOOL-CALL-1", nil)
	ack(run.ID, token, archivist, "TOOL-CALL-1", nil)
	ack(run.ID, token, human, "independent-read", nil)
	ack(standalone.ID, standaloneToken, human, "TOOL-CALL-1", command.ErrIdempotencyConflict)
	ack(standalone.ID, standaloneToken, human, "independent-read", command.ErrIdempotencyConflict)
	if view(standalone.ID).Summary.FailureAcknowledged {
		t.Fatal("another work inherited the review")
	}
	attempts := make(chan error, 4)
	for range cap(attempts) {
		go func() {
			attempts <- service.AcknowledgeFailure(ctx, standalone.ID, standaloneToken, human, "operator-request")
		}()
	}
	for range cap(attempts) {
		if err := <-attempts; err != nil {
			t.Fatal("concurrent replay", err)
		}
	}
	closeDB()
	open()
	rebuild()
	ack(run.ID, token, archivist, "TOOL-CALL-1", nil)
	after := view(run.ID)
	if !after.Summary.FailureAcknowledged || after.Summary.State != archivework.StateFailed || after.Summary.ResultCount != 1 ||
		after.Summary.FailureReviewToken != token || !reflect.DeepEqual(after.Failures, before.Failures) ||
		!reflect.DeepEqual(after.CompletedWork, before.CompletedWork) || !view(standalone.ID).Summary.FailureAcknowledged {
		t.Fatal("restart lost the review or original outcome")
	}
	for _, old := range original {
		current, err := ledger.Load(old.TargetID)
		if err != nil || !reflect.DeepEqual(current, old) {
			t.Fatalf("source aggregate changed: %s, %v", old.TargetID, err)
		}
	}
	// Inspect the public audit records and the independent immutable snapshot.
	for _, tc := range []struct {
		request, workID, token, evidence, via string
		actor                                 command.Actor
	}{
		{"TOOL-CALL-1", run.ID, token, "JOB-A-failure-1", "mcp", archivist},
		{"operator-request", standalone.ID, standaloneToken, "", "archive_workspace", human},
	} {
		key := "acknowledge-work-failure:" + tc.request
		receipt, ok, err := ledger.FindReceipt(key)
		if err != nil || !ok || len(receipt.Result.Events) != 1 {
			t.Fatalf("missing receipt for %s: %v", key, err)
		}
		event := receipt.Result.Events[0]
		envelope, err := ledger.AcceptedEnvelope(receipt.Result.CommandID, key)
		if err != nil || event.EventType != "WorkFailureAcknowledged" || event.Actor != tc.actor || envelope.Actor != tc.actor ||
			envelope.RequestedVia != tc.via || envelope.Parameters["request_id"] != tc.request ||
			event.Payload["review_token"] != tc.token || event.Payload["work_id"] != tc.workID {
			t.Fatalf("incorrect audit record for %s", key)
		}
		stored, err := ledger.Load(event.TargetID)
		var record struct {
			Actor          command.Actor
			WorkID         string    `json:"work_id"`
			RequestID      string    `json:"request_id"`
			AcknowledgedAt time.Time `json:"acknowledged_at"`
			Failures       []struct {
				EvidenceID string `json:"failure_evidence_id"`
				Revision   uint64 `json:"job_revision"`
			}
		}
		if err != nil || stored.Revision != 1 || json.Unmarshal(stored.State, &record) != nil || record.Actor != tc.actor || record.WorkID != tc.workID ||
			record.RequestID != tc.request || !record.AcknowledgedAt.Equal(now) || len(record.Failures) != 1 ||
			record.Failures[0].EvidenceID != tc.evidence || record.Failures[0].Revision != 1 {
			t.Fatalf("incorrect acknowledgment: %s, %v", stored.State, err)
		}
	}
	db, release, err := sqlitebase.Acquire(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var sourceEvents, reviewEvents int
	if err := db.QueryRow("SELECT COUNT(*) FILTER (WHERE json_extract(payload,'$.event_type') = 'FixtureRecorded'), COUNT(*) FILTER (WHERE json_extract(payload,'$.event_type') = 'WorkFailureAcknowledged') FROM domain_events").Scan(&sourceEvents, &reviewEvents); err != nil || sourceEvents != 4 || reviewEvents != 2 {
		t.Fatalf("events after replay: original=%d review=%d err=%v", sourceEvents, reviewEvents, err)
	}
	requirePending := func(reason string) {
		t.Helper()
		summary := view(run.ID).Summary
		if summary.State != archivework.StateFailed || summary.FailureReviewToken != "" || summary.FailureAcknowledged {
			t.Errorf("%s: state=%s token=%q acknowledged=%v", reason, summary.State, summary.FailureReviewToken, summary.FailureAcknowledged)
		}
		if err := service.AcknowledgeFailure(ctx, run.ID, token, archivist, "TOOL-CALL-1"); !errors.Is(err, archivework.ErrFailureReviewChanged) {
			t.Errorf("%s: replay of previous acknowledgment: %v", reason, err)
		}
	}
	drives[0].HoldCount = 1
	requirePending("same run has an open HOLD")
	drives[0].HoldCount = 0
	drives[0].ArchiveRunState = "TRANSCRIPTION_READY"
	requirePending("same run has a transcription follow-up")
	drives[0].ArchiveRunState = "COMPLETED"
	drives[0].Folders = []archiveintakeworkspace.FolderView{{Folder: "A", DecisionID: "organize-A", StepState: workflow.Queued}}
	requirePending("folder decision with a pending organization Job")
	drives[0].Folders = nil
	branch := makeJob("JOB-BRANCHED", "", workflow.Failed)
	branch.Steps = append(branch.Steps, job.Step{Workflow: workflow.Step{ID: "independent", State: workflow.Queued}, ExecutorKind: vocabulary.ExecutorWorker, LastEventAt: now})
	write(branch.ID, branch.Revision, branch)
	rebuild()
	if got := view(branch.ID).Summary; got.FailureReviewToken != "" || got.FailureAcknowledged {
		t.Fatalf("independently runnable branch was hidden by the failed current step: %+v", got)
	}

	sibling := makeJob("JOB-SIBLING", run.ID, workflow.Queued)
	write(sibling.ID, sibling.Revision, sibling)
	requirePending("newly queued sibling is not in the Job read model yet")
	for _, state := range []workflow.StepState{workflow.Queued, workflow.Running, workflow.Waiting} {
		sibling.Revision++
		sibling.Steps[0].Workflow.State = state
		if state == workflow.Waiting {
			sibling.Steps[0].Workflow.WaitReason = vocabulary.WaitApproval
			sibling.Steps[0].ErrorClass = "RETRY_PENDING"
		}
		write(sibling.ID, sibling.Revision, sibling)
		rebuild()
		requirePending(string(state))
	}
	sibling.Revision++
	sibling.Steps[0].Workflow.State, sibling.Steps[0].Workflow.WaitReason, sibling.Steps[0].ErrorClass = workflow.Completed, "", ""
	write(sibling.ID, sibling.Revision, sibling)
	rebuild()
	if done := view(run.ID).Summary; done.FailureReviewToken == "" || done.State != archivework.StateFailed {
		t.Fatalf("terminal sibling prevented review of the remaining failure: %+v", done)
	}
	second := makeJob("JOB-A-2", run.ID, workflow.Failed)
	write(second.ID, 1, second)
	rebuild()
	next := view(run.ID)
	if next.Summary.FailureAcknowledged || next.Summary.FailureReviewToken == "" || next.Summary.FailureReviewToken == token || len(next.Failures) != 2 {
		t.Fatal("newly failed child inherited a past review")
	}
	ack(run.ID, token, archivist, "TOOL-CALL-1", archivework.ErrFailureReviewChanged)
	ledger.beforeCommit = func() {
		sibling.Revision++
		sibling.CurrentStepID = "catalog"
		sibling.Steps = append(sibling.Steps, job.Step{Workflow: workflow.Step{ID: "catalog", State: workflow.Queued}, ExecutorKind: vocabulary.ExecutorWorker, LastEventAt: now})
		write(sibling.ID, sibling.Revision, sibling)
	}
	ack(run.ID, next.Summary.FailureReviewToken, human, "sibling-changed-during-commit", archivework.ErrFailureReviewChanged)
	if _, found, err := ledger.FindReceipt("acknowledge-work-failure:sibling-changed-during-commit"); err != nil || found {
		t.Fatal("changed sibling received a success receipt", err)
	}
	rebuild()
	requirePending("queued catalog step following a completed sibling step")
	sibling.Revision++
	sibling.Steps[1].Workflow.State = workflow.Cancelled
	write(sibling.ID, sibling.Revision, sibling)
	rebuild()
	next = view(run.ID)
	if next.Summary.FailureReviewToken == "" || next.Summary.FailureAcknowledged {
		t.Fatal("fully terminal run with a cancelled sibling must be reviewable")
	}
	ledger.beforeCommit = func() {
		child.Revision++
		child.Steps[0].FailureEvidence = append(child.Steps[0].FailureEvidence, job.StepFailureEvidence{EvidenceID: "JOB-A-failure-2", FailureSequence: 2, StepID: "publish", ResultingState: workflow.Failed})
		write(child.ID, child.Revision, child)
	}
	ack(run.ID, next.Summary.FailureReviewToken, human, "racing", archivework.ErrFailureReviewChanged)
	if _, found, err := ledger.FindReceipt("acknowledge-work-failure:racing"); err != nil || found {
		t.Fatal("stale commit leaked a receipt", err)
	}
	if view(run.ID).Summary.FailureReviewToken != "" {
		t.Fatal("stale read projection issued a review token")
	}
	rebuild()
	latest := view(run.ID)
	if latest.Summary.FailureAcknowledged || latest.Summary.FailureReviewToken == "" || latest.Summary.FailureReviewToken == next.Summary.FailureReviewToken {
		t.Fatal("changed Job inherited a past review")
	}
	ack(run.ID, next.Summary.FailureReviewToken, human, "late", archivework.ErrFailureReviewChanged)
	ack(run.ID, latest.Summary.FailureReviewToken, human, "fresh", nil)
	t.Run("folder holds and transcript quality on a shared drive", func(t *testing.T) {
		other := run
		other.ID, other.StartIdempotencyKey, other.CreatedAt, other.FolderIDs = "RUN-UNRELATED", "other", now.Add(time.Minute), []string{"other-folder"}
		write(other.ID, 1, other)
		organizationStore, err := sqlitearchiveorganization.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer organizationStore.Close()
		decision := organization.OrganizationDecision{ID: "HOLD-A", Sequence: 1, Folder: "A", Disposition: vocabulary.OrganizationHold}
		err = organizationStore.SaveReceipt(ctx, organization.ArchiveOrganizationReceipt{
			ID: run.ID, InputDigest: "test-input", IdempotencyKey: "classification-a", InputRevision: 1,
			WorkspaceDriveID: run.SourceVolumeID, WorkerID: run.WorkerID, SessionID: "intake", CompletedAt: now,
			Files: []organization.CoordinatedFile{{RelativePath: "A/video.mp4"}}, Folders: []organization.CoordinatedFolder{{Folder: "A", Decision: decision}},
		})
		if err != nil {
			t.Fatal(err)
		}
		intake, err := archiveintakeworkspace.New(organizationStore, ledger)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := archiveworkspace.NewQueryService(projections)
		if err != nil {
			t.Fatal(err)
		}
		works, err := archivework.New(ledger, jobs, intake)
		if err != nil {
			t.Fatal(err)
		}
		historical, err := works.Detail(ctx, run.ID)
		if err != nil || historical.Summary.ReplacementWorkID != "" || historical.Summary.HoldCount != 1 ||
			historical.Summary.FailureReviewToken != "" || historical.Summary.FailureAcknowledged {
			t.Fatalf("historical run with open HOLD: %+v, %v", historical.Summary, err)
		}
		if err := works.AcknowledgeFailure(ctx, run.ID, latest.Summary.FailureReviewToken, human, "historical"); !errors.Is(err, archivework.ErrFailureReviewChanged) {
			t.Fatalf("review of original run with open HOLD: %v", err)
		}
		if current, err := works.Detail(ctx, other.ID); err != nil || current.Summary.HoldCount != 0 {
			t.Fatalf("unrelated newer work inherited a HOLD: %+v, %v", current.Summary, err)
		}
		resolved := decision
		resolved.ID, resolved.Sequence, resolved.Disposition = "RESOLVED-A", 2, vocabulary.OrganizationExcludeFromRun
		if err := organizationStore.AppendOverride(ctx, "resolved-hold", "resolved-input", decision.ID, resolved); err != nil {
			t.Fatal(err)
		}
		if closed, err := works.Detail(ctx, run.ID); err != nil || closed.Summary.HoldCount != 0 || !closed.Summary.FailureAcknowledged {
			t.Fatalf("terminal failure with its hold resolved: %+v, %v", closed.Summary, err)
		}

		// A transcript can be published with an advisory and its later package
		// revision can fail. Both records must remain independently available.
		folder := other.FolderIDs[0]
		stt := makeJob("STT-QUALITY", other.ID, workflow.Failed)
		stt.TemplateName = "archive-transcription"
		stt.Steps[0].ExecutionSpec.Parameters.MediaFolder = folder
		assessment := &transcription.QualityAssessment{
			PolicyReference: transcription.QualityPolicyReference, State: transcription.QualityReviewRecommended,
			Reasons:        []transcription.QualityReason{transcription.QualityReasonSegmentTooLong},
			DurationMillis: 3516100, SegmentCount: 1010, TextCharacterCount: 14054,
		}
		transcript := job.Step{
			Workflow: workflow.Step{ID: "transcript", State: workflow.Completed}, ExecutorKind: vocabulary.ExecutorWorker, LastEventAt: now,
			ExecutionSpec: &execution.StepExecutionSpec{Outputs: []execution.OutputTarget{{ID: "TEXT-1", OriginalAssetID: "ASSET-1"}}},
			OutputRecord:  &execution.StepOutputRecord{Outputs: []execution.StepOutput{{ID: "TEXT-1", Kind: execution.OutputTranscript, TranscriptQuality: assessment}}},
		}
		stt.Steps = append(stt.Steps, transcript)
		write(stt.ID, stt.Revision, stt)
		rebuild()
		err = organizationStore.SaveReceipt(ctx, organization.ArchiveOrganizationReceipt{
			ID: other.ID, InputDigest: "quality-input", IdempotencyKey: "classify-quality", InputRevision: 1,
			WorkspaceDriveID: other.SourceVolumeID, WorkerID: other.WorkerID, SessionID: "intake-quality", CompletedAt: other.CreatedAt,
			Files: []organization.CoordinatedFile{{RelativePath: folder + "/video.mp4"}},
			Folders: []organization.CoordinatedFolder{{Folder: folder, Decision: organization.OrganizationDecision{
				ID: "DECISION-QUALITY", Sequence: 1, Folder: folder, Disposition: vocabulary.OrganizationAsIs,
			}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		failed, err := works.Detail(ctx, other.ID)
		if err != nil || failed.Summary.State != archivework.StateFailed || failed.Summary.FailureReviewToken == "" {
			t.Fatalf("quality advisory blocked an otherwise terminal failure: %+v, %v", failed.Summary, err)
		}
		if err := works.AcknowledgeFailure(ctx, other.ID, failed.Summary.FailureReviewToken, archivist, "review-publish-failure"); err != nil {
			t.Fatal(err)
		}
		confirmed, err := works.Detail(ctx, other.ID)
		if err != nil || !confirmed.Summary.FailureAcknowledged || !reflect.DeepEqual(confirmed.Failures, failed.Failures) {
			t.Fatal("failure acknowledgment was lost", err)
		}
		projected, err := intake.Projection(ctx)
		if err != nil || len(projected) != 1 || len(projected[0].Folders) != 1 || projected[0].StageOneRemaining != 0 || projected[0].StageTwoRemaining != 0 || projected[0].HoldCount != 0 {
			t.Fatal("unexpected drive work after acknowledgment", err)
		}
		want := archiveintakeworkspace.TranscriptQualityView{TranscriptID: "TEXT-1", OriginalAssetID: "ASSET-1", State: assessment.State,
			Reasons: assessment.Reasons, DurationMillis: assessment.DurationMillis, SegmentCount: assessment.SegmentCount, TextCharacterCount: assessment.TextCharacterCount}
		if !reflect.DeepEqual(projected[0].Folders[0].TranscriptQualities, []archiveintakeworkspace.TranscriptQualityView{want}) {
			t.Fatalf("acknowledging the failure changed the stored transcript advisory: %+v", projected[0].Folders[0].TranscriptQualities)
		}
	})
	replacement := run
	replacement.ID, replacement.StartIdempotencyKey, replacement.CreatedAt = "RUN-B", "run-b", now.Add(time.Hour)
	write(replacement.ID, 1, replacement)
	replaced := view(run.ID).Summary
	if replaced.State != archivework.StateFailed || replaced.FailureReviewToken != "" || replaced.ReplacementWorkID != replacement.ID {
		t.Fatalf("replacement: %+v", replaced)
	}
	ack(run.ID, latest.Summary.FailureReviewToken, human, "replaced", archivework.ErrFailureReviewChanged)
	checkStoredResult()
}
