package httpmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/adapter/archivistmcpclient"
	"videoarchive/internal/adapter/codexcli"
	"videoarchive/internal/adapter/mcpproxy"
	"videoarchive/internal/application/archivework"
	"videoarchive/internal/application/archivistcontrol"
	"videoarchive/internal/application/archivistloop"
	"videoarchive/internal/application/systemstatus"
	"videoarchive/internal/application/workdiagnostics"
	"videoarchive/internal/core/archivistruntime"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/vocabulary"
)

func codexBridge(t *testing.T, handler http.Handler) *codexcli.MCPServer {
	t.Helper()
	control := httptest.NewServer(handler)
	t.Cleanup(control.Close)
	proxy, err := mcpproxy.New(mcpproxy.Configuration{ListenAddress: "127.0.0.1:0", ControlURL: control.URL, ArchivistHostID: "HOST-1", Credential: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	local := httptest.NewServer(proxy)
	t.Cleanup(local.Close)
	client, err := archivistmcpclient.New(local.URL, local.Client())
	if err != nil {
		t.Fatal(err)
	}
	return &codexcli.MCPServer{Runtime: archivistloop.RuntimeContext{SessionID: "SESSION-1", TurnID: "TURN-1", FencingToken: 1}, Tools: client}
}

func bridgeRPC(t *testing.T, bridge *codexcli.MCPServer, method string, params any) json.RawMessage {
	t.Helper()
	var input, output bytes.Buffer
	if err := json.NewEncoder(&input).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}); err != nil {
		t.Fatal(err)
	}
	if err := bridge.Serve(context.Background(), &input, &output); err != nil {
		t.Fatal(err)
	}
	var reply struct{ Result json.RawMessage }
	if err := json.Unmarshal(output.Bytes(), &reply); err != nil || len(reply.Result) == 0 {
		t.Fatalf("stdio RPC %s: %s", method, output.Bytes())
	}
	return reply.Result
}

func bridgeCall(t *testing.T, bridge *codexcli.MCPServer, name string, input any, wantStatus int) json.RawMessage {
	t.Helper()
	result := bridgeRPC(t, bridge, "tools/call", map[string]any{"name": name, "arguments": input})
	var message struct {
		IsError bool
		Content []struct{ Text string }
	}
	var reply struct {
		Status int
		Body   json.RawMessage
	}
	if json.Unmarshal(result, &message) != nil || len(message.Content) != 1 || json.Unmarshal([]byte(message.Content[0].Text), &reply) != nil ||
		reply.Status != wantStatus || message.IsError != (wantStatus >= 400) {
		t.Fatalf("%s wanted %d: %s", name, wantStatus, result)
	}
	return reply.Body
}

func checkUnboundFailureOverview(t *testing.T, handler *Handler, now time.Time) {
	t.Helper()
	var works systemStatusWorks
	diagnostics := systemStatusDiagnostics{}
	for i := range 52 {
		id := fmt.Sprintf("RUN-%02d", i)
		works = append(works, archivework.Summary{WorkID: id, Kind: archivework.ArchiveRunWork, State: archivework.StateFailed, Revision: 2, LastEventAt: now})
		count := i
		diagnostics[id] = workdiagnostics.Snapshot{ResultCount: &count, Facts: []workdiagnostics.Fact{
			{Code: "ARCHIVE_RUN_OUTCOME", EvidenceID: "EVD-OUTCOME-" + id, ObservedAt: now},
			{Code: "WORKER_FAILURE_RECORDED", EvidenceID: "EVD-FAILURE-" + id, ObservedAt: now},
		}}
	}
	works = append(works, archivework.Summary{WorkID: "HISTORICAL", Kind: archivework.ArchiveRunWork, State: archivework.StateFailed, ReplacementWorkID: "RUN-00"})
	status, err := systemstatus.New(works, systemStatusWorkers{}, systemStatusHosts{}, diagnostics, &completionStatusFixture{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	handler.systemStatus, handler.workDiagnostics = status, fixedWorkDiagnostics{}
	bridge := codexBridge(t, handler)
	list := string(bridgeRPC(t, bridge, "tools/list", map[string]any{}))
	if !strings.Contains(list, "archive_system_status_get_v1") || !strings.Contains(list, "failed_work") || strings.Contains(list, `"required":null`) {
		t.Fatalf("Codex discovery does not identify the archive-wide read: %s", list)
	}
	bridgeCall(t, bridge, "archive_work_diagnostics_get_v1", map[string]any{"work_id": "RUN-00"}, http.StatusBadRequest)
	failed := bridgeCall(t, bridge, "archive_work_diagnostics_get_v1", map[string]any{}, http.StatusConflict)
	var denial struct {
		Error struct {
			Code     string
			NextRead struct {
				Tool  string
				Input map[string]string
			} `json:"next_read"`
		}
	}
	if json.Unmarshal(failed, &denial) != nil || denial.Error.Code != "MCP_WORK_REFERENCE_REQUIRED" || denial.Error.NextRead.Tool != ToolSystemStatusGet || denial.Error.NextRead.Input["view"] != "failed_work" {
		t.Fatalf("unbound diagnosis: %s", failed)
	}
	read := bridgeCall(t, bridge, "archive_system_status_get_v1", denial.Error.NextRead.Input, http.StatusOK)
	var reply struct{ Data failureOverview }
	if json.Unmarshal(read, &reply) != nil || reply.Data.WorkCounts.Failed != 52 || reply.Data.WorkCounts.Completed != 1 || len(reply.Data.OpenIssues) != 50 || reply.Data.OmittedIssueCount != 2 || bytes.Contains(read, []byte("HISTORICAL")) {
		t.Fatalf("incorrect failed-work scope: %s", read)
	}
	for i, issue := range reply.Data.OpenIssues {
		d := issue.Diagnostic
		if d == nil || d.ResultCount == nil || *d.ResultCount != i || d.Outcome == nil || d.Outcome.EvidenceID != "EVD-OUTCOME-"+issue.WorkID || d.LatestFailure == nil || d.LatestFailure.EvidenceID != "EVD-FAILURE-"+issue.WorkID {
			t.Fatalf("missing evidence in open issue %s: %+v", issue.WorkID, d)
		}
	}
}

type reviewCommandFixture struct {
	completedRunReader
	workID, token, requestID string
	actor                    command.Actor
}

func (f *reviewCommandFixture) AcknowledgeFailure(_ context.Context, workID, token string, actor command.Actor, requestID string) error {
	if workID != "RUN-FAILED" || token != "review-current" {
		return errors.New("review conflict")
	}
	f.workID, f.token, f.actor, f.requestID = workID, token, actor, requestID
	return nil
}

// Requirement: MCP-022
func TestHumanStandardTurnAcknowledgesOneObservedFailureThroughCodexMCP(t *testing.T) {
	h := holdReviewMCPHandler(t, nil)
	h.systemStatus = &systemstatus.Service{}
	h.work = completedRunReader{}
	if list := bridgeRPC(t, codexBridge(t, h), "tools/list", map[string]any{}); bytes.Contains(list, []byte("archive_work_failure_acknowledge_v1")) {
		t.Fatal("unwired review command advertised")
	}
	review := &reviewCommandFixture{}
	h.work = review
	var calls []archivistcontrol.ToolCallProjection
	h.archivists = fixtureArchivistRuntime{submittedBy: vocabulary.ActorHuman, recordedCalls: &calls}
	bridge := codexBridge(t, h)
	const name = "archive_work_failure_acknowledge_v1"
	if list := bridgeRPC(t, bridge, "tools/list", map[string]any{}); !bytes.Contains(list, []byte(name)) {
		t.Fatal("Codex did not receive the review tool")
	}
	input := map[string]string{"work_id": "RUN-FAILED", "failure_review_token": "review-current"}
	for _, tc := range []struct {
		actor  vocabulary.ActorType
		policy archivistruntime.ArchivistTurnToolPolicy
	}{
		{vocabulary.ActorHuman, archivistruntime.ToolPolicyDiagnostic},
		{vocabulary.ActorSystem, archivistruntime.ToolPolicyAdvisory},
		{vocabulary.ActorSystem, archivistruntime.ToolPolicyRemediation},
		{vocabulary.ActorSystem, archivistruntime.ToolPolicyStandard},
	} {
		h.archivists = fixtureArchivistRuntime{submittedBy: tc.actor, policy: tc.policy, recordedCalls: &calls}
		bridgeCall(t, bridge, name, input, http.StatusForbidden)
	}
	if review.requestID != "" {
		t.Fatal("restricted Turn acknowledged a failure")
	}
	h.archivists = fixtureArchivistRuntime{submittedBy: vocabulary.ActorHuman, recordedCalls: &calls}
	bridgeCall(t, bridge, name, map[string]string{"work_id": "RUN-FAILED"}, http.StatusBadRequest)
	bridgeCall(t, bridge, name, map[string]string{"work_id": "DIFFERENT", "failure_review_token": "review-current"}, http.StatusConflict)
	bridgeCall(t, bridge, name, map[string]string{"work_id": "RUN-FAILED", "failure_review_token": "outdated"}, http.StatusConflict)
	accepted := bridgeCall(t, bridge, name, input, http.StatusOK)
	var receipt struct {
		Data struct {
			WorkID       string `json:"work_id"`
			RequestID    string `json:"request_id"`
			Acknowledged bool
		}
	}
	if json.Unmarshal(accepted, &receipt) != nil || !receipt.Data.Acknowledged || receipt.Data.WorkID != review.workID || review.token != "review-current" ||
		review.actor != (command.Actor{Type: vocabulary.ActorArchivist, ID: "archivist:SESSION-1"}) || review.requestID == "" || receipt.Data.RequestID != review.requestID {
		t.Fatalf("invalid persisted command identity: %s, %+v", accepted, review)
	}
	if !slices.ContainsFunc(calls, func(c archivistcontrol.ToolCallProjection) bool {
		return c.ToolName == ToolWorkFailureAcknowledge && c.TargetID == review.workID && c.State == "COMPLETED"
	}) {
		t.Fatal("missing per-work tool receipt", calls)
	}
}
