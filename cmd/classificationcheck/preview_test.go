package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"videoarchive/internal/adapter/sqlitearchiveorganization"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/mediaanalysis"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
)

// Requirement: ORG-034
func TestPolicyPreviewComparesRecordedAndProposedFolders(t *testing.T) {
	const event = "391216-행사"
	const clip = event + "/VJ/M4ROOT/CLIP"
	const proxy = event + "/VJ/M4ROOT/SUB"
	const position = event + "/천장캠"
	const program = event + "/PGM"
	dbPath := filepath.Join(t.TempDir(), "control #1.db")
	states, err := sqlitecommand.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer states.Close()
	receipts, err := sqlitearchiveorganization.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer receipts.Close()

	first := storePreviewRun(t, states, receipts, "run-a", map[string][]string{
		clip: {"C10.MP4", "C9.MP4"}, proxy: {"C9S01.MP4"}, position: {"channel.mov"},
	}, program)
	storePreviewRun(t, states, receipts, "run-b", map[string][]string{program: {"pgm.mov"}}, "")
	// An operator subsequently excluded the proxy. The preview compares the
	// original automatic HOLD and its match to the selected camera original.
	for _, f := range first.Folders {
		if f.Folder == proxy {
			override := f.Decision
			override.ID, override.Sequence, override.DecidedByType = "override", 2, vocabulary.ActorHuman
			override.Disposition = vocabulary.OrganizationExcludeFromRun
			if err := receipts.AppendOverride(t.Context(), "override-key", "override-digest", f.Decision.ID, override); err != nil {
				t.Fatal(err)
			}
		}
	}
	defaults := organization.DefaultClassificationYAML()
	savePolicy := func(name, contents string) string {
		t.Helper()
		filename := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(filename, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		return filename
	}
	var candidate map[string]any
	if err := yaml.Unmarshal([]byte(defaults), &candidate); err != nil {
		t.Fatal(err)
	}
	candidate["render"] = map[string]any{"vj_mode": "individual", "vj_kbps": 6000, "recording_kbps": 6000}
	candidateYAML, err := yaml.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	defaultFile := savePolicy("default.yaml", defaults)
	rulesFile := savePolicy("candidate.yaml", string(candidateYAML))
	invoke := func(rules string, ids ...string) (previewReport, []byte, error) {
		var out bytes.Buffer
		err := preview(append([]string{"-db", dbPath, "-rules", rules}, ids...), &out)
		var report previewReport
		if err == nil {
			err = json.Unmarshal(out.Bytes(), &report)
		}
		return report, out.Bytes(), err
	}
	// Read while the production stores still have uncheckpointed WAL entries.
	control, _, err := invoke(defaultFile, "run-a", "run-b")
	if err != nil || len(control.Runs) != 2 || len(control.Runs[0].Affected) != 0 || len(control.Runs[1].Affected) != 0 {
		t.Fatalf("default policy on original receipts: %+v, %v", control, err)
	}
	if err := states.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receipts.Close(); err != nil {
		t.Fatal(err)
	}
	contents := func() []byte {
		t.Helper()
		data, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := sha256.Sum256(contents())
	result, firstJSON, err := invoke(rulesFile, "run-b", "run-a")
	if err != nil || len(result.Runs) != 2 || result.Runs[0].ID != "run-a" || result.Runs[1].ID != "run-b" {
		t.Fatalf("multi-run preview: %+v, %v", result, err)
	}
	a, b := result.Runs[0], result.Runs[1]
	if !slices.Equal(a.Affected, []string{clip}) || a.RecordedVideos != 2 || a.ProposedVideos != 3 ||
		len(a.Folders) != 3 || len(b.Affected) != 0 || b.RecordedVideos != 1 || b.ProposedVideos != 1 {
		t.Fatalf("wrong affected folders or expected output count: %+v", result)
	}
	for _, f := range a.Folders {
		switch f.Folder {
		case clip:
			want := []cutPreview{{clip + "/C9.MP4", 0}, {clip + "/C10.MP4", 12_000}}
			if !slices.Equal(f.Recorded.OrderedCuts, want) || f.Recorded.Disposition != vocabulary.OrganizationCompileSourceSequence ||
				f.Proposed.Disposition != vocabulary.OrganizationRenderRecordings || len(f.Proposed.OrderedCuts) != 0 || len(f.Proposed.Sources) != 2 {
				t.Fatalf("cut sequence not compared: %+v", f)
			}
			for i, s := range f.Proposed.Sources {
				if s.Role != organization.RoleSource || s.Profile != "archive-1080p-6mbps@v1" ||
					f.Recorded.Sources[i].Profile != "archive-1080p-20mbps@v1" {
					t.Fatalf("source profile not compared: %+v", f)
				}
			}
		case proxy:
			if f.Recorded.Disposition != vocabulary.OrganizationHold || f.Proposed.Sources[0].HoldReason != "MATCHED_PROXY" ||
				f.Proposed.Sources[0].MatchedOriginal != clip+"/C9.MP4" {
				t.Fatalf("lost camera index or used later override: %+v", f)
			}
		case position:
			if f.Proposed.ExpectedVideos != 1 || f.Proposed.Sources[0].Role != organization.RoleRecording ||
				f.Proposed.Sources[0].Profile != "archive-1080p-6mbps@v1" {
				t.Fatalf("lost pinned sibling outside the selected scope: %+v", f)
			}
		}
	}
	_, secondJSON, err := invoke(rulesFile, "run-a", "run-b")
	if err != nil || !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("unstable output: %v", err)
	}
	if _, partial, err := invoke(rulesFile, "run-a", "unknown"); err == nil || len(partial) != 0 {
		t.Fatalf("missing run produced apparent success or partial output: %q, %v", partial, err)
	}
	entries, err := os.ReadDir(filepath.Dir(dbPath))
	if err != nil || len(entries) != 1 || before != sha256.Sum256(contents()) {
		t.Fatalf("preview changed the standalone database or created sidecars: %v, %v", entries, err)
	}

	// Remove one side of each persisted link. A candidate that otherwise
	// reproduces the receipt must now fail instead of reporting parity.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct{ id, mutation string }{
		{"run-a", `UPDATE aggregate_states SET state=json_remove(state, '$.classification_contexts') WHERE target_id=?`},
		{"run-b", `UPDATE archive_organization_runs SET payload=json_remove(payload, '$.folders[0].decision.Inputs[0].Inspection') WHERE archive_run_id=?`},
	} {
		if _, err := db.Exec(tc.mutation, tc.id); err != nil {
			t.Fatal(err)
		}
		if _, partial, err := invoke(defaultFile, tc.id); err == nil || len(partial) > 0 {
			t.Fatalf("incomplete evidence for %s produced %q, %v", tc.id, partial, err)
		}
	}
}

// Persist the original automatic decision and the independently pinned READY
// listing with Control's SQLite adapters. The preview receives only their path.
func storePreviewRun(t *testing.T, states *sqlitecommand.Store, receipts *sqlitearchiveorganization.Store, id string, selected map[string][]string, sibling string) organization.ArchiveOrganizationReceipt {
	t.Helper()
	now := time.Unix(100, 0).UTC()
	run := archiverun.State{ID: id, Revision: 1, StartIdempotencyKey: id + "-start", FolderDiscoveryRevision: 17,
		ClassificationPolicy: 4, ClassificationContexts: map[string]organization.EventContext{},
		WorkerID: "worker", SourceStorageID: "source", SourceVolumeID: "drive", SourcePhysicalDeviceID: "device", ArchiveStorageID: "archive",
		SelectedBy: command.Actor{ID: "operator", Type: vocabulary.ActorHuman}, CreatedAt: now,
		StageOwnerships: []archiverun.StageOwnership{{Kind: archiverun.OrganizationStage}, {Kind: archiverun.TranscriptionStage}}}
	receipt := organization.ArchiveOrganizationReceipt{ID: id, SessionID: id + "-session", CompletedAt: now, IdempotencyKey: run.StartIdempotencyKey,
		WorkerID: run.WorkerID, WorkspaceDriveID: run.SourceVolumeID, InputRevision: run.FolderDiscoveryRevision, InputDigest: "fixed"}
	inventory := worker.StorageObservation{DiscoveryState: vocabulary.FolderDiscoveryReady, DiscoveryRevision: run.FolderDiscoveryRevision}
	if sibling != "" {
		inventory.Folders = append(inventory.Folders, worker.MediaFolderObservation{Folder: sibling, VideoCount: 1,
			Videos: []worker.MediaFileObservation{{FileName: "program.mov", RelativePath: sibling + "/program.mov", SizeBytes: 50_000_000}}})
	}
	inputs := map[string][]organization.Input{}
	originals := organization.CameraOriginalIndex{}
	for folder, names := range selected {
		run.FolderIDs = append(run.FolderIDs, folder)
		listing := worker.MediaFolderObservation{Folder: folder, VideoCount: len(names)}
		for _, name := range names {
			rel := path.Join(folder, name)
			size, duration := int64(1_000_000), int64(12_000)
			if strings.HasSuffix(folder, "/SUB") {
				size /= 10
			}
			if strings.HasSuffix(folder, "/천장캠") {
				duration = 1_500_000
			}
			asset := id + "-" + rel
			inspection := mediaanalysis.MediaInspection{ID: "i-" + asset, OriginalAssetID: asset, OriginalChecksum: strings.Repeat("a", 64), Containers: []string{"mov"},
				DurationMillis: duration, SizeBytes: size, InspectedAt: now, ProcessorVersion: "ffprobe", ObservedBy: run.WorkerID,
				VideoStreams: []mediaanalysis.VideoStream{{Codec: "h264", Width: 1920, Height: 1080, BitRate: 30_000_000, FrameRate: mediaanalysis.Rational{Numerator: 30, Denominator: 1}}},
				AudioStreams: []mediaanalysis.AudioStream{{Index: 1, Codec: "aac", SampleRateHz: 48000, Channels: 2}}}
			inputs[folder] = append(inputs[folder], organization.Input{OriginalAssetID: asset, RelativePath: rel, Inspection: inspection})
			listing.Videos = append(listing.Videos, worker.MediaFileObservation{RelativePath: rel, FileName: name, SizeBytes: uint64(size)})
			receipt.Files = append(receipt.Files, organization.CoordinatedFile{RelativePath: rel, ObservationID: "o-" + asset, OriginalAssetID: asset, InspectionID: inspection.ID})
			originals.Observe(rel, uint64(size))
		}
		inventory.Folders = append(inventory.Folders, listing)
	}
	slices.Sort(run.FolderIDs)
	contexts := organization.InspectListing(run.SourceVolumeID, inventory)
	policy := organization.DefaultPolicy()
	policy.Version = run.ClassificationPolicy
	for _, folder := range run.FolderIDs {
		ctx := contexts[folder].EventContext
		run.ClassificationContexts[folder] = ctx
		d, err := organization.Classify(organization.AutoRequest{Policy: policy, CameraOriginals: originals, EventContext: ctx,
			WorkspaceDriveID: run.SourceVolumeID, InputRevision: run.FolderDiscoveryRevision, Folder: folder, Inputs: inputs[folder], DecidedAt: now, DecisionID: id + "-" + folder})
		if err != nil {
			t.Fatal(err)
		}
		receipt.Folders = append(receipt.Folders, organization.CoordinatedFolder{Folder: folder, Decision: d})
	}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := states.Seed(t.Context(), command.Snapshot{TargetID: id, Revision: run.Revision, State: data}); err != nil {
		t.Fatal(err)
	}
	if err := receipts.SaveReceipt(t.Context(), receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}
