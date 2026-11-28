package sqlitecommand

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"videoarchive/internal/adapter/sqliteevidence"
	"videoarchive/internal/application/capability"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/job"
)

// A managed operation has one execution per fenced assignment, even when
// claim or result delivery is repeated. The event, receipt and observations
// share the same transaction, including on rollback.
func appendWorkerCapability(tx *sql.Tx, event command.Event, o job.StepObservation) error {
	if o.CapabilityRunID == "" {
		return nil
	}
	e := capability.Evidence{RunID: o.CapabilityRunID, CapabilityName: string(o.Operation), CapabilityVersion: 1,
		CommandID: event.CommandID, TargetID: event.TargetID, Actor: event.Actor, RequestedVia: event.RequestedVia,
		JobID: event.TargetID, StepID: o.StepID, WorkerID: o.WorkerID, FencingToken: o.FencingToken, StepEvidenceID: o.EvidenceID, ObservedAt: o.ObservedAt}
	if o.WorkspaceDriveID != "" {
		e.WorkspaceDriveIDs = []string{o.WorkspaceDriveID}
	}
	switch o.Event {
	case "StepReserved":
		e.Phase = capability.EvidenceRequested
	case "StepStarted":
		e.Phase, e.StartedAt = capability.EvidenceStarted, o.ObservedAt
	default:
		var started string
		err := tx.QueryRow("SELECT observed_at FROM capability_evidence WHERE run_id=? AND phase=?", e.RunID, capability.EvidenceStarted).Scan(&started)
		if errors.Is(err, sql.ErrNoRows) {
			e.StartUnobserved = true
		} else if err != nil {
			return err
		} else if e.StartedAt, err = time.Parse(time.RFC3339Nano, started); err != nil {
			return err
		}
		e.FinishedAt = o.ObservedAt
		switch o.Event {
		case "StepCompleted":
			e.Phase, e.Outcome = capability.EvidenceCompleted, "SUCCEEDED"
			e.VerificationReferences = o.VerificationReferences
		case "StepRetryScheduled", "StepFailed":
			e.Phase, e.Outcome, e.ErrorClass = capability.EvidenceFailed, "FAILED", o.CauseCode
			e.StepEvidenceID = o.FailureEvidenceID
		case "StepAssignmentCancelled":
			e.Phase, e.Outcome, e.ErrorClass = capability.EvidenceCancelled, "CANCELLED", "CANCELLED"
		case "StepRecoveryApplied", "StepReservationExpired", "StepExecutionLeaseExpired":
			e.Phase, e.Outcome, e.ErrorClass = capability.EvidenceInterrupted, "INTERRUPTED", "EXECUTION_LEASE_EXPIRED"
			if o.Event == "StepReservationExpired" {
				e.ErrorClass = "RESERVATION_EXPIRED"
			}
			if o.RecoveryEvidenceID != "" {
				e.StepEvidenceID = o.RecoveryEvidenceID
			}
		default:
			return nil
		}
	}
	return sqliteevidence.Append(context.Background(), tx, e.WithSafeIDs())
}

// The partial index excludes progress reports. Only committed transition
// records through the displayed Job revision can close a measured interval.
func (store *Store) StepObservations(ctx context.Context, jobID string, revision uint64) ([]job.StepObservation, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT json_extract(payload,'$.payload.step_observations')
		FROM domain_events WHERE target_id = ? AND json_extract(payload,'$.payload.step_observations') IS NOT NULL
		AND json_extract(payload,'$.after_revision') <= ? ORDER BY sequence`, jobID, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var observations []job.StepObservation
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var group []job.StepObservation
		if err := json.Unmarshal(raw, &group); err != nil {
			return nil, err
		}
		observations = append(observations, group...)
	}
	return observations, rows.Err()
}
