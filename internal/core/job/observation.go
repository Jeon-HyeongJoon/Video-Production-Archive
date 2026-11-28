package job

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"time"

	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

var disclosedVerification = regexp.MustCompile(`^(verification://[a-z_]+/[A-Za-z0-9_-]{1,192}/[0-9a-f]{64}|publish(-reused)?://[a-f0-9]{64}/[A-Za-z0-9_-]{1,192}/[0-9a-f]{64}|evidence://[A-Za-z0-9_-]{1,192})$`)

// StepObservation records a committed Control boundary. A fencing token on
// a retry identifies the execution that ended, not a future assignment.
type StepObservation struct {
	CapabilityRunID        string                `json:"capability_run_id,omitempty"`
	Operation              execution.Operation   `json:"operation,omitempty"`
	WorkspaceDriveID       string                `json:"workspace_drive_id,omitempty"`
	CauseCode              string                `json:"cause_code,omitempty"`
	EvidenceID             string                `json:"evidence_id"`
	StepID                 string                `json:"step_id"`
	Event                  string                `json:"event"`
	State                  workflow.StepState    `json:"state"`
	WaitReason             vocabulary.WaitReason `json:"wait_reason,omitempty"`
	WorkerID               string                `json:"worker_id,omitempty"`
	FencingToken           uint64                `json:"fencing_token,omitempty"`
	ObservedAt             time.Time             `json:"observed_at"`
	FailureEvidenceID      string                `json:"failure_evidence_id,omitempty"`
	RecoveryEvidenceID     string                `json:"recovery_evidence_id,omitempty"`
	VerificationReferences []string              `json:"verification_references,omitempty"`
}

func (step Step) Observation(commandID, event string, at time.Time) StepObservation {
	digest := sha256.Sum256([]byte(commandID + "\x00" + step.Workflow.ID + "\x00" + event))
	o := StepObservation{
		EvidenceID: fmt.Sprintf("EVD-STEP-%X", digest[:12]), StepID: step.Workflow.ID, Event: event,
		State: step.Workflow.State, WaitReason: step.Workflow.WaitReason, FencingToken: step.Workflow.LastFencingToken,
		WorkerID: step.WorkerID, ObservedAt: at.UTC(),
	}
	if spec := step.ExecutionSpec; spec != nil {
		o.Operation, o.WorkspaceDriveID = spec.Operation, spec.Parameters.WorkspaceDriveID
		switch event {
		case "StepReserved", "StepStarted", "StepCompleted", "StepRetryScheduled", "StepFailed",
			"StepRecoveryApplied", "StepReservationExpired", "StepExecutionLeaseExpired", "StepAssignmentCancelled":
			if o.FencingToken != 0 {
				key := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", spec.JobID, o.StepID, o.FencingToken)))
				o.CapabilityRunID = fmt.Sprintf("EVD-OP-%X", key[:12])
			}
		}
	}
	switch event {
	case "StepRetryScheduled", "StepFailed":
		if n := len(step.FailureEvidence); n > 0 {
			o.FailureEvidenceID = step.FailureEvidence[n-1].EvidenceID
			o.CauseCode = step.FailureEvidence[n-1].CauseCode
		}
	case "StepRecoveryApplied":
		if n := len(step.RecoveryEvidence); n > 0 {
			o.RecoveryEvidenceID = step.RecoveryEvidence[n-1].EvidenceID
		}
	case "StepCompleted":
		if record := step.OutputRecord; record != nil {
			for _, ref := range record.VerificationReferences {
				if disclosedVerification.MatchString(ref) {
					o.VerificationReferences = append(o.VerificationReferences, ref)
					continue
				}
				// A Worker-supplied reference can contain a private path. The
				// fingerprint identifies the exact stored reference without
				// disclosing it in the dashboard or the Archivist response.
				hash := sha256.Sum256([]byte(ref))
				o.VerificationReferences = append(o.VerificationReferences, fmt.Sprintf("EVD-VERIFICATION-%X", hash[:16]))
			}
		}
	}
	return o
}
