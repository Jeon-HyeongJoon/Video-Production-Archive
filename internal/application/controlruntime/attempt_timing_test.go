package controlruntime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"videoarchive/internal/adapter/controlruntime"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/application/capability"
	"videoarchive/internal/application/systemstatus"
	"videoarchive/internal/application/workdiagnostics"
	"videoarchive/internal/application/workerclient"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/vocabulary"
)

// Requirement: OBS-014
func TestArchivistReadsFencedTranscriptionWaitRetryAndVerifiedOutcome(t *testing.T) {
	const id, secret = "STT-TIMING", "runtime-service-secret"
	cfg := runtimeTestConfiguration(t)
	cfg.DatabasePath = filepath.Join(t.TempDir(), "control.db")
	cfg.Workers[0].ProcessingKinds[vocabulary.ProcessingAudioExtract] = true
	cfg.Workers[0].ProcessingKinds[vocabulary.ProcessingSTT] = true
	base := time.Date(2026, 11, 25, 2, 0, 0, 0, time.UTC)
	var seconds atomic.Int64
	now := func() time.Time { return base.Add(time.Duration(seconds.Load()) * time.Second) }
	video := execution.InputReference{OriginalAssetID: "ASSET-1", ArtifactID: "VIDEO-1", StorageID: "scratch-main", RelativePath: "package/video.mp4", Kind: execution.OutputRendition, Checksum: strings.Repeat("a", 64)}
	audio, err := execution.NewStepExecutionSpec(execution.StepExecutionSpec{
		JobID: id, TemplateName: "archive-transcription", StepID: "audio", Operation: execution.OperationExtractSpeechAudio,
		Inputs: []execution.InputReference{video}, Outputs: []execution.OutputTarget{{OriginalAssetID: "ASSET-1", ID: "AUDIO-1", Kind: execution.OutputAudio, StorageID: "scratch-main", RelativePath: "staging/audio.wav"}},
		ProfileReference: "speech-ko-enhanced-16k@v1",
		Parameters:       execution.StepExecutionParameters{ArchiveRunID: "RUN-1", WorkspaceDriveID: "volume-1", ArchiveStorageID: "scratch-main", InputRevision: 1, OrganizationDecisionID: "DECISION-1", ArchivePackageRevision: 1, SourceInputs: []execution.InputReference{video}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := sqlitecommand.Open(cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	handler, _ := job.NewHandler(now)
	bus := command.NewAuthorizedCreatingExecutor(ledger, func(command.Envelope) error { return nil }, handler.Handle)
	_, err = bus.Execute(command.Envelope{CommandID: "C-STT", CommandType: job.CreateCommand, Actor: command.Actor{Type: command.SystemActor, ID: "fixture"}, RequestedVia: "fixture", TargetID: id, IdempotencyKey: "C-STT", Reason: "timed transcription",
		Parameters: map[string]any{"template_name": "archive-transcription", "target_title": "timed transcript", "step_execution_specs": map[string]execution.StepExecutionSpec{"audio": audio}}})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := controlruntime.OpenWithDependencies(context.Background(), cfg, "timing", controlruntime.Dependencies{Now: now, Secrets: runtimeSecret(secret)})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	heartbeat := func(sequence, heavy int) {
		t.Helper()
		body := fmt.Sprintf(`{"worker_id":"worker-main","snapshot_id":%d,"observed_at":%q,"heavy_running":%d,"idle_stable_millis":360000,"available_memory_bytes":34359738368,"scratch_free_bytes":536870912000,"accepting_work":true,"accessible_storage_ids":["scratch-main"]}`, sequence, now().Format(time.RFC3339Nano), heavy)
		r := workerHeartbeatRequest(rt.Handler(), body, secret)
		if r.Code != 200 {
			t.Fatal(r.Code, r.Body)
		}
	}
	claim := func(step string, token uint64) {
		t.Helper()
		r := workerProtocolRequest(rt.Handler(), "/worker/v1/steps/claim", "", secret)
		var a struct{ Data workerclient.Assignment }
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &a) != nil || a.Data.StepID != step || a.Data.FencingToken != token {
			t.Fatalf("claim %s/%d: %d %s", step, token, r.Code, r.Body)
		}
	}
	report := func(body string) {
		t.Helper()
		r := workerProtocolRequest(rt.Handler(), "/worker/v1/steps/result", body, secret)
		if r.Code != 200 {
			t.Fatal(r.Code, r.Body)
		}
	}
	heartbeat(1, 1)
	claim("audio", 1)
	seconds.Store(1)
	report(workerSuccessResult(t, cfg.DatabasePath, id, "audio", 1, "fixture://audio"))
	seconds.Store(21)
	heartbeat(2, 0)
	seconds.Store(23)
	claim("transcript", 1)
	seconds.Store(27)
	heartbeat(3, 1)
	failed := `{"job_id":"STT-TIMING","step_id":"transcript","fencing_token":1,"success":false,"failure_class":"TRANSIENT","error_class":"STEP_EXECUTION_FAILED","cause_code":"PROCESS_EXIT_NONZERO","process_exit_code":17}`
	report(failed)
	report(failed)
	seconds.Store(35)
	heartbeat(4, 0)
	seconds.Store(36)
	claim("transcript", 2)
	seconds.Store(41)
	report(workerSuccessResult(t, cfg.DatabasePath, id, "transcript", 2, "fixture://transcript"))
	snapshot, err := ledger.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	turn := fmt.Sprintf(`{"turn_id":"TURN-INCIDENT","request_id":"REQ","prompt":"작업 시도","work_reference":{"kind":"JOB","work_id":%q,"revision":%d}}`, id, snapshot.Revision)
	startArchivistTestTurn(t, rt, "SESSION-INCIDENT", "TURN-INCIDENT", "REQ", turn)
	readAt := time.Now()
	r := incidentCall(t, rt, 1, "timing", "archive.work.diagnostics.get.v1", `{}`)
	var diag struct{ Data workdiagnostics.Snapshot }
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &diag) != nil || len(diag.Data.Jobs) != 1 {
		t.Fatal(r.Code, r.Body)
	}
	d := diag.Data.Jobs[0]
	if len(d.FailureEvidence) != 1 || d.FailureEvidence[0].CauseCode != "PROCESS_EXIT_NONZERO" {
		t.Fatal(d.FailureEvidence)
	}
	var waits, runs []int64
	var tokens []uint64
	var timeline []archiveworkspace.StepInterval
	for _, row := range d.Intervals {
		if row.StepID != "transcript" {
			continue
		}
		timeline = append(timeline, row)
		switch row.Event {
		case "StepWaiting":
			if row.WaitReason != vocabulary.WaitSlot || row.ElapsedMillis == nil {
				t.Fatal(row)
			}
			waits = append(waits, *row.ElapsedMillis)
		case "StepStarted":
			if row.ElapsedMillis == nil || row.UntilEvidenceID == "" {
				t.Fatal(row)
			}
			runs = append(runs, *row.ElapsedMillis)
			tokens = append(tokens, row.FencingToken)
		case "StepRetryScheduled":
			if row.FailureEvidenceID != d.FailureEvidence[0].EvidenceID || row.CauseCode != "PROCESS_EXIT_NONZERO" || !row.ObservedAt.Equal(base.Add(27*time.Second)) {
				t.Fatal(row)
			}
		case "StepCompleted":
			if !slices.Contains(row.VerificationReferences, "evidence://output-verified") || row.FencingToken != 2 {
				t.Fatal(row)
			}
		}
	}
	if !slices.Equal(waits, []int64{20000, 8000}) || !slices.Equal(runs, []int64{4000, 5000}) || !slices.Equal(tokens, []uint64{1, 2}) || timeline[len(timeline)-1].Event != "StepCompleted" {
		t.Fatalf("wait=%v runs=%v tokens=%v timeline=%+v", waits, runs, tokens, timeline)
	}
	t.Logf("diagnosis_tool_calls=1 diagnosis_elapsed=%s wait_ms=%v execution_ms=%v tokens=%v", time.Since(readAt), waits, runs, tokens)
	dash := runtimeRequest(rt.Handler(), http.MethodGet, "/api/v1/jobs/"+id, "", nil, "", "")
	var detail struct {
		Data struct {
			Steps []struct {
				ID        string
				Intervals []archiveworkspace.StepInterval `json:"observed_intervals"`
			}
		}
	}
	if err := json.Unmarshal(dash.Body.Bytes(), &detail); err != nil || dash.Code != 200 {
		t.Fatal(err, dash.Code)
	}
	if !slices.ContainsFunc(detail.Data.Steps, func(s struct {
		ID        string
		Intervals []archiveworkspace.StepInterval `json:"observed_intervals"`
	}) bool {
		return s.ID == "transcript" && reflect.DeepEqual(s.Intervals, timeline)
	}) {
		t.Fatal("dashboard and MCP intervals differ")
	}
	status := incidentCall(t, rt, 1, "status", "archive.system.status.get.v1", `{}`)
	var sys struct{ Data systemstatus.Snapshot }
	if status.Code != 200 || json.Unmarshal(status.Body.Bytes(), &sys) != nil {
		t.Fatal(status.Code, status.Body)
	}
	var attempts []capability.Evidence
	for _, e := range sys.Data.CapabilityRuns {
		if e.CapabilityName == "TRANSCRIBE_AUDIO" && e.JobID == id {
			attempts = append(attempts, e)
		}
	}
	if len(attempts) != 2 || attempts[0].RunID == attempts[1].RunID || attempts[0].Outcome != "SUCCEEDED" || attempts[0].FencingToken != 2 || attempts[0].StartedAt != base.Add(36*time.Second) || !slices.Equal(attempts[0].VerificationReferences, timeline[len(timeline)-1].VerificationReferences) || attempts[1].ErrorClass != "PROCESS_EXIT_NONZERO" || attempts[1].StepEvidenceID != d.FailureEvidence[0].EvidenceID || !slices.Equal(attempts[1].WorkspaceDriveIDs, []string{"volume-1"}) {
		t.Fatalf("worker capabilities: %+v", attempts)
	}
	for _, attempt := range attempts {
		res := incidentCall(t, rt, 1, "phases-"+attempt.RunID, "archive.system.status.get.v1", fmt.Sprintf(`{"view":"capability_run","run_id":%q}`, attempt.RunID))
		var reply struct{ Data []capability.Evidence }
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &reply) != nil || len(reply.Data) != 3 || reply.Data[0].Phase != capability.EvidenceRequested || reply.Data[1].Phase != capability.EvidenceStarted || reply.Data[2].Phase != attempt.Phase || reply.Data[2].StepEvidenceID != attempt.StepEvidenceID {
			t.Fatalf("archivist phase lookup: %s", res.Body)
		}
	}
}
