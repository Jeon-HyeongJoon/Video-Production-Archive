package controlruntime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/adapter/sqliteevidence"
	"videoarchive/internal/application/capability"
	"videoarchive/internal/core/job"
)

// Requirement: OBS-015
func TestArchivistReadsControlMutationAndCompletionDeliveryReceipts(t *testing.T) {
	rt, _, assignment, _ := startFailedIncidentTurn(t)
	cookie, token := runtimeSession(t, rt.Handler())
	const origin = "http://127.0.0.1:8080"
	routes := []struct{ path, operation string }{
		{"/archive-commit/missing/approval", "archive.preservation.approve"},
		{"/jobs", "archive.job.create"},
		{"/jobs/missing/cancel", "archive.job.cancel"},
		{"/archivist-hosts/missing/start", "archive.archivist.host.start"},
		{"/archivist-sessions", "archive.archivist.session.create"},
		{"/archivist-sessions/missing/remove", "archive.archivist.session.remove"},
		{"/archivist-sessions/missing/turns", "archive.archivist.turn.create"},
		{"/action-cards/missing/execute", "archive.action_card.execute"},
		{"/action-cards/missing/reject", "archive.action_card.reject"},
		{"/archive-intake/missing/override", "archive.intake.decision.override"},
		{"/archive-intake-sessions", "archive.intake.select"},
		{"/archive-intake/runs", "archive.run.start"},
		{"/archive-runs/missing/transcription", "archive.transcription.start"},
	}
	lookup := func(id string) capability.Evidence {
		t.Helper()
		if id == "" {
			t.Fatal("missing capability receipt")
		}
		r := incidentCall(t, rt, 1, "read-"+id, "archive.system.status.get.v1", fmt.Sprintf(`{"view":"capability_run","run_id":%q}`, id))
		var reply struct{ Data []capability.Evidence }
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &reply) != nil || len(reply.Data) != 3 ||
			reply.Data[0].Phase != capability.EvidenceRequested || reply.Data[1].Phase != capability.EvidenceStarted || reply.Data[2].RunID != id {
			t.Fatalf("lookup %s: %s", id, r.Body)
		}
		return reply.Data[2]
	}
	seen := map[string]bool{}
	for _, route := range routes {
		w := runtimeRequest(rt.Handler(), http.MethodPost, "/api/v1"+route.path, "{", cookie, token, origin)
		id := w.Header().Get("X-Capability-Run-ID")
		e := lookup(id)
		if w.Code != 400 || e.ErrorClass != "INVALID_JSON" || e.Outcome != "FAILED" || e.CapabilityName != route.operation || e.RequestedVia != "control_http" || seen[id] {
			t.Fatalf("%s: %+v, %s", route.path, e, w.Body)
		}
		seen[id] = true
	}
	// A valid business refusal and a successful replay share their real target.
	payload := `{"job_id":"JOB-AUDIT","command_id":"CMD-AUDIT","idempotency_key":"create-audit","reason":"fixture","template_name":"occasion-recording","target_title":"fixture"}`
	for range 2 {
		w := runtimeRequest(rt.Handler(), http.MethodPost, "/api/v1/jobs", payload, cookie, token, origin)
		e := lookup(w.Header().Get("X-Capability-Run-ID"))
		if w.Code != 201 || e.Phase != capability.EvidenceCompleted || e.TargetID != "JOB-AUDIT" || !slices.Contains(e.ResultIDs, "JOB-AUDIT") || e.CommandID != "CMD-AUDIT" || seen[e.RunID] {
			t.Fatal(w.Code, w.Body, e)
		}
		seen[e.RunID] = true
	}
	w := runtimeRequest(rt.Handler(), http.MethodPost, "/api/v1/jobs/JOB-AUDIT/cancel", `{"command_id":"CMD-STALE","idempotency_key":"stale","reason":"fixture","expected_revision":20}`, cookie, token, origin)
	e := lookup(w.Header().Get("X-Capability-Run-ID"))
	if w.Code != 409 || e.ErrorClass != "COMMAND_CONFLICT" || e.TargetID != "JOB-AUDIT" || e.CommandID != "CMD-STALE" {
		t.Fatal(w.Code, w.Body, e)
	}
	// The failed media assignment is independently delivered by Control's
	// durable completion queue. An idle scan must never produce this receipt.
	deadline := time.Now().Add(4 * time.Second)
	for i := 0; ; i++ {
		r := incidentCall(t, rt, 1, fmt.Sprintf("delivery-%d", i), "archive.system.status.get.v1", fmt.Sprintf(`{"view":"capability_target","target_id":%q}`, assignment.JobID))
		var status struct{ Data []capability.Evidence }
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &status) != nil {
			t.Fatal(r.Body)
		}
		observed := slices.ContainsFunc(status.Data, func(e capability.Evidence) bool {
			return e.CapabilityName == "archive.worker.completion.deliver" && e.JobID == assignment.JobID && e.RequestedVia == "coordinator" && e.Outcome == "SUCCEEDED" && slices.Contains(e.ResultIDs, e.TargetID)
		})
		if observed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("completion delivery missing", assignment.JobID)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Logf("mutation_routes=%d failed_validation=%d accepted_replays=2 stale_revision=1 completion_delivery=1", len(routes), len(routes))
}

func assertArchiveRunCapabilityReceipts(t *testing.T, dbPath, runID string) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlitecommand.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger, err := sqliteevidence.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	states, err := db.ListSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	var operations []string
	var sttJobs []string
	count := 0
	for _, snapshot := range states {
		state, err := job.Decode(snapshot)
		if err != nil {
			continue
		}
		rows, err := ledger.ByTarget(ctx, state.ID)
		if err != nil {
			t.Fatal(err)
		}
		if state.TemplateName == "archive-transcription" {
			sttJobs = append(sttJobs, state.ID)
		}
		for _, step := range state.Steps {
			if step.ExecutionSpec == nil || step.ExecutionSpec.Parameters.ArchiveRunID != runID || step.OutputRecord == nil {
				continue
			}
			record := step.OutputRecord
			op := string(step.ExecutionSpec.Operation)
			if !slices.ContainsFunc(rows, func(e capability.Evidence) bool {
				return e.JobID == state.ID && e.StepID == step.Workflow.ID && e.CapabilityName == op && e.FencingToken == record.FencingToken && e.WorkerID == record.WorkerID && e.Outcome == "SUCCEEDED" && len(e.VerificationReferences) > 0
			}) {
				t.Fatalf("missing verified Worker receipt for %s/%s %s", state.ID, step.Workflow.ID, op)
			}
			if !slices.Contains(operations, op) {
				operations = append(operations, op)
			}
			count++
		}
	}
	rows, err := ledger.ByTarget(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(sttJobs)
	if len(sttJobs) == 0 || !slices.ContainsFunc(rows, func(e capability.Evidence) bool {
		if e.CapabilityName != "archive.transcription.auto_start" || e.Outcome != "SUCCEEDED" || e.RequestedVia != "coordinator" {
			return false
		}
		ids := slices.DeleteFunc(slices.Clone(e.ResultIDs), func(id string) bool { return id == runID })
		slices.Sort(ids)
		return slices.Equal(ids, sttJobs)
	}) {
		t.Fatalf("automatic transcription receipt for %v missing: %+v", sttJobs, rows)
	}
	if count == 0 {
		t.Fatal("no completed typed Worker steps")
	}
	slices.Sort(operations)
	t.Logf("managed_verified_steps=%d operations=%v auto_start_result_jobs=%d", count, operations, len(sttJobs))
}
