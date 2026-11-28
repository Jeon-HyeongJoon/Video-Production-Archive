package sqlitearchivist

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
	"videoarchive/internal/adapter/sqliteevidence"

	"videoarchive/internal/application/archivistcontrol"
	"videoarchive/internal/core/archivistruntime"
	"videoarchive/internal/core/vocabulary"
)

// Requirement: LRH-012
func TestArchiveRunRecallQueuesOneSystemTurnPerTriggerWhileHostIsOffline(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 31, 15, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "archivist.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hosts := archivistruntime.NewHostRegistry([]archivistruntime.HostDefinition{{
		ID: "HOST-1", Enabled: true, CredentialRef: "secret://host",
		AllowedBackends: map[vocabulary.RuntimeBackend]bool{vocabulary.RuntimeEmbeddedCore: true},
		AllowedCLIIDs:   map[string]bool{"codex": true}, AllowedWorkspaceRootIDs: map[string]bool{"video-project": true},
	}}, recallVerifier{}, time.Minute)
	service, err := archivistcontrol.New(store, hosts, func() time.Time { return now }, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := sqliteevidence.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	service.SetEvidenceSink(evidence)

	if _, err := service.CreateSession(ctx, archivistruntime.SessionSpec{
		ID: "SESSION-1", ArchivistHostID: "HOST-1", Backend: vocabulary.RuntimeEmbeddedCore,
		CLIID: "codex", WorkspaceRootID: "video-project",
	}, ""); err != nil {
		t.Fatal(err)
	}
	selection, err := archivistruntime.NewDriveSelection(archivistruntime.DriveSelection{
		WorkerID: "WORKER-1", WorkspaceDriveID: "VOLUME-1",
		IntakeSessionID: "INTAKE-1", SourceVolumeID: "VOLUME-1", SourceStorageID: "SOURCE-1",
		ArchiveStorageID: "ARCHIVE-1", CandidateRevision: 4, FolderDiscoveryRevision: 7,
		FolderIDs: []string{"recordings"}, SelectedBy: "operator-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := archivistruntime.NewTurnWithDriveSelection("TURN-START-1", "SESSION-1", "REQUEST-START-1", &selection)
	if err != nil {
		t.Fatal(err)
	}
	turn.State = vocabulary.ArchivistTurnCompleted
	if err := store.CreateTurn(ctx, archivistcontrol.TurnRecord{Turn: turn, Prompt: "start archive run", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := service.BindArchiveRun(ctx, "SESSION-1", turn.ID, "ARCHIVE-RUN-1", 1); err != nil {
		t.Fatal(err)
	}
	for _, projection := range []struct {
		state string
		holds int
	}{
		{state: "STAGE_ONE_RUNNING", holds: 2},
		{state: "TRANSCRIPTION_READY", holds: 2},
		{state: "STAGE_TWO_RUNNING", holds: 2},
		{state: "COMPLETED", holds: 2},
	} {
		for attempt := 0; attempt < 2; attempt++ {
			if err := service.RecallArchiveRunProjection(ctx, "ARCHIVE-RUN-1", 1, projection.state, projection.holds); err != nil {
				t.Fatalf("projection recall failed: state=%s attempt=%d err=%v", projection.state, attempt, err)
			}
		}
		if projection.state == "STAGE_TWO_RUNNING" {
			pending, err := store.ListTurns(ctx, "SESSION-1")
			if err != nil {
				t.Fatal(err)
			}
			for _, record := range pending {
				if record.Turn.WorkContext != nil && record.Turn.WorkContext.Trigger == archivistruntime.WorkArchiveRunComplete {
					t.Fatalf("full completion was recalled while transcription was publishing: %+v", record.Turn.WorkContext)
				}
			}
		}
	}
	turns, err := store.ListTurns(ctx, "SESSION-1")
	if err != nil || len(turns) != 4 {
		t.Fatalf("expected one Turn per distinct trigger: turns=%+v err=%v", turns, err)
	}
	systemTurns := 0
	triggers := map[archivistruntime.ArchiveRunWorkTrigger]bool{}
	for _, stored := range turns {
		if stored.Turn.WorkContext == nil || stored.Turn.WorkContext.WorkID != "ARCHIVE-RUN-1" ||
			stored.Turn.WorkContext.OriginTurnID != turn.ID {
			t.Fatalf("Turn was not joined by structured ArchiveRun work context: %+v", stored.Turn)
		}
		if stored.Turn.WorkReference == nil || stored.Turn.WorkReference.Kind != archivistruntime.WorkArchiveRun ||
			stored.Turn.WorkReference.WorkID != "ARCHIVE-RUN-1" || stored.Turn.WorkReference.Revision != 1 {
			t.Fatalf("Turn did not retain the persistent ArchiveRun handoff reference: %+v", stored.Turn)
		}
		triggers[stored.Turn.WorkContext.Trigger] = true
		if stored.Turn.SubmittedBy == vocabulary.ActorSystem {
			systemTurns++
		}
	}
	receipts, err := evidence.ByTarget(ctx, "ARCHIVE-RUN-1")
	if err != nil || len(receipts) != systemTurns {
		t.Fatal(receipts, err)
	}
	for _, e := range receipts {
		if e.CapabilityName != "archive.archivist.recall" || e.SessionID != "SESSION-1" || e.TurnID == "" || !slices.Contains(e.ResultIDs, e.TurnID) || e.Outcome != "SUCCEEDED" {
			t.Fatal(e)
		}
	}
	if systemTurns != 3 {
		t.Fatalf("projection triggers were not deduplicated: turns=%+v", turns)
	}
	for _, trigger := range []archivistruntime.ArchiveRunWorkTrigger{
		archivistruntime.WorkArchiveRunStarted, archivistruntime.WorkNewHold,
		archivistruntime.WorkStageOneComplete, archivistruntime.WorkArchiveRunComplete,
	} {
		if !triggers[trigger] {
			t.Fatalf("structured recall trigger %s is missing: %+v", trigger, turns)
		}
	}
	if _, err := service.Claim(ctx, "HOST-1"); !errors.Is(err, archivistruntime.ErrArchivistHostOffline) {
		t.Fatalf("offline Host unexpectedly claimed a recall: %v", err)
	}
	if err := service.Heartbeat("HOST-1", "host-secret"); err != nil {
		t.Fatal(err)
	}
	claimed, err := service.Claim(ctx, "HOST-1")
	if err != nil || claimed.Turn.SubmittedBy != vocabulary.ActorSystem || claimed.Turn.DriveSelection == nil ||
		claimed.Turn.DriveSelection.ArchiveRunID != "ARCHIVE-RUN-1" {
		t.Fatalf("reconnected Host did not receive the same queued recall: %+v err=%v", claimed, err)
	}
}

func TestAdvisoryTurnPersistsPolicyAndDeduplicatesDriveFingerprintAcrossSessions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 15, 15, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "archivist.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hosts := archivistruntime.NewHostRegistry([]archivistruntime.HostDefinition{{
		ID: "HOST-1", Enabled: true, CredentialRef: "secret://host",
		AllowedBackends: map[vocabulary.RuntimeBackend]bool{vocabulary.RuntimeEmbeddedCore: true},
		AllowedCLIIDs:   map[string]bool{"codex": true}, AllowedWorkspaceRootIDs: map[string]bool{"video-project": true},
	}}, recallVerifier{}, time.Minute)
	service, err := archivistcontrol.New(store, hosts, func() time.Time { return now }, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := sqliteevidence.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	service.SetEvidenceSink(evidence)

	for _, sessionID := range []string{"SESSION-1", "SESSION-2"} {
		if _, err := service.CreateSession(ctx, archivistruntime.SessionSpec{
			ID: sessionID, ArchivistHostID: "HOST-1", Backend: vocabulary.RuntimeEmbeddedCore,
			CLIID: "codex", WorkspaceRootID: "video-project",
		}, ""); err != nil {
			t.Fatal(err)
		}
	}
	event := archivistcontrol.AdvisoryEvent{
		SessionID: "SESSION-1", Kind: archivistcontrol.AdvisoryNewDrive,
		TriggerID: "VOLUME-NEW:4:7", Prompt: "inspect the new drive and prepare a proposal",
	}
	first, replayed, err := service.HandleAdvisoryEvent(ctx, event)
	if err != nil || replayed {
		t.Fatalf("first advisory was not created: record=%+v replayed=%v err=%v", first, replayed, err)
	}
	event.SessionID = "SESSION-2"
	second, replayed, err := service.HandleAdvisoryEvent(ctx, event)
	if err != nil || !replayed || second.Turn.ID != first.Turn.ID || second.Turn.SessionID != "SESSION-1" {
		t.Fatalf("drive advisory was not globally deduplicated: first=%+v second=%+v replayed=%v err=%v", first, second, replayed, err)
	}
	receipts, err := evidence.ByTarget(ctx, "SESSION-1")
	if err != nil || len(receipts) != 1 || receipts[0].CapabilityName != "archive.archivist.advisory" || receipts[0].TurnID != first.Turn.ID || !slices.Contains(receipts[0].InputIDs, event.TriggerID) || !slices.Contains(receipts[0].ResultIDs, first.Turn.ID) {
		t.Fatal(receipts, err)
	}
	stored, err := store.Turn(ctx, first.Turn.ID)
	if err != nil || stored.Turn.ToolPolicy.Effective() != archivistruntime.ToolPolicyAdvisory ||
		stored.Turn.SubmittedBy != vocabulary.ActorSystem || stored.Turn.DriveSelection != nil {
		t.Fatalf("advisory policy was not durable: %+v err=%v", stored, err)
	}
}

func TestWorkDiagnosticAdvisoryPersistsRemediationPolicy(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 17, 8, 0, 0, 0, time.UTC)
	store, err := Open(filepath.Join(t.TempDir(), "archivist.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hosts := archivistruntime.NewHostRegistry([]archivistruntime.HostDefinition{{
		ID: "HOST-1", Enabled: true, CredentialRef: "secret://host",
		AllowedBackends: map[vocabulary.RuntimeBackend]bool{vocabulary.RuntimeEmbeddedCore: true},
		AllowedCLIIDs:   map[string]bool{"codex": true}, AllowedWorkspaceRootIDs: map[string]bool{"video-project": true},
	}}, recallVerifier{}, time.Minute)
	service, err := archivistcontrol.New(store, hosts, func() time.Time { return now }, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateSession(ctx, archivistruntime.SessionSpec{
		ID: "SESSION-RECOVERY", ArchivistHostID: "HOST-1", Backend: vocabulary.RuntimeEmbeddedCore,
		CLIID: "codex", WorkspaceRootID: "video-project",
	}, ""); err != nil {
		t.Fatal(err)
	}
	reference := archivistruntime.WorkReference{Kind: archivistruntime.WorkJob, WorkID: "JOB-RECOVERY", Revision: 4}
	check := &archivistcontrol.DiagnosticCheck{Subjects: []string{"JOB-RECOVERY/render/1"}, FailedStep: "render", Causes: []string{"JOB-RECOVERY/render/NO_INPUT"}}
	record, replayed, err := service.HandleAdvisoryEvent(ctx, archivistcontrol.AdvisoryEvent{
		SessionID: "SESSION-RECOVERY", Kind: archivistcontrol.AdvisoryWorkDiagnostic,
		TriggerID: "diagnostic-fingerprint", Prompt: "diagnose, recover current evidence, and verify", Work: &reference, Check: check,
	})
	if err != nil || replayed || record.Turn.ToolPolicy != archivistruntime.ToolPolicyRemediation ||
		record.Turn.SubmittedBy != vocabulary.ActorSystem || record.Turn.WorkReference == nil || record.Turn.WorkReference.WorkID != reference.WorkID {
		t.Fatalf("work diagnostic advisory did not persist remediation authority: record=%+v replayed=%v err=%v", record, replayed, err)
	}
	sessions, err := service.Projection(ctx)
	if err != nil || len(sessions) != 1 || len(sessions[0].Turns) != 1 || !reflect.DeepEqual(sessions[0].Turns[0].Check, check) {
		t.Fatalf("stored diagnostic comparison unavailable in projection: %+v, %v", sessions, err)
	}
}

func TestLegacyReadOnlyWorkDiagnosticAdvisoryRemainsDeduplicatedAfterPolicyUpgrade(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 17, 8, 0, 0, 0, time.UTC)
	store, err := Open(filepath.Join(t.TempDir(), "archivist.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hosts := archivistruntime.NewHostRegistry([]archivistruntime.HostDefinition{{
		ID: "HOST-1", Enabled: true, CredentialRef: "secret://host",
		AllowedBackends: map[vocabulary.RuntimeBackend]bool{vocabulary.RuntimeEmbeddedCore: true},
		AllowedCLIIDs:   map[string]bool{"codex": true}, AllowedWorkspaceRootIDs: map[string]bool{"video-project": true},
	}}, recallVerifier{}, time.Minute)
	service, err := archivistcontrol.New(store, hosts, func() time.Time { return now }, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "SESSION-LEGACY-DIAGNOSTIC"
	if _, err := service.CreateSession(ctx, archivistruntime.SessionSpec{
		ID: sessionID, ArchivistHostID: "HOST-1", Backend: vocabulary.RuntimeEmbeddedCore,
		CLIID: "codex", WorkspaceRootID: "video-project",
	}, ""); err != nil {
		t.Fatal(err)
	}
	reference := archivistruntime.WorkReference{Kind: archivistruntime.WorkJob, WorkID: "JOB-LEGACY", Revision: 3}
	const triggerID = "legacy-diagnostic-fingerprint"
	identity := sessionID + "\x00" + string(archivistcontrol.AdvisoryWorkDiagnostic) + "\x00" + triggerID
	digest := sha256.Sum256([]byte(identity))
	turnID := "SYSTEM-ADVISORY-" + hex.EncodeToString(digest[:12])
	legacy, err := archivistruntime.NewAdvisorySystemTurn(turnID, sessionID, "REQUEST-"+turnID, &reference)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateTurn(ctx, archivistcontrol.TurnRecord{Turn: legacy, Prompt: "legacy diagnosis", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	record, replayed, err := service.HandleAdvisoryEvent(ctx, archivistcontrol.AdvisoryEvent{
		SessionID: sessionID, Kind: archivistcontrol.AdvisoryWorkDiagnostic,
		TriggerID: triggerID, Prompt: "diagnose and recover", Work: &reference,
	})
	if err != nil || !replayed || record.Turn.ID != turnID || record.Turn.ToolPolicy.Effective() != archivistruntime.ToolPolicyAdvisory {
		t.Fatalf("legacy diagnostic advisory was not safely deduplicated: record=%+v replayed=%v err=%v", record, replayed, err)
	}
}

type recallVerifier struct{}

func (recallVerifier) Verify(archivistHostID, credentialRef, presentedCredential string) bool {
	return archivistHostID == "HOST-1" && credentialRef == "secret://host" && presentedCredential == "host-secret"
}

// Requirement: LRH-025
func TestHumanFailureDiagnosisPersistsPinnedReadOnlyPolicy(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "diagnosis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hosts := archivistruntime.NewHostRegistry([]archivistruntime.HostDefinition{{
		ID: "HOST-1", Enabled: true, CredentialRef: "secret://host",
		AllowedBackends: map[vocabulary.RuntimeBackend]bool{vocabulary.RuntimeEmbeddedCore: true},
		AllowedCLIIDs:   map[string]bool{"codex": true}, AllowedWorkspaceRootIDs: map[string]bool{"archive": true},
	}}, recallVerifier{}, time.Minute)
	service, err := archivistcontrol.New(store, hosts, time.Now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.CreateSession(ctx, archivistruntime.SessionSpec{ID: "SESSION", ArchivistHostID: "HOST-1", Backend: vocabulary.RuntimeEmbeddedCore, CLIID: "codex", WorkspaceRootID: "archive"}, "")
	if err != nil {
		t.Fatal(err)
	}
	ref := archivistruntime.WorkReference{Kind: archivistruntime.WorkJob, WorkID: "failed-folder", Revision: 12}
	if _, err := service.SubmitDiagnosticTurn(ctx, "SESSION", "DIAG", "REQ", "실패 근거 확인", &ref); err != nil {
		t.Fatal(err)
	}
	record, err := store.Turn(ctx, "DIAG")
	if err != nil || record.Turn.ToolPolicy != archivistruntime.ToolPolicyDiagnostic || record.Turn.WorkReference == nil || *record.Turn.WorkReference != ref || record.Turn.SubmittedBy != vocabulary.ActorHuman {
		t.Fatalf("stored diagnosis: %+v, %v", record, err)
	}
	if _, err := service.SubmitDiagnosticTurn(ctx, "SESSION", "UNBOUND", "REQ2", "진단", nil); !errors.Is(err, archivistcontrol.ErrInvalidRequest) {
		t.Fatalf("unbound diagnosis: %v", err)
	}
}
