package httpcontrol

import (
	"net/http"

	"videoarchive/internal/application/capability"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/security"
)

// Only authenticated, CSRF-checked browser operations enter the ledger.
// Project server-returned identifiers before writing the response so a caller
// can look up the same receipt even when the business operation was refused.
type mutationResponse struct {
	http.ResponseWriter
	request                      *http.Request
	operation, target, commandID string
	inv                          *capability.Invocation
}

func (h *Handler) mutation(operation, pathKey string, next http.HandlerFunc) http.HandlerFunc {
	if h.evidence == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		next(&mutationResponse{ResponseWriter: w, request: r, operation: operation, target: r.PathValue(pathKey)}, r)
	}
}

func (w *mutationResponse) begin(h *Handler) error {
	principal, _ := w.request.Context().Value(principalContextKey{}).(security.Principal)
	target := w.target
	if target == "" {
		target = w.operation
	} // collection before an object has been selected
	inv, err := capability.Begin(w.request.Context(), h.evidence, capability.Input{
		Name: w.operation, Version: 1,
		Command: command.Envelope{TargetID: target, Actor: command.Actor{Type: principal.ActorType, ID: principal.ID}, RequestedVia: "control_http"},
	}, h.now)
	if err == nil {
		w.inv = inv
		w.Header().Set("X-Capability-Run-ID", inv.RunID())
	}
	return err
}

func bindMutationCommand(w http.ResponseWriter, id string) {
	if receipt, ok := w.(*mutationResponse); ok {
		receipt.commandID = id
	}
}

func (w *mutationResponse) finish(status int, value any) error {
	ref := capability.Reference{CommandID: w.commandID}
	var outcome error
	body, _ := value.(map[string]any)
	if status >= 400 {
		failure, _ := body["error"].(map[string]string)
		code := failure["code"]
		if code == "" {
			code = "CAUSE_UNOBSERVED"
		}
		outcome = &command.ExecutionFailure{Code: code}
	} else {
		data, _ := body["data"].(map[string]any)
		if id, ok := data["command_id"].(string); ok {
			ref.CommandID = id
		}
		ref.JobID, _ = data["job_id"].(string)
		for _, key := range []string{"target_id", "turn_id", "decision_id", "archive_run_id", "action_card_id", "session_id", "archivist_host_id", "workspace_drive_id", "job_id"} {
			if id, ok := data[key].(string); ok && id != "" {
				ref.ResultIDs = append(ref.ResultIDs, id)
			}
		}
		if ids, ok := data["job_ids"].([]string); ok {
			ref.ResultIDs = append(ref.ResultIDs, ids...)
		}
		if card, ok := value.(map[string]string); ok && card["approval_id"] != "" {
			ref.ResultIDs = append(ref.ResultIDs, card["approval_id"])
		}
		if w.target == "" && len(ref.ResultIDs) > 0 {
			w.target = ref.ResultIDs[0]
		}
	}
	return w.inv.Finish(w.request.Context(), w.target, ref, outcome)
}
