package httpmcp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"videoarchive/internal/application/archivework"
	"videoarchive/internal/application/systemstatus"
	"videoarchive/internal/application/workdiagnostics"
	"videoarchive/internal/core/archivistruntime"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/vocabulary"
)

// The system projection owns inbox membership, ordering and its 50-issue limit.
// The focused read keeps the review token and publication evidence together
// without sending every child attempt and reservation through model context.
type failureIssue struct {
	systemstatus.OpenIssue
	Diagnostic *failureIssueDiagnostic `json:"diagnostic,omitempty"`
}

type failureIssueDiagnostic struct {
	ResultCount   *int                  `json:"result_count,omitempty"`
	Outcome       *workdiagnostics.Fact `json:"archive_run_outcome,omitempty"`
	LatestFailure *workdiagnostics.Fact `json:"latest_recorded_failure,omitempty"`
}

type failureOverview struct {
	ObservedAt        time.Time               `json:"observed_at"`
	WorkCounts        systemstatus.WorkCounts `json:"work_counts"`
	OpenIssues        []failureIssue          `json:"open_issues"`
	OmittedIssueCount int                     `json:"omitted_issue_count"`
}

func failedWorkOverview(snapshot systemstatus.Snapshot) failureOverview {
	result := failureOverview{ObservedAt: snapshot.ObservedAt, WorkCounts: snapshot.WorkCounts, OpenIssues: []failureIssue{}}
	for _, issue := range snapshot.OpenIssues {
		if issue.State != archivework.StateFailed {
			continue
		}
		row := failureIssue{OpenIssue: issue}
		if diagnostic := issue.Diagnostic; diagnostic != nil {
			detail := &failureIssueDiagnostic{ResultCount: diagnostic.ResultCount}
			for i := range diagnostic.Facts {
				fact := &diagnostic.Facts[i]
				switch fact.Code {
				case "ARCHIVE_RUN_OUTCOME":
					detail.Outcome = fact
				case "WORKER_FAILURE_RECORDED", "REPORTED_FAILURE":
					if detail.LatestFailure == nil || fact.ObservedAt.After(detail.LatestFailure.ObservedAt) {
						detail.LatestFailure = fact
					}
				}
			}
			row.Diagnostic = detail
		}
		result.OpenIssues = append(result.OpenIssues, row)
	}
	result.OmittedIssueCount = snapshot.WorkCounts.Failed - len(result.OpenIssues)
	return result
}

func (handler *Handler) acknowledgeWorkFailure(writer http.ResponseWriter, request *http.Request, call callRequest, turn archivistruntime.Turn) {
	service, ok := handler.work.(failureAcknowledger)
	if !ok || handler.systemStatus == nil {
		handler.failTool(writer, request, call, http.StatusNotFound, "MCP_CAPABILITY_NOT_FOUND", "")
		return
	}
	if turn.SubmittedBy != vocabulary.ActorHuman || turn.ToolPolicy.Effective() != archivistruntime.ToolPolicyStandard {
		handler.failTool(writer, request, call, http.StatusForbidden, "MCP_HUMAN_REQUEST_REQUIRED", "")
		return
	}
	var input struct {
		WorkID string `json:"work_id"`
		Token  string `json:"failure_review_token"`
	}
	if !decodeToolInput(call.Input, &input) || strings.TrimSpace(input.WorkID) == "" || strings.TrimSpace(input.Token) == "" || strings.TrimSpace(call.IdempotencyKey) == "" {
		handler.failTool(writer, request, call, http.StatusBadRequest, "MCP_INPUT_INVALID", "")
		return
	}
	actor := command.Actor{Type: vocabulary.ActorArchivist, ID: "archivist:" + call.SessionID}
	err := service.AcknowledgeFailure(request.Context(), input.WorkID, input.Token, actor, call.IdempotencyKey)
	if errors.Is(err, archivework.ErrWorkNotFound) {
		handler.failTool(writer, request, call, http.StatusNotFound, "MCP_WORK_NOT_FOUND", input.WorkID)
		return
	}
	if err != nil {
		handler.failTool(writer, request, call, http.StatusConflict, "MCP_FAILURE_ACKNOWLEDGEMENT_REJECTED", input.WorkID)
		return
	}
	if err := handler.recordCall(context.WithoutCancel(request.Context()), call, input.WorkID, "COMPLETED", ""); err != nil {
		writeError(writer, http.StatusInternalServerError, "MCP_TOOL_CALL_RECORD_FAILED")
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"data": map[string]any{
		"work_id": input.WorkID, "acknowledged": true, "request_id": call.IdempotencyKey,
	}})
}
