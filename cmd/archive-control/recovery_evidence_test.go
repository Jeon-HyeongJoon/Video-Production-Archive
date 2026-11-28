package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/archivepackage"
	"videoarchive/internal/adapter/sqliteevidence"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/vocabulary"
)

func TestRecoveryCLIRetainsFailureBeforeEmptyDatabaseAndVerifiedReportAfterRetry(t *testing.T) {
	ctx := context.Background()
	dir, dest := t.TempDir(), t.TempDir()
	db := filepath.Join(dir, "new-control.db")
	cfg, err := os.ReadFile("../../config.example.yaml")
	checkRecovery(t, err)
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgText := strings.NewReplacer("data/control.db", filepath.ToSlash(db), "E:/Archive/archive", filepath.ToSlash(dest)).Replace(string(cfg))
	checkRecovery(t, os.WriteFile(cfgPath, []byte(cfgText), 0600))
	args := []string{"restore", "-config", cfgPath, "-storage", "archive-primary"}
	if err := runRecovery(ctx, args, io.Discard, io.Discard); err == nil {
		t.Fatal("restore accepted empty archive")
	}
	if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed verification changed restore target", err)
	}
	src, err := archive.OpenStorageRoot(t.TempDir())
	checkRecovery(t, err)
	defer src.Close()
	root, err := archive.OpenStorageRoot(dest)
	checkRecovery(t, err)
	defer root.Close()
	data := []byte("video")
	checkRecovery(t, src.WriteFile("camera.mov", data, 0600))
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	p, err := archivebundle.NewPublisher(src, root)
	checkRecovery(t, err)
	_, err = p.PublishInitial(archivebundle.InitialRequest{LayoutVersion: archive.PackageLayoutVersion(1), PackageID: "VP-20261125-0001", WorkspaceDriveID: "drive", DecisionID: "decision-1", MediaFolder: "event", Disposition: vocabulary.OrganizationAsIs, ProfileReference: "profile-v1", CreatedAt: time.Now(),
		Sources: []archivebundle.SourceReference{{OriginalAssetID: "asset-1", OriginalName: "camera.mov", RelativePath: "camera.mov", Checksum: hash, SizeBytes: int64(len(data))}},
		Video:   archivebundle.FileSource{Root: archivebundle.RootSource, Path: "camera.mov", Checksum: hash}})
	checkRecovery(t, err)
	var out bytes.Buffer
	checkRecovery(t, runRecovery(ctx, args, &out, io.Discard))
	var reply struct {
		archivepackage.RecoveryReport
		RunID           string `json:"capability_run_id"`
		ReportReference string `json:"report_reference"`
	}
	checkRecovery(t, json.Unmarshal(out.Bytes(), &reply))
	actualReport, err := json.Marshal(reply.RecoveryReport)
	checkRecovery(t, err)
	if reply.VerifiedFiles == 0 || reply.ReportReference != fmt.Sprintf("recovery-report:sha256:%x", sha256.Sum256(actualReport)) {
		t.Fatal(reply)
	}
	primary, err := sqliteevidence.Open(db)
	checkRecovery(t, err)
	defer primary.Close()
	reader := sqliteevidence.ControlReader{Primary: primary, ControlDB: db}
	rows, err := reader.ByTarget(ctx, "archive-primary")
	if err != nil || len(rows) != 2 || rows[1].Outcome != "FAILED" || rows[1].ErrorClass == "" || rows[0].Outcome != "SUCCEEDED" || rows[0].RunID != reply.RunID || !slices.Contains(rows[0].VerificationReferences, reply.ReportReference) {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		phases, err := reader.ByRun(ctx, row.RunID)
		if err != nil || len(phases) != 3 {
			t.Fatal(phases, err)
		}
	}
}
