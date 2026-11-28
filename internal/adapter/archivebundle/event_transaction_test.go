package archivebundle

import (
	"errors"
	"path"
	"testing"
	"time"

	"videoarchive/internal/core/archive"
)

// Requirement: ARC-028
func TestEventPublicationResumesAfterEachPublicRenameBoundary(t *testing.T) {
	for _, boundary := range []string{"initial manifest", "PGM.transcript.json", "PGM.txt", "PGM.srt", "PGM.json", eventManifestName} {
		t.Run(boundary, func(t *testing.T) {
			p, src, dest, sum, _, _ := publisherFixture(t)
			const dir = "391216-행사"
			r := EventInitialRequest{
				InitialRequest: compactInitialRequest("VP-20261125-RECOVER", "decision", sum, []SourceReference{{OriginalAssetID: "asset", OriginalName: "event.mov", RelativePath: "recordings/event.mov", Checksum: sum}}),
				MetadataPath:   path.Join(dir, "PGM.json"), OccasionID: "OCC", RunID: "RUN", InputRevision: 1,
				Inspection: EventOutputInspection{ID: "inspection", Size: int64(len("immutable-video")), Duration: 1200, Container: "mp4", Codec: "h264", Width: 1920, Height: 1080, BitRate: 6123456}}
			r.LayoutVersion = archive.PackageLayoutEventFolder
			sibling := r
			sibling.PackageID = "VP-20261125-SIBLING"
			sibling.MetadataPath = path.Join(dir, "PGM-2.json")
			other, err := p.PublishInitialEvent(sibling)
			if err != nil {
				t.Fatal(err)
			}
			stop := errors.New("injected process interruption")
			interrupt := func(name string) func(string) error {
				return func(file string) error {
					if file == name {
						return stop
					}
					return nil
				}
			}
			if boundary == "initial manifest" {
				p.beforeEventReplace = interrupt(eventManifestName)
				if _, err := p.PublishInitialEvent(r); !errors.Is(err, stop) {
					t.Fatal("initial write did not stop", err)
				}
				p, err = NewPublisher(src, dest)
				if err != nil {
					t.Fatal(err)
				}
				collision := r
				collision.MetadataPath = "elsewhere/PGM.json"
				if _, err := p.PublishInitialEvent(collision); !errors.Is(err, ErrPackageExists) {
					t.Fatal("pending package ID was relocated", err)
				}
			}
			initial, err := p.PublishInitialEvent(r)
			if err != nil {
				t.Fatal(err)
			}
			conflict := r
			conflict.PackageID = "VP-20261125-CASE"
			conflict.MetadataPath = path.Join(dir, "pgm.json")
			if _, err := p.PublishInitialEvent(conflict); !errors.Is(err, ErrPackageExists) {
				t.Fatal("case collision replaced package", err)
			}
			revision := RevisionRequest{PackageID: r.PackageID, ExpectedMetadataPath: r.MetadataPath, BaseRevision: initial.Revision, CreatedAt: r.CreatedAt.Add(time.Hour)}
			write := func(file, content string) FileSource {
				t.Helper()
				if err := dest.WriteFile(file, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
				return FileSource{Root: RootArchive, Path: file, Checksum: fixtureDigest(content)}
			}
			revision.Transcript = write("staging/transcript.json", `{"content":{"language":"ko","segments":[{"sequence":1,"end_millis":1000,"text":"행사"}]}}`)
			revision.TranscriptText = write("staging/transcript.txt", "행사\n")
			revision.Subtitle = write("staging/subtitle.srt", "1\n00:00:00,000 --> 00:00:01,000\n행사\n")
			if boundary != "initial manifest" {
				p.beforeEventReplace = interrupt(boundary)
				if _, err := p.ReviseStored(revision); !errors.Is(err, stop) {
					t.Fatal("revision did not stop", err)
				}
				if _, err := InspectEventFolder(dest, dir); err == nil {
					t.Fatal("unfinished channel reported as current")
				}
				p, err = NewPublisher(src, dest)
				if err != nil {
					t.Fatal(err)
				}
			}
			published, err := p.ReviseStored(revision)
			if err != nil {
				t.Fatal(err)
			}
			revision.CreatedAt = revision.CreatedAt.Add(time.Hour)
			replay, err := p.ReviseStored(revision)
			if err != nil || replay.Revision != 2 || replay.ManifestDigest != published.ManifestDigest {
				t.Fatal("retry altered revision", replay, err)
			}
			for file, expected := range map[string]string{other.MetadataPath: other.ManifestDigest, other.VideoPath: sum, published.VideoPath: sum, published.SubtitlePath: revision.Subtitle.Checksum, published.TranscriptTextPath: revision.TranscriptText.Checksum, published.TranscriptPath: revision.Transcript.Checksum} {
				_, hash, err := dest.FileSHA256(file)
				if err != nil || hash != expected {
					t.Fatalf("unexpected %s: %s, %v", file, hash, err)
				}
			}
			channels, err := InspectEventFolder(dest, dir)
			if err != nil || len(channels) != 2 {
				t.Fatal(channels, err)
			}
			event, _, err := readEventManifest(dest, dir)
			if err != nil || event.Revision != 3 {
				t.Fatal("duplicate event revision", event, err)
			}
		})
	}
}
