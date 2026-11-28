package workerexecutor

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/archivecatalog"
	"videoarchive/internal/adapter/workerconfig"
	"videoarchive/internal/application/workerclient"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
)

type eventWorkerFixture struct {
	reg       *Registry
	src, dest *archive.StorageRoot
	specs     []execution.StepExecutionSpec
}

func newEventWorkerFixture(t *testing.T) eventWorkerFixture {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	renderTestOK(t, err)
	probe, err := exec.LookPath("ffprobe")
	renderTestOK(t, err)
	source, dest := t.TempDir(), t.TempDir()
	conf := workerconfig.Configuration{ID: "event-worker", AccessibleStorageIDs: []string{"src", "dst"}, StorageRoots: []workerconfig.StorageRootConfiguration{{StorageID: "src", Root: source}, {StorageID: "dst", Root: dest}},
		Tools: workerconfig.MediaTools{FFmpeg: workerconfig.LocalTool{Executable: ffmpeg, Version: "test"}, FFprobe: workerconfig.LocalTool{Executable: probe, Version: "test"}}}
	roots, err := workerconfig.OpenStorageRoots(conf)
	renderTestOK(t, err)
	t.Cleanup(func() { roots.Close() })
	reg, err := NewProduction(conf, roots)
	renderTestOK(t, err)
	f := eventWorkerFixture{reg: reg, src: roots.MustRoot("src"), dest: roots.MustRoot("dst")}
	renderTestOK(t, f.dest.MkdirAll("staging", 0700))
	created := time.Date(2026, 11, 24, 12, 30, 0, 0, time.UTC)
	const dir = "391216-행사와 장소"
	for i, label := range []string{"VJ-소스컷", "PGM", "천장캠", "측면캠"} {
		folder := path.Join(dir, label)
		renderTestOK(t, f.src.MkdirAll(folder, 0700))
		name := "원래 영상 " + strconv.Itoa(i) + ".mp4"
		relative := path.Join(folder, name)
		mediaCommand(t, ffmpeg, "-v", "error", "-nostdin", "-f", "lavfi", "-i", "color=c="+[]string{"red", "blue", "green", "yellow"}[i]+":s=96x64:d=0.5", "-threads", "1", "-c:v", "libx264", filepath.Join(source, filepath.FromSlash(relative)))
		size, hash, err := f.src.FileSHA256(relative)
		renderTestOK(t, err)
		in := execution.InputReference{OriginalAssetID: "ORIGINAL-" + label, OriginalName: name, StorageID: "src", RelativePath: relative, Checksum: hash, SourceSizeBytes: size, SourceCreatedAt: created, DurationMillis: 520, ProfileReference: "archive-1080p-6mbps@v1"}
		param := execution.StepExecutionParameters{OccasionID: "OCC-391216", ArchiveRunID: "RUN", InputRevision: 3, ArchiveStorageID: "dst", WorkspaceDriveID: "VOLUME", ArchiveDate: "20261125", OrganizationDecisionID: "DEC-" + label, MediaFolder: folder,
			SourceInputs: []execution.InputReference{in}, SelectedProfileReference: in.ProfileReference, Disposition: vocabulary.OrganizationRenderRecordings}
		resultPath := "staging/" + label + ".mp4"
		var originalID = in.OriginalAssetID
		if i == 0 {
			second := in
			second.OriginalAssetID = "AAA-second"
			second.OriginalName = "둘째 컷.mp4"
			second.RelativePath = path.Join(folder, second.OriginalName)
			_, _, err := f.src.CopyFileFrom(f.src, in.RelativePath, second.RelativePath, 0600)
			renderTestOK(t, err)
			param.SourceInputs = []execution.InputReference{second, in}
			param.Disposition = vocabulary.OrganizationCompileSourceSequence
			param.SourceTimeline = &organization.SourceTimeline{ID: "timeline", Revision: 1, DecisionID: param.OrganizationDecisionID,
				Clips:   []organization.SourceClip{{Sequence: 1, OriginalAssetID: in.OriginalAssetID, OutMillis: 520}, {Sequence: 2, OriginalAssetID: second.OriginalAssetID, OutMillis: 520}},
				Markers: []organization.CutMarker{{BeforeClipID: in.OriginalAssetID, AfterClipID: second.OriginalAssetID, AtMillis: 520}}}
			originalID = ""
			mediaCommand(t, ffmpeg, "-v", "error", "-nostdin", "-stream_loop", "1", "-i", filepath.Join(source, filepath.FromSlash(relative)), "-c", "copy", filepath.Join(dest, filepath.FromSlash(resultPath)))
		} else {
			_, _, err := f.dest.CopyFileFrom(f.src, relative, resultPath, 0600)
			renderTestOK(t, err)
		}
		_, videoHash, err := f.dest.FileSHA256(resultPath)
		renderTestOK(t, err)
		placement := organization.OccasionPlacement{ID: param.OccasionID, Directory: dir, Channel: label}
		sourceKey := relative
		if i == 0 {
			sourceKey = ""
		}
		preview := placement.Output(folder, sourceKey)
		target := execution.OutputTarget{ID: "VP-20261125-CH" + strconv.Itoa(i), Kind: execution.OutputOrganizedMedia, StorageID: "dst", OriginalAssetID: originalID, RelativePath: path.Join(preview.Directory, preview.Metadata)}
		param.OccasionMetadataPaths = map[string]string{originalID: target.RelativePath}
		spec, err := execution.NewStepExecutionSpec(execution.StepExecutionSpec{JobID: "job-" + label, StepID: "organize", TemplateName: "archive-intake-test", Operation: execution.OperationOrganizeMedia, Parameters: param,
			Inputs: []execution.InputReference{{ArtifactID: "render-" + label, OriginalAssetID: originalID, Kind: execution.OutputRendition, StorageID: "dst", RelativePath: resultPath, Checksum: videoHash}}, Outputs: []execution.OutputTarget{target}})
		renderTestOK(t, err)
		f.specs = append(f.specs, spec)
	}
	return f
}

func (f eventWorkerFixture) run(t *testing.T, spec execution.StepExecutionSpec) execution.StepOutput {
	t.Helper()
	r := f.reg.ExecuteDirect(context.Background(), spec, 1)
	if !r.Success || len(r.Outputs) != 1 {
		t.Fatalf("%s: %+v", spec.Operation, r)
	}
	return r.Outputs[0]
}

func (f eventWorkerFixture) runConcurrent(t *testing.T, specs []execution.StepExecutionSpec) []execution.StepOutput {
	t.Helper()
	results := make([]workerclient.ExecutionResult, len(specs))
	start := make(chan struct{})
	done := make(chan struct{}, len(results))
	for i, spec := range specs {
		go func() { <-start; results[i] = f.reg.ExecuteDirect(context.Background(), spec, 1); done <- struct{}{} }()
	}
	close(start)
	for range results {
		<-done
	}
	var outputs []execution.StepOutput
	for i, r := range results {
		if !r.Success || len(r.Outputs) != 1 {
			t.Fatalf("publish %d: %+v", i, r)
		}
		outputs = append(outputs, r.Outputs[0])
	}
	return outputs
}

func (f eventWorkerFixture) catalogSpec(t *testing.T, origin execution.StepExecutionSpec, out execution.StepOutput) execution.StepExecutionSpec {
	t.Helper()
	spec, err := execution.NewStepExecutionSpec(execution.StepExecutionSpec{JobID: origin.JobID, StepID: "archive_catalog", TemplateName: origin.TemplateName, Operation: execution.OperationWriteArchiveCatalog, Parameters: origin.Parameters,
		Inputs:  []execution.InputReference{{ArtifactID: out.ID, Kind: out.Kind, StorageID: "dst", RelativePath: out.RelativePath, Checksum: out.Checksum}},
		Outputs: []execution.OutputTarget{{ID: "catalog", Kind: execution.OutputArchiveCatalog, StorageID: "dst", RelativePath: "archive-catalog.csv"}}})
	renderTestOK(t, err)
	return spec
}

func (f eventWorkerFixture) rows(t *testing.T) map[string]map[string]string {
	t.Helper()
	raw, err := f.dest.ReadFile("archive-catalog.csv")
	renderTestOK(t, err)
	cells, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	renderTestOK(t, err)
	rows := map[string]map[string]string{}
	for _, record := range cells[1:] {
		r := map[string]string{}
		for i, k := range cells[0] {
			r[k] = record[i]
		}
		rows[r["archive_package_id"]] = r
	}
	rec, err := archivecatalog.NewReconciler(f.dest)
	renderTestOK(t, err)
	v, err := rec.Verify()
	renderTestOK(t, err)
	if !v.Current() || v.Coverage.LayoutPackages[4] != len(f.specs) || v.Coverage.CandidateVideos != len(f.specs) {
		t.Fatalf("readback: %+v", v)
	}
	return rows
}

// Requirement: ARC-026
func TestWorkerPublishesConcurrentEventChannelsAtTheirPreviewPaths(t *testing.T) {
	f := newEventWorkerFixture(t)
	outputs := f.runConcurrent(t, f.specs)
	var catalogs []execution.StepExecutionSpec
	for i, o := range outputs {
		if replay := f.run(t, f.specs[i]); replay.RelativePath != o.RelativePath || replay.Checksum != o.Checksum {
			t.Fatal("unstable organize replay", replay, o)
		}
		catalogs = append(catalogs, f.catalogSpec(t, f.specs[i], o))
	}
	for i, output := range f.runConcurrent(t, catalogs) {
		receipt := output.CatalogPublication
		if receipt == nil || len(receipt.Packages) != 1 || receipt.Packages[0].ManifestDigest != outputs[i].Checksum {
			t.Fatal("missing catalog receipt", receipt)
		}
	}
	rows := f.rows(t)
	for i, spec := range f.specs {
		o := outputs[i]
		target := spec.Outputs[0]
		expectedVideo, ok := archive.OccasionVideoPath(target.RelativePath)
		row := rows[o.ID]
		size, hash, err := f.dest.FileSHA256(expectedVideo)
		renderTestOK(t, err)
		if !ok || hash != spec.Inputs[0].Checksum || row["manifest_digest"] != o.Checksum || row["package_revision"] != "1" || row["result_video_path"] != expectedVideo || row["result_folder"] != path.Dir(target.RelativePath) {
			t.Fatal("preview or catalog mismatch", row, expectedVideo)
		}
		t.Logf("package=%s revision=1 path=%s video_sha256=%s channel_sha256=%s", o.ID, expectedVideo, hash, o.Checksum)
		raw, err := f.dest.ReadFile(target.RelativePath)
		renderTestOK(t, err)
		var doc struct {
			archivebundle.Metadata
			Timeline   *organization.SourceTimeline        `json:"source_timeline"`
			Inspection archivebundle.EventOutputInspection `json:"output_inspection"`
		}
		renderTestOK(t, json.Unmarshal(raw, &doc))
		if doc.ArchiveDate != "2026-11-25" || doc.Inspection.Width != 96 || doc.Inspection.Height != 64 || doc.Inspection.Size != size || doc.Inspection.Codec != "h264" || doc.Inspection.BitRate <= 0 || doc.Inspection.Duration <= 0 || !reflect.DeepEqual(doc.Timeline, spec.Parameters.SourceTimeline) {
			t.Fatal("measurements or timeline lost", doc)
		}
		for j, s := range doc.Sources {
			if doc.Timeline != nil && s.OriginalAssetID != doc.Timeline.Clips[j].OriginalAssetID {
				t.Fatal("source order", doc.Sources)
			}
			_, hash, err := f.src.FileSHA256(s.RelativePath)
			renderTestOK(t, err)
			if hash != s.Checksum || s.OriginalName != path.Base(s.RelativePath) || !s.SourceCreatedAt.Equal(spec.Parameters.SourceInputs[0].SourceCreatedAt) {
				t.Fatal("source mismatch", s)
			}
		}
	}
}

// Requirement: ARC-027
func TestWorkerRevisesOneEventChannelAndKeepsItsCatalogReceiptCurrent(t *testing.T) {
	f := newEventWorkerFixture(t)
	outputs := f.runConcurrent(t, f.specs)
	for i, o := range outputs {
		f.run(t, f.catalogSpec(t, f.specs[i], o))
	}
	before := f.rows(t)
	base := f.specs[1]
	out := outputs[1]
	p := base.Parameters
	p.ArchivePackageID = out.ID
	p.ArchivePackageRevision = 1
	p.ArchivePackageMetadataPath = out.RelativePath
	var inputs []execution.InputReference
	for _, s := range []struct {
		name, content string
		kind          execution.OutputKind
	}{
		{"result.json", `{"schema_version":1,"content":{"language":"ko","segments":[{"sequence":1,"end_millis":500,"text":"행사"}]}}`, execution.OutputTranscript},
		{"result.txt", "행사\n", execution.OutputTranscriptText}, {"result.srt", "1\n00:00:00,000 --> 00:00:00,500\n행사\n", execution.OutputSubtitle}} {
		file := path.Join("staging", s.name)
		renderTestOK(t, f.dest.WriteFile(file, []byte(s.content), 0600))
		_, hash, err := f.dest.FileSHA256(file)
		renderTestOK(t, err)
		inputs = append(inputs, execution.InputReference{Kind: s.kind, ArtifactID: s.name, StorageID: "dst", RelativePath: file, Checksum: hash})
	}
	spec, err := execution.NewStepExecutionSpec(execution.StepExecutionSpec{JobID: "stt", StepID: "archive_package_revision", TemplateName: "archive-transcription", Operation: execution.OperationReviseArchivePackage, Parameters: p, Inputs: inputs,
		Outputs: []execution.OutputTarget{{ID: out.ID, Kind: execution.OutputArchiveRevision, StorageID: "dst", RelativePath: out.RelativePath}}})
	renderTestOK(t, err)
	revision := f.run(t, spec)
	replay := f.run(t, spec)
	if replay.Checksum != revision.Checksum || revision.Checksum == out.Checksum {
		t.Fatal("revision replay", revision, replay)
	}
	receipt := f.run(t, f.catalogSpec(t, spec, revision)).CatalogPublication
	if receipt == nil || len(receipt.Packages) != 1 || receipt.Packages[0].Revision != 2 || receipt.Packages[0].ManifestDigest != revision.Checksum {
		t.Fatal("revision catalog receipt", receipt)
	}
	t.Logf("package=%s revision=2 channel_sha256=%s catalog_sha256=%s", out.ID, revision.Checksum, receipt.CatalogSHA256)
	if stale := f.reg.ExecuteDirect(context.Background(), f.catalogSpec(t, base, out), 3); stale.Success {
		t.Fatal("accepted stale stage-one receipt")
	}
	rows := f.rows(t)
	for i, o := range outputs {
		row := rows[o.ID]
		if i != 1 {
			if !reflect.DeepEqual(row, before[o.ID]) {
				t.Fatal("sibling row changed", row)
			}
			_, hash, err := f.dest.FileSHA256(o.RelativePath)
			renderTestOK(t, err)
			if hash != o.Checksum {
				t.Fatal("sibling metadata changed")
			}
			continue
		}
		if row["package_revision"] != "2" || row["manifest_digest"] != revision.Checksum {
			t.Fatal("stale row", row)
		}
		for j, col := range []string{"transcript_path", "transcript_text_path", "subtitle_path"} {
			_, hash, err := f.dest.FileSHA256(row[col])
			renderTestOK(t, err)
			if hash != inputs[j].Checksum {
				t.Fatal("unverified sidecar", col, row[col])
			}
		}
		video, _ := archive.OccasionVideoPath(o.RelativePath)
		if row["subtitle_path"] != video[:len(video)-4]+".srt" {
			t.Fatal("subtitle belongs to wrong stem", row)
		}
	}
	csvBefore, err := f.dest.ReadFile("archive-catalog.csv")
	renderTestOK(t, err)
	renderTestOK(t, f.dest.WriteFile(rows[out.ID]["subtitle_path"], []byte("damaged subtitle"), 0600))
	if result := f.reg.ExecuteDirect(context.Background(), f.catalogSpec(t, spec, revision), 4); result.Success {
		t.Fatal("catalog replay accepted a changed public subtitle")
	}
	csvAfter, err := f.dest.ReadFile("archive-catalog.csv")
	renderTestOK(t, err)
	if !bytes.Equal(csvBefore, csvAfter) {
		t.Fatal("failed verification replaced the root catalog")
	}
}

// Requirement: ARC-029
func TestWorkerReplaysFrozenPreEventOrganizePaths(t *testing.T) {
	f := newEventWorkerFixture(t)
	for _, name := range []string{"undated", "dated", "flat", "compact", "compact-with-assessment"} {
		t.Run(name, func(t *testing.T) {
			spec := f.specs[1]
			spec.Outputs = append([]execution.OutputTarget(nil), spec.Outputs...)
			spec.Parameters.OccasionID = ""
			spec.Parameters.OccasionMetadataPaths = nil
			if name == "compact-with-assessment" {
				spec.Parameters.SourceInputs = append([]execution.InputReference(nil), spec.Parameters.SourceInputs...)
				spec.Parameters.SourceInputs[0].InspectionID = "inspect-silent"
				spec.Parameters.SourceInputs[0].SpeechAssessment = &mediaanalysis.SpeechAssessment{Decision: mediaanalysis.SpeechSkip, Reason: "NO_AUDIO_STREAM", Method: "fixture@1", StreamIndex: -1}
			}
			id := "VP-20261125-" + name
			spec.Outputs[0].ID = id
			dir, err := archive.PackageRevisionDirectory(id, 1)
			renderTestOK(t, err)
			pres, err := archive.PresentFlatPackage(id, spec.Parameters.MediaFolder, []string{spec.Parameters.SourceInputs[0].OriginalName})
			renderTestOK(t, err)
			pinned := map[string]string{
				"undated": path.Join("packages", id, "revisions", "000001", "metadata.json"),
				"dated":   path.Join(dir, "metadata.json"), "flat": path.Join(pres.PackageDirectory, "metadata.json"),
				"compact":                 path.Join(pres.PackageDirectory, archivebundle.CompactPackageDocumentName),
				"compact-with-assessment": path.Join(pres.PackageDirectory, archivebundle.CompactPackageDocumentName),
			}
			spec.Outputs[0].RelativePath = pinned[name]
			spec, err = execution.NewStepExecutionSpec(spec)
			renderTestOK(t, err)
			first := f.run(t, spec)
			retry := f.run(t, spec)
			if retry.Checksum != first.Checksum || first.RelativePath != pinned[name] {
				t.Fatal("legacy retry changed publication", first, retry)
			}
			pub, err := archivebundle.NewPublisher(f.src, f.dest)
			renderTestOK(t, err)
			current, err := pub.Current(id)
			renderTestOK(t, err)
			_, hash, err := f.dest.FileSHA256(current.VideoPath)
			renderTestOK(t, err)
			if current.Revision != 1 || current.MetadataPath != pinned[name] || hash != spec.Inputs[0].Checksum {
				t.Fatal("legacy package moved", current)
			}
			// Request the same address again after its video became damaged.
			renderTestOK(t, f.dest.WriteFile(current.VideoPath, []byte("damage"), 0600))
			if invalid := f.reg.ExecuteDirect(context.Background(), spec, 2); invalid.Success {
				t.Fatal("damaged legacy publication reused")
			}
		})
	}
}
