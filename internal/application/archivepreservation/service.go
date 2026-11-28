package archivepreservation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/archivecatalog"
	"videoarchive/internal/core/approval"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/job"
	"videoarchive/internal/core/qc"
	"videoarchive/internal/core/security"
	"videoarchive/internal/core/storage"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

type Service struct {
	Store interface {
		command.Store
		EventSequence(string) (uint64, error)
	}
	Storages []storage.Topology
	Device   func(*archive.StorageRoot) (string, error)
}

type Selection struct{ JobID, PackageID, QCID, PrimaryID, ReplicaID string }

type Card struct {
	CommittedRevision uint64                             `json:"committed_revision,omitempty"`
	CommittedManifest string                             `json:"committed_manifest_sha256,omitempty"`
	ApproverRole      vocabulary.UserRole                `json:"approver_role,omitempty"`
	Spec              archivebundle.PreservationSpec     `json:"spec"`
	Approval          *approval.Record                   `json:"approval,omitempty"`
	Receipt           *archivebundle.PreservationReceipt `json:"receipt,omitempty"`
}

func (s Service) Card(key string) (Card, error) {
	var c Card
	if len(key) != 64 {
		return c, command.ErrTargetNotFound
	}
	snap, err := s.Store.Load("archive-preservation-" + key)
	if err != nil {
		return c, err
	}
	if json.Unmarshal(snap.State, &c) != nil || c.Spec.Key() != key {
		return c, archive.ErrCommitPrecondition
	}
	if c.Approval != nil {
		sequence, err := s.Store.EventSequence("archive-preservation-" + key + "-ArchiveCommitApproved-event")
		if err != nil {
			return Card{}, err
		}
		c.Approval.Sequence = sequence
	}
	return c, nil
}

type inputs struct {
	pair    archivebundle.ReplicaPair
	spec    archivebundle.PreservationSpec
	qcBytes []byte
}

func (i inputs) close() { i.pair.Primary.Close(); i.pair.Replica.Close() }

func (s Service) open(sel Selection, applying *archivebundle.PreservationSpec) (inputs, error) {
	var i inputs
	var primary, replica storage.Topology
	for _, st := range s.Storages {
		switch st.StorageID {
		case sel.PrimaryID:
			primary = st
		case sel.ReplicaID:
			replica = st
		}
	}
	if primary.Role != vocabulary.StorageArchivePrimary || replica.Role != vocabulary.StorageArchiveMirror && replica.Role != vocabulary.StorageBackupOffsite ||
		primary.PhysicalDeviceID == replica.PhysicalDeviceID || primary.VolumeID == replica.VolumeID {
		return i, archive.ErrCommitPrecondition
	}
	snap, err := s.Store.Load(sel.JobID)
	if err != nil {
		return i, err
	}
	j, err := job.Decode(snap)
	if err != nil {
		return i, err
	}
	var metadataPath string
	var videoID, qcWorker string
	var assessment execution.StepOutput
	for _, step := range j.Steps {
		if step.Workflow.State != workflow.Completed || step.OutputRecord == nil || step.ExecutionSpec == nil || step.ExecutionSpec.Digest == "" || step.OutputRecord.SpecDigest != step.ExecutionSpec.Digest {
			continue
		}
		for _, out := range step.OutputRecord.Outputs {
			switch {
			case step.ExecutionSpec.Operation == execution.OperationOrganizeMedia && out.Kind == execution.OutputOrganizedMedia && out.ID == sel.PackageID && out.StorageID == primary.StorageID:
				if metadataPath != "" {
					return i, fmt.Errorf("%w: ambiguous package output", archive.ErrCommitPrecondition)
				}
				metadataPath = out.RelativePath
				videoID = packageVideoID(step.ExecutionSpec, out.ID)
			case step.ExecutionSpec.Operation == execution.OperationQCRendition && out.Kind == execution.OutputQCAssessment && out.ID == sel.QCID:
				if assessment.ID != "" {
					return i, archive.ErrCommitPrecondition
				}
				assessment = out
				qcWorker = step.OutputRecord.WorkerID
			}
		}
	}
	if metadataPath == "" || assessment.ID == "" || videoID == "" || qcWorker == "" {
		return i, fmt.Errorf("%w: completed organization and QC outputs required", archive.ErrCommitPrecondition)
	}
	i.pair.PrimaryID, i.pair.ReplicaID, i.pair.ReplicaRole = primary.StorageID, replica.StorageID, replica.Role
	i.pair.Primary, err = archive.OpenStorageRoot(primary.Root)
	if err != nil {
		return i, err
	}
	i.pair.Replica, err = archive.OpenStorageRoot(replica.Root)
	if err != nil {
		i.pair.Primary.Close()
		return i, err
	}
	ok := false
	defer func() {
		if !ok {
			i.close()
		}
	}()
	i.pair.PrimaryDevice, err = s.Device(i.pair.Primary)
	if err != nil {
		return i, err
	}
	i.pair.ReplicaDevice, err = s.Device(i.pair.Replica)
	if err != nil {
		return i, err
	}
	for _, st := range s.Storages {
		if st.StorageID == assessment.StorageID {
			root, err := archive.OpenStorageRoot(st.Root)
			if err != nil {
				return i, err
			}
			defer root.Close()
			i.qcBytes, err = root.ReadFile(assessment.RelativePath)
			if err != nil {
				return i, err
			}
			break
		}
	}
	var measured qc.QCAssessment
	if json.Unmarshal(i.qcBytes, &measured) != nil || measured.CreatedBy != qcWorker || measured.TargetArtifactID != videoID {
		return i, archive.ErrCommitPrecondition
	}
	if applying != nil {
		if path.Join(applying.Directory, applying.MetadataFile) != metadataPath || applying.QCDigest != assessment.Checksum {
			return i, archive.ErrCommitPrecondition
		}
		i.spec = *applying
		ok = true
		return i, nil
	}
	i.spec, _, err = i.pair.Review(sel.PackageID, path.Dir(metadataPath), sel.JobID, assessment.ID, assessment.Checksum, i.qcBytes)
	if err != nil || path.Join(i.spec.Directory, i.spec.MetadataFile) != metadataPath {
		return i, errors.Join(archive.ErrCommitPrecondition, err)
	}
	ok = true
	return i, nil
}

// Independent outputs identify their input by original asset. A compiled
// channel has exactly one rendition input for the complete timeline.
func packageVideoID(spec *execution.StepExecutionSpec, packageID string) string {
	for _, target := range spec.Outputs {
		if target.ID != packageID {
			continue
		}
		var id string
		for _, input := range spec.Inputs {
			if (input.Kind != "" && input.Kind != execution.OutputRendition) || (target.OriginalAssetID != "" && input.OriginalAssetID != target.OriginalAssetID) {
				continue
			}
			if id != "" {
				return ""
			}
			id = input.ArtifactID
			if id == "" {
				id = input.OriginalAssetID
			}
		}
		return id
	}
	return ""
}

func (s Service) reopen(spec archivebundle.PreservationSpec) (inputs, error) {
	i, err := s.open(Selection{spec.JobID, spec.PackageID, spec.QCID, spec.Primary, spec.Replica}, nil)
	if err == nil && i.spec != spec {
		i.close()
		return inputs{}, archive.ErrCommitPrecondition
	}
	return i, err
}

// stage records a single deterministic transition and its receipt in the same
// command.Store transaction. All filesystem operations are outside the handler.
func (s Service) stage(c Card, actor command.Actor, from uint64, kind, reason string) error {
	key := c.Spec.Key()
	id := "archive-preservation-" + key + "-" + kind
	envelope := command.Envelope{
		CommandID: id, CommandType: kind, TargetID: "archive-preservation-" + key, Actor: actor,
		RequestedVia: "archive_preservation", ExpectedRevision: from, IdempotencyKey: id, Reason: reason,
		Parameters: map[string]any{"spec_sha256": key, "reason": reason},
	}
	executor := command.NewAuthorizedCreatingExecutor(s.Store, nil, func(e command.Envelope, prior command.Snapshot) (command.Change, error) {
		raw, err := json.Marshal(c)
		if err != nil {
			return command.Change{}, err
		}
		payload := map[string]any{"spec_sha256": key, "storage_id": c.Spec.Primary, "package_id": c.Spec.PackageID, "manifest_sha256": c.Spec.Manifest}
		if kind == "ArchiveCommitApproved" {
			payload["approval"] = c.Approval
		}
		if c.Receipt != nil {
			payload["committed_revision"] = c.CommittedRevision
			payload["committed_manifest_sha256"] = c.CommittedManifest
		}
		return command.Change{Revision: prior.Revision + 1, State: raw, Events: []command.Event{{EventID: id + "-event", EventType: kind, Payload: payload}}}, nil
	})
	_, err := executor.Execute(envelope)
	if errors.Is(err, command.ErrRevisionConflict) || errors.Is(err, command.ErrIdempotencyConflict) {
		receipt, found, readErr := s.Store.FindReceipt(id)
		if readErr != nil {
			return readErr
		}
		hash, hashErr := envelope.Digest()
		if found && hashErr == nil && receipt.Failure == nil && receipt.Digest == hash {
			return nil
		}
	}
	return err
}

func (s Service) Prepare(sel Selection) (Card, error) {
	i, err := s.open(sel, nil)
	if err != nil {
		return Card{}, err
	}
	defer i.close()
	c := Card{Spec: i.spec}
	if err = s.stage(c, command.Actor{Type: command.WorkerActor, ID: "archive-media"}, 0, "ArchiveCommitReviewed", "Verified package and QC output"); err != nil {
		return Card{}, err
	}
	return s.Card(c.Spec.Key())
}

func (s Service) Approve(key, reason string, who security.Principal) (Card, error) {
	if who.ActorType != vocabulary.ActorHuman || who.ID == "" || !who.Role.Valid() || strings.TrimSpace(reason) == "" {
		return Card{}, archive.ErrCommitPrecondition
	}
	c, err := s.Card(key)
	if err != nil {
		return Card{}, err
	}
	i, err := s.reopen(c.Spec)
	if err != nil {
		return Card{}, err
	}
	defer i.close()
	a := approval.Record{
		ID: "approval-" + key, ActorType: who.ActorType, ActorID: who.ID,
		TargetID: c.Spec.PackageID, TargetRevision: c.Spec.Revision, TargetDigest: c.Spec.Manifest,
		Decision: vocabulary.ApprovalApproved, Reason: reason, Basis: []string{key, c.Spec.QCDigest}, OccurredAt: time.Now().UTC(),
	}
	c.Approval = &a
	c.ApproverRole = who.Role
	if err = s.stage(c, command.Actor{Type: who.ActorType, ID: who.ID}, 1, "ArchiveCommitApproved", reason); err != nil {
		return Card{}, err
	}
	return s.Card(key)
}

func (s Service) Apply(ctx context.Context, key string) (Card, error) {
	c, err := s.Card(key)
	if err != nil {
		return Card{}, err
	}
	if c.Approval == nil {
		return Card{}, archive.ErrCommitPrecondition
	}
	if !security.Authorize(security.Request{ActorType: c.Approval.ActorType, Role: c.ApproverRole, Action: security.Commit,
		TargetID: c.Spec.PackageID, TargetRevision: c.Spec.Revision, Approvals: []approval.Record{*c.Approval}}) {
		return Card{}, archive.ErrCommitPrecondition
	}
	spec := c.Spec
	i, err := s.open(Selection{spec.JobID, spec.PackageID, spec.QCID, spec.Primary, spec.Replica}, &spec)
	if err != nil {
		return Card{}, err
	}
	defer i.close()
	receipt, err := i.pair.CommitReplica(ctx, c.Spec, *c.Approval, i.qcBytes)
	if err != nil {
		return Card{}, err
	}
	var finalDigest string
	for _, root := range []*archive.StorageRoot{i.pair.Replica, i.pair.Primary} {
		var p archivebundle.Package
		var m archivebundle.Metadata
		if spec.Layout == archive.PackageLayoutEventFolder {
			ch, readErr := archivebundle.InspectEventChannel(root, spec.Directory, spec.PackageID)
			p, m, err = ch.Package, ch.Metadata, readErr
			if err == nil && p.Revision != spec.Revision+1 {
				return Card{}, archive.ErrCommitPrecondition
			}
		} else {
			p, m, err = archivebundle.InspectCompactMetadata(root, spec.Directory)
			if err == nil && (p.ManifestDigest != spec.Manifest || p.Revision != spec.Revision) {
				return Card{}, archive.ErrCommitPrecondition
			}
		}
		if err != nil || p.State != archive.PackageCommitted || finalDigest != "" && p.ManifestDigest != finalDigest {
			return Card{}, errors.Join(archive.ErrCommitPrecondition, err)
		}
		finalDigest = p.ManifestDigest
		c.CommittedManifest, c.CommittedRevision = finalDigest, p.Revision
		row, err := archivecatalog.PackageRowFrom(m, p)
		if err != nil {
			return Card{}, err
		}
		catalog, err := archivecatalog.NewPublisher(root)
		if err != nil {
			return Card{}, err
		}
		if _, err = catalog.PublishPackageRowsMerged([]archivecatalog.PackageRow{row}, "archive-catalog.csv.partial", "archive-catalog.csv"); err != nil {
			return Card{}, err
		}
	}
	c.Receipt = &receipt
	if err = s.stage(c, command.Actor{Type: command.WorkerActor, ID: "archive-media"}, 2, "ArchiveCommitted", "Verified both current projections and published catalogs"); err != nil {
		return Card{}, err
	}
	return s.Card(key)
}
