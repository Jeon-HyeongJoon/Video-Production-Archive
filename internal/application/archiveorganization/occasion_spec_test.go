package archiveorganization

import (
	"encoding/json"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/pipeline"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
)

// Requirement: ORG-030
func TestOccasionJobsPinThePreviewAddressForEachPublication(t *testing.T) {
	const occasion = "촬영물/39.12.16-공연"
	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	policy := organization.DefaultPolicy()
	policy.Version = organization.DrivePolicyVersion
	obs := worker.StorageObservation{DiscoveryState: vocabulary.FolderDiscoveryReady, DiscoveryRevision: 19}
	requests := map[string]organization.AutoRequest{}
	for _, tc := range []struct {
		channel string
		names   []string
	}{
		{"PGM", []string{"recording.mov"}},
		{"카드A/VJ", []string{"C0001.MP4", "C0002.MP4"}},
		{"카드B/VJ", []string{"C0001.MP4", "c0001.mov"}},
	} {
		folder := path.Join(occasion, tc.channel)
		f := worker.MediaFolderObservation{Folder: folder, VideoCount: len(tc.names)}
		req := organization.AutoRequest{Folder: folder, WorkspaceDriveID: "VOL-A", InputRevision: obs.DiscoveryRevision, Policy: policy, DecisionID: "D-" + tc.channel, DecidedAt: now}
		for i, name := range tc.names {
			rel, size := path.Join(folder, name), len(folder)+i+1
			id := "asset-" + name
			f.Videos = append(f.Videos, worker.MediaFileObservation{RelativePath: rel, FileName: name, SizeBytes: uint64(size)})
			req.Inputs = append(req.Inputs, organization.Input{OriginalAssetID: id, RelativePath: rel, Inspection: mediaanalysis.MediaInspection{
				ID: "inspect-" + name, OriginalAssetID: id, OriginalChecksum: strings.Repeat("a", 64), SizeBytes: int64(size), DurationMillis: 3000,
				Containers: []string{"mov"}, VideoStreams: []mediaanalysis.VideoStream{{Codec: "h264", Width: 1920, Height: 1080,
					FrameRate: mediaanalysis.Rational{Numerator: 30, Denominator: 1}, BitRate: 30_000_000}},
				ProcessorVersion: "ffprobe-test", ObservedBy: "W", InspectedAt: now,
			}})
		}
		obs.Folders, requests[folder] = append(obs.Folders, f), req
	}
	list := organization.InspectListing("VOL-A", obs)
	slices.Reverse(obs.Folders)
	again := organization.InspectListing("VOL-A", obs)
	other := organization.InspectListing("VOL-B", obs)
	seen := map[string]bool{}
	var id, directory string
	for folder, req := range requests {
		ctx := list[folder]
		req.EventContext = ctx.EventContext
		d, err := organization.Classify(req)
		if err != nil || d.Placement == nil || ctx.Preview == nil || d.Disposition == vocabulary.OrganizationHold {
			t.Fatalf("no publication for %s: %+v %v", folder, d, err)
		}
		if strings.Contains(folder, "카드A") && d.Disposition != vocabulary.OrganizationCompileSourceSequence {
			t.Fatal("compatible sequence split", folder)
		}
		template, err := pipeline.ArchiveOrganization(d.Disposition)
		if err != nil {
			t.Fatal(err)
		}
		first, err := firstWorkerSpec("RUN", FolderJobID("RUN", "SESSION", req.InputRevision, folder), template.Name, "SOURCE", "DEST", d)
		if err != nil {
			t.Fatal(err)
		}
		// Reload the immutable first Step as a resumed Worker would.
		data, err := json.Marshal(first)
		if err != nil {
			t.Fatal(err)
		}
		var reloaded execution.StepExecutionSpec
		if err := json.Unmarshal(data, &reloaded); err != nil || reloaded.Validate() != nil {
			t.Fatal("invalid persisted spec", err)
		}
		targets := organizeAfter(t, reloaded)
		if id == "" {
			id, directory = first.Parameters.OccasionID, ctx.Preview.Directory
		}
		if id == "" || first.Parameters.OccasionID != id || directory != ctx.Preview.Directory ||
			!strings.HasPrefix(directory, "39.12.16-공연") || *again[folder].Preview != *ctx.Preview ||
			other[folder].Preview.Directory == directory || other[folder].Placement.ID == id {
			t.Fatalf("unstable event identity: %+v", first.Parameters)
		}
		for _, target := range targets {
			source := ""
			for _, input := range req.Inputs {
				if input.OriginalAssetID == target.OriginalAssetID {
					source = input.RelativePath
				}
			}
			preview := ctx.Placement.Output(folder, source)
			want := path.Join(directory, preview.Metadata)
			if seen[strings.ToLower(want)] || target.RelativePath != want || first.Parameters.OccasionMetadataPaths[target.OriginalAssetID] != want ||
				!strings.HasPrefix(target.ID, "VP-20261125-") {
				t.Fatalf("duplicate or unpinned target: %+v want %q", target, want)
			}
			seen[strings.ToLower(want)] = true
		}
		legacy := first
		legacy.Parameters.OccasionID, legacy.Parameters.OccasionMetadataPaths = "", nil
		legacy, err = execution.NewStepExecutionSpec(legacy)
		if err != nil {
			t.Fatal(err)
		}
		for index, target := range organizeAfter(t, legacy) {
			if target.ID != targets[index].ID || path.Base(target.RelativePath) != ".archive-package.json" {
				t.Fatal("legacy target changed", target)
			}
		}
	}
	if len(seen) != 4 {
		t.Fatalf("want two individual cuts, one sequence, one recording; got %v", seen)
	}
}

func organizeAfter(t *testing.T, first execution.StepExecutionSpec) []execution.OutputTarget {
	t.Helper()
	var outputs []execution.StepOutput
	for _, out := range first.Outputs {
		outputs = append(outputs, execution.StepOutput{ID: out.ID, Kind: out.Kind, RelativePath: out.RelativePath, StorageID: out.StorageID, Checksum: strings.Repeat("b", 64)})
	}
	record, err := execution.NewStepOutputRecord(first, 1, "W", time.Unix(1, 0), outputs, []string{"verified"})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := execution.MaterializeDependentStepExecutionSpec(execution.MaterializeRequest{JobID: first.JobID, TemplateName: first.TemplateName, StepID: "organize",
		Completed: []execution.CompletedStep{{StepID: first.StepID, Spec: first, OutputRecord: record}}})
	if err != nil {
		t.Fatal(err)
	}
	return spec.Outputs
}
