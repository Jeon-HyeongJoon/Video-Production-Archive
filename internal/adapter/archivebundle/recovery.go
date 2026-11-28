package archivebundle

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"videoarchive/internal/core/archive"
)

// RecoveryPublication contains the evidence actually present on the destination.
// A package revision marker is preserved separately from Control command Events.
type RecoveryPublication struct {
	Metadata
	State          archive.PackageState `json:"state"`
	MetadataPath   string               `json:"metadata_path"`
	MetadataSHA256 string               `json:"metadata_sha256"`
	// A preservation confirmation retains the identity of the channel or
	// compact document that the producing Job originally published.
	StoredMetadataSHA256 string                     `json:"stored_metadata_sha256,omitempty"`
	OccasionID           string                     `json:"occasion_id,omitempty"`
	Documents            map[string]json.RawMessage `json:"documents"`
	RevisionManifests    map[string]string          `json:"revision_manifests,omitempty"`
	Files                []CompactFile              `json:"verified_files"`
	RevisionEvents       []json.RawMessage          `json:"revision_events,omitempty"`
}

// ReadRecoveryPublications discovers packages independently of the rebuildable
// root catalog. Only the legacy packages tree has nested package directories.
func ReadRecoveryPublications(ctx context.Context, root *archive.StorageRoot) ([]RecoveryPublication, error) {
	var result []RecoveryPublication
	directories := map[string]string{}
	markers := map[string]string{}
	var walk func(string, int) error
	walk = func(dir string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := root.ReadDir(dir)
		if err != nil {
			return err
		}
		directories[dir] = recoveryListing(entries)
		marker := ""
		var dirs []string
		var unclaimedMedia bool
		for _, e := range entries {
			name := e.Name()
			if dir == "." {
				switch name {
				case ".archive-locks", ".archive-receipts", "staging", "catalog":
					continue
				}
			}
			if e.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
				return fmt.Errorf("unsafe archive entry %s", path.Join(dir, name))
			}
			if e.IsDir() {
				dirs = append(dirs, path.Join(dir, name))
				continue
			}
			switch name {
			case CompactPackageDocumentName, "current.json", eventManifestName:
				if marker != "" {
					return fmt.Errorf("conflicting recovery documents in %s", dir)
				}
				marker = name
			}
			if strings.EqualFold(path.Ext(name), ".mp4") || name == "metadata.json" || name == "manifest-sha256.txt" {
				unclaimedMedia = true
			}
		}
		if marker != "" {
			file := path.Join(dir, marker)
			_, hash, err := root.FileSHA256(file)
			if err != nil {
				return err
			}
			markers[file] = hash
			var records []RecoveryPublication
			switch marker {
			case CompactPackageDocumentName:
				if depth != 1 {
					return ErrInvalidRequest
				}
				rec, err := readCompactPublication(root, dir)
				if err != nil {
					return err
				}
				records = append(records, rec)
			case eventManifestName:
				if depth != 1 {
					return ErrInvalidRequest
				}
				records, err = readEventPublications(root, dir, entries)
				if err != nil {
					return err
				}
			case "current.json":
				rec, err := readManifestPublication(root, dir)
				if err != nil {
					return err
				}
				records = append(records, rec)
			}
			for _, r := range records {
				if _, err := normalizeSources(r.Sources); err != nil || len(r.Sources) == 0 || !packageIDPattern.MatchString(r.PackageID) || r.DecisionID == "" || !r.State.Valid() {
					return ErrInvalidRequest
				}
			}
			result = append(result, records...)
			return nil
		}
		if unclaimedMedia || strings.HasPrefix(path.Base(dir), "VP-") {
			return fmt.Errorf("missing recovery document in %s", dir)
		}
		for _, child := range dirs {
			if depth >= 1 && !(dir == "packages" || strings.HasPrefix(dir, "packages/")) {
				continue
			}
			if depth >= 5 {
				return fmt.Errorf("unrecognized package directory %s", child)
			}
			if err := walk(child, depth+1); err != nil {
				return fmt.Errorf("%s: %w", child, err)
			}
		}
		return nil
	}
	if err := walk(".", 0); err != nil {
		return nil, err
	}
	for dir, initial := range directories {
		entries, err := root.ReadDir(dir)
		if err != nil || recoveryListing(entries) != initial {
			return nil, fmt.Errorf("archive directory changed at %s: %w", dir, errors.Join(ErrPackageState, err))
		}
	}
	for file, initial := range markers {
		_, hash, err := root.FileSHA256(file)
		if err != nil || hash != initial {
			return nil, fmt.Errorf("publication changed at %s: %w", file, errors.Join(ErrPackageState, err))
		}
	}
	slices.SortFunc(result, func(a, b RecoveryPublication) int { return strings.Compare(a.PackageID, b.PackageID) })
	for i := 1; i < len(result); i++ {
		if result[i-1].PackageID == result[i].PackageID {
			return nil, fmt.Errorf("duplicate package ID %s", result[i].PackageID)
		}
	}
	if len(result) == 0 {
		return nil, errors.New("destination contains no published packages")
	}
	return result, nil
}

func recoveryListing(entries []fs.DirEntry) string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name()+"\x00"+e.Type().String())
	}
	slices.Sort(names)
	return strings.Join(names, "\x00")
}

func readCompactPublication(root *archive.StorageRoot, dir string) (RecoveryPublication, error) {
	raw, err := root.ReadFile(path.Join(dir, CompactPackageDocumentName))
	if err != nil {
		return RecoveryPublication{}, err
	}
	doc, err := decodeCompactDocument(raw)
	if err != nil {
		return RecoveryPublication{}, err
	}
	pkg, err := doc.inspectFiles(root, dir, dir)
	if err != nil {
		return RecoveryPublication{}, err
	}
	r := RecoveryPublication{Metadata: doc.Metadata, State: doc.State, MetadataPath: pkg.MetadataPath, MetadataSHA256: digest(raw), Documents: map[string]json.RawMessage{pkg.MetadataPath: raw}}
	if doc.State == archive.PackageCommitted {
		stored := doc
		stored.State = archive.PackageStored
		stored.Preservation = nil
		original, err := encodeCompactDocument(stored)
		if err != nil {
			return RecoveryPublication{}, err
		}
		r.StoredMetadataSHA256 = digest(original)
	}
	for _, f := range doc.Revisions[len(doc.Revisions)-1].Files {
		if !f.Embedded {
			r.Files = append(r.Files, CompactFile{Path: path.Join(dir, f.Path), Checksum: f.Checksum, Size: f.Size})
		}
	}

	return r, nil
}

func readEventPublications(root *archive.StorageRoot, dir string, entries []fs.DirEntry) ([]RecoveryPublication, error) {
	var records []RecoveryPublication
	// The shared reader verifies the channel set, names, all bytes and
	// any unfinished publication intent before exposing the channels.
	channels, err := InspectEventFolder(root, dir)
	if err != nil {
		return nil, err
	}
	event, _, err := readEventManifest(root, dir)
	if err != nil {
		return nil, err
	}
	if len(channels) != len(event.Channels) {
		return nil, ErrPackageState
	}
	seen := event.reservedNames()
	for i, ref := range event.Channels {
		channel := channels[i].Package
		if channel.PackageID != ref.PackageID || channel.ManifestDigest != ref.Digest {
			return nil, ErrPackageState
		}
		file := path.Join(dir, ref.MetadataFile)
		raw, err := root.ReadFile(file)
		var doc channelDocument
		if err != nil || digest(raw) != ref.Digest || json.Unmarshal(raw, &doc) != nil {
			return nil, errors.Join(ErrStoredFileMismatch, err)
		}
		r := RecoveryPublication{Metadata: doc.Metadata, State: doc.State, MetadataPath: file, MetadataSHA256: ref.Digest, OccasionID: event.Occasion, Documents: map[string]json.RawMessage{file: raw}}
		if doc.Preservation != nil {
			_, hash, err := approvedChannel(doc)
			if err != nil || hash != doc.Preservation.Spec.Document || archive.ValidateCommit(doc.Preservation.Evidence) != nil {
				return nil, ErrPackageState
			}
			r.StoredMetadataSHA256 = hash
		}
		for _, f := range doc.Files {
			seen[strings.ToLower(f.Name)] = true
			r.Files = append(r.Files, CompactFile{Path: path.Join(dir, f.Name), Size: f.Size, Checksum: f.Digest})
			if f.Kind == "TRANSCRIPT" {
				if err := r.keepTranscript(root, path.Join(dir, f.Name), f.Digest); err != nil {
					return nil, err
				}
			}
		}
		records = append(records, r)
	}
	for _, e := range entries {
		if strings.EqualFold(path.Ext(e.Name()), ".mp4") && !seen[strings.ToLower(e.Name())] {
			return nil, fmt.Errorf("unclaimed video %s", path.Join(dir, e.Name()))
		}
	}

	return records, nil
}

func readManifestPublication(root *archive.StorageRoot, dir string) (RecoveryPublication, error) {
	var r RecoveryPublication
	raw, err := root.ReadFile(path.Join(dir, "current.json"))
	if err != nil {
		return r, err
	}
	var cur currentDocument
	if json.Unmarshal(raw, &cur) != nil || cur.Revision == 0 || !cur.State.Valid() || !checksumPattern.MatchString(cur.ManifestDigest) {
		return r, ErrInvalidRequest
	}
	v1 := cur.LayoutVersion <= archive.PackageLayoutDateRevisionTree
	if v1 {
		canonical, err := archive.PackageDirectory(cur.PackageID)
		if err != nil || (dir != canonical && dir != path.Join("packages", cur.PackageID)) {
			return r, ErrInvalidRequest
		}
	} else if cur.LayoutVersion != FlatLayoutVersion || path.Dir(dir) != "." {
		return r, ErrInvalidRequest
	}
	r.Documents = map[string]json.RawMessage{path.Join(dir, "current.json"): raw}
	r.RevisionManifests = make(map[string]string)
	// v1 retains each revision in a directory. v2 keeps the payloads under
	// .rNNNNNN names and shares the immutable video across revisions.
	for rev := uint64(1); rev <= cur.Revision; rev++ {
		base := dir
		if v1 {
			base = path.Join(dir, "revisions", fmt.Sprintf("%06d", rev))
		}
		resolve := func(name string) string {
			if !v1 && rev < cur.Revision {
				return path.Join(dir, revisionFileName(rev, name))
			}
			return path.Join(base, name)
		}
		file := resolve("metadata.json")
		raw, err := root.ReadFile(file)
		if err != nil {
			return r, err
		}
		var m Metadata
		if json.Unmarshal(raw, &m) != nil || m.PackageID != cur.PackageID || m.Revision != rev || m.VideoFileName != path.Base(m.VideoFileName) || m.VideoPath != path.Join(base, m.VideoFileName) || (!v1 && m.LayoutVersion != FlatLayoutVersion) || (v1 && m.LayoutVersion > archive.PackageLayoutDateRevisionTree) {
			return r, ErrInvalidRequest
		}
		r.Documents[file] = raw
		manifest, err := root.ReadFile(resolve("manifest-sha256.txt"))
		if err != nil || (rev == cur.Revision && digest(manifest) != cur.ManifestDigest) {
			return r, errors.Join(ErrStoredFileMismatch, err)
		}
		r.RevisionManifests[resolve("manifest-sha256.txt")] = string(manifest)
		checks := map[string]string{}
		for _, line := range strings.Split(strings.TrimSuffix(string(manifest), "\n"), "\n") {
			hash, name, ok := strings.Cut(line, "  ")
			if !ok || !checksumPattern.MatchString(hash) || name != path.Base(name) || strings.ContainsAny(name, `\:`) || strings.HasPrefix(name, ".") || name == "" || checks[name] != "" {
				return r, ErrInvalidRequest
			}
			target := resolve(name)
			if name == m.VideoFileName {
				target = m.VideoPath
			}
			size, actual, err := root.FileSHA256(target)
			if err != nil || actual != hash {
				return r, fmt.Errorf("%s: %w", target, errors.Join(ErrStoredFileMismatch, err))
			}
			checks[name] = hash
			if rev == cur.Revision {
				r.Files = append(r.Files, CompactFile{Path: target, Size: size, Checksum: hash})
			}
		}
		for _, required := range []string{m.VideoFileName, "events.jsonl", "files.csv", "metadata.json", "README.md"} {
			if checks[required] == "" {
				return r, ErrInvalidRequest
			}
		}
		for _, file := range []string{m.TranscriptPath, m.TranscriptTextPath, m.SubtitlePath} {
			if file != "" && (path.Dir(file) != base || checks[path.Base(file)] == "") {
				return r, ErrInvalidRequest
			}
		}
		if m.TranscriptPath != "" {
			name := path.Base(m.TranscriptPath)
			if err := r.keepTranscript(root, resolve(name), checks[name]); err != nil {
				return r, err
			}
		}
		if digest(raw) != checks["metadata.json"] {
			return r, ErrStoredFileMismatch
		}
		fileList, err := root.ReadFile(resolve("files.csv"))
		if err != nil || digest(fileList) != checks["files.csv"] || !matchesRecoveryFileList(fileList, checks) {
			return r, errors.Join(ErrInvalidRequest, err)
		}
		if !v1 {
			csv, err := root.ReadFile(resolve("video-info.csv"))
			if err != nil || m.VideoInfoPath != path.Join(dir, "video-info.csv") || digest(csv) != checks["video-info.csv"] || verifyVideoInfo(m, csv) != nil {
				return r, errors.Join(ErrInvalidRequest, err)
			}
			if rev == cur.Revision {
				// The public projection and the immutable revision used for
				// retries must name the same bytes.
				checks["manifest-sha256.txt"] = cur.ManifestDigest
				for name, want := range checks {
					if name == m.VideoFileName {
						continue
					}
					file := path.Join(dir, revisionFileName(rev, name))
					_, hash, err := root.FileSHA256(file)
					if err != nil || hash != want {
						return r, fmt.Errorf("%s: %w", file, errors.Join(ErrStoredFileMismatch, err))
					}
				}
			}
		}
		events, err := root.ReadFile(resolve("events.jsonl"))
		if err != nil || digest(events) != checks["events.jsonl"] {
			return r, errors.Join(ErrStoredFileMismatch, err)
		}
		if v1 || rev == cur.Revision {
			for _, line := range bytes.Split(bytes.TrimSpace(events), []byte{'\n'}) {
				var e struct {
					Type     string `json:"event_type"`
					ID       string `json:"package_id"`
					Revision uint64 `json:"revision"`
				}
				if json.Unmarshal(line, &e) != nil || e.ID != m.PackageID || e.Revision == 0 || e.Revision > rev || e.Type == "" {
					return r, ErrInvalidRequest
				}
				r.RevisionEvents = append(r.RevisionEvents, json.RawMessage(line))
			}
		}
		r.Metadata = m
		r.MetadataPath = file
		r.MetadataSHA256 = digest(raw)
	}
	if v1 {
		r.LayoutVersion = archive.PackageLayoutDateRevisionTree
	}
	r.State = cur.State
	return r, nil
}

func (r *RecoveryPublication) keepTranscript(root *archive.StorageRoot, file, checksum string) error {
	raw, err := root.ReadFile(file)
	if err != nil || digest(raw) != checksum || !json.Valid(raw) {
		return fmt.Errorf("transcript %s: %w", file, errors.Join(ErrInvalidRequest, err))
	}
	r.Documents[file] = raw
	return nil
}

func matchesRecoveryFileList(raw []byte, manifest map[string]string) bool {
	rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil || len(rows) != len(manifest) || len(rows) == 0 || !slices.Equal(rows[0], []string{"path", "sha256"}) {
		return false
	}
	seen := map[string]bool{}
	for _, row := range rows[1:] {
		if row[0] == "files.csv" || seen[row[0]] || !checksumPattern.MatchString(row[1]) || manifest[row[0]] != row[1] {
			return false
		}
		seen[row[0]] = true
	}
	return true
}
