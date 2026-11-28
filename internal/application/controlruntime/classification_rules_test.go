package controlruntime_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"videoarchive/internal/adapter/bootconfig"
	"videoarchive/internal/adapter/controlruntime"
	"videoarchive/internal/adapter/storageinventory"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
)

// Requirement: ORG-033
func TestArchiveRunResumesWithItsOriginalClassificationRules(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source, dest := filepath.Join(dir, "source"), filepath.Join(dir, "archive")
	const folder = "391216-event/현장클립"
	if err := os.MkdirAll(filepath.Join(source, folder), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, folder, "master.mov"), []byte("source for rules replay"), 0600); err != nil {
		t.Fatal(err)
	}
	probe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	settings := registeredMediaConfiguration(t, dir, source, dest, probe)
	configPath := filepath.Join(dir, "control.yaml")
	base, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append(base, []byte("\nclassification_rules_file: operator.yaml\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := archive.OpenReadOnlyStorageRoot(source)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := storageinventory.ScanSource(ctx, root)
	root.Close()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	open := func(document string, inspectedAt time.Time) *controlruntime.Runtime {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "operator.yaml"), []byte(document), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := bootconfig.Load(configPath)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := controlruntime.OpenWithDependencies(ctx, cfg, "test", controlruntime.Dependencies{
			Secrets: runtimeSecret("test"), Now: func() time.Time { return now },
			ArchiveIntakeAnalyzers: driveAnalyzerFactoryFixture{now: inspectedAt},
		})
		if err != nil {
			t.Fatal(err)
		}
		heartbeat := `{"worker_id":"worker-main","snapshot_id":1,"observed_at":"2026-11-28T01:00:00Z","accepting_work":true,"accessible_storage_ids":["source-main","archive-main"]}`
		if r := workerHeartbeatRequest(rt.Handler(), heartbeat, "test"); r.Code != http.StatusOK {
			rt.Close()
			t.Fatalf("heartbeat %d %s", r.Code, r.Body)
		}
		return rt
	}
	start := func(rt *controlruntime.Runtime, id string) int {
		t.Helper()
		cookie, token := runtimeSession(t, rt.Handler())
		body := fmt.Sprintf(`{"archive_run_id":%q,"idempotency_key":%q,"session_id":"SESSION-RULES","source_volume_id":"source-volume","expected_candidate_revision":1,"archive_storage_id":"archive-main","input_revision":%d,"folder_ids":[%q]}`, id, id, inventory.DiscoveryRevision, folder)
		response := runtimeRequest(rt.Handler(), http.MethodPost, "/api/v1/archive-intake/runs", body, cookie, token, "http://127.0.0.1:8080")
		return response.Code
	}
	original := organization.DefaultClassificationYAML()
	first := open(original, time.Time{}) // Missing inspection timestamp makes ingestion fail after the run is recorded.
	status := start(first, "RUN-ORIGINAL")
	first.Close()
	if status < 400 {
		t.Fatalf("incomplete inspection unexpectedly succeeded: %d", status)
	}
	example, err := os.ReadFile("../../../policies/classification.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	second := open(string(example), now)
	defer second.Close()
	db, err := sql.Open("sqlite", settings.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		id, rules   string
		disposition vocabulary.OrganizationDisposition
	}{
		{"RUN-ORIGINAL", original, vocabulary.OrganizationHold},
		{"RUN-NEW", string(example), vocabulary.OrganizationRenderRecordings},
	} {
		if status := start(second, tc.id); status != http.StatusCreated {
			t.Fatalf("start %s after restart: %d", tc.id, status)
		}
		var runJSON, receiptJSON []byte
		if err := db.QueryRow("SELECT s.state, r.payload FROM aggregate_states s JOIN archive_organization_runs r ON r.archive_run_id=s.target_id WHERE s.target_id=?", tc.id).Scan(&runJSON, &receiptJSON); err != nil {
			t.Fatal(err)
		}
		var run archiverun.State
		var receipt organization.ArchiveOrganizationReceipt
		if err := json.Unmarshal(runJSON, &run); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(receiptJSON, &receipt); err != nil {
			t.Fatal(err)
		}
		if run.ClassificationRulesYAML != tc.rules || run.ClassificationRulesSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(tc.rules))) || len(receipt.Folders) != 1 {
			t.Fatalf("%s did not use its pinned rules: hash=%s folders=%+v", tc.id, run.ClassificationRulesSHA256, receipt.Folders)
		}
		decision := receipt.Folders[0].Decision
		if decision.Disposition != tc.disposition || decision.ClassificationRulesSHA256 != run.ClassificationRulesSHA256 || len(decision.Inputs) != 1 {
			t.Fatalf("%s receipt does not explain its recorded policy: %+v", tc.id, decision)
		}
		selection := decision.Inputs[0].RenderSelection
		if tc.disposition == vocabulary.OrganizationRenderRecordings && (selection == nil || selection.Role != organization.RoleSource || selection.ProfileReference != "archive-1080p-20mbps@v1") {
			t.Fatalf("%s example should select VJ at 20 Mbps: %+v", tc.id, selection)
		}
	}
}
