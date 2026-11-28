package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/archivepackage"
	"videoarchive/internal/adapter/sqlitecatalog"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/core/approval"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/asset"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/intake"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/qc"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

// Requirement: ARC-007
func TestControlRecoversVerifiedDestinationIntoEmptySQLite(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	src, err := archive.OpenStorageRoot(t.TempDir())
	checkRecovery(t, err)
	defer src.Close()
	dest := t.TempDir()
	root, err := archive.OpenStorageRoot(dest)
	checkRecovery(t, err)
	defer root.Close()
	video := []byte("archive-recovery-camera-fixture")
	hash := fmt.Sprintf("%x", sha256.Sum256(video))
	checkRecovery(t, src.WriteFile("camera.mov", video, 0600))
	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	obs, err := intake.NewInputFileObservation(intake.InputFileObservation{ID: "observation-1", StorageID: "source", WorkspaceDriveID: "drive", RelativePath: "camera.mov", OriginalName: "camera.mov", SizeBytes: int64(len(video)), Checksum: hash, ObservedBy: "worker", ObservedAt: now})
	checkRecovery(t, err)
	original, err := asset.RegisterOriginalAsset("asset-1", obs, "worker", now)
	checkRecovery(t, err)
	sourceDB := filepath.Join(tmp, "source.db")
	catalog, err := sqlitecatalog.Open(sourceDB)
	checkRecovery(t, err)
	checkRecovery(t, catalog.AppendObservation(ctx, obs))
	checkRecovery(t, catalog.AppendOriginal(ctx, original))
	checkRecovery(t, catalog.Close())
	pub, err := archivebundle.NewPublisher(src, root)
	checkRecovery(t, err)
	var publications []archivebundle.Package
	outputFor := func(p archivebundle.Package, kind execution.OutputKind) execution.StepOutput {
		_, checksum, err := root.FileSHA256(p.MetadataPath)
		checkRecovery(t, err)
		return execution.StepOutput{ID: p.PackageID, StorageID: "archive-primary", Kind: kind, RelativePath: p.MetadataPath, Checksum: checksum}
	}
	var organized, revised []execution.StepOutput
	for v := 1; v <= 4; v++ {
		req := archivebundle.InitialRequest{LayoutVersion: archive.PackageLayoutVersion(v), PackageID: fmt.Sprintf("VP-20261125-000%d", v), WorkspaceDriveID: "drive", DecisionID: fmt.Sprintf("decision-%d", v), MediaFolder: "event", Disposition: vocabulary.OrganizationAsIs, ProfileReference: "profile-v1", CreatedAt: now,
			Sources: []archivebundle.SourceReference{{OriginalAssetID: original.ID, OriginalName: original.OriginalName, RelativePath: obs.RelativePath, Checksum: hash, SizeBytes: obs.SizeBytes}},
			Video:   archivebundle.FileSource{Root: archivebundle.RootSource, Path: obs.RelativePath, Checksum: hash}}
		var p archivebundle.Package
		switch v {
		case 1:
			p, err = pub.PublishInitial(req)
		case 2:
			p, err = pub.PublishInitialV2(req)
		case 3:
			p, err = pub.PublishInitialCompact(req)
		case 4:
			p, err = pub.PublishInitialEvent(archivebundle.EventInitialRequest{InitialRequest: req, OccasionID: "occasion-1", RunID: "run-4", InputRevision: 1, MetadataPath: "occasion/recording.json", Inspection: archivebundle.EventOutputInspection{ID: "probe-4", Size: obs.SizeBytes, Duration: 1000, Container: "mov", Codec: "h264", Width: 1280, Height: 720, BitRate: 1000}})
		}
		checkRecovery(t, err)
		organized = append(organized, outputFor(p, execution.OutputOrganizedMedia))
		if v < 4 {
			sidecar := func(name, content string) archivebundle.FileSource {
				checkRecovery(t, src.WriteFile(name, []byte(content), 0600))
				return archivebundle.FileSource{Root: archivebundle.RootSource, Path: name, Checksum: fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}
			}
			p, err = pub.ReviseStored(archivebundle.RevisionRequest{PackageID: p.PackageID, ExpectedMetadataPath: strings.Replace(p.MetadataPath, "/revisions/000001/", "/revisions/000002/", 1), BaseRevision: 1, CreatedAt: now.Add(time.Hour), Transcript: sidecar("transcript.json", `{"segments":[]}`), TranscriptText: sidecar("transcript.txt", "test"), Subtitle: sidecar("subtitle.srt", "test")})
			checkRecovery(t, err)
			revised = append(revised, outputFor(p, execution.OutputArchiveRevision))
		}
		publications = append(publications, p)
	}
	store, err := sqlitecommand.Open(sourceDB)
	checkRecovery(t, err)
	recordJob := func(id, step string, outs []execution.StepOutput) []byte {
		state := job.State{ID: id, Revision: 1, Steps: []job.Step{{Workflow: workflow.Step{ID: step, State: workflow.Completed}, OutputRecord: &execution.StepOutputRecord{WorkerID: "worker", RecordedAt: now, Outputs: outs}}}}
		stateRaw, err := json.Marshal(state)
		checkRecovery(t, err)
		bus := command.NewAuthorizedCreatingExecutor(store, nil, func(command.Envelope, command.Snapshot) (command.Change, error) {
			return command.Change{Revision: 1, State: stateRaw, Events: []command.Event{{EventID: id + "-event", EventType: "StepCompleted", Payload: map[string]any{"token": uint64(9007199254740993)}}}}, nil
		})
		result, err := bus.Execute(command.Envelope{CommandID: id + "-report", CommandType: "worker.report", Actor: command.Actor{Type: command.WorkerActor, ID: "worker"}, RequestedVia: "worker-api", TargetID: id, IdempotencyKey: id + "-report", Reason: "record verified outputs"})
		checkRecovery(t, err)
		raw, err := json.Marshal(result.Events[0])
		checkRecovery(t, err)
		return raw
	}
	wantEvent := recordJob("job-1", "organize", organized)
	wantRevisionEvent := recordJob("job-2", "revise-archive-package", revised)
	unrelated := organized[0]
	unrelated.StorageID = "other"
	recordJob("unrelated-job", "organize", []execution.StepOutput{unrelated})
	checkRecovery(t, store.Close())

	cfg, err := os.ReadFile("../../config.example.yaml")
	checkRecovery(t, err)
	run := func(action, dbPath string) (archivepackage.RecoveryReport, error) {
		config := strings.ReplaceAll(string(cfg), "data/control.db", filepath.ToSlash(dbPath))
		config = strings.ReplaceAll(config, "E:/Archive/archive", filepath.ToSlash(dest))
		configPath := filepath.Join(tmp, "boot.yaml")
		checkRecovery(t, os.WriteFile(configPath, []byte(config), 0600))
		var out bytes.Buffer
		start := time.Now()
		err := runRecovery(ctx, []string{action, "-config", configPath, "-storage", "archive-primary"}, &out, io.Discard)
		var report archivepackage.RecoveryReport
		if err == nil {
			checkRecovery(t, json.Unmarshal(out.Bytes(), &report))
		}
		t.Logf("%s %s elapsed=%s packages=%d files=%d command_events=%d revision_events=%d err=%v", action, filepath.Base(dbPath), time.Since(start), report.Packages, report.VerifiedFiles, report.CommandEvents, report.RevisionEvents, err)
		return report, err
	}
	query := func(dbPath, query string, args ...any) string {
		db, err := sql.Open("sqlite", dbPath)
		checkRecovery(t, err)
		defer db.Close()
		var s string
		checkRecovery(t, db.QueryRow(query, args...).Scan(&s))
		return s
	}
	legacy := filepath.Join(tmp, "legacy.db")
	r, err := run("restore", legacy)
	checkRecovery(t, err)
	if r.Packages != 4 || r.RevisionEvents != 4 || r.CommandEvents != 0 || len(r.Gaps) != 4 || query(legacy, "SELECT count(*) FROM domain_events") != "0" {
		t.Fatalf("layout-only recovery %+v", r)
	}
	if query(legacy, `SELECT group_concat(package_id || '/' || json_extract(payload,'$.revision'),',') FROM (SELECT * FROM recovered_archive_revision_events ORDER BY package_id,ordinal)`) != "VP-20261125-0001/1,VP-20261125-0001/2,VP-20261125-0002/1,VP-20261125-0002/2" {
		t.Fatal("recorded legacy revision markers differ")
	}
	if query(legacy, `SELECT json_extract(payload,'$.occasion_id') FROM recovered_archive_packages WHERE package_id=?`, publications[3].PackageID) != "occasion-1" {
		t.Fatal("lost occasion relationship")
	}
	if query(legacy, `SELECT count(*) FROM recovered_archive_sources WHERE asset_id='asset-1'`) != "4" {
		t.Fatal("missing package/source relationships")
	}
	for _, p := range publications {
		if query(legacy, `SELECT checksum FROM recovered_archive_files WHERE package_id=? AND path=?`, p.PackageID, p.VideoPath) != hash {
			t.Fatal("restored video checksum differs", p)
		}
	}
	saved, err := run("save", sourceDB)
	checkRecovery(t, err)
	if saved.CommandEvents != 2 || saved.OriginalAssets != 1 || saved.SourceReferences != 4 || saved.VerifiedFiles != r.VerifiedFiles || len(saved.Gaps) != 0 {
		t.Fatal(saved)
	}
	// Confirmation changes the compact document and the v4 channel. Their
	// original Worker receipts must still bind to the preserved content.
	mirror, err := archive.OpenStorageRoot(t.TempDir())
	checkRecovery(t, err)
	defer mirror.Close()
	pair := archivebundle.ReplicaPair{Primary: root, Replica: mirror, PrimaryID: "archive-primary", ReplicaID: "mirror", PrimaryDevice: "fixture-disk-1", ReplicaDevice: "fixture-disk-2", ReplicaRole: vocabulary.StorageArchiveMirror}
	for _, p := range publications[2:] {
		assessment := qc.QCAssessment{ID: "qc-" + p.PackageID, TargetArtifactID: "video", TargetChecksum: hash, ProfileReference: "profile-v1", Outcome: qc.Passed, CreatedBy: "worker", CreatedAt: now}
		for _, kind := range []qc.CheckKind{qc.CheckDecodable, qc.CheckChecksum, qc.CheckDuration, qc.CheckContainer, qc.CheckVideoCodec, qc.CheckAudioCodec, qc.CheckDimensions, qc.CheckFileSize} {
			observation := "measured"
			switch kind {
			case qc.CheckDecodable:
				observation = string(qc.DecodeCompleted)
			case qc.CheckChecksum:
				observation = hash
			}
			assessment.Checks = append(assessment.Checks, qc.Check{Kind: kind, Actual: observation, Passed: true})
		}
		raw, err := json.Marshal(assessment)
		checkRecovery(t, err)
		spec, _, err := pair.Review(p.PackageID, path.Dir(p.MetadataPath), "job-1", assessment.ID, fmt.Sprintf("%x", sha256.Sum256(raw)), raw)
		checkRecovery(t, err)
		decision := approval.Record{ID: "approve-" + p.PackageID, Sequence: 1, ActorType: vocabulary.ActorHuman, ActorID: "operator", TargetID: p.PackageID, TargetDigest: spec.Manifest, TargetRevision: spec.Revision, Decision: vocabulary.ApprovalApproved, Reason: "verified fixture", Basis: []string{spec.Key()}, OccurredAt: now}
		_, err = pair.CommitReplica(ctx, spec, decision, raw)
		checkRecovery(t, err)
	}
	_, err = run("save", sourceDB)
	checkRecovery(t, err)
	checkpoint, err := root.ReadFile(".archive-recovery.json")
	checkRecovery(t, err)
	_, err = run("save", sourceDB)
	checkRecovery(t, err)
	replayed, err := root.ReadFile(".archive-recovery.json")
	checkRecovery(t, err)
	if !bytes.Equal(replayed, checkpoint) {
		t.Fatal("repeated save changed checkpoint")
	}
	// Recovery can now run with the entire original database offline.
	checkRecovery(t, os.Rename(sourceDB, sourceDB+".offline"))
	target := filepath.Join(tmp, "restored.db")
	checkRecovery(t, root.WriteFile(publications[2].VideoPath, []byte("wrong"), 0600))
	_, err = run("restore", target)
	if err == nil {
		t.Fatal("damaged video restored")
	}
	checkRecovery(t, root.WriteFile(publications[2].VideoPath, video, 0600))
	checkRecovery(t, root.WriteFile(".archive-recovery.json", checkpoint[:len(checkpoint)-1], 0600))
	_, err = run("restore", target)
	if err == nil {
		t.Fatal("damaged checkpoint treated as absent")
	}
	checkRecovery(t, root.WriteFile(".archive-recovery.json", checkpoint, 0600))
	store, err = sqlitecommand.Open(target)
	checkRecovery(t, err)
	checkRecovery(t, store.Close())
	execSQL := func(q string) {
		db, err := sql.Open("sqlite", target)
		checkRecovery(t, err)
		defer db.Close()
		_, err = db.Exec(q)
		checkRecovery(t, err)
	}
	execSQL(`CREATE TRIGGER reject_history BEFORE INSERT ON domain_events BEGIN SELECT RAISE(ABORT,'injected storage failure'); END`)
	_, err = run("restore", target)
	if err == nil || !strings.Contains(err.Error(), "injected storage failure") {
		t.Fatalf("unobserved write failure: %v", err)
	}
	if query(target, "SELECT count(*) FROM original_assets") != "0" || query(target, "SELECT count(*) FROM sqlite_master WHERE name='recovered_archive_packages'") != "0" {
		t.Fatal("partial transaction visible after reopen")
	}
	execSQL("DROP TRIGGER reject_history")
	for i := 0; i < 2; i++ {
		restored, err := run("restore", target)
		checkRecovery(t, err)
		if restored.CommandEvents != 2 || query(target, "SELECT count(*) FROM domain_events") != "2" || query(target, "SELECT count(*) FROM recovered_archive_producers") != "7" || query(target, "SELECT count(*) FROM command_records") != "0" || query(target, "SELECT group_concat(payload,'|') FROM (SELECT payload FROM domain_events ORDER BY sequence)") != string(wantEvent)+"|"+string(wantRevisionEvent) {
			t.Fatalf("reopen or replay changed records: %+v", restored)
		}
		if query(target, `SELECT count(*) FROM recovered_archive_packages WHERE json_extract(payload,'$.state')='COMMITTED'`) != "2" {
			t.Fatal("lost committed state")
		}
	}
	catalog, err = sqlitecatalog.Open(target)
	checkRecovery(t, err)
	actual, ok, err := catalog.FindOriginal(ctx, original.ID)
	checkRecovery(t, err)
	if !ok || actual != original {
		t.Fatal("Control catalog lost registration", actual)
	}
	actualObs, err := catalog.Observation(ctx, obs.ID)
	checkRecovery(t, err)
	if actualObs != obs {
		t.Fatal("Control catalog lost observation", actualObs)
	}
	checkRecovery(t, catalog.Close())
	_, err = run("save", target)
	checkRecovery(t, err)
	extracted, err := root.ReadFile(".archive-recovery.json")
	checkRecovery(t, err)
	if !bytes.Equal(extracted, checkpoint) {
		t.Fatal("saving the reopened restored DB lost publication evidence")
	}
	execSQL(`UPDATE domain_events SET payload='{"other":"existing evidence"}' WHERE event_id='job-1-event'`)
	_, err = run("restore", target)
	if !errors.Is(err, archivepackage.ErrPackageConflict) || query(target, "SELECT payload FROM domain_events WHERE event_id='job-1-event'") != `{"other":"existing evidence"}` {
		t.Fatalf("existing identity overwritten: %v", err)
	}
	lateID := "VP-20261125-LATE"
	_, err = pub.PublishInitialCompact(archivebundle.InitialRequest{LayoutVersion: archivebundle.CompactLayoutVersion, PackageID: lateID, WorkspaceDriveID: "drive", DecisionID: "late-decision", MediaFolder: "late", Disposition: vocabulary.OrganizationAsIs, ProfileReference: "profile-v1", CreatedAt: now.Add(2 * time.Hour),
		Sources: []archivebundle.SourceReference{{OriginalAssetID: "late-source", OriginalName: obs.OriginalName, RelativePath: obs.RelativePath, Checksum: hash}},
		Video:   archivebundle.FileSource{Root: archivebundle.RootSource, Path: obs.RelativePath, Checksum: hash}})
	checkRecovery(t, err)
	expanded, err := run("restore", filepath.Join(tmp, "later.db"))
	checkRecovery(t, err)
	if expanded.Packages != 5 || expanded.CommandEvents != 2 || len(expanded.Gaps) != 1 || !strings.Contains(expanded.Gaps[0], lateID) {
		t.Fatalf("package added after checkpoint: %+v", expanded)
	}
	partial, err := run("save", sourceDB+".offline")
	checkRecovery(t, err)
	if partial.Packages != 5 || partial.OriginalAssets != 1 || partial.CommandEvents != 2 || len(partial.Gaps) != 2 {
		t.Fatalf("mixed Control coverage: %+v", partial)
	}
	mixed := filepath.Join(tmp, "mixed.db")
	partial, err = run("restore", mixed)
	checkRecovery(t, err)
	if len(partial.Gaps) != 2 || query(mixed, "SELECT count(*) FROM original_assets WHERE asset_id='late-source'") != "0" {
		t.Fatal("missing registration invented", partial)
	}
}

func checkRecovery(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
