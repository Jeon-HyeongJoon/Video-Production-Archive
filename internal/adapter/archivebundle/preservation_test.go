package archivebundle

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"reflect"
	"testing"
	"time"

	"videoarchive/internal/core/approval"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/qc"
	"videoarchive/internal/core/vocabulary"
)

func TestReplicaProjectionCrashFencesRevisionUntilBothDevicesSettle(t *testing.T) {
	for _, layout := range []archive.PackageLayoutVersion{3, 4} {
		t.Run(map[archive.PackageLayoutVersion]string{3: "compact", 4: "event"}[layout], func(t *testing.T) {
			p, _, primary, sum, _, _ := publisherFixture(t)
			mirror, err := archive.OpenStorageRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer mirror.Close()
			initial := compactInitialRequest("VP-20261125-CRASH", "decision", sum, []SourceReference{{OriginalAssetID: "asset", OriginalName: "event.mov", RelativePath: "recordings/event.mov", Checksum: sum}})
			initial.LayoutVersion = layout
			var stored Package
			if layout == 3 {
				stored, err = p.PublishInitialCompact(initial)
			} else {
				stored, err = p.PublishInitialEvent(EventInitialRequest{InitialRequest: initial, OccasionID: "occasion", RunID: "run", InputRevision: 1, MetadataPath: "event/PGM.json", Inspection: EventOutputInspection{ID: "inspect", Duration: 1000, Size: 15, Width: 10, Height: 10, BitRate: 800, Container: "mp4", Codec: "h264"}})
			}
			if err != nil {
				t.Fatal(err)
			}
			q := qc.QCAssessment{ID: "qc", TargetArtifactID: "video", TargetChecksum: sum, ProfileReference: initial.ProfileReference, Outcome: qc.Passed, CreatedBy: "worker", CreatedAt: time.Now().UTC()}
			for _, k := range []qc.CheckKind{qc.CheckDecodable, qc.CheckChecksum, qc.CheckDuration, qc.CheckContainer, qc.CheckVideoCodec, qc.CheckAudioCodec, qc.CheckDimensions, qc.CheckFileSize} {
				actual := "measured"
				if k == qc.CheckDecodable {
					actual = string(qc.DecodeCompleted)
				}
				if k == qc.CheckChecksum {
					actual = sum
				}
				q.Checks = append(q.Checks, qc.Check{Kind: k, Actual: actual, Passed: true})
			}
			raw, err := json.Marshal(q)
			if err != nil {
				t.Fatal(err)
			}
			pair := ReplicaPair{Primary: primary, Replica: mirror, PrimaryID: "a", ReplicaID: "b", PrimaryDevice: "disk1", ReplicaDevice: "disk2", ReplicaRole: vocabulary.StorageArchiveMirror}
			s, _, err := pair.Review(stored.PackageID, path.Dir(stored.MetadataPath), "job", q.ID, digest(raw), raw)
			if err != nil {
				t.Fatal(err)
			}
			a := approval.Record{ID: "approve", Sequence: 2, ActorType: vocabulary.ActorHuman, ActorID: "operator", TargetID: s.PackageID, TargetDigest: s.Manifest, TargetRevision: s.Revision, Decision: vocabulary.ApprovalApproved, Reason: "review", Basis: []string{s.Key()}, OccurredAt: time.Now().UTC()}
			stop := errors.New("power loss after mirror replace")
			stale, oldApproval := s, a
			stale.Manifest = digest([]byte("older approved manifest at the same revision"))
			oldApproval.TargetDigest, oldApproval.Basis = stale.Manifest, []string{stale.Key()}
			if _, err := pair.CommitReplica(context.Background(), stale, oldApproval, raw); !errors.Is(err, archive.ErrCommitPrecondition) {
				t.Fatalf("stale digest at current revision accepted: %v", err)
			}
			if entries, err := mirror.ReadDir("."); err != nil || len(entries) != 0 {
				t.Fatal("stale digest wrote to replica", entries, err)
			}
			if _, err = pair.commitReplica(context.Background(), s, a, raw, func() error { return stop }); !errors.Is(err, stop) {
				t.Fatal(err)
			}
			r, _ := NewPublisher(mirror, mirror)
			m, err := r.Current(s.PackageID)
			if err != nil || m.State != archive.PackageCommitted {
				t.Fatal(m, err)
			}
			curr, err := p.Current(s.PackageID)
			if err != nil || curr.State != archive.PackageStored {
				t.Fatal(curr, err)
			}
			rev := RevisionRequest{PackageID: s.PackageID, BaseRevision: s.Revision, CreatedAt: time.Now().UTC()}
			if _, err = p.ReviseStored(rev); err == nil {
				t.Fatal("partial commit allowed a revision")
			}
			done, err := pair.CommitReplica(context.Background(), s, a, raw)
			if err != nil {
				t.Fatal(err)
			}
			replay, err := pair.CommitReplica(context.Background(), s, a, raw)
			if err != nil || !reflect.DeepEqual(done, replay) {
				t.Fatal(err)
			}
		})
	}
}
