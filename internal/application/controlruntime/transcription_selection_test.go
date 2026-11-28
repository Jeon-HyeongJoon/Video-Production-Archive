package controlruntime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"videoarchive/internal/adapter/bootconfig"

	"videoarchive/internal/adapter/controlruntime"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/adapter/storageinventory"
	"videoarchive/internal/application/archiveorganization"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/asset"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/mediaanalysis"
)

type selectionAnalyzerFactory struct{ now time.Time }

func (f selectionAnalyzerFactory) New(root *archive.ReadOnlyStorageRoot) (archiveorganization.MediaAnalyzer, error) {
	return selectionAnalyzer{driveAnalyzerFixture{root: root, now: f.now}}, nil
}

type selectionAnalyzer struct{ driveAnalyzerFixture }

func (a selectionAnalyzer) Inspect(ctx context.Context, id string, original asset.OriginalAsset, relative, worker string) (mediaanalysis.MediaInspection, error) {
	value, err := a.driveAnalyzerFixture.Inspect(ctx, id, original, relative, worker)
	value.DurationMillis = 3000
	assessment := &mediaanalysis.SpeechAssessment{Decision: mediaanalysis.SpeechTranscribe, Reason: "SPEECH", Method: "test@v1", ModelSHA256: strings.Repeat("a", 64), Windows: 4, StreamIndex: 1, SpeechMillis: 2000, AnalyzedMillis: 3000}
	switch {
	case strings.Contains(relative, "silent"):
		assessment.Decision, assessment.Reason = mediaanalysis.SpeechSkip, "NO_AUDIO"
		assessment.Windows, assessment.SpeechMillis, assessment.AnalyzedMillis = 0, 0, 0
		value.AudioStreams = nil
	case strings.Contains(relative, "music") || strings.Contains(relative, "sequence/VJ/C0001"):
		assessment.Decision, assessment.Reason, assessment.SpeechMillis, assessment.MusicMillis = mediaanalysis.SpeechSkip, "MUSIC", 0, 3000
	case strings.Contains(relative, "quiet"):
		assessment.Decision, assessment.Reason, assessment.SpeechMillis = mediaanalysis.SpeechSkip, "SILENCE", 0
	case strings.Contains(relative, "C0003"):
		assessment.Decision, assessment.Reason, assessment.SpeechMillis, assessment.CrowdMillis = mediaanalysis.SpeechSkip, "CROWD", 0, 3000
	case strings.Contains(relative, "review"):
		assessment = &mediaanalysis.SpeechAssessment{Decision: mediaanalysis.SpeechReview, Reason: "BACKEND_UNAVAILABLE", Method: "test@v1"}
	}
	if strings.HasSuffix(relative, "individual/VJ/C0001.mov") {
		assessment.StreamIndex = 4
		stream := value.AudioStreams[0]
		stream.Index = 4
		value.AudioStreams = append(value.AudioStreams, stream)
	}
	value.SpeechAssessment = assessment
	return value, err
}

// Requirement: ORG-007
func TestArchiveRunAutomaticallyTranscribesPublishedPackagesWithSpeech(t *testing.T) {
	directory := t.TempDir()
	source, destination := filepath.Join(directory, "source"), filepath.Join(directory, "archive")
	folders := map[string][]string{
		"391216-event/sequence/VJ":   {"C0001.mov", "C0002.mov"},
		"391216-event/individual/VJ": {"C0001.mov", "C0003.mov"},
		"391216-event/PGM":           {"master.mov", "silent.mov", "music.mov", "quiet.mov", "review.mov"},
		"촬영물/391216-event/카드1":       {"C0001.mov", "PGM-recording.mov"},
	}
	var selected []string
	for folder, names := range folders {
		selected = append(selected, folder)
		if err := os.MkdirAll(filepath.Join(source, folder), 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(source, folder, name), []byte(path.Join(folder, name)), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	slices.Sort(selected)
	if err := os.Mkdir(destination, 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	configuration := registeredMediaConfiguration(t, directory, source, destination, executable)
	now := time.Now().UTC()
	steps := runSpeechSelection(t, source, selected, now, configuration, selectionAnalyzerFactory{now}, settleClaimedFixtureStep)
	if steps["sequence_render"] != 1 || steps["render"] != 3 || steps["audio"] != 5 || steps["transcript"] != 5 || steps["subtitle"] != 5 {
		t.Fatalf("unexpected render and transcription steps: %v", steps)
	}
	store, err := sqlitecommand.Open(configuration.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var got []string
	snapshots, err := store.ListSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range snapshots {
		state, err := job.Decode(snapshot)
		if err != nil || state.TemplateName != "archive-transcription" {
			continue
		}
		for _, step := range state.Steps {
			if step.Workflow.ID != "audio" {
				continue
			}
			spec := step.ExecutionSpec
			if spec == nil || len(spec.Inputs) != 1 || spec.Inputs[0].StorageID != "archive-main" {
				t.Fatalf("wrong recording pipeline: %+v", spec)
			}
			if spec.Parameters.OccasionID != "" {
				video, ok := archive.OccasionVideoPath(spec.Parameters.ArchivePackageMetadataPath)
				if !ok || len(spec.Inputs) != 1 || spec.Inputs[0].RelativePath != video {
					t.Fatalf("stage-two video differs from its event channel: %+v", spec)
				}
			}
			var parts []string
			for _, source := range spec.Parameters.SourceInputs {
				parts = append(parts, source.RelativePath)
			}
			if timeline := spec.Parameters.SourceTimeline; timeline != nil {
				if len(parts) != 2 || timeline.Clips[0].OriginalAssetID != spec.Parameters.SourceInputs[0].OriginalAssetID ||
					timeline.Clips[1].OriginalAssetID != spec.Parameters.SourceInputs[1].OriginalAssetID || spec.Inputs[0].OriginalAssetID != "" {
					t.Fatalf("sequence lost its ordered sources: %+v", spec)
				}
			} else if len(parts) != 1 || spec.Inputs[0].OriginalAssetID != spec.Parameters.SourceInputs[0].OriginalAssetID {
				t.Fatalf("individual package lost its original: %+v", spec)
			}
			wantProfile := "archive-1080p-6mbps@v1"
			if strings.Contains(parts[0], "/C0001.mov") {
				wantProfile = "archive-1080p-20mbps@v1"
			}
			if strings.Contains(parts[0], "individual/VJ/") && (spec.Inputs[0].AudioStreamIndex == nil || *spec.Inputs[0].AudioStreamIndex != 2) {
				t.Fatalf("second original audio track did not map to stream 2 on the published render: %+v", spec.Inputs)
			}
			if spec.Parameters.SelectedProfileReference != wantProfile {
				t.Fatalf("unexpected profile for %v: %s", parts, spec.Parameters.SelectedProfileReference)
			}
			got = append(got, strings.Join(parts, "+"))
		}
	}
	slices.Sort(got)
	want := []string{"391216-event/PGM/master.mov", "391216-event/individual/VJ/C0001.mov",
		"391216-event/sequence/VJ/C0001.mov+391216-event/sequence/VJ/C0002.mov",
		"촬영물/391216-event/카드1/C0001.mov", "촬영물/391216-event/카드1/PGM-recording.mov"}
	if !slices.Equal(got, want) {
		t.Fatalf("automatic STT sources %q, want %q", got, want)
	}
	assertArchiveRunCapabilityReceipts(t, configuration.DatabasePath, "RUN-STT")
	t.Logf("completed steps %v; transcription sources %q", steps, got)
}

func runSpeechSelection(t *testing.T, source string, selected []string, now time.Time, configuration bootconfig.Configuration, analyzer archiveorganization.AnalyzerFactory, settle func(*testing.T, http.Handler, string, *httptest.ResponseRecorder) string) map[string]int {
	t.Helper()
	rt, err := controlruntime.OpenWithDependencies(context.Background(), configuration, "test", controlruntime.Dependencies{
		Secrets: runtimeSecret("runtime-service-secret"), Now: func() time.Time { return now },
		ArchiveIntakeAnalyzers: analyzer,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close() })
	h := rt.Handler()
	heartbeat := func(id int) {
		t.Helper()
		body := fmt.Sprintf(`{"worker_id":"worker-main","snapshot_id":%d,"observed_at":%q,"cpu_average_5m":2,"gpu_average_5m":0,"idle_stable_millis":360000,"available_memory_bytes":34359738368,"available_vram_bytes":8589934592,"scratch_free_bytes":536870912000,"heavy_running":0,"light_running":0,"accepting_work":true,"accessible_storage_ids":["source-main","archive-main"]}`, id, now.Format(time.RFC3339Nano))
		if r := workerHeartbeatRequest(h, body, "runtime-service-secret"); r.Code != http.StatusOK {
			t.Fatal(r.Code, r.Body.String())
		}
	}
	heartbeat(1)
	root, err := archive.OpenReadOnlyStorageRoot(source)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := storageinventory.ScanSource(context.Background(), root)
	root.Close()
	if err != nil {
		t.Fatal(err)
	}
	cookie, token := runtimeSession(t, h)
	names, _ := json.Marshal(selected)
	body := fmt.Sprintf(`{"archive_run_id":"RUN-STT","idempotency_key":"run:stt","session_id":"SESSION-STT","source_volume_id":"source-volume","expected_candidate_revision":1,"archive_storage_id":"archive-main","input_revision":%d,"folder_ids":%s}`, inventory.DiscoveryRevision, names)
	if r := runtimeRequest(h, http.MethodPost, "/api/v1/archive-intake/runs", body, cookie, token, "http://127.0.0.1:8080"); r.Code != http.StatusCreated {
		t.Fatal(r.Code, r.Body.String())
	}
	steps := map[string]int{}
	var view struct {
		Data []struct {
			RunID string `json:"archive_run_id"`
			State string `json:"archive_run_state"`
		} `json:"data"`
	}
	deadline := time.Now().Add(2 * time.Minute)
	for i := 2; ; i++ {
		heartbeat(i)
		claim := workerProtocolRequest(h, "/worker/v1/steps/claim", "", "runtime-service-secret")
		switch claim.Code {
		case http.StatusOK:
			steps[settle(t, h, configuration.DatabasePath, claim)]++
		case http.StatusNoContent:
			projected := runtimeRequest(h, http.MethodGet, "/api/v1/archive-intake", "", nil, "", "")
			if json.Unmarshal(projected.Body.Bytes(), &view) != nil || len(view.Data) != 1 || view.Data[0].RunID != "RUN-STT" {
				t.Fatalf("run projection: %s", projected.Body.String())
			}
			if view.Data[0].State != "COMPLETED" {
				time.Sleep(20 * time.Millisecond)
			}
		default:
			t.Fatalf("claim returned %d: %s", claim.Code, claim.Body.String())
		}
		if len(view.Data) == 1 && view.Data[0].State == "COMPLETED" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run stalled: %+v, steps %v", view, steps)
		}
	}
	return steps
}
