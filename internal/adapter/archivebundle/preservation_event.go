package archivebundle

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"reflect"
	"strings"
	"time"

	"videoarchive/internal/core/approval"
	"videoarchive/internal/core/archive"
)

func eventFence(packageID string) string {
	return path.Join(".archive-receipts", "preservation", "packages", packageID+".json")
}

// The approved SHA identifies the original, state-bearing channel document.
// A committed v4 channel advances one revision. Reconstruct the original
// published bytes to bind the approval even when replay reads the new revision.
func approvedChannel(d channelDocument) (channelDocument, string, error) {
	if d.Preservation != nil {
		if d.State != archive.PackageCommitted || d.Revision < 2 {
			return d, "", ErrPackageState
		}
		d.Revision--
		d.Preservation = nil
		d.State = archive.PackageStored
	}
	if d.State != archive.PackageStored {
		return d, "", ErrPackageState
	}
	raw, err := json.Marshal(d)
	return d, digest(raw), err
}

func (p ReplicaPair) reviewEvent(s *PreservationSpec) (CompactFile, Metadata, error) {
	var video CompactFile
	if _, err := InspectEventChannel(p.Primary, s.Directory, s.PackageID); err != nil {
		return video, Metadata{}, err
	}
	event, _, err := readEventManifest(p.Primary, s.Directory)
	if err != nil {
		return video, Metadata{}, err
	}
	for _, ref := range event.Channels {
		if ref.PackageID != s.PackageID {
			continue
		}
		d, err := readEventChannel(p.Primary, s.Directory, ref, event.reservedNames(), false)
		if err != nil {
			return video, Metadata{}, err
		}
		original, h, err := approvedChannel(d)
		if err != nil || d.Preservation == nil && h != ref.Digest {
			return video, Metadata{}, errors.Join(ErrPackageState, err)
		}
		s.Layout, s.Revision, s.Manifest, s.Document, s.MetadataFile, s.Occasion = event.Layout, original.Revision, h, h, ref.MetadataFile, event.Occasion
		if d.Preservation != nil && d.Preservation.Spec != *s {
			return video, Metadata{}, ErrPackageState
		}
		fence := eventFence(s.PackageID)
		if exists, err := p.Primary.Exists(fence); err != nil {
			return video, Metadata{}, err
		} else if exists {
			var pending PreservationReceipt
			raw, err := p.Primary.ReadFile(fence)
			if err != nil || json.Unmarshal(raw, &pending) != nil || pending.Spec != *s {
				return video, Metadata{}, errors.Join(ErrPackageState, err)
			}
		}
		if original.Revision > 1 || d.TranscriptPath != "" || d.TranscriptTextPath != "" || d.SubtitlePath != "" {
			if d.TranscriptPath == "" || d.TranscriptTextPath == "" || d.SubtitlePath == "" {
				return video, Metadata{}, ErrPackageState
			}
		}
		for _, f := range d.Files {
			if f.Kind == "VIDEO" {
				video = CompactFile{Path: f.Name, Checksum: f.Digest, Size: f.Size}
			}
		}
		return video, d.Metadata, nil
	}
	return video, Metadata{}, ErrPackageState
}

func (p ReplicaPair) commitEventReplica(ctx context.Context, s PreservationSpec, a approval.Record, qcBytes []byte, afterMirror func() error) (PreservationReceipt, error) {
	var empty PreservationReceipt
	if err := p.validate(); err != nil {
		return empty, err
	}
	if !packageIDPattern.MatchString(s.PackageID) || !validEventDirectory(s.Directory) || s.Primary != p.PrimaryID || s.Replica != p.ReplicaID || s.PrimaryDevice != p.PrimaryDevice || s.ReplicaDevice != p.ReplicaDevice || s.ReplicaRole != p.ReplicaRole || digest(qcBytes) != s.QCDigest {
		return empty, archive.ErrCommitPrecondition
	}
	fence := eventFence(s.PackageID)
	receipt, fenced, err := loadEventFence(p.Primary, fence, s, a)
	if err != nil {
		return empty, err
	}
	if !fenced {
		live, _, err := p.Review(s.PackageID, s.Directory, s.JobID, s.QCID, s.QCDigest, qcBytes)
		if err != nil || live != s {
			return empty, errors.Join(archive.ErrCommitPrecondition, err)
		}
	}
	// Both event locks protect sibling references and filenames. They also
	// finish an interrupted event.json-last publication before reading it.
	var primary, mirror eventPublication
	for _, root := range p.lockOrder() {
		publisher := Publisher{archive: root}
		lock, err := publisher.acquirePackageLock(s.PackageID)
		if err != nil {
			return empty, err
		}
		defer lock.Close()
		tx, err := publisher.openEventTransaction(s.Directory)
		if err != nil {
			return empty, err
		}
		defer tx.lock.Close()
		e, err := tx.load(s.PackageID)
		if err != nil {
			return empty, err
		}
		if root == p.Primary {
			primary = e
		} else {
			mirror = e
		}
	}
	live, assessment, err := p.Review(s.PackageID, s.Directory, s.JobID, s.QCID, s.QCDigest, qcBytes)
	if err != nil || live != s {
		return empty, errors.Join(archive.ErrCommitPrecondition, err)
	}
	receipt, fenced, err = loadEventFence(p.Primary, fence, s, a)
	if err != nil {
		return empty, err
	}
	if primary.prior.Preservation != nil && (!fenced || !reflect.DeepEqual(primary.prior.Preservation, &receipt)) {
		return empty, ErrPackageState
	}
	if mirror.ref.PackageID == "" {
		if fenced || primary.prior.Preservation != nil {
			return empty, ErrStoredFileMismatch
		}
		if _, err := (&Publisher{archive: p.Replica}).readCurrent(s.PackageID); err == nil {
			return empty, ErrPackageExists
		}
		if err := copyEventChannel(ctx, s, &primary, &mirror); err != nil {
			return empty, err
		}
		mirror, err = mirror.tx.load(s.PackageID)
		if err != nil {
			return empty, err
		}
	}
	_, h, err := approvedChannel(mirror.prior)
	if err != nil || h != s.Manifest || mirror.ref.MetadataFile != s.MetadataFile || mirror.manifest.Occasion != s.Occasion || mirror.prior.Preservation == nil && mirror.ref.Digest != s.Manifest {
		return empty, errors.Join(ErrStoredFileMismatch, err)
	}
	sidecars := []string{eventManifestName, s.MetadataFile}
	for _, f := range primary.prior.Files {
		if f.Kind != "VIDEO" {
			sidecars = append(sidecars, f.Name)
		}
	}
	if !fenced {
		if mirror.prior.Preservation != nil {
			return empty, ErrPackageState
		}
		receipt = *newReceipt(s, a, assessment, sidecars, time.Now().UTC())
		if err := archive.ValidateCommit(receipt.Evidence); err != nil {
			return empty, err
		}
		if err := p.Primary.MkdirAll(path.Dir(fence), 0700); err != nil {
			return empty, err
		}
		raw, err := json.Marshal(receipt)
		if err != nil {
			return empty, err
		}
		if err := (&Publisher{archive: p.Primary}).writeCurrentFile(fence, raw); err != nil {
			return empty, err
		}
	}
	if !validReceipt(&receipt, s, a, assessment, sidecars) {
		return empty, ErrPackageState
	}
	for index, e := range []*eventPublication{&mirror, &primary} {
		if e.prior.Preservation == nil {
			stage, err := e.tx.prepare()
			if err != nil {
				return empty, err
			}
			d := e.prior
			d.State, d.Revision, d.Preservation = archive.PackageCommitted, d.Revision+1, &receipt
			if _, err := e.publish(stage, e.ref.MetadataFile, d, nil); err != nil {
				return empty, err
			}
		} else if !reflect.DeepEqual(e.prior.Preservation, &receipt) {
			return empty, ErrPackageState
		}
		if index == 0 && afterMirror != nil {
			if err := afterMirror(); err != nil {
				return empty, err
			}
		}
	}
	return receipt, nil
}

func copyEventChannel(ctx context.Context, s PreservationSpec, primary, mirror *eventPublication) error {
	if mirror.manifest.Revision == 0 {
		mirror.manifest = eventManifest{Layout: s.Layout, Occasion: s.Occasion}
	}
	if mirror.manifest.Occasion != s.Occasion || mirror.claimed[strings.ToLower(s.MetadataFile)] {
		return ErrPackageExists
	}
	stem := strings.TrimSuffix(s.MetadataFile, ".json")
	for _, name := range []string{stem + ".srt", stem + ".txt", stem + ".transcript.json"} {
		if mirror.claimed[strings.ToLower(name)] {
			return ErrPackageExists
		}
	}
	stage, err := mirror.tx.prepare()
	if err != nil {
		return err
	}
	var replacements []eventReplacement
	for _, f := range primary.prior.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if mirror.claimed[strings.ToLower(f.Name)] {
			return ErrPackageExists
		}
		n, h, err := mirror.tx.root.CopyFileFrom(primary.tx.root, path.Join(s.Directory, f.Name), path.Join(stage, "next", f.Name), 0600)
		if err != nil || n != f.Size || h != f.Digest {
			return errors.Join(ErrStoredFileMismatch, err)
		}
		replacements = append(replacements, eventReplacement{Name: f.Name, After: f.Digest})
	}
	if err := (&Publisher{archive: mirror.tx.root}).bindEventPackage(s.PackageID, s.Occasion, path.Join(s.Directory, s.MetadataFile)); err != nil {
		return err
	}
	_, err = mirror.publish(stage, s.MetadataFile, primary.prior, replacements)
	return err
}

func loadEventFence(root *archive.StorageRoot, file string, s PreservationSpec, a approval.Record) (PreservationReceipt, bool, error) {
	var r PreservationReceipt
	exists, err := root.Exists(file)
	if err != nil || !exists {
		return r, exists, err
	}
	raw, err := root.ReadFile(file)
	if err != nil || json.Unmarshal(raw, &r) != nil || r.Spec != s || !reflect.DeepEqual(r.Evidence.Approval, a) || archive.ValidateCommit(r.Evidence) != nil {
		return r, true, errors.Join(ErrPackageState, err)
	}
	return r, true, nil
}
