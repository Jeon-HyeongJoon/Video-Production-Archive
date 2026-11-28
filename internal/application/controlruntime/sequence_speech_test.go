package controlruntime_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/adapter/ffprobe"
	"videoarchive/internal/adapter/workerconfig"
	"videoarchive/internal/application/archiveorganization"
	"videoarchive/internal/application/workerclient"
	"videoarchive/internal/application/workerexecutor"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/asset"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/transcription"
)

// The default engine fixture checks the exact interval sent to whisper-cli.
// The same test also runs unmodified with the real engine, model and spoken WAV.
func TestMain(m *testing.M) {
	if os.Getenv("ARCHIVE_TEST_SEQUENCE_WHISPER") == "1" {
		option := func(name string) string {
			i := slices.Index(os.Args, name)
			if i == -1 || i+1 >= len(os.Args) {
				return ""
			}
			return os.Args[i+1]
		}
		if option("-ot") != "1500" || option("-d") != "5500" {
			os.Exit(21)
		}
		if err := os.WriteFile(option("-of")+".json", []byte(`{"result":{"language":"ko"},"transcription":[{"offsets":{"from":1600,"to":2500},"text":"행사 안내"}]}`), 0600); err != nil {
			os.Exit(22)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type sequenceAssessmentFactory struct{ probe string }

func (f sequenceAssessmentFactory) New(root *archive.ReadOnlyStorageRoot) (archiveorganization.MediaAnalyzer, error) {
	p, err := ffprobe.NewInspector(f.probe, "actual", "worker-main", ffprobe.OSRunner{})
	return sequenceAssessmentAnalyzer{p, root}, err
}

type sequenceAssessmentAnalyzer struct {
	probe *ffprobe.Inspector
	root  *archive.ReadOnlyStorageRoot
}

func (a sequenceAssessmentAnalyzer) Inspect(ctx context.Context, id string, original asset.OriginalAsset, relative, worker string) (mediaanalysis.MediaInspection, error) {
	file, err := a.root.ExternalProcessPath(relative)
	if err != nil {
		return mediaanalysis.MediaInspection{}, err
	}
	v, err := a.probe.Inspect(ctx, ffprobe.Request{InspectionID: id, OriginalAssetID: original.ID, OriginalChecksum: original.Checksum, ResolvedInputPath: file})
	if err != nil {
		return v, err
	}
	assessment := mediaanalysis.SpeechAssessment{Decision: mediaanalysis.SpeechSkip, Reason: "MUSIC", Method: "fixture@v1", ModelSHA256: strings.Repeat("b", 64), AnalyzedMillis: v.DurationMillis, StreamIndex: 1, Windows: 10}
	if path.Base(relative) == "C0002.mov" {
		assessment.StreamIndex = 2
		assessment.Decision, assessment.Reason = mediaanalysis.SpeechTranscribe, "SPEECH"
		assessment.SpeechMillis = 5500
		assessment.SpeechRanges = []mediaanalysis.SpeechRange{{StartMillis: 500, EndMillis: 6000}}
	} else {
		assessment.MusicMillis = v.DurationMillis
	}
	v.SpeechAssessment = &assessment
	return mediaanalysis.NewMediaInspection(v)
}

// Requirement: SPH-002
func TestMergedSequenceTranscribesPublishedSpeechIntervalsAndCatalogsOneRevision(t *testing.T) {
	ffmpeg, e1 := exec.LookPath("ffmpeg")
	probe, e2 := exec.LookPath("ffprobe")
	if e1 != nil || e2 != nil {
		t.Skip("requires FFmpeg and ffprobe")
	}
	dir := t.TempDir()
	source, dest := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	const folder = "391216-sequence/VJ"
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.MkdirAll(filepath.Join(source, folder), 0700))
	check(os.Mkdir(dest, 0700))
	tool, model, spoken := os.Getenv("ARCHIVE_WHISPER_PATH"), os.Getenv("ARCHIVE_WHISPER_MODEL_PATH"), os.Getenv("ARCHIVE_KOREAN_AUDIO_PATH")
	if os.Getenv("ARCHIVE_SEQUENCE_SPEECH_ACCEPTANCE") != "1" {
		spoken = ""
		var err error
		tool, err = os.Executable()
		check(err)
		model = filepath.Join(dir, "fixture.bin")
		check(os.WriteFile(model, []byte("fixture"), 0600))
		t.Setenv("ARCHIVE_TEST_SEQUENCE_WHISPER", "1")
	} else if tool == "" || model == "" || spoken == "" {
		t.Fatal("real-engine mode requires the engine, model and spoken WAV together")
	}
	const first = "C0001.mov"
	const second = "C0002.mov"
	for i, name := range []string{first, second} {
		args := []string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "color=s=160x90:r=25", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono"}
		length := "1"
		if i == 1 {
			length = "6"
			args = append(args, "-itsoffset", "0.500")
			if spoken == "" {
				args = append(args, "-f", "lavfi", "-i", "sine=f=440:r=48000")
			} else {
				args = append(args, "-i", spoken)
			}
		} else {
			args = append(args, "-f", "lavfi", "-i", "sine=f=220:r=48000")
		}
		args = append(args, "-map", "0:v", "-map", "1:a", "-map", "2:a", "-t", length, "-c:v", "prores_ks", "-threads", "1", "-c:a", "pcm_s16le", "-ar", "48000", filepath.Join(source, folder, name))
		if output, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("fixture media: %v %s", err, output)
		}
	}
	conf := workerconfig.Configuration{ID: "worker-main", AccessibleStorageIDs: []string{"source-main", "archive-main", "models"}, StorageRoots: []workerconfig.StorageRootConfiguration{
		{StorageID: "source-main", Root: source}, {StorageID: "archive-main", Root: dest}, {StorageID: "models", Root: filepath.Dir(model)}},
		Tools: workerconfig.MediaTools{FFmpeg: workerconfig.LocalTool{Executable: ffmpeg, Version: "actual"}, FFprobe: workerconfig.LocalTool{Executable: probe, Version: "actual"},
			WhisperCPP: &workerconfig.WhisperTool{LocalTool: workerconfig.LocalTool{Executable: tool, Version: "test"}, ModelStorageID: "models", ModelRelativePath: filepath.Base(model),
				Profile: transcription.Profile{ID: "event-ko", Version: 1, ModelID: "test", Language: "ko", ThreadCount: 4}}}}
	roots, err := workerconfig.OpenStorageRoots(conf)
	check(err)
	defer roots.Close()
	reg, err := workerexecutor.NewProduction(conf, roots)
	check(err)
	var audioID, videoID, videoSHA string
	var sources []execution.InputReference
	archiveRoot := roots.MustRoot("archive-main")
	var metadataPath string
	settle := func(t *testing.T, h http.Handler, _ string, claim *httptest.ResponseRecorder) string {
		t.Helper()
		var response struct {
			Data workerclient.Assignment `json:"data"`
		}
		check(json.Unmarshal(claim.Body.Bytes(), &response))
		a := response.Data
		spec := a.ExecutionSpec
		if a.StepID == "audio" {
			p := spec.Parameters
			video, ok := archive.OccasionVideoPath(p.ArchivePackageMetadataPath)
			if !ok || len(spec.Inputs) != 1 || spec.Inputs[0].OriginalAssetID != "" || spec.Inputs[0].StorageID != "archive-main" ||
				spec.Inputs[0].RelativePath != video || spec.Inputs[0].ArtifactID != videoID || spec.Inputs[0].Checksum != videoSHA || len(p.SourceInputs) != 2 || p.SourceTimeline == nil ||
				!strings.HasSuffix(p.SourceInputs[0].RelativePath, first) || !strings.HasSuffix(p.SourceInputs[1].RelativePath, second) {
				t.Fatalf("wrong published video or sources: %+v", spec)
			}
			audioID, metadataPath, sources = spec.Outputs[0].ID, p.ArchivePackageMetadataPath, p.SourceInputs
		}
		result := reg.Execute(context.Background(), a)
		if !result.Success {
			t.Fatalf("%s: %+v", a.StepID, result)
		}
		if a.StepID == "audio" {
			wav, err := archiveRoot.ReadFile(result.Outputs[0].RelativePath)
			check(err)
			data := bytes.Index(wav, []byte("data"))
			if data < 0 || len(wav) < data+8+6*32000 {
				t.Fatal("incomplete extracted WAV")
			}
			pcm := wav[data+8:]
			peak := func(start, end int) int {
				level := 0
				for pos := 32 * start; pos < 32*end; pos += 2 {
					v := int(int16(binary.LittleEndian.Uint16(pcm[pos:])))
					level = max(level, v, -v)
				}
				return level
			}
			if quiet, talk := peak(1100, 1300), peak(2000, 6000); quiet > 25 || talk < 100 {
				t.Fatalf("input track offset or selection lost: peak before speech %d, during speech %d", quiet, talk)
			}
		}
		if a.StepID == "sequence_render" {
			videoID, videoSHA = result.Outputs[0].ID, result.Outputs[0].Checksum
		}
		record, err := execution.NewStepOutputRecord(spec, a.FencingToken, conf.ID, time.Now().UTC(), result.Outputs, result.VerificationReferences)
		check(err)
		body, err := json.Marshal(map[string]any{"job_id": a.JobID, "step_id": a.StepID, "fencing_token": a.FencingToken, "success": true, "output_record": record, "log_reference": "worker://verified"})
		check(err)
		if r := workerProtocolRequest(h, "/worker/v1/steps/result", string(body), "runtime-service-secret"); r.Code != http.StatusOK {
			t.Fatalf("settle %s: %s", a.StepID, r.Body.String())
		}
		return a.StepID
	}
	control := registeredMediaConfiguration(t, dir, source, dest, probe)
	steps := runSpeechSelection(t, source, []string{folder}, time.Now().UTC(), control, sequenceAssessmentFactory{probe}, settle)
	for _, step := range []string{"sequence_render", "qc", "organize", "audio", "transcript", "subtitle", "transcript_text", "archive_package_revision", "archive_catalog"} {
		want := 1
		if step == "archive_catalog" {
			want = 2
		}
		if steps[step] != want {
			t.Fatalf("steps %v", steps)
		}
	}
	read := func(file string) []byte { t.Helper(); b, err := archiveRoot.ReadFile(file); check(err); return b }
	var doc struct {
		Revision   int
		Timeline   organization.SourceTimeline `json:"source_timeline"`
		Transcript string                      `json:"transcript_path"`
		Text       string                      `json:"transcript_text_path"`
		Subtitle   string                      `json:"subtitle_path"`
	}
	check(json.Unmarshal(read(metadataPath), &doc))
	if doc.Revision != 2 || len(doc.Timeline.Clips) != 2 || len(doc.Timeline.Markers) != 1 || doc.Timeline.Markers[0].AtMillis != 1000 {
		t.Fatal(doc)
	}
	var tr struct {
		AudioID  string   `json:"audio_artifact_id"`
		Timeline string   `json:"input_timeline_id"`
		Roots    []string `json:"root_original_asset_ids"`
		Content  transcription.Content
	}
	check(json.Unmarshal(read(doc.Transcript), &tr))
	ids := []string{sources[0].OriginalAssetID, sources[1].OriginalAssetID}
	slices.Sort(ids)
	if tr.AudioID != audioID || tr.Timeline != doc.Timeline.ID || !slices.Equal(tr.Roots, ids) || len(tr.Content.Segments) == 0 {
		t.Fatal(tr)
	}
	srt, txt := read(doc.Subtitle), read(doc.Text)
	for _, seg := range tr.Content.Segments {
		if seg.StartMillis < 1500 || seg.EndMillis > 7000 || !bytes.Contains(srt, []byte(seg.Text)) || !bytes.Contains(txt, []byte(seg.Text)) {
			t.Fatalf("unmapped published cue %+v", seg)
		}
	}
	catalog, err := csv.NewReader(bytes.NewReader(read("archive-catalog.csv"))).ReadAll()
	check(err)
	if len(catalog) != 2 || !slices.Contains(catalog[0], "package_revision") || catalog[1][slices.Index(catalog[0], "package_revision")] != strconv.Itoa(doc.Revision) || !slices.Contains(catalog[1], doc.Subtitle) {
		t.Fatal(catalog)
	}
	for _, src := range sources {
		_, sha, err := roots.MustRoot("source-main").FileSHA256(src.RelativePath)
		check(err)
		if sha != src.Checksum {
			t.Fatal("source changed")
		}
	}
	t.Logf("completed %v; roots %v; %d published cue(s) %q; %s revision %d", steps, ids, len(tr.Content.Segments), strings.TrimSpace(string(srt)), metadataPath, doc.Revision)
}
