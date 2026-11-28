package httpmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/adapter/sqlitearchiveorganization"
	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/application/archivework"
	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/core/archivistruntime"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

type publicationJobList struct{ fixtureArchiveWorkspace }

func (publicationJobList) Inbox(context.Context) ([]archiveworkspace.JobSummary, error) {
	return nil, nil
}

// Requirement: MCP-023
func TestBoundWorkReturnsVerifiedSubtitlesAndCutMarkers(t *testing.T) {
	const run = "RUN-MIXED-ASSEMBLY"
	now := time.Unix(123, 0).UTC()
	videoSHA, docSHA, revisionSHA := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	store, err := sqlitearchiveorganization.Open(filepath.Join(t.TempDir(), "receipts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	r := organization.ArchiveOrganizationReceipt{ID: run, SessionID: "SESSION", WorkspaceDriveID: "DRIVE", WorkerID: "W", InputRevision: 19, IdempotencyKey: "start", InputDigest: "digest", CompletedAt: now}
	snapshots := map[string]command.Snapshot{}
	save := func(state job.State) {
		state.Revision, state.CurrentStepID, state.TargetTitle = 1, state.Steps[0].Workflow.ID, state.ID
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		snapshots[state.ID] = command.Snapshot{TargetID: state.ID, Revision: 1, State: raw}
	}
	step := func(s execution.StepExecutionSpec, checksum string, extra ...string) job.Step {
		t.Helper()
		s, err := execution.NewStepExecutionSpec(s)
		if err != nil {
			t.Fatalf("%s %s: %v", s.JobID, s.StepID, err)
		}
		target := s.Outputs[0]
		out := execution.StepOutput{ID: target.ID, Kind: target.Kind, StorageID: target.StorageID, RelativePath: target.RelativePath, Checksum: checksum}
		rec, err := execution.NewStepOutputRecord(s, 1, "W", now, []execution.StepOutput{out}, append([]string{out.VerificationReference(s.Operation)}, extra...))
		if err != nil {
			t.Fatal(err)
		}
		return job.Step{Workflow: workflow.Step{ID: s.StepID, State: workflow.Completed}, ExecutionSpec: &s, OutputRecord: &rec}
	}
	for _, tc := range []struct {
		name  string
		clips int
	}{{"VJ", 3}, {"Long", 12}, {"Unobserved", 3}, {"Changed", 3}, {"TimelineChanged", 3}, {"SequenceSpeech", 3}, {"WrongSequence", 3}, {"WrongSource", 3}, {"Review", 3}, {"PGM", 1}, {"CLN", 1}, {"OtherRunOnly", 1}, {"SiblingSubtitle", 1}} {
		folder, document, pkg := "261125-office/"+tc.name, "261125-office/"+tc.name+".json", "VP-20261125-"+tc.name
		d := organization.OrganizationDecision{ID: "D-" + tc.name, Folder: folder, WorkspaceDriveID: "DRIVE", InputRevision: 19, PolicyVersion: 4, Sequence: 1, Disposition: vocabulary.OrganizationRenderRecordings}
		p := execution.StepExecutionParameters{ArchiveRunID: run, WorkspaceDriveID: "DRIVE", MediaFolder: folder, InputRevision: 19, ArchiveStorageID: "ARCHIVE", OrganizationDecisionID: d.ID, OccasionID: "OCC-1"}
		for i := range tc.clips {
			asset := fmt.Sprintf("%s-%d", tc.name, i)
			name := asset + ".mov"
			source := execution.InputReference{OriginalAssetID: asset, OriginalName: name, StorageID: "SOURCE", RelativePath: path.Join(folder, name), Checksum: videoSHA}
			p.SourceInputs = append(p.SourceInputs, source)
			d.Inputs = append(d.Inputs, organization.Input{OriginalAssetID: asset, RelativePath: source.RelativePath, Inspection: mediaanalysis.MediaInspection{ID: "inspect-" + asset, DurationMillis: 3036, AudioStreams: []mediaanalysis.AudioStream{{Codec: "aac"}}}})
			r.Files = append(r.Files, organization.CoordinatedFile{RelativePath: source.RelativePath, OriginalAssetID: asset})
		}
		key := d.Inputs[0].OriginalAssetID
		first := job.State{ID: "JOB-" + tc.name, TemplateName: "archive-intake-render-recordings"}
		rendition := execution.InputReference{OriginalAssetID: key, ArtifactID: "video-" + tc.name, Kind: execution.OutputRendition, StorageID: "ARCHIVE", RelativePath: "staging/" + tc.name + ".mp4", Checksum: videoSHA}
		if tc.clips > 1 {
			switch tc.name {
			case "SequenceSpeech", "WrongSequence", "WrongSource":
				d.Inputs[2].Inspection.SpeechAssessment = &mediaanalysis.SpeechAssessment{Decision: mediaanalysis.SpeechTranscribe}
			case "Review":
				d.Inputs[2].Inspection.SpeechAssessment = &mediaanalysis.SpeechAssessment{Decision: mediaanalysis.SpeechReview}
			}
			key, rendition.OriginalAssetID = "", ""
			first.TemplateName = "archive-intake-source-sequence"
			d.Disposition = vocabulary.OrganizationCompileSourceSequence
			line, err := organization.BuildSourceTimeline("TIMELINE-"+tc.name, 1, d)
			if err != nil {
				t.Fatal(err)
			}
			p.SourceTimeline = &line
		}
		p.Disposition = d.Disposition
		p.OccasionMetadataPaths = map[string]string{key: document}
		qcID := "QC-" + tc.name
		qc := execution.StepExecutionSpec{JobID: first.ID, TemplateName: first.TemplateName, StepID: "qc", Operation: execution.OperationQCRendition, Parameters: p, Inputs: []execution.InputReference{rendition}, Outputs: []execution.OutputTarget{{ID: qcID, Kind: execution.OutputQCAssessment, StorageID: "ARCHIVE", RelativePath: "staging/" + qcID + ".json"}}}
		var refs []string
		if tc.clips > 1 && tc.name != "Unobserved" {
			refs = append(refs, execution.VerifiedCutMarkersReference(qcID, rendition.Checksum))
		}
		first.Steps = append(first.Steps, step(qc, docSHA, refs...))
		if tc.name == "Changed" {
			rendition.Checksum = revisionSHA
		}
		if tc.name == "TimelineChanged" {
			d.Inputs[0].Inspection.DurationMillis++
			line, err := organization.BuildSourceTimeline(p.SourceTimeline.ID, 1, d)
			if err != nil {
				t.Fatal(err)
			}
			p.SourceTimeline = &line
		}
		organize := execution.StepExecutionSpec{JobID: first.ID, TemplateName: first.TemplateName, StepID: "organize", Operation: execution.OperationOrganizeMedia, Parameters: p, Inputs: []execution.InputReference{rendition}, Outputs: []execution.OutputTarget{{ID: pkg, Kind: execution.OutputOrganizedMedia, StorageID: "ARCHIVE", RelativePath: document, OriginalAssetID: key}}}
		first.Steps = append(first.Steps, step(organize, docSHA))
		save(first)
		r.Folders = append(r.Folders, organization.CoordinatedFolder{Folder: folder, Decision: d, JobID: first.ID})
		if tc.clips > 1 && !d.TranscribesInput(d.Inputs[2]) {
			continue
		}
		if tc.name == "WrongSequence" {
			other := *p.SourceTimeline
			other.Revision++
			p.SourceTimeline = &other
		}
		if tc.name == "WrongSource" {
			p.SourceInputs = slices.Clone(p.SourceInputs)
			p.SourceInputs[0], p.SourceInputs[2] = p.SourceInputs[2], p.SourceInputs[0]
		}
		if tc.name == "OtherRunOnly" {
			p.ArchiveRunID = "ANOTHER-RUN"
		}
		p.OccasionMetadataPaths = nil
		p.ArchivePackageID, p.ArchivePackageMetadataPath, p.ArchivePackageRevision = pkg, document, 1
		stt := job.State{ID: "STT-" + tc.name, TemplateName: "archive-transcription"}
		revision := execution.StepExecutionSpec{JobID: stt.ID, TemplateName: stt.TemplateName, StepID: "archive_package_revision", Operation: execution.OperationReviseArchivePackage, Parameters: p,
			Outputs: []execution.OutputTarget{{ID: pkg, Kind: execution.OutputArchiveRevision, StorageID: "ARCHIVE", RelativePath: document}}}
		for _, kind := range []execution.OutputKind{execution.OutputTranscript, execution.OutputTranscriptText, execution.OutputSubtitle} {
			revision.Inputs = append(revision.Inputs, execution.InputReference{ArtifactID: "out-" + string(kind), Kind: kind, OriginalAssetID: key, StorageID: "ARCHIVE", RelativePath: "staging/" + string(kind), Checksum: videoSHA})
		}
		if tc.name == "SiblingSubtitle" {
			revision.Inputs[2].OriginalAssetID = "PGM-0"
		}
		stt.Steps = []job.Step{step(revision, revisionSHA)}
		save(stt)
	}
	if err = store.SaveReceipt(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	ledger := command.NewMemoryStore(snapshots)
	drives, err := archiveintakeworkspace.New(store, ledger)
	if err != nil {
		t.Fatal(err)
	}
	work, err := archivework.New(ledger, publicationJobList{}, drives)
	if err != nil {
		t.Fatal(err)
	}
	h := holdReviewMCPHandler(t, nil)
	h.work = work
	h.archivists = fixtureArchivistRuntime{work: &archivistruntime.WorkReference{Kind: archivistruntime.WorkArchiveRun, WorkID: run, Revision: 1}, selectionErr: true}
	response := mcpTestRequest(h, http.MethodPost, "/mcp/v1/call", archiveToolCall("RESULT", ToolWorkOutputsList, `{}`), "secret")
	var body struct {
		Data struct {
			Outputs []publishedWorkVideo `json:"published_outputs"`
		}
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || len(body.Data.Outputs) != len(r.Folders) {
		t.Fatal(response.Code, response.Body.String())
	}
	for _, out := range body.Data.Outputs {
		name := strings.TrimPrefix(out.ArchivePackageID, "VP-20261125-")
		if out.RelativeMetadata != "261125-office/"+name+".json" {
			t.Fatal(out)
		}
		switch name {
		case "PGM", "CLN", "SequenceSpeech":
			if out.SubtitleState != "PUBLISHED" || out.RelativeSubtitle != "261125-office/"+name+".srt" || out.PackageRevision != 2 || out.MetadataSHA256 != revisionSHA || out.SubtitleReference == "" {
				t.Fatal(out)
			}
		case "OtherRunOnly", "SiblingSubtitle", "WrongSequence", "WrongSource":
			if out.SubtitleState != "UNVERIFIED" || out.RelativeSubtitle != "" || out.PackageRevision != 1 || out.NextCheck == "" {
				t.Fatal(out)
			}
		case "Review":
			if out.SubtitleState != "REVIEW_REQUIRED" || out.SubtitleReason != "SOURCE_SPEECH_REVIEW" || out.RelativeSubtitle != "" {
				t.Fatal(out)
			}
		default:
			if out.SubtitleState != "NOT_APPLICABLE" || out.SubtitleReason != "SOURCE_SEQUENCE" || out.RelativeSubtitle != "" {
				t.Fatal(out)
			}
			switch name {
			case "VJ":
				if out.CutMarkersState != "VERIFIED" || out.CutMarkerCount != 2 || !slices.Equal(out.CutMarkerPositionsMillis, []int64{3036, 6072}) || out.CutMarkersReference != execution.VerifiedCutMarkersReference("QC-VJ", videoSHA) {
					t.Fatal(out)
				}
			case "Long":
				if out.CutMarkerCount != 11 || len(out.CutMarkerPositionsMillis) != 8 || out.CutMarkerPositionsMillis[7] != 8*3036 {
					t.Fatal(out)
				}
			default:
				if out.CutMarkersState != "UNVERIFIED" || len(out.CutMarkerPositionsMillis) != 0 || out.CutMarkersReference != "" {
					t.Fatal(out)
				}
			}
		}
	}
}
