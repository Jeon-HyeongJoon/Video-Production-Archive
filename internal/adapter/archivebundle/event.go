package archivebundle

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/transcription"
	"videoarchive/internal/core/vocabulary"
)

const eventManifestName = "event.json"

type eventReference struct {
	PackageID    string `json:"package_id"`
	MetadataFile string `json:"metadata_file"`
	Digest       string `json:"metadata_sha256"`
}

type eventManifest struct {
	Layout   archive.PackageLayoutVersion `json:"layout_version"`
	Revision uint64                       `json:"revision"`
	Occasion string                       `json:"occasion_id"`
	Channels []eventReference             `json:"channels"`
}

type EventOutputInspection struct {
	ID        string `json:"id"`
	Duration  int64  `json:"duration_millis"`
	Size      int64  `json:"size_bytes"`
	Container string `json:"container"`
	Codec     string `json:"video_codec"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	BitRate   int64  `json:"video_bitrate_bps"`
}

type eventFile struct {
	Kind   string `json:"kind"`
	Name   string `json:"path"`
	Digest string `json:"sha256"`
	Size   int64  `json:"size_bytes"`
}

type channelDocument struct {
	Preservation *PreservationReceipt `json:"preservation,omitempty"`
	Metadata
	Timeline      *organization.SourceTimeline     `json:"source_timeline,omitempty"`
	Quality       *transcription.QualityAssessment `json:"transcript_quality,omitempty"`
	SelfDigest    string                           `json:"manifest_digest,omitempty"`
	Schema        int                              `json:"schema_version"`
	State         archive.PackageState             `json:"state"`
	RunID         string                           `json:"archive_run_id"`
	InputRevision uint64                           `json:"input_revision"`
	Inspection    EventOutputInspection            `json:"output_inspection"`
	Files         []eventFile                      `json:"files"`
}

func directEventName(name string) bool {
	first, _, _ := strings.Cut(name, ".")
	// Check the first component independently for Windows device names with
	// extensions. The preview may add a collision suffix to an 80-rune label.
	return first != "" && len(name) <= 255 && !strings.HasPrefix(name, ".") && strings.TrimSpace(name) == name &&
		!strings.HasSuffix(name, ".") && !strings.ContainsAny(name, `<>:"/\|?*`) &&
		strings.IndexFunc(name, func(r rune) bool { return r < 32 }) < 0 &&
		(len(first) > 4 || archive.SafeWindowsFileStem(first) == first)
}

func validEventDirectory(dir string) bool {
	switch strings.ToLower(dir) {
	case "packages", "catalog", "staging", "archive-catalog.csv":
		return false
	}
	return directEventName(dir)
}

func eventTarget(target string) (dir, stem string, err error) {
	dir, file := path.Dir(target), path.Base(target)
	stem = strings.TrimSuffix(file, ".json")
	if !validEventDirectory(dir) || target != path.Join(dir, file) || !directEventName(file) || stem == file ||
		strings.EqualFold(file, eventManifestName) || strings.EqualFold(file, "metadata.json") || strings.EqualFold(file, "current.json") {
		return "", "", ErrLayoutPathMismatch
	}
	return dir, stem, nil
}

func readEventManifest(root *archive.StorageRoot, dir string) (eventManifest, string, error) {
	var event eventManifest
	raw, err := root.ReadFile(path.Join(dir, eventManifestName))
	if err != nil {
		return event, "", err
	}
	if json.Unmarshal(raw, &event) != nil || event.Layout != archive.PackageLayoutEventFolder || event.Revision == 0 || event.Occasion == "" || len(event.Channels) == 0 {
		return event, "", ErrInvalidRequest
	}
	names := map[string]bool{eventManifestName: true}
	ids := map[string]bool{}
	for _, ref := range event.Channels {
		name := strings.ToLower(ref.MetadataFile)
		if !directEventName(ref.MetadataFile) || !strings.HasSuffix(name, ".json") || names[name] || ref.PackageID == "" || ids[ref.PackageID] || !checksumPattern.MatchString(ref.Digest) {
			return event, "", ErrInvalidRequest
		}
		names[name], ids[ref.PackageID] = true, true
	}
	return event, digest(raw), nil
}

func (doc channelDocument) validate(dir, name string) error {
	qc := doc.Inspection
	stem := strings.TrimSuffix(name, path.Ext(name))
	if doc.Schema != 1 || doc.LayoutVersion != archive.PackageLayoutEventFolder || doc.Revision == 0 || !doc.State.Valid() ||
		doc.WorkspaceDriveID == "" || doc.DecisionID == "" || doc.ProfileReference == "" || !doc.Disposition.ProducesMedia() || doc.CreatedAt.IsZero() ||
		doc.RunID == "" || doc.InputRevision == 0 || doc.SelfDigest != "" || len(doc.Sources) == 0 ||
		qc.ID == "" || qc.Duration <= 0 || qc.Size <= 0 || qc.Width <= 0 || qc.Height <= 0 || qc.BitRate <= 0 || qc.Container == "" || qc.Codec == "" ||
		!directEventName(doc.VideoFileName) || doc.VideoFileName != stem+".mp4" || doc.VideoPath != path.Join(dir, doc.VideoFileName) {
		return ErrInvalidRequest
	}
	if doc.Disposition == vocabulary.OrganizationCompileSourceSequence {
		if doc.Timeline == nil || doc.Timeline.Validate() != nil || doc.Timeline.DecisionID != doc.DecisionID || len(doc.Timeline.Clips) != len(doc.Sources) {
			return ErrInvalidRequest
		}
		for i, clip := range doc.Timeline.Clips {
			if clip.OriginalAssetID != doc.Sources[i].OriginalAssetID {
				return ErrInvalidRequest
			}
		}
	}
	if (doc.TranscriptPath == "") != (doc.SubtitlePath == "") || (doc.TranscriptPath == "") != (doc.TranscriptTextPath == "") ||
		(doc.TranscriptPath != "" && (doc.Quality == nil || doc.Quality.Validate() != nil)) {
		return ErrInvalidRequest
	}
	ids := map[string]bool{}
	for _, source := range doc.Sources {
		if source.RelativePath == "" || normalizePath(source.RelativePath) != strings.ReplaceAll(source.RelativePath, "\\", "/") ||
			source.OriginalAssetID == "" || ids[source.OriginalAssetID] || source.OriginalName == "" || !checksumPattern.MatchString(source.Checksum) {
			return ErrInvalidRequest
		}
		ids[source.OriginalAssetID] = true
	}
	return nil
}

func (d channelDocument) asPackage(dir string, ref eventReference) Package {
	return Package{PackageID: d.PackageID, LayoutVersion: d.LayoutVersion, Revision: d.Revision, State: d.State, ManifestDigest: ref.Digest,
		ArchiveDate: d.ArchiveDate, MediaFolder: d.MediaFolder, DisplayName: d.DisplayName, VideoFileName: d.VideoFileName, VideoPath: d.VideoPath,
		TranscriptPath: d.TranscriptPath, TranscriptTextPath: d.TranscriptTextPath, SubtitlePath: d.SubtitlePath,
		MetadataPath: path.Join(dir, ref.MetadataFile), ManifestPath: path.Join(dir, eventManifestName)}
}

func readEventChannel(root *archive.StorageRoot, dir string, ref eventReference, seen map[string]bool, verifyFiles bool) (channelDocument, error) {
	var d channelDocument
	raw, err := root.ReadFile(path.Join(dir, ref.MetadataFile))
	if err != nil {
		return d, err
	}
	if digest(raw) != ref.Digest || json.Unmarshal(raw, &d) != nil || d.PackageID != ref.PackageID || d.validate(dir, ref.MetadataFile) != nil {
		return d, ErrInvalidRequest
	}
	roles := map[string]string{}
	for _, f := range d.Files {
		name := strings.ToLower(f.Name)
		if !directEventName(f.Name) || seen[name] || f.Kind == "" || f.Size < 0 || !checksumPattern.MatchString(f.Digest) {
			return d, ErrInvalidRequest
		}
		seen[name] = true
		if f.Kind == "VIDEO" && (f.Name != d.VideoFileName || f.Size != d.Inspection.Size) {
			return d, ErrInvalidRequest
		}
		if verifyFiles {
			size, hash, err := root.FileSHA256(path.Join(dir, f.Name))
			if err != nil || size != f.Size || hash != f.Digest {
				return d, errors.Join(ErrStoredFileMismatch, err)
			}
		}
		roles[path.Join(dir, f.Name)] = f.Kind
	}
	if roles[d.VideoPath] != "VIDEO" {
		return d, ErrInvalidRequest
	}
	for kind, file := range map[string]string{"TRANSCRIPT": d.TranscriptPath, "TRANSCRIPT_TEXT": d.TranscriptTextPath, "SUBTITLE": d.SubtitlePath} {
		if file != "" && roles[file] != kind {
			return d, ErrInvalidRequest
		}
	}
	return d, nil
}

type StoredEventChannel struct {
	Package  Package
	Metadata Metadata
}

func InspectEventFolder(root *archive.StorageRoot, dir string) ([]StoredEventChannel, error) {
	return inspectEventChannels(root, dir, "")
}

// InspectEventChannel checks ownership across channel documents and hashes
// only this package's files when a catalog publication updates one row.
func InspectEventChannel(root *archive.StorageRoot, dir, packageID string) (StoredEventChannel, error) {
	channels, err := inspectEventChannels(root, dir, packageID)
	if err != nil {
		return StoredEventChannel{}, err
	}
	for _, c := range channels {
		if c.Package.PackageID == packageID {
			return c, nil
		}
	}
	return StoredEventChannel{}, ErrInvalidRequest
}

func inspectEventChannels(root *archive.StorageRoot, dir, packageID string) ([]StoredEventChannel, error) {
	if pending, err := root.Exists(path.Join(eventJournal(dir), "pending")); err != nil || pending {
		return nil, errors.Join(ErrPackageState, err)
	}
	event, _, err := readEventManifest(root, dir)
	if err != nil {
		return nil, err
	}
	entries, err := root.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, entry := range entries {
		name := strings.ToLower(entry.Name())
		if names[name] {
			return nil, fmt.Errorf("%w: conflicting filename %s", ErrInvalidRequest, entry.Name())
		}
		names[name] = true
	}
	seen := event.reservedNames()
	var channels []StoredEventChannel
	var invalid error
	for _, ref := range event.Channels {
		d, err := readEventChannel(root, dir, ref, seen, packageID == "" || packageID == ref.PackageID)
		if err != nil {
			invalid = errors.Join(invalid, fmt.Errorf("%w: %s", err, ref.MetadataFile))
			continue
		}
		channels = append(channels, StoredEventChannel{d.asPackage(dir, ref), d.Metadata})
	}
	return channels, invalid
}

func (e eventManifest) reservedNames() map[string]bool {
	names := map[string]bool{eventManifestName: true}
	for _, ref := range e.Channels {
		names[strings.ToLower(ref.MetadataFile)] = true
	}
	return names
}
