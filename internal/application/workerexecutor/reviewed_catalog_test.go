package workerexecutor

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"videoarchive/internal/adapter/archivecatalog"
	"videoarchive/internal/adapter/workerconfig"
	"videoarchive/internal/application/workerclient"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/execution"
)

// Requirement: ARC-030
func TestCatalogRepairAppliesOnlyTheReviewedDestination(t *testing.T) {
	f := newArchiveRecoveryFixture(t, archive.PackageLayoutFlatResultFolder)
	f.configuration.StorageRoots = append(f.configuration.StorageRoots, workerconfig.StorageRootConfiguration{StorageID: "report", Root: t.TempDir()})
	f.configuration.AccessibleStorageIDs = append(f.configuration.AccessibleStorageIDs, "report")
	roots, err := workerconfig.OpenStorageRoots(f.configuration)
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()
	registry, err := NewProduction(f.configuration, roots)
	if err != nil {
		t.Fatal(err)
	}
	reconciler, err := archivecatalog.NewReconciler(roots.MustRoot("archive"))
	if err != nil {
		t.Fatal(err)
	}
	initial, err := reconciler.Rebuild()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	revise := func(spec execution.StepExecutionSpec, metadataPath string) {
		t.Helper()
		spec.Operation = execution.OperationReviseArchivePackage
		spec.Outputs = []execution.OutputTarget{{ID: spec.Parameters.ArchivePackageID, Kind: execution.OutputArchiveRevision, StorageID: "archive", RelativePath: metadataPath}}
		spec, err := execution.NewStepExecutionSpec(spec)
		if err != nil {
			t.Fatal(err)
		}
		result := registry.ExecuteOperation(ctx, spec, 1)
		if !result.Success {
			t.Fatalf("revise: %+v", result)
		}
	}
	run := func(op execution.Operation, target execution.OutputTarget, inputs ...execution.InputReference) workerclient.ExecutionResult {
		t.Helper()
		spec, err := execution.NewStepExecutionSpec(execution.StepExecutionSpec{
			JobID: "CATALOG-TEST", StepID: target.ID, Operation: op, TemplateName: "archive-catalog-maintenance",
			Inputs: inputs, Outputs: []execution.OutputTarget{target}, Parameters: execution.StepExecutionParameters{
				WorkspaceDriveID: "VOLUME-1", ArchiveStorageID: "archive", InputRevision: 1,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return registry.ExecuteOperation(ctx, spec, 1)
	}
	verify := func(name string) execution.InputReference {
		t.Helper()
		target := execution.OutputTarget{ID: name, Kind: execution.OutputArchiveCatalogVerification, StorageID: "report", RelativePath: name + ".json"}
		result := run(execution.OperationVerifyArchiveCatalog, target)
		if !result.Success || len(result.Outputs) != 1 {
			t.Fatalf("verify: %+v", result)
		}
		return execution.InputReference{ArtifactID: name, Kind: target.Kind, StorageID: target.StorageID, RelativePath: target.RelativePath, Checksum: result.Outputs[0].Checksum}
	}
	repair := execution.OutputTarget{ID: "REPAIR", Kind: execution.OutputArchiveCatalog, StorageID: "archive", RelativePath: "archive-catalog.csv"}
	revise(f.spec, f.stored.MetadataPath)
	stale := verify("first")
	revise(f.recoveryWithNewText(t, f.other, 1, "a second package changed"), f.other.MetadataPath)
	result := run(execution.OperationRebuildArchiveCatalog, repair, stale)
	if result.Success || result.CauseCode != "ARCHIVE_CATALOG_REVIEW_STALE" {
		t.Fatalf("stale report authorized new repairs: %+v", result)
	}
	_, unchanged, err := roots.MustRoot("archive").FileSHA256(repair.RelativePath)
	if err != nil || unchanged != initial.Checksum {
		t.Fatalf("stale report changed catalog: %v %s", err, unchanged)
	}
	reviewed := verify("second")
	// A valid, checksummed report for a different registered destination
	// cannot authorize this destination even when both contain identical files.
	reportRoot := roots.MustRoot("report")
	raw, err := reportRoot.ReadFile(reviewed.RelativePath)
	if err != nil {
		t.Fatal(err)
	}
	var foreign archivecatalog.Verification
	if err := json.Unmarshal(raw, &foreign); err != nil {
		t.Fatal(err)
	}
	foreign.ArchiveStorageID = "other-archive"
	raw, err = json.Marshal(foreign)
	if err != nil {
		t.Fatal(err)
	}
	wrong := reviewed
	wrong.ArtifactID, wrong.RelativePath = "foreign", "foreign.json"
	if err := reportRoot.WriteFile(wrong.RelativePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	_, wrong.Checksum, err = reportRoot.FileSHA256(wrong.RelativePath)
	if err != nil {
		t.Fatal(err)
	}
	if result := run(execution.OperationRebuildArchiveCatalog, repair, wrong); result.Success || result.CauseCode != "ARCHIVE_CATALOG_REVIEW_STALE" {
		t.Fatalf("wrong destination: %+v", result)
	}
	archiveRoot := roots.MustRoot("archive")
	csv, err := archiveRoot.ReadFile(repair.RelativePath)
	if err != nil {
		t.Fatal(err)
	}
	// The package documents still match the review, but the root CSV was
	// independently changed after review. Preserve those exact bytes.
	edited := bytes.TrimRight(csv, "\r\n")
	if bytes.Equal(csv, edited) {
		t.Fatal("expected a line terminator in the fixture catalog")
	}
	if err := archiveRoot.WriteFile(repair.RelativePath, edited, 0600); err != nil {
		t.Fatal(err)
	}
	if result := run(execution.OperationRebuildArchiveCatalog, repair, reviewed); result.Success || result.CauseCode != "ARCHIVE_CATALOG_REVIEW_STALE" {
		t.Fatalf("changed root CSV: %+v", result)
	}
	preserved, err := archiveRoot.ReadFile(repair.RelativePath)
	if err != nil || !bytes.Equal(preserved, edited) {
		t.Fatalf("changed CSV was overwritten: %v", err)
	}
	if err := archiveRoot.WriteFile(repair.RelativePath, csv, 0600); err != nil {
		t.Fatal(err)
	}
	var published string
	var firstFile os.FileInfo
	for i := 0; i < 2; i++ {
		result = run(execution.OperationRebuildArchiveCatalog, repair, reviewed)
		if !result.Success || len(result.Outputs) != 1 {
			t.Fatalf("repair attempt %d: %+v", i, result)
		}
		if !slices.Contains(result.VerificationReferences, "archive-catalog://review/"+reviewed.ArtifactID+"/sha256="+reviewed.Checksum) {
			t.Fatalf("reviewed report is missing from the receipt: %+v", result.VerificationReferences)
		}
		hash := result.Outputs[0].Checksum
		if hash == initial.Checksum || (i > 0 && hash != published) {
			t.Fatalf("repair did not converge: %s", hash)
		}
		published = hash
		file, err := archiveRoot.Open(repair.RelativePath)
		if err != nil {
			t.Fatal(err)
		}
		info, err := file.Stat()
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstFile = info
		} else if !os.SameFile(firstFile, info) || !firstFile.ModTime().Equal(info.ModTime()) {
			t.Fatal("replaying the identical review rewrote the catalog")
		}
	}
	final, err := reconciler.Verify()
	if err != nil || !final.Current() || final.CatalogSHA256 != published || len(final.Entries) != 2 {
		t.Fatalf("destination after reviewed repair: %+v %v", final, err)
	}
}
