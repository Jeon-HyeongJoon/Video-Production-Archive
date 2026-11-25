package archivework

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

var ErrFailureReviewChanged = errors.New("there is no matching current failure to acknowledge")

const failureReviewPrefix = "work-failure-review:"

type reviewedFailure struct {
	JobID       string `json:"job_id"`
	JobRevision uint64 `json:"job_revision"`
	StepID      string `json:"step_id"`
	EvidenceID  string `json:"failure_evidence_id,omitempty"`
	ErrorClass  string `json:"error_class,omitempty"`
}

type failureReview struct {
	WorkID   string            `json:"work_id"`
	Kind     Kind              `json:"work_kind"`
	Failures []reviewedFailure `json:"failures"`
	// Pin all observed Jobs through commit while preserving the identity of
	// existing acknowledgments for the same terminal failure evidence.
	observedJobs map[string]uint64
}

func (r failureReview) token() string {
	// Only scalar IDs, revisions and an ordered slice are encoded here.
	data, _ := json.Marshal(r)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type failureAcknowledgment struct {
	failureReview
	ReviewToken    string        `json:"review_token"`
	Actor          command.Actor `json:"actor"`
	RequestID      string        `json:"request_id"`
	AcknowledgedAt time.Time     `json:"acknowledged_at"`
}

func readAcknowledgment(snapshot command.Snapshot) (failureAcknowledgment, bool) {
	var ack failureAcknowledgment
	if snapshot.Revision != 1 || json.Unmarshal(snapshot.State, &ack) != nil || ack.WorkID == "" ||
		!reviewer(ack.Actor) || ack.RequestID == "" || ack.AcknowledgedAt.IsZero() ||
		len(ack.Failures) == 0 || snapshot.TargetID != failureReviewPrefix+ack.ReviewToken || ack.token() != ack.ReviewToken {
		return failureAcknowledgment{}, false
	}
	return ack, true
}

func reviewer(actor command.Actor) bool {
	return strings.TrimSpace(actor.ID) != "" && (actor.Type == command.HumanActor || actor.Type == command.ArchivistActor)
}

// A failed step can strand its dependent steps in QUEUED. Independent
// branches that can still run, or already hold execution, keep the Job open.
func jobHasPendingSteps(state job.State) bool {
	var steps map[string]*workflow.Step
	for _, item := range state.Steps {
		step := item.Workflow
		if step.State.Terminal() {
			continue
		}
		if step.State != workflow.Queued {
			return true
		}
		if steps == nil {
			steps = make(map[string]*workflow.Step, len(state.Steps))
			for i := range state.Steps {
				steps[state.Steps[i].Workflow.ID] = &state.Steps[i].Workflow
			}
		}
		if step.Ready(steps) {
			return true
		}
	}
	return false
}

// The disposable Job projection can briefly lag the command ledger. Issue a
// token only for a failure the reader actually sees at its current revision.
func currentReviewFailure(state job.State, summary archiveworkspace.JobSummary) (reviewedFailure, bool) {
	if state.Revision != summary.Revision || state.CurrentStepID != summary.CurrentStepID {
		return reviewedFailure{}, false
	}
	for _, step := range state.Steps {
		if step.Workflow.ID != summary.CurrentStepID || step.Workflow.State != summary.StepState || step.ErrorClass != summary.ErrorClass {
			continue
		}
		failure := reviewedFailure{JobID: state.ID, JobRevision: state.Revision, StepID: state.CurrentStepID, ErrorClass: step.ErrorClass}
		if n := len(step.FailureEvidence); n > 0 {
			failure.EvidenceID = step.FailureEvidence[n-1].EvidenceID
		}
		return failure, true
	}
	return reviewedFailure{}, false
}

func (view *View) projectFailureReview(jobs map[string]reviewedFailure, acknowledged map[string]bool, drive archiveintakeworkspace.DriveView) {
	if view.Summary.State != StateFailed || view.Summary.ReplacementWorkID != "" || len(view.Failures) == 0 ||
		view.Summary.HoldCount > 0 || driveHasPendingReviewWork(drive) {
		return
	}
	review := failureReview{WorkID: view.Summary.WorkID, Kind: view.Summary.Kind, observedJobs: make(map[string]uint64, len(view.Children))}
	for _, child := range view.Children {
		review.observedJobs[child.Job.JobID] = child.Job.Revision
	}
	// Failures inherit the stable ordering of the work's children.
	for _, item := range view.Failures {
		failure, ok := jobs[item.JobID]
		if !ok {
			return
		}
		review.Failures = append(review.Failures, failure)
	}
	view.review = review
	view.Summary.FailureReviewToken = review.token()
	view.Summary.FailureAcknowledged = acknowledged[view.Summary.FailureReviewToken]
}

func driveHasPendingReviewWork(drive archiveintakeworkspace.DriveView) bool {
	if drive.StageTwoRemaining > 0 || drive.ArchiveRunState == "TRANSCRIPTION_READY" || driveNeedsReview(drive) {
		return true
	}
	for _, folder := range drive.Folders {
		// Before inspection finishes, the drive also lists selected folder
		// names with no decision. A failed inspection cannot start those Jobs.
		if folder.DecisionID != "" && folder.Disposition != vocabulary.OrganizationExcludeFromRun &&
			folder.TranscriptionJobID == "" && (!folder.StepState.Terminal() || folder.CanAddTranscription) {
			return true
		}
	}
	return false
}

func (s *Service) AcknowledgeFailure(ctx context.Context, workID, reviewToken string, actor command.Actor, requestID string) error {
	if s.commands == nil {
		return ErrInvalidService
	}
	if !reviewer(actor) || strings.TrimSpace(requestID) == "" {
		return command.ErrInvalidEnvelope
	}
	view, err := s.Detail(ctx, workID)
	if err != nil {
		return err
	}
	if reviewToken == "" || view.Summary.FailureReviewToken != reviewToken {
		return ErrFailureReviewChanged
	}
	via := "archive_workspace"
	if actor.Type == command.ArchivistActor {
		via = "mcp"
	}
	key := "acknowledge-work-failure:" + requestID
	envelope := command.Envelope{
		CommandID: key, IdempotencyKey: key, CommandType: "archive_work.acknowledge_failure", Actor: actor, RequestedVia: via,
		TargetID: failureReviewPrefix + reviewToken, Reason: "acknowledge the displayed work failure",
		Parameters: map[string]any{"work_id": view.review.WorkID, "review_token": reviewToken, "request_id": requestID, "failures": view.review.Failures},
	}
	if view.Summary.FailureAcknowledged {
		return s.recordRepeatedReview(envelope, view.review)
	}
	executor := command.NewAuthorizedCreatingExecutor(s.commands, nil, func(command.Envelope, command.Snapshot) (command.Change, error) {
		ack := failureAcknowledgment{failureReview: view.review, ReviewToken: reviewToken, Actor: actor, RequestID: requestID, AcknowledgedAt: s.now().UTC()}
		if ack.AcknowledgedAt.IsZero() {
			return command.Change{}, ErrInvalidService
		}
		payload, err := json.Marshal(ack)
		if err != nil {
			return command.Change{}, err
		}
		return command.Change{
			Revision: 1, State: payload, ObservedRevisions: view.review.observedJobs,
			Events: []command.Event{{EventID: key + ":event", EventType: "WorkFailureAcknowledged", Payload: envelope.Parameters}},
		}, nil
	})
	_, err = executor.Execute(envelope)
	if errors.Is(err, command.ErrRevisionConflict) || errors.Is(err, command.ErrIdempotencyConflict) {
		// A concurrent reviewer may have committed this same evidence first.
		current, readErr := s.Detail(ctx, workID)
		if readErr != nil {
			return readErr
		}
		if current.Summary.FailureReviewToken != reviewToken {
			return ErrFailureReviewChanged
		}
		if current.Summary.FailureAcknowledged {
			return s.recordRepeatedReview(envelope, current.review)
		}
		if errors.Is(err, command.ErrRevisionConflict) {
			return ErrFailureReviewChanged
		}
	}
	return err
}

// A second reviewer gets an auditable receipt for their own request without
// changing the first acknowledgment or raising another event.
func (s *Service) recordRepeatedReview(envelope command.Envelope, review failureReview) error {
	digest, err := envelope.Digest()
	if err != nil {
		return err
	}
	receipt, found, err := s.commands.FindReceipt(envelope.IdempotencyKey)
	if err != nil {
		return err
	}
	if !found {
		revisions := maps.Clone(review.observedJobs)
		revisions[envelope.TargetID] = 1
		result := command.Result{CommandID: envelope.CommandID, TargetID: envelope.TargetID, Revision: 1}
		err = s.commands.Commit(envelope.IdempotencyKey, command.Commit{
			ObservedRevisions: revisions, Record: command.CommandRecord{Envelope: envelope, Accepted: true},
			Receipt: &command.Receipt{Digest: digest, Result: result},
		})
		if errors.Is(err, command.ErrRevisionConflict) {
			return ErrFailureReviewChanged
		}
		if !errors.Is(err, command.ErrIdempotencyConflict) {
			return err
		}
		receipt, found, err = s.commands.FindReceipt(envelope.IdempotencyKey)
		if err != nil {
			return err
		}
	}
	if !found || receipt.Digest != digest {
		return command.ErrIdempotencyConflict
	}
	if receipt.Failure != nil {
		return receipt.Failure
	}
	return nil
}
