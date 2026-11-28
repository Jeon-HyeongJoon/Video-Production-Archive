package workerexecutor

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"videoarchive/internal/adapter/httpworker"
	"videoarchive/internal/adapter/sqlitearchiveworkspace"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/adapter/workerconfig"
	"videoarchive/internal/application/dispatchcoordinator"
	"videoarchive/internal/application/workerclient"
	"videoarchive/internal/application/workercontrol"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
	"videoarchive/internal/core/workflow"
)

// Run the test binary as each of the three external tools on any platform.
// The interpreter waits for the test over HTTP after receiving decoded input.
func TestMain(m *testing.M) {
	if gate := os.Getenv("ARCHIVE_TEST_INSPECTION_GATE"); gate != "" {
		if err := inspectionFixtureTool(gate, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func inspectionFixtureTool(gate string, args []string) error {
	switch args[0] {
	case "-v": // ffprobe
		name := filepath.Base(args[len(args)-1])
		audio := ""
		if name == "2.mp4" || name == "3.mp4" {
			audio = `,{"index":1,"codec_type":"audio","codec_name":"aac","sample_rate":"16000","channels":1}`
		}
		_, err := fmt.Printf(`{"format":{"format_name":"mp4","duration":"0.975","size":"1"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":320,"height":180,"avg_frame_rate":"25/1"}%s]}`, audio)
		return err
	case "-nostdin": // FFmpeg stream passed to the model process
		data, err := os.ReadFile(args[slices.Index(args, "-i")+1])
		if err == nil {
			_, err = os.Stdout.Write(data)
		}
		return err
	case "-I": // detector evidence for exactly one full window
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		speech, uncertain, first, ranges := 0, 15600, -1, "[]"
		if string(data) == "speech" {
			response, err := http.Get(gate)
			if err != nil {
				return err
			}
			response.Body.Close()
			speech, uncertain, first, ranges = 15600, 0, 0, "[[0,15600]]"
		}
		_, err = fmt.Printf(`{"model_sha256":%q,"frames":15600,"windows":1,"speech":%d,"music":0,"crowd":0,"silence":0,"uncertain":%d,"first_speech":%d,"ranges":%s,"range_overflow":false}`, args[4], speech, uncertain, first, ranges)
		return err
	default:
		return fmt.Errorf("unexpected fixture tool argument %q", args[0])
	}
}

type inspectionWorker struct{}

func (inspectionWorker) Resolve(string) (string, error) { return "test", nil }
func (inspectionWorker) Snapshot(context.Context) (worker.Metrics, error) {
	return worker.Metrics{AvailableMemoryBytes: 8 << 30, ScratchFreeBytes: 32 << 30, AcceptingWork: true, IdleStableFor: time.Hour}, nil
}

// Requirement: SPH-005
func TestInspectionReportsLiveSpeechDecisions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	entered := make(chan chan struct{}, 1)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release := make(chan struct{})
		entered <- release
		select {
		case <-release:
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer model.Close()
	t.Setenv("ARCHIVE_TEST_INSPECTION_GATE", model.URL)
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	tool, err := os.Executable()
	renderTestOK(t, err)
	t.Setenv("ARCHIVE_SPEECH_PYTHON", tool)
	t.Setenv("ARCHIVE_SPEECH_MODEL", "fixture-model")
	src, dst := t.TempDir(), t.TempDir()
	for _, name := range []string{"first", "other", "second"} {
		renderTestOK(t, os.Mkdir(filepath.Join(src, name), 0700))
	}
	for name, content := range map[string]string{"first/1.mp4": "video", "first/2.mp4": "speech", "second/3.mp4": "uncertain", "other/outside.mp4": ""} {
		renderTestOK(t, os.WriteFile(filepath.Join(src, name), []byte(content), 0600))
	}
	config := workerconfig.Configuration{
		ID: "worker", AccessibleStorageIDs: []string{"src", "dst"}, CredentialReference: "test",
		StorageRoots:  []workerconfig.StorageRootConfiguration{{StorageID: "src", Root: src}, {StorageID: "dst", Root: dst}},
		Tools:         workerconfig.MediaTools{FFmpeg: workerconfig.LocalTool{Executable: tool, Version: "fixture"}, FFprobe: workerconfig.LocalTool{Executable: tool, Version: "fixture"}},
		ClaimInterval: 20 * time.Millisecond, HeartbeatInterval: time.Hour,
	}
	roots, err := workerconfig.OpenStorageRoots(config)
	renderTestOK(t, err)
	defer roots.Close()
	registry, err := NewProduction(config, roots)
	renderTestOK(t, err)
	spec, err := execution.NewStepExecutionSpec(execution.StepExecutionSpec{
		JobID: "job", StepID: "inspect", TemplateName: "archive-intake-inspection", Operation: execution.OperationInspectMedia,
		Outputs: []execution.OutputTarget{{ID: "inspection", Kind: execution.OutputMediaInspection, StorageID: "dst", RelativePath: "staging/inspection.json"}},
		Parameters: execution.StepExecutionParameters{
			RequireSpeechAssessment: true, ArchiveRunID: "run", ArchiveIntakeSessionID: "session", StartIdempotencyKey: "start",
			SourceStorageID: "src", ArchiveStorageID: "dst", WorkspaceDriveID: "drive", InputRevision: 1,
			FolderIDs: []string{"first", "second"}, RequestedAt: time.Now().UTC(), RequestedBy: "operator",
		},
	})
	renderTestOK(t, err)
	// The zero-byte original fails at the checksum/size boundary. Its check
	// has already begun, but neither headers nor a speech decision exist.
	empty := spec
	empty.Parameters.FolderIDs = []string{"other"}
	empty, err = execution.NewStepExecutionSpec(empty)
	renderTestOK(t, err)
	var failedChecks []execution.ProgressUpdate
	failed := registry.ExecuteDirect(execution.WithProgressReporter(ctx, func(_ context.Context, u execution.ProgressUpdate) error {
		if u.Status == execution.ProgressInspecting {
			failedChecks = append(failedChecks, u)
		}
		return nil
	}), empty, 6)
	if failed.Success || len(failedChecks) != 1 || failedChecks[0].InspectionPhase != execution.InspectionOriginalCheck ||
		failedChecks[0].InputCount != 1 || failedChecks[0].InspectionCompleted() != 0 {
		t.Fatalf("invalid original produced incorrect evidence: %+v", failedChecks)
	}
	waitForModel := func() chan struct{} {
		t.Helper()
		select {
		case release := <-entered:
			return release
		case <-ctx.Done():
			t.Fatal("selected audio never reached the blocked model", ctx.Err())
			return nil
		}
	}
	cancelled, stop := context.WithCancel(ctx)
	defer stop()
	var observations []execution.ProgressUpdate
	cancelled = execution.WithProgressReporter(cancelled, func(_ context.Context, update execution.ProgressUpdate) error {
		if update.Status == execution.ProgressInspecting {
			observations = append(observations, update)
		}
		return nil
	})
	done := make(chan workerclient.ExecutionResult, 1)
	go func() { done <- registry.ExecuteDirect(cancelled, spec, 7) }()
	waitForModel()
	stop()
	select {
	case res := <-done:
		if res.Cancellation == nil || !res.Cancellation.ProcessStopped || !res.Cancellation.CleanupConfirmed || len(observations) != 4 {
			t.Fatalf("cancelled inspection: %+v, observations %+v", res, observations)
		}
		last := observations[3]
		if last.InspectionPhase != execution.InspectionSpeechAssessment || last.InputIndex != 2 || last.InputCount != 3 || last.SpeechSkipped != 1 || last.InspectionCompleted() != 1 {
			t.Fatal("unfinished source affected totals", last)
		}
	case <-ctx.Done():
		t.Fatal("blocked model did not stop")
	}
	if exists, err := roots.MustRoot("dst").Exists(spec.Outputs[0].RelativePath); err != nil || exists {
		t.Fatal("cancelled inspection published output", exists, err)
	}

	store, err := sqlitecommand.Open(filepath.Join(t.TempDir(), "control.db"))
	renderTestOK(t, err)
	defer store.Close()
	projection, err := sqlitearchiveworkspace.Open(filepath.Join(t.TempDir(), "projection.db"))
	renderTestOK(t, err)
	defer projection.Close()
	jobs, err := job.NewHandler(time.Now)
	renderTestOK(t, err)
	bus := command.NewAuthorizedCreatingExecutor(store, func(command.Envelope) error { return nil }, jobs.Handle)
	createJob := func(spec execution.StepExecutionSpec) {
		t.Helper()
		_, err := bus.Execute(command.Envelope{
			CommandID: spec.JobID + ":create", CommandType: job.CreateCommand,
			Actor: command.Actor{Type: vocabulary.ActorSystem, ID: "intake"}, RequestedVia: "APPLICATION",
			TargetID: spec.JobID, IdempotencyKey: spec.JobID + ":create", Reason: "inspect pinned folder scope", Parameters: map[string]any{
				"template_name": spec.TemplateName, "target_title": "drive", "required_storage_ids": config.AccessibleStorageIDs,
				"step_execution_specs": map[string]execution.StepExecutionSpec{spec.StepID: spec},
			},
		})
		renderTestOK(t, err)
	}
	createJob(spec)
	workers := worker.NewRegistry([]worker.Definition{{ID: "worker", Enabled: true, CredentialRef: "test", AllowedStorageIDs: map[string]bool{"src": true, "dst": true}, ProcessingKinds: map[vocabulary.ProcessingKind]bool{vocabulary.ProcessingInspect: true}}}, renderWorkerCredential{}, time.Hour)
	dispatch, err := dispatchcoordinator.New(store, workers, projection, time.Now, time.Minute, time.Minute)
	renderTestOK(t, err)
	service, err := workercontrol.New(store, projection, dispatch, time.Now)
	renderTestOK(t, err)
	workerHTTP, err := httpworker.NewWithExecution(workers, time.Now, dispatch, service)
	renderTestOK(t, err)
	server := httptest.NewServer(workerHTTP)
	defer server.Close()
	config.ControlURL, err = url.Parse(server.URL)
	renderTestOK(t, err)
	client, err := workerclient.NewWithExecutor(config, inspectionWorker{}, server.Client(), inspectionWorker{}, time.Now, registry)
	renderTestOK(t, err)
	runner, stopRunner := context.WithCancel(ctx)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = client.Run(runner, func(err error) {
			if runner.Err() == nil {
				t.Errorf("worker: %v", err)
			}
		})
	}()
	defer func() { stopRunner(); <-exited }()
	release := waitForModel()
	waitForStep := func(jobID string, match func(job.Step) bool) job.State {
		t.Helper()
		for {
			snap, err := store.Load(jobID)
			renderTestOK(t, err)
			state, err := job.Decode(snap)
			renderTestOK(t, err)
			if match(state.Steps[0]) {
				return state
			}
			select {
			case <-ctx.Done():
				t.Fatalf("missing inspection evidence, last step %+v", state.Steps[0])
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	live := waitForStep(spec.JobID, func(s job.Step) bool {
		return len(s.ProgressEvidence) > 0 && s.ProgressEvidence[len(s.ProgressEvidence)-1].Update.InspectionPhase == execution.InspectionSpeechAssessment
	})
	step := live.Steps[0]
	ev := step.ProgressEvidence[len(step.ProgressEvidence)-1]
	if step.Workflow.State != workflow.Running || step.OutputRecord != nil || step.Progress != 1.0/3 || ev.Update.InputIndex != 2 || ev.Update.SpeechSkipped != 1 || ev.Update.InspectionCompleted() != 1 || ev.EvidenceID == "" {
		t.Fatalf("incorrect live SQLite receipt during blocked model: %+v", step)
	}
	report := workercontrol.ProgressReport{JobID: spec.JobID, StepID: spec.StepID, WorkerID: ev.WorkerID, FencingToken: ev.FencingToken, ReportSequence: ev.ReportSequence, Update: ev.Update}
	replayed, err := store.RecordWorkerProgress(ctx, report, time.Now().UTC())
	if err != nil || replayed.Revision != live.Revision {
		t.Fatal("replayed report changed revision", replayed.Revision, err)
	}
	for _, alter := range []func(*workercontrol.ProgressReport){
		func(p *workercontrol.ProgressReport) { p.FencingToken++ },
		func(p *workercontrol.ProgressReport) { p.Update.SpeechReview++; p.Update.SpeechSkipped-- },
		func(p *workercontrol.ProgressReport) {
			p.ReportSequence++
			p.Update.InspectionPhase = execution.InspectionOriginalCheck
		},
		func(p *workercontrol.ProgressReport) {
			p.ReportSequence++
			p.Update.SpeechSkipped = math.MaxUint32
			p.Update.SpeechReview = 2
		},
	} {
		invalid := report
		alter(&invalid)
		if _, err := store.RecordWorkerProgress(ctx, invalid, time.Now().UTC()); err == nil {
			t.Fatal("accepted stale, conflicting or invalid progress", invalid)
		}
	}
	close(release)
	hasRecord := func(s job.Step) bool { return s.OutputRecord != nil }
	final := waitForStep(spec.JobID, hasRecord).Steps[0]
	if final.Workflow.State != workflow.Completed || len(final.OutputRecord.InspectedMedia) != 3 ||
		final.ProgressReportCounts[ev.FencingToken] != uint64(len(final.ProgressEvidence)) {
		t.Fatalf("incomplete settlement: %+v", final)
	}
	var phases []string
	for _, e := range final.ProgressEvidence {
		if e.Update.Status == execution.ProgressInspecting {
			u := e.Update
			phases = append(phases, fmt.Sprintf("%d/%d %s %d/%d/%d", u.InputIndex, u.InputCount, u.InspectionPhase, u.SpeechRequired, u.SpeechSkipped, u.SpeechReview))
		}
	}
	want := []string{"1/3 ORIGINAL_CHECK 0/0/0", "1/3 FILE_COMPLETE 0/1/0", "2/3 ORIGINAL_CHECK 0/1/0", "2/3 SPEECH_ASSESSMENT 0/1/0", "2/3 FILE_COMPLETE 1/1/0", "3/3 ORIGINAL_CHECK 1/1/0", "3/3 SPEECH_ASSESSMENT 1/1/0", "3/3 FILE_COMPLETE 1/1/1"}
	if !slices.Equal(phases, want) {
		t.Fatalf("observed %v, want %v", phases, want)
	}
	for i, decision := range []string{mediaanalysis.SpeechSkip, mediaanalysis.SpeechTranscribe, mediaanalysis.SpeechReview} {
		if got := final.OutputRecord.InspectedMedia[i].Inspection.SpeechAssessment.Decision; got != decision {
			t.Fatalf("source %d decision %s", i+1, got)
		}
	}

	// A fast batch exceeds the HTTP queue capacity. A later model stalls after
	// the first speech phase, so the sampler must flush the newest observation
	// even when no further execution callback arrives.
	const extraSilent = 40
	renderTestOK(t, os.Mkdir(filepath.Join(src, "batch"), 0700))
	for i := 1; i <= extraSilent; i++ {
		renderTestOK(t, os.WriteFile(filepath.Join(src, "batch", fmt.Sprintf("silent-%d.mp4", i)), []byte("video"), 0600))
	}
	renderTestOK(t, os.WriteFile(filepath.Join(src, "batch", "3.mp4"), []byte("uncertain"), 0600))
	large := spec
	large.JobID = "large-inspection"
	large.Parameters.ArchiveRunID = "large-run"
	large.Parameters.FolderIDs = []string{"batch", "first", "second"}
	large.Outputs = slices.Clone(spec.Outputs)
	large.Outputs[0].RelativePath = "staging/large.json"
	large, err = execution.NewStepExecutionSpec(large)
	renderTestOK(t, err)
	started := time.Now()
	createJob(large)
	renderTestOK(t, dispatch.DispatchAvailable(ctx))
	resume := waitForModel()
	waitForStep(large.JobID, func(s job.Step) bool {
		if len(s.ProgressEvidence) == 0 {
			return false
		}
		u := s.ProgressEvidence[len(s.ProgressEvidence)-1].Update
		return s.OutputRecord == nil && u.InspectionPhase == execution.InspectionSpeechAssessment &&
			u.InputCount == extraSilent+4 && u.InputIndex == extraSilent+3 && u.SpeechSkipped == extraSilent+1 && u.SpeechReview == 1 && u.SpeechRequired == 0
	})
	close(resume)
	settled := waitForStep(large.JobID, hasRecord).Steps[0]
	evidence := settled.ProgressEvidence
	if len(evidence) < 2 || len(evidence) > 9+int(time.Since(started)/time.Second) {
		t.Fatalf("unexpected large inspection evidence length %d", len(evidence))
	}
	last := evidence[len(evidence)-2].Update
	if evidence[len(evidence)-1].Update.Status != execution.ProgressCheckingOutputs || last.InspectionPhase != execution.InspectionFileComplete ||
		last.InputCount != extraSilent+4 || last.SpeechRequired != 1 || last.SpeechReview != 2 || last.SpeechSkipped != extraSilent+1 ||
		settled.ProgressReportCounts[evidence[0].FencingToken] != uint64(len(evidence)) {
		t.Fatalf("incorrect coalesced settlement: %+v", evidence)
	}
	t.Logf("large inspection completed %d selected files with %d stored progress observations in %v", last.InspectionCompleted(), len(evidence), time.Since(started).Round(time.Millisecond))
}
