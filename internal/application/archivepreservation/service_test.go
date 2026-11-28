package archivepreservation_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/archivecatalog"
	"videoarchive/internal/adapter/httpcontrol"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/application/archivepreservation"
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

type catalogReader struct{ httpcontrol.CatalogReader }
type workspaceReader struct {
	httpcontrol.ArchiveWorkspaceReader
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func assertOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func mustFail(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("unexpected success")
	}
}
func root(t *testing.T, dir string) *archive.StorageRoot {
	t.Helper()
	r, err := archive.OpenStorageRoot(dir)
	assertOK(t, err)
	t.Cleanup(func() { r.Close() })
	return r
}

type sample struct {
	s               archivepreservation.Service
	sel             archivepreservation.Selection
	primary, mirror *archive.StorageRoot
	publisher       *archivebundle.Publisher
	stored          archivebundle.Package
	qcBytes         []byte
	revision        archivebundle.RevisionRequest
}

func fixture(t *testing.T, layout archive.PackageLayoutVersion) sample {
	t.Helper()
	srcDir, primaryDir, mirrorDir := t.TempDir(), t.TempDir(), t.TempDir()
	src, primary, mirror := root(t, srcDir), root(t, primaryDir), root(t, mirrorDir)
	video := []byte("selected video")
	assertOK(t, src.WriteFile("input.mp4", video, 0600))
	pub, err := archivebundle.NewPublisher(src, primary)
	assertOK(t, err)
	now := time.Date(2026, 11, 25, 9, 30, 0, 0, time.UTC)
	request := archivebundle.InitialRequest{LayoutVersion: layout, PackageID: "VP-20261125-TEST", WorkspaceDriveID: "source-volume", DecisionID: "decision", MediaFolder: "clip",
		Disposition: vocabulary.OrganizationAsIs, ProfileReference: "archive-1080p-6mbps@v1", Sources: []archivebundle.SourceReference{{OriginalAssetID: "asset", OriginalName: "input.mp4", RelativePath: "input.mp4", Checksum: digest(video)}},
		Video: archivebundle.FileSource{Root: archivebundle.RootSource, Path: "input.mp4", Checksum: digest(video)}, CreatedAt: now}
	var published archivebundle.Package
	if layout == archive.PackageLayoutEventFolder {
		event := archivebundle.EventInitialRequest{InitialRequest: request, OccasionID: "occasion", MetadataPath: "event/PGM.json", RunID: "run", InputRevision: 1,
			Inspection: archivebundle.EventOutputInspection{ID: "inspection", Duration: 1000, Size: int64(len(video)), Container: "mp4", Codec: "h264", Width: 16, Height: 16, BitRate: 8000}}
		published, err = pub.PublishInitialEvent(event)
		assertOK(t, err)
		event.PackageID = "VP-20261125-SIBLING"
		event.MetadataPath = "event/CAM.json"
		_, err = pub.PublishInitialEvent(event)
		assertOK(t, err)
		mirrorPub, err := archivebundle.NewPublisher(src, mirror)
		assertOK(t, err)
		_, err = mirrorPub.PublishInitialEvent(event)
		assertOK(t, err)
	} else {
		published, err = pub.PublishInitialCompact(request)
		assertOK(t, err)
	}
	assertOK(t, primary.MkdirAll("staging", 0700))
	assess := qc.QCAssessment{ID: "QC-1", TargetArtifactID: "video", TargetChecksum: digest(video), ProfileReference: request.ProfileReference, SourceInspectionID: "inspection", Outcome: qc.Passed, CreatedBy: "worker", CreatedAt: now}
	for _, k := range []qc.CheckKind{qc.CheckDecodable, qc.CheckChecksum, qc.CheckFileSize, qc.CheckContainer, qc.CheckVideoCodec, qc.CheckAudioCodec, qc.CheckDimensions, qc.CheckDuration} {
		actual := "observed"
		if k == qc.CheckDecodable {
			actual = string(qc.DecodeCompleted)
		}
		if k == qc.CheckChecksum {
			actual = digest(video)
		}
		assess.Checks = append(assess.Checks, qc.Check{Kind: k, Passed: true, Actual: actual, Expected: actual})
	}
	data, err := json.Marshal(assess)
	assertOK(t, err)
	assertOK(t, primary.WriteFile("staging/qc.json", data, 0600))
	store, err := sqlitecommand.Open(filepath.Join(t.TempDir(), "command.db"))
	assertOK(t, err)
	t.Cleanup(func() { store.Close() })
	state := job.State{ID: "job", Revision: 3, TemplateName: "archive-intake-as-is", TargetTitle: "input", CurrentStepID: "organize"}
	step := func(id string, op execution.Operation, out execution.StepOutput) job.Step {
		return job.Step{Workflow: workflow.Step{ID: id, State: workflow.Completed}, ExecutionSpec: &execution.StepExecutionSpec{Operation: op, Digest: "persisted-" + id}, OutputRecord: &execution.StepOutputRecord{WorkerID: "worker", SpecDigest: "persisted-" + id, Outputs: []execution.StepOutput{out}}}
	}
	state.Steps = []job.Step{step("qc", execution.OperationQCRendition, execution.StepOutput{ID: assess.ID, Kind: execution.OutputQCAssessment, StorageID: "primary", RelativePath: "staging/qc.json", Checksum: digest(data)}), step("organize", execution.OperationOrganizeMedia, execution.StepOutput{ID: request.PackageID, Kind: execution.OutputOrganizedMedia, StorageID: "primary", RelativePath: published.MetadataPath})}
	state.Steps[1].ExecutionSpec.Inputs = []execution.InputReference{{Kind: execution.OutputRendition, ArtifactID: "video", OriginalAssetID: "asset"}}
	state.Steps[1].ExecutionSpec.Outputs = []execution.OutputTarget{{ID: request.PackageID, OriginalAssetID: "asset"}}
	b, err := json.Marshal(state)
	assertOK(t, err)
	assertOK(t, store.Seed(context.Background(), command.Snapshot{TargetID: state.ID, Revision: state.Revision, State: b}))
	service := archivepreservation.Service{Store: store, Storages: []storage.Topology{{StorageID: "primary", Role: vocabulary.StorageArchivePrimary, Root: primaryDir, PhysicalDeviceID: "registered-A", VolumeID: "A"}, {StorageID: "mirror", Role: vocabulary.StorageArchiveMirror, Root: mirrorDir, PhysicalDeviceID: "registered-B", VolumeID: "B"}}, Device: func(r *archive.StorageRoot) (string, error) {
		if r.Overlaps(primary) {
			return "observed-disk-A", nil
		}
		return "observed-disk-B", nil
	}}
	source := func(name, content string) archivebundle.FileSource {
		file := "staging/" + name
		assertOK(t, primary.WriteFile(file, []byte(content), 0600))
		return archivebundle.FileSource{Root: archivebundle.RootArchive, Path: file, Checksum: digest([]byte(content))}
	}
	rev := archivebundle.RevisionRequest{BaseRevision: 1, PackageID: published.PackageID, CreatedAt: now.Add(time.Hour), ExpectedMetadataPath: published.MetadataPath,
		Transcript: source("transcript.json", `{"content":{"language":"ko","segments":[{"sequence":1,"end_millis":1000,"text":"행사"}]}}`), TranscriptText: source("transcript.txt", "행사"), Subtitle: source("subtitle.srt", "1\n00:00:00,000 --> 00:00:01,000\n행사\n")}
	return sample{service, archivepreservation.Selection{JobID: state.ID, PackageID: request.PackageID, QCID: assess.ID, PrimaryID: "primary", ReplicaID: "mirror"}, primary, mirror, pub, published, data, rev}
}

func browserApproval(t *testing.T, s *archivepreservation.Service, key string) {
	t.Helper()
	h, err := httpcontrol.New(httpcontrol.Configuration{Preservation: s, Access: security.AccessConfig{Mode: security.AuthDisabled, AllowedNetworks: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}, AllowedOrigins: []string{"http://test"}, Catalog: catalogReader{}, ArchiveWorkspace: workspaceReader{}, Notifications: http.NotFoundHandler(), Version: "test"})
	assertOK(t, err)
	call := func(method, location, body, csrf string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, location, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:9090"
		r.Header.Set("Origin", "http://test")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", csrf)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	page := call("GET", "/archive-commit/"+key, "", "", nil)
	if page.Code != 200 || !strings.Contains(page.Body.String(), key) {
		t.Fatal(page.Code, page.Body.String())
	}
	resp := call("GET", "/api/v1/session", "", "", nil).Result()
	defer resp.Body.Close()
	token := resp.Cookies()[0]
	if call("POST", "/api/v1/archive-commit/"+key+"/approval", `{"reason":"reviewed"}`, "", nil).Code != 403 {
		t.Fatal("missing CSRF accepted")
	}
	r := call("POST", "/api/v1/archive-commit/"+key+"/approval", `{"reason":"reviewed"}`, token.Value, token)
	if r.Code != 200 {
		t.Fatalf("approval %d %s", r.Code, r.Body.String())
	}
}

// Requirement: ARC-031
func TestReviewedReplicaCommitRevalidatesBothCopiesAndResumes(t *testing.T) {
	for _, layout := range []archive.PackageLayoutVersion{archive.PackageLayoutCompactResultFolder, archive.PackageLayoutEventFolder} {
		t.Run(map[archive.PackageLayoutVersion]string{3: "compact", 4: "event"}[layout], func(t *testing.T) {
			f := fixture(t, layout)
			ctx := context.Background()
			alias := f.s
			alias.Device = func(*archive.StorageRoot) (string, error) { return "same-disk", nil }
			_, err := alias.Prepare(f.sel)
			mustFail(t, err)
			c, err := f.s.Prepare(f.sel)
			assertOK(t, err)
			_, err = f.s.Apply(ctx, c.Spec.Key())
			mustFail(t, err)
			browserApproval(t, &f.s, c.Spec.Key())
			revised, err := f.publisher.ReviseStored(f.revision)
			assertOK(t, err)
			_, err = f.s.Apply(ctx, c.Spec.Key())
			mustFail(t, err)
			if ok, _ := f.mirror.Exists(revised.VideoPath); ok {
				t.Fatal("stale approval copied the selected channel")
			}
			c, err = f.s.Prepare(f.sel)
			assertOK(t, err)
			assertOK(t, f.primary.WriteFile("staging/qc.json", []byte("changed"), 0600))
			_, err = f.s.Approve(c.Spec.Key(), "reviewed", security.Principal{ID: "H", ActorType: vocabulary.ActorHuman, Role: security.Operator})
			mustFail(t, err)
			assertOK(t, f.primary.WriteFile("staging/qc.json", f.qcBytes, 0600))
			browserApproval(t, &f.s, c.Spec.Key())
			var metadata archivebundle.Metadata
			document, err := f.primary.ReadFile(revised.MetadataPath)
			assertOK(t, err)
			assertOK(t, json.Unmarshal(document, &metadata))
			row, err := archivecatalog.PackageRowFrom(metadata, revised)
			assertOK(t, err)
			catalog, err := archivecatalog.NewPublisher(f.primary)
			assertOK(t, err)
			_, err = catalog.PublishPackageRowsMerged([]archivecatalog.PackageRow{row}, "archive-catalog.csv.partial", "archive-catalog.csv")
			assertOK(t, err)
			beforeCSV, err := f.primary.ReadFile("archive-catalog.csv")
			assertOK(t, err)
			before, _ := f.mirror.ReadFile("event/CAM.json")
			// Interrupt the assembled workflow after both package projections
			// have advanced. The original approval and bytes survive a new service.
			assertOK(t, f.primary.WriteFile("archive-catalog.csv", []byte("incomplete CSV"), 0600))
			_, err = f.s.Apply(ctx, c.Spec.Key())
			mustFail(t, err)
			unsettled, err := f.s.Card(c.Spec.Key())
			assertOK(t, err)
			if unsettled.Receipt != nil {
				t.Fatal("success recorded before catalog publication")
			}
			assertOK(t, f.primary.WriteFile("archive-catalog.csv", beforeCSV, 0600))
			restarted := f.s
			completed, err := restarted.Apply(ctx, c.Spec.Key())
			assertOK(t, err)
			projected, err := f.s.Store.(*sqlitecommand.Store).PackageState(ctx, c.Spec.Primary, c.Spec.PackageID)
			assertOK(t, err)
			if projected != archive.PackageCommitted {
				t.Fatal("workspace reports stale package state", projected)
			}
			again, err := restarted.Apply(ctx, c.Spec.Key())
			assertOK(t, err)
			if !reflect.DeepEqual(completed, again) || completed.Approval.TargetDigest != revised.ManifestDigest || len(completed.Receipt.Evidence.Copies) != 2 {
				t.Fatal("approval or receipt changed on replay")
			}
			for _, r := range []*archive.StorageRoot{f.primary, f.mirror} {
				p, err := archivebundle.NewPublisher(r, r)
				assertOK(t, err)
				current, err := p.Current(f.sel.PackageID)
				assertOK(t, err)
				if current.State != archive.PackageCommitted || current.ManifestDigest != completed.CommittedManifest || current.Revision != completed.CommittedRevision || current.Revision != revised.Revision+map[archive.PackageLayoutVersion]uint64{3: 0, 4: 1}[layout] {
					t.Fatal(current)
				}
				data, err := r.ReadFile("archive-catalog.csv")
				assertOK(t, err)
				if !bytes.Contains(data, []byte("COMMITTED")) || !bytes.Contains(data, []byte(current.ManifestDigest)) {
					t.Fatal("catalog differs from current")
				}
				reconciler, err := archivecatalog.NewReconciler(r)
				assertOK(t, err)
				v, err := reconciler.Verify()
				assertOK(t, err)
				matches := 0
				for _, entry := range v.Entries {
					if entry.PackageID == c.Spec.PackageID && entry.State == archivecatalog.ConsistencyCurrent && entry.ResultFolder == c.Spec.Directory {
						matches++
					}
				}
				if matches != 1 {
					t.Fatal("catalog reconciliation did not find the committed package", v.Entries)
				}
			}
			if layout == archive.PackageLayoutEventFolder {
				after, err := f.mirror.ReadFile("event/CAM.json")
				assertOK(t, err)
				if !bytes.Equal(before, after) {
					t.Fatal("sibling changed")
				}
			}
			t.Logf("approved_revision=%d manifest=%s qc_sha256=%s approval_sequence=%d copies=%d committed_revision=%d committed_sha256=%s", completed.Spec.Revision, completed.Spec.Manifest, completed.Spec.QCDigest, completed.Approval.Sequence, len(completed.Receipt.Evidence.Copies), completed.CommittedRevision, completed.CommittedManifest)
			subtitle, err := f.mirror.ReadFile(revised.SubtitlePath)
			assertOK(t, err)
			assertOK(t, f.mirror.WriteFile(revised.SubtitlePath, []byte("damaged"), 0600))
			_, err = restarted.Apply(ctx, c.Spec.Key())
			mustFail(t, err)
			assertOK(t, f.mirror.WriteFile(revised.SubtitlePath, subtitle, 0600))
			_, err = restarted.Apply(ctx, c.Spec.Key())
			assertOK(t, err)
		})
	}
}
