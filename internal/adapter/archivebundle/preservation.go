package archivebundle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	"videoarchive/internal/core/approval"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/qc"
	"videoarchive/internal/core/vocabulary"
)

// PreservationSpec contains only registered identities, root-relative paths and
// content identities. It is the object presented to the operator for approval.
type PreservationSpec struct {
	Occasion      string                       `json:"occasion_id,omitempty"`
	MetadataFile  string                       `json:"metadata_file"`
	PackageID     string                       `json:"package_id"`
	Directory     string                       `json:"directory"`
	Layout        archive.PackageLayoutVersion `json:"layout_version"`
	Revision      uint64                       `json:"revision"`
	Manifest      string                       `json:"manifest_sha256"`
	Document      string                       `json:"content_document_sha256"`
	Primary       string                       `json:"primary_storage_id"`
	Replica       string                       `json:"replica_storage_id"`
	PrimaryDevice string                       `json:"primary_physical_device_id"`
	ReplicaDevice string                       `json:"replica_physical_device_id"`
	ReplicaRole   vocabulary.StorageRole       `json:"replica_role"`
	JobID         string                       `json:"qc_job_id"`
	QCID          string                       `json:"qc_output_id"`
	QCDigest      string                       `json:"qc_output_sha256"`
}

func (s PreservationSpec) Key() string {
	raw, _ := json.Marshal(s)
	return digest(raw)
}

type PreservationReceipt struct {
	Spec       PreservationSpec       `json:"spec"`
	Evidence   archive.CommitEvidence `json:"evidence"`
	Assessment qc.QCAssessment        `json:"qc_assessment"`
}

type ReplicaPair struct {
	Primary, Replica                                   *archive.StorageRoot
	PrimaryID, ReplicaID, PrimaryDevice, ReplicaDevice string
	ReplicaRole                                        vocabulary.StorageRole
}

func (p ReplicaPair) lockOrder() [2]*archive.StorageRoot {
	if p.PrimaryDevice < p.ReplicaDevice {
		return [2]*archive.StorageRoot{p.Primary, p.Replica}
	}
	return [2]*archive.StorageRoot{p.Replica, p.Primary}
}

var ErrSamePhysicalDevice = errors.New("primary and replica resolve to the same physical disk")

func (p ReplicaPair) validate() error {
	if p.PrimaryDevice != "" && p.PrimaryDevice == p.ReplicaDevice {
		return errors.Join(archive.ErrCommitPrecondition, ErrSamePhysicalDevice)
	}
	if p.Primary == nil || p.Replica == nil || p.Primary.Overlaps(p.Replica) || p.PrimaryID == "" || p.ReplicaID == "" || p.PrimaryID == p.ReplicaID ||
		p.PrimaryDevice == "" || p.ReplicaDevice == "" ||
		(p.ReplicaRole != vocabulary.StorageArchiveMirror && p.ReplicaRole != vocabulary.StorageBackupOffsite) {
		return fmt.Errorf("%w: independent primary and replica required", archive.ErrCommitPrecondition)
	}
	return nil
}

func checkedCompact(root *archive.StorageRoot, location, directory string) (CompactDocument, error) {
	raw, err := root.ReadFile(path.Join(location, CompactPackageDocumentName))
	if err != nil {
		return CompactDocument{}, err
	}
	doc, err := decodeCompactDocument(raw)
	if err != nil {
		return doc, err
	}
	// Updating the state must preserve every field of this layout.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return doc, err
	}
	if _, err := doc.inspectFiles(root, location, directory); err != nil {
		return doc, err
	}
	current := doc.Revisions[len(doc.Revisions)-1]
	expected := map[string]bool{doc.VideoFileName: false, "video-info.csv": false}
	if doc.Revision > 1 {
		if doc.TranscriptPath != path.Join(directory, CompactPackageDocumentName) || doc.TranscriptTextPath != path.Join(directory, "transcript.txt") || doc.SubtitlePath != path.Join(directory, "subtitle.srt") {
			return doc, ErrPackageState
		}
		expected["transcript.json"], expected["transcript.txt"], expected["subtitle.srt"] = true, false, false
	} else if doc.TranscriptPath != "" || doc.TranscriptTextPath != "" || doc.SubtitlePath != "" {
		return doc, ErrPackageState
	}
	if len(current.Files) != len(expected) {
		return doc, ErrPackageState
	}
	for _, f := range current.Files {
		embedded, ok := expected[f.Path]
		if !ok || embedded != f.Embedded {
			return doc, ErrPackageState
		}
	}
	return doc, nil
}

func documentDigest(doc CompactDocument) string {
	doc.Preservation = nil
	doc.State = archive.PackageStored
	raw, _ := json.Marshal(doc)
	return digest(raw)
}

func (p ReplicaPair) Review(packageID, directory, jobID, qcID, qcHash string, qcBytes []byte) (PreservationSpec, qc.QCAssessment, error) {
	var s PreservationSpec
	var assessment qc.QCAssessment
	if err := p.validate(); err != nil {
		return s, assessment, err
	}
	if !packageIDPattern.MatchString(packageID) || directory == "" || directory != path.Base(directory) || strings.HasPrefix(directory, ".") || strings.ContainsAny(directory, `\:`) || jobID == "" || qcID == "" || digest(qcBytes) != qcHash {
		return s, assessment, archive.ErrCommitPrecondition
	}
	s = PreservationSpec{
		PackageID: packageID, Directory: directory, Primary: p.PrimaryID, Replica: p.ReplicaID,
		PrimaryDevice: p.PrimaryDevice, ReplicaDevice: p.ReplicaDevice, ReplicaRole: p.ReplicaRole,
		JobID: jobID, QCID: qcID, QCDigest: qcHash,
	}
	video, metadata, err := p.reviewContent(&s)
	if err != nil {
		return s, assessment, err
	}
	if json.Unmarshal(qcBytes, &assessment) != nil || assessment.ID != qcID || assessment.Outcome != qc.Passed || assessment.ProfileReference != metadata.ProfileReference || assessment.CreatedAt.IsZero() || assessment.TargetArtifactID == "" || assessment.CreatedBy == "" {
		return s, assessment, archive.ErrCommitPrecondition
	}
	if assessment.TargetChecksum != video.Checksum || video.Size <= 0 {
		return s, assessment, archive.ErrCommitPrecondition
	}
	seen := map[qc.CheckKind]bool{}
	for _, c := range assessment.Checks {
		if !c.Passed || seen[c.Kind] {
			return s, assessment, archive.ErrCommitPrecondition
		}
		switch c.Kind {
		case qc.CheckDecodable:
			if c.Actual != string(qc.DecodeCompleted) {
				return s, assessment, archive.ErrCommitPrecondition
			}
		case qc.CheckChecksum:
			if c.Actual != video.Checksum {
				return s, assessment, archive.ErrCommitPrecondition
			}
		}
		seen[c.Kind] = true
	}
	for _, k := range []qc.CheckKind{qc.CheckDecodable, qc.CheckChecksum, qc.CheckFileSize, qc.CheckContainer, qc.CheckVideoCodec, qc.CheckAudioCodec, qc.CheckDimensions, qc.CheckDuration} {
		if !seen[k] {
			return s, assessment, archive.ErrCommitPrecondition
		}
	}
	if metadata.Disposition == vocabulary.OrganizationCompileSourceSequence && !seen[qc.CheckCutMarkers] {
		return s, assessment, archive.ErrCommitPrecondition
	}
	return s, assessment, nil
}

func (p ReplicaPair) reviewContent(s *PreservationSpec) (CompactFile, Metadata, error) {
	var video CompactFile
	exists, err := p.Primary.Exists(path.Join(s.Directory, eventManifestName))
	if err != nil {
		return video, Metadata{}, err
	}
	if exists {
		return p.reviewEvent(s)
	}
	doc, err := checkedCompact(p.Primary, s.Directory, s.Directory)
	if err != nil {
		return video, Metadata{}, fmt.Errorf("verify layout v3 primary: %w", err)
	}
	s.Layout, s.Revision, s.Manifest, s.Document, s.MetadataFile = doc.LayoutVersion, doc.Revision, doc.ManifestDigest, documentDigest(doc), CompactPackageDocumentName
	if doc.PackageID != s.PackageID || doc.Preservation != nil && doc.Preservation.Spec != *s || doc.State == archive.PackageCommitted && doc.Preservation == nil {
		return video, doc.Metadata, ErrPackageState
	}
	for _, f := range doc.Revisions[len(doc.Revisions)-1].Files {
		if f.Path == doc.VideoFileName {
			video = f
		}
	}
	return video, doc.Metadata, nil
}

func (p ReplicaPair) CommitReplica(ctx context.Context, s PreservationSpec, decision approval.Record, qcBytes []byte) (PreservationReceipt, error) {
	return p.commitReplica(ctx, s, decision, qcBytes, nil)
}

func (p ReplicaPair) commitReplica(ctx context.Context, s PreservationSpec, a approval.Record, qcBytes []byte, afterMirror func() error) (PreservationReceipt, error) {
	var empty PreservationReceipt
	if !a.ValidFor(s.PackageID, s.Revision, s.Manifest) || a.Decision != vocabulary.ApprovalApproved || !slices.Contains(a.Basis, s.Key()) {
		return empty, archive.ErrCommitPrecondition
	}
	if s.Layout == archive.PackageLayoutEventFolder {
		return p.commitEventReplica(ctx, s, a, qcBytes, afterMirror)
	}
	live, _, err := p.Review(s.PackageID, s.Directory, s.JobID, s.QCID, s.QCDigest, qcBytes)
	if err != nil || live != s {
		return empty, errors.Join(archive.ErrCommitPrecondition, err)
	}
	// Stable device order also serializes deployments using reversed roles.
	for _, root := range p.lockOrder() {
		const lockDir = ".archive-locks/packages"
		if err := root.MkdirAll(lockDir, 0700); err != nil {
			return empty, err
		}
		lock, err := root.AcquireExclusiveLock(ctx, path.Join(lockDir, s.PackageID+".lock"))
		if err != nil {
			return empty, err
		}
		defer lock.Close()
	}
	live, assessment, err := p.Review(s.PackageID, s.Directory, s.JobID, s.QCID, s.QCDigest, qcBytes)
	if err != nil || live != s {
		return empty, errors.Join(archive.ErrCommitPrecondition, err)
	}
	doc, err := (&Publisher{archive: p.Primary}).readCompactDocument(s.Directory)
	if err != nil {
		return empty, err
	}
	replica, err := p.verifiedReplica(ctx, s, doc)
	if err != nil {
		return empty, err
	}
	present := []string{CompactPackageDocumentName}
	for _, f := range doc.Revisions[len(doc.Revisions)-1].Files {
		if f.Path != doc.VideoFileName {
			present = append(present, f.Path)
		}
	}
	receipt := doc.Preservation
	if receipt == nil {
		if replica.Preservation != nil || replica.State != archive.PackageStored {
			return empty, ErrPackageState
		}
		receipt = newReceipt(s, a, assessment, present, time.Now().UTC())
	}
	if !validReceipt(receipt, s, a, assessment, present) ||
		(replica.Preservation != nil && !reflect.DeepEqual(replica.Preservation, receipt)) || (replica.State == archive.PackageCommitted && replica.Preservation == nil) {
		return empty, archive.ErrCommitPrecondition
	}
	if doc.Preservation == nil {
		doc.Preservation = receipt // durable intent fences revisions until both projections agree
		if err := writeProjection(p.Primary, s, doc); err != nil {
			return empty, err
		}
	}
	if replica.State != archive.PackageCommitted {
		replica.Preservation, replica.State = receipt, archive.PackageCommitted
		if err := writeProjection(p.Replica, s, replica); err != nil {
			return empty, err
		}
	}
	if afterMirror != nil {
		if err := afterMirror(); err != nil {
			return empty, err
		}
	}
	if doc.State != archive.PackageCommitted {
		doc.State = archive.PackageCommitted
		if err := writeProjection(p.Primary, s, doc); err != nil {
			return empty, err
		}
	}
	return *receipt, nil
}

// Stage only known files under an internal, content-addressed directory. On a
// retry a verified completed video need not be recopied.
func (p ReplicaPair) verifiedReplica(ctx context.Context, s PreservationSpec, doc CompactDocument) (CompactDocument, error) {
	var empty CompactDocument
	exists, err := p.Replica.Exists(s.Directory)
	if err != nil {
		return empty, err
	}
	if !exists {
		if doc.Preservation != nil || doc.State == archive.PackageCommitted {
			return empty, fmt.Errorf("%w: recorded replica missing", ErrPackageState)
		}
		if _, err := (&Publisher{archive: p.Replica}).readCurrent(s.PackageID); err == nil {
			return empty, ErrPackageExists
		}
		stage := path.Join(".archive-receipts", "preservation", s.Key(), "copy")
		if err := p.Replica.MkdirAll(stage, 0700); err != nil {
			return empty, err
		}
		for _, f := range doc.Revisions[len(doc.Revisions)-1].Files {
			if err := ctx.Err(); err != nil {
				return empty, err
			}
			if f.Embedded {
				continue
			}
			if err := f.verifyStored(p.Replica, stage); err == nil {
				continue
			}
			n, h, err := p.Replica.CopyFileFrom(p.Primary, path.Join(s.Directory, f.Path), path.Join(stage, f.Path), 0600)
			if err != nil || n != f.Size || h != f.Checksum {
				return empty, errors.Join(ErrStoredFileMismatch, err)
			}
		}
		raw, err := encodeCompactDocument(doc)
		if err != nil {
			return empty, err
		}
		if err := p.Replica.WriteFile(path.Join(stage, CompactPackageDocumentName), raw, 0600); err != nil {
			return empty, err
		}
		if _, err := checkedCompact(p.Replica, stage, s.Directory); err != nil {
			return empty, err
		}
		if err := p.Replica.Rename(stage, s.Directory); err != nil {
			return empty, err
		}
	}
	replica, err := checkedCompact(p.Replica, s.Directory, s.Directory)
	if err != nil || documentDigest(replica) != s.Document {
		return empty, errors.Join(ErrStoredFileMismatch, err)
	}
	return replica, nil
}

func writeProjection(root *archive.StorageRoot, s PreservationSpec, doc CompactDocument) error {
	dir := path.Join(".archive-receipts", "preservation", s.Key())
	if err := root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	raw, err := encodeCompactDocument(doc)
	if err != nil {
		return err
	}
	tmp := path.Join(dir, "projection.partial")
	if err := root.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	stored, err := root.ReadFile(tmp)
	if err != nil || !bytes.Equal(stored, raw) {
		return errors.Join(ErrStoredFileMismatch, err)
	}
	return root.Rename(tmp, path.Join(s.Directory, CompactPackageDocumentName))
}

func newReceipt(s PreservationSpec, a approval.Record, assessment qc.QCAssessment, present []string, now time.Time) *PreservationReceipt {
	id := s.Key()
	e := archive.CommitEvidence{LayoutVersion: s.Layout, PackageID: s.PackageID, PackageRevision: s.Revision, ManifestDigest: s.Manifest, Approval: a,
		QC:       archive.QCVerification{ID: assessment.ID, PackageID: s.PackageID, PackageRevision: s.Revision, Outcome: archive.VerificationPassed, VerifiedAt: now},
		Sidecars: archive.SidecarVerification{ID: id + "/sidecars", PackageID: s.PackageID, PackageRevision: s.Revision, Required: present, Present: present, VerifiedAt: now},
		Manifest: archive.ManifestVerification{ID: id + "/manifest", PackageID: s.PackageID, PackageRevision: s.Revision, ManifestDigest: s.Manifest, VerifiedAt: now},
		Copies: []archive.ArchiveCopyEvidence{
			{ID: id + "/primary", StorageID: s.Primary, PhysicalDeviceID: s.PrimaryDevice, ManifestDigest: s.Manifest, VerifiedAt: now},
			{ID: id + "/replica", StorageID: s.Replica, PhysicalDeviceID: s.ReplicaDevice, ManifestDigest: s.Manifest, VerifiedAt: now}}}
	return &PreservationReceipt{Spec: s, Evidence: e, Assessment: assessment}
}

func validReceipt(r *PreservationReceipt, s PreservationSpec, a approval.Record, q qc.QCAssessment, present []string) bool {
	if r == nil || archive.ValidateCommit(r.Evidence) != nil {
		return false
	}
	expected := newReceipt(s, a, q, present, r.Evidence.Manifest.VerifiedAt)
	return reflect.DeepEqual(r, expected)
}
