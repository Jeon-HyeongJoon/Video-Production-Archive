package capability

import (
	"context"
	"errors"
	"time"

	"videoarchive/internal/core/command"
)

var (
	ErrInvalidEvidence    = errors.New("invalid capability evidence")
	ErrInvalidCorrelation = errors.New("invalid capability correlation")
)

type EvidencePhase string

const (
	EvidenceRequested   EvidencePhase = "CAPABILITY_REQUESTED"
	EvidenceStarted     EvidencePhase = "CAPABILITY_STARTED"
	EvidenceCompleted   EvidencePhase = "CAPABILITY_COMPLETED"
	EvidenceFailed      EvidencePhase = "CAPABILITY_FAILED"
	EvidenceCancelled   EvidencePhase = "CAPABILITY_CANCELLED"
	EvidenceInterrupted EvidencePhase = "CAPABILITY_INTERRUPTED"
)

type ArchivistCorrelation struct {
	HostID     string `json:"archivist_host_id,omitempty"`
	SessionID  string `json:"archivist_session_id,omitempty"`
	TurnID     string `json:"archivist_turn_id,omitempty"`
	ToolCallID string `json:"archivist_tool_call_id,omitempty"`
}
type Evidence struct {
	ArchivistCorrelation
	FencingToken           uint64        `json:"fencing_token,omitempty"`
	StepEvidenceID         string        `json:"step_evidence_id,omitempty"`
	StartUnobserved        bool          `json:"start_unobserved,omitempty"`
	RunID                  string        `json:"run_id"`
	Phase                  EvidencePhase `json:"phase"`
	CapabilityName         string        `json:"capability_name"`
	CapabilityVersion      uint32        `json:"capability_version"`
	CommandID              string        `json:"command_id,omitempty"`
	TargetID               string        `json:"target_id"`
	Actor                  command.Actor `json:"actor"`
	RequestedVia           string        `json:"requested_via"`
	JobID                  string        `json:"job_id,omitempty"`
	StepID                 string        `json:"step_id,omitempty"`
	WorkerID               string        `json:"worker_id,omitempty"`
	WorkspaceDriveIDs      []string      `json:"workspace_drive_ids,omitempty"`
	InputIDs               []string      `json:"input_ids,omitempty"`
	ResultIDs              []string      `json:"result_ids,omitempty"`
	VerificationReferences []string      `json:"verification_references,omitempty"`
	StartedAt              time.Time     `json:"started_at,omitzero"`
	ObservedAt             time.Time     `json:"observed_at"`
	FinishedAt             time.Time     `json:"finished_at,omitzero"`
	Outcome                string        `json:"outcome,omitempty"`
	ErrorClass             string        `json:"error_class,omitempty"`
}

func (evidence Evidence) Validate() error {
	if evidence.StartUnobserved && (evidence.FencingToken == 0 || evidence.StepEvidenceID == "" || evidence.FinishedAt.IsZero()) {
		return ErrInvalidEvidence
	}
	if evidence.RunID == "" || evidence.CapabilityName == "" || evidence.CapabilityVersion == 0 ||
		evidence.TargetID == "" || !evidence.Actor.Type.Valid() ||
		evidence.Actor.ID == "" || evidence.RequestedVia == "" || evidence.ObservedAt.IsZero() {
		return ErrInvalidEvidence
	}
	switch evidence.Phase {
	case EvidenceRequested:
		if !evidence.StartedAt.IsZero() || !evidence.FinishedAt.IsZero() || evidence.Outcome != "" || evidence.ErrorClass != "" {
			return ErrInvalidEvidence
		}
	case EvidenceStarted:
		if evidence.StartedAt.IsZero() || !evidence.FinishedAt.IsZero() || evidence.Outcome != "" || evidence.ErrorClass != "" {
			return ErrInvalidEvidence
		}
	case EvidenceCompleted:
		if evidence.StartedAt.IsZero() != evidence.StartUnobserved || evidence.FinishedAt.IsZero() || evidence.Outcome != "SUCCEEDED" || evidence.ErrorClass != "" {
			return ErrInvalidEvidence
		}
	case EvidenceFailed:
		if evidence.StartedAt.IsZero() != evidence.StartUnobserved || evidence.FinishedAt.IsZero() || evidence.Outcome != "FAILED" || evidence.ErrorClass == "" {
			return ErrInvalidEvidence
		}
	case EvidenceCancelled:
		if evidence.StartedAt.IsZero() != evidence.StartUnobserved || evidence.FinishedAt.IsZero() || evidence.Outcome != "CANCELLED" || evidence.ErrorClass != "CANCELLED" {
			return ErrInvalidEvidence
		}
	case EvidenceInterrupted:
		if evidence.StartedAt.IsZero() != evidence.StartUnobserved || evidence.FinishedAt.IsZero() || evidence.Outcome != "INTERRUPTED" || evidence.ErrorClass == "" || evidence.FencingToken == 0 {
			return ErrInvalidEvidence
		}
	default:
		return ErrInvalidEvidence
	}
	return nil
}

func (evidence Evidence) WithSafeIDs() Evidence {
	evidence.CommandID = safeReference(evidence.CommandID)
	evidence.TargetID = safeReference(evidence.TargetID)
	evidence.Actor.ID = safeReference(evidence.Actor.ID)
	evidence.CapabilityName = safeReference(evidence.CapabilityName)
	evidence.RequestedVia = safeReference(evidence.RequestedVia)
	evidence.JobID = safeReference(evidence.JobID)
	evidence.StepID = safeReference(evidence.StepID)
	evidence.WorkerID = safeReference(evidence.WorkerID)
	evidence.WorkspaceDriveIDs = safeReferences(evidence.WorkspaceDriveIDs)
	evidence.InputIDs = safeReferences(evidence.InputIDs)
	return evidence
}

func safeReferences(source []string) []string {
	if len(source) == 0 {
		return nil
	}
	ids := make([]string, len(source))
	for i, v := range source {
		ids[i] = safeReference(v)
	}
	return ids
}

type EvidenceSink interface {
	Append(context.Context, Evidence) error
}

type ObservedPort struct {
	next Port
	sink EvidenceSink
	now  func() time.Time
}

var _ Port = (*ObservedPort)(nil)

func NewObservedPort(next Port, sink EvidenceSink) (*ObservedPort, error) {
	if next == nil || sink == nil {
		return nil, ErrInvalidEvidence
	}
	return &ObservedPort{next: next, sink: sink, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (port *ObservedPort) Execute(ctx context.Context, input Input) (Receipt, error) {
	if input.Correlation.RunID == "" {
		return Receipt{}, ErrInvalidCorrelation
	}
	inv, err := Begin(ctx, port.sink, input, port.now)
	if err != nil {
		return Receipt{}, err
	}
	receipt, execErr := port.next.Execute(ctx, input)
	if err := inv.Finish(ctx, "", receipt.Reference, execErr); err != nil {
		return receipt, errors.Join(execErr, err)
	}
	return receipt, execErr
}

type Invocation struct {
	sink    EvidenceSink
	started Evidence
	now     func() time.Time
}

func (inv *Invocation) RunID() string { return inv.started.RunID }

// Observe wraps a real application effect. Polling callers invoke it only
// after selecting work, so an empty poll never creates a capability receipt.
func Observe(ctx context.Context, sink EvidenceSink, input Input, now func() time.Time, execute func() (Reference, error)) error {
	if sink == nil {
		_, err := execute()
		return err
	}
	inv, err := Begin(ctx, sink, input, now)
	if err != nil {
		return err
	}
	ref, runErr := execute()
	if err := inv.Finish(ctx, "", ref, runErr); err != nil {
		return errors.Join(runErr, err)
	}
	return runErr
}

func Begin(ctx context.Context, sink EvidenceSink, input Input, now func() time.Time) (*Invocation, error) {
	if sink == nil || now == nil {
		return nil, ErrInvalidEvidence
	}
	if input.Correlation.RunID == "" {
		id, err := newRunID()
		if err != nil {
			return nil, err
		}
		input.Correlation.RunID = id
	}
	evidenceCtx := context.WithoutCancel(ctx)
	requestedAt := now().UTC()
	base := Evidence{
		RunID: safeReference(input.Correlation.RunID), Phase: EvidenceRequested,
		ArchivistCorrelation: ArchivistCorrelation{HostID: safeReference(input.Correlation.HostID), SessionID: safeReference(input.Correlation.SessionID), TurnID: safeReference(input.Correlation.TurnID), ToolCallID: safeReference(input.Correlation.ToolCallID)},
		CapabilityName:       input.Name, CapabilityVersion: input.Version,
		CommandID: input.Command.CommandID, TargetID: input.Command.TargetID,
		Actor: input.Command.Actor, RequestedVia: input.Command.RequestedVia,
		JobID: input.Correlation.JobID, StepID: input.Correlation.StepID,
		WorkerID:          input.Correlation.WorkerID,
		WorkspaceDriveIDs: append([]string(nil), input.Correlation.WorkspaceDriveIDs...),
		InputIDs:          append([]string(nil), input.Correlation.InputIDs...),
		ObservedAt:        requestedAt,
	}
	base = base.WithSafeIDs()
	if err := sink.Append(evidenceCtx, base); err != nil {
		return nil, err
	}

	startedAt := now().UTC()
	started := base
	started.Phase = EvidenceStarted
	started.StartedAt = startedAt
	started.ObservedAt = startedAt
	if err := sink.Append(evidenceCtx, started); err != nil {
		return nil, err
	}

	return &Invocation{sink: sink, started: started, now: now}, nil
}

func (inv *Invocation) Finish(ctx context.Context, target string, ref Reference, executionErr error) error {
	terminal := inv.started
	terminal.ObservedAt = inv.now().UTC()
	terminal.FinishedAt = terminal.ObservedAt
	if target != "" {
		terminal.TargetID = safeReference(target)
	}
	if ref.CommandID != "" {
		terminal.CommandID = safeReference(ref.CommandID)
	}
	if ref.JobID != "" {
		terminal.JobID = safeReference(ref.JobID)
	}
	if ref.StepID != "" {
		terminal.StepID = safeReference(ref.StepID)
	}
	if executionErr != nil {
		terminal.Phase, terminal.Outcome, terminal.ErrorClass = classifyFailure(executionErr)
	} else {
		terminal.Phase, terminal.Outcome = EvidenceCompleted, "SUCCEEDED"
		if ref.ResultID != "" {
			terminal.ResultIDs = []string{safeReference(ref.ResultID)}
		}
		terminal.ResultIDs = append(terminal.ResultIDs, safeReferences(ref.ResultIDs)...)
		for _, verification := range ref.VerificationReferences {
			if verification == "" {
				continue
			}
			terminal.VerificationReferences = append(terminal.VerificationReferences, safeReference(verification))
		}
	}
	return inv.sink.Append(context.WithoutCancel(ctx), terminal)
}

func classifyFailure(err error) (EvidencePhase, string, string) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return EvidenceCancelled, "CANCELLED", "CANCELLED"
	}
	var failure *command.ExecutionFailure
	if errors.As(err, &failure) {
		return EvidenceFailed, "FAILED", safeReference(failure.Code)
	}
	if errors.Is(err, command.ErrRevisionConflict) {
		return EvidenceFailed, "FAILED", "REVISION_CONFLICT"
	}
	if errors.Is(err, command.ErrIdempotencyConflict) {
		return EvidenceFailed, "FAILED", "IDEMPOTENCY_CONFLICT"
	}
	return EvidenceFailed, "FAILED", "CAPABILITY_EXECUTION"
}
