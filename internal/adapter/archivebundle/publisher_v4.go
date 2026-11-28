package archivebundle

import (
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strings"

	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/transcription"
)

type EventInitialRequest struct {
	InitialRequest
	OccasionID    string
	MetadataPath  string
	RunID         string
	InputRevision uint64
	Timeline      *organization.SourceTimeline
	Inspection    EventOutputInspection
}

// The event lock protects the filename namespace shared by independently
// scheduled channel jobs. The package lock also prevents one ID being published
// into two events by competing assignments.
type eventPublication struct {
	tx       *eventTransaction
	manifest eventManifest
	digest   string
	ref      eventReference
	prior    channelDocument
	claimed  map[string]bool
}

func (tx *eventTransaction) load(packageID string) (eventPublication, error) {
	e := eventPublication{tx: tx, claimed: map[string]bool{}}
	exists, err := tx.root.Exists(tx.dir)
	if err != nil || !exists {
		return e, err
	}
	entries, err := tx.root.ReadDir(tx.dir)
	if err != nil || len(entries) == 0 {
		return e, err
	}
	for _, entry := range entries {
		name := strings.ToLower(entry.Name())
		if e.claimed[name] || !entry.Type().IsRegular() {
			return e, ErrInvalidRequest
		}
		e.claimed[name] = true
	}
	event, hash, err := readEventManifest(tx.root, tx.dir)
	if err != nil {
		return e, err
	}
	e.manifest, e.digest = event, hash
	seen := event.reservedNames()
	for _, ref := range event.Channels {
		d, err := readEventChannel(tx.root, tx.dir, ref, seen, ref.PackageID == packageID)
		if err != nil {
			return e, err
		}
		if ref.PackageID == packageID {
			e.ref, e.prior = ref, d
		} else {
			// Reserve the future structured transcript even before STT runs.
			stem := strings.TrimSuffix(ref.MetadataFile, path.Ext(ref.MetadataFile))
			e.claimed[strings.ToLower(stem+".transcript.json")] = true
		}
	}
	// Include referenced but missing sibling files in the namespace.
	for name := range seen {
		e.claimed[name] = true
	}
	return e, nil
}

func (p *Publisher) PublishInitialEvent(r EventInitialRequest) (Package, error) {
	dir, stem, err := eventTarget(r.MetadataPath)
	if err != nil {
		return Package{}, err
	}
	if r.LayoutVersion != archive.PackageLayoutEventFolder || r.OccasionID == "" || r.InputRevision == 0 ||
		r.RunID == "" || r.CreatedAt.IsZero() || r.WorkspaceDriveID == "" || r.DecisionID == "" ||
		r.ProfileReference == "" || !r.Disposition.ProducesMedia() || !checksumPattern.MatchString(r.Video.Checksum) {
		return Package{}, ErrInvalidRequest
	}
	sources, err := normalizeSources(r.Sources)
	if err != nil {
		return Package{}, err
	}
	if r.Timeline != nil {
		if r.Timeline.Validate() != nil || len(r.Timeline.Clips) != len(sources) {
			return Package{}, ErrInvalidRequest
		}
		byID := map[string]SourceReference{}
		for _, s := range sources {
			byID[s.OriginalAssetID] = s
		}
		for i, clip := range r.Timeline.Clips {
			sources[i] = byID[clip.OriginalAssetID]
		}
	}
	names := make([]string, 0, len(sources))
	for _, s := range sources {
		names = append(names, s.OriginalName)
	}
	presentation, err := archive.PresentPackage(r.PackageID, r.MediaFolder, names)
	if err != nil {
		return Package{}, err
	}
	metaName := path.Base(r.MetadataPath)
	video := eventFile{Kind: "VIDEO", Name: stem + ".mp4", Digest: r.Video.Checksum, Size: r.Inspection.Size}
	d := channelDocument{
		Schema: 1, State: archive.PackageStored, RunID: r.RunID, InputRevision: r.InputRevision,
		Timeline: r.Timeline, Inspection: r.Inspection, Files: []eventFile{video},
		Metadata: Metadata{
			LayoutVersion: r.LayoutVersion, PackageID: r.PackageID, Revision: 1, CreatedAt: r.CreatedAt.UTC(),
			WorkspaceDriveID: r.WorkspaceDriveID, DecisionID: r.DecisionID,
			MediaFolder: presentation.MediaFolder, DisplayName: presentation.DisplayName, ArchiveDate: presentation.ArchiveDate,
			VideoFileName: video.Name, VideoPath: path.Join(dir, video.Name), Disposition: r.Disposition, ProfileReference: r.ProfileReference, Sources: sources,
		},
	}
	if err := d.validate(dir, metaName); err != nil {
		return Package{}, err
	}
	lock, err := p.acquirePackageLock(r.PackageID)
	if err != nil {
		return Package{}, err
	}
	defer lock.Close()
	tx, err := p.openEventTransaction(dir)
	if err != nil {
		return Package{}, err
	}
	defer tx.lock.Close()
	e, err := tx.load(r.PackageID)
	if err != nil {
		return Package{}, err
	}
	if e.manifest.Revision == 0 {
		e.manifest = eventManifest{Layout: archive.PackageLayoutEventFolder, Occasion: r.OccasionID}
	}
	if e.manifest.Occasion != r.OccasionID {
		return Package{}, ErrPackageExists
	}
	if e.ref.PackageID != "" {
		// The first successful publisher fixed the time. Only an identical
		// request can reuse its verified bytes after losing a Worker reply.
		d.CreatedAt = e.prior.CreatedAt
		raw, err := json.Marshal(d)
		if err != nil || e.ref.MetadataFile != metaName || digest(raw) != e.ref.Digest {
			return Package{}, ErrPackageExists
		}
		return d.asPackage(dir, e.ref), nil
	}
	if _, err := p.readCurrent(r.PackageID); err == nil {
		return Package{}, ErrPackageExists
	}
	for _, name := range []string{metaName, video.Name, stem + ".srt", stem + ".txt", stem + ".transcript.json"} {
		if !directEventName(name) || e.claimed[strings.ToLower(name)] {
			return Package{}, ErrPackageExists
		}
	}
	stage, err := tx.prepare()
	if err != nil {
		return Package{}, err
	}
	dest := path.Join(stage, "next", video.Name)
	if _, err := p.copyVerified(r.Video, dest); err != nil {
		return Package{}, err
	}
	info, err := p.archive.Stat(dest)
	if err != nil || info.Size() != video.Size {
		return Package{}, errors.Join(ErrStoredFileMismatch, err)
	}
	if err := p.bindEventPackage(r.PackageID, r.OccasionID, r.MetadataPath); err != nil {
		return Package{}, err
	}
	return e.publish(stage, metaName, d, []eventReplacement{{Name: video.Name, After: video.Digest}})
}

// A crash on the first event publication may leave no public manifest
// naming this ID yet. Its fixed address survives under the package lock.
func (p *Publisher) bindEventPackage(id, occasion, metadata string) error {
	const dir = ".archive-receipts/event-packages"
	if err := p.archive.MkdirAll(dir, 0700); err != nil {
		return err
	}
	target := path.Join(dir, id+".json")
	raw, err := json.Marshal(struct {
		Occasion string `json:"occasion_id"`
		Metadata string `json:"metadata_path"`
	}{occasion, metadata})
	if err != nil {
		return err
	}
	exists, err := p.archive.Exists(target)
	if err != nil {
		return err
	}
	if exists {
		stored, err := p.archive.ReadFile(target)
		if err != nil {
			return err
		}
		if string(raw) != string(stored) {
			return ErrPackageExists
		}
		return nil
	}
	return p.writeCurrentFile(target, raw)
}

func (e *eventPublication) publish(stage, metaName string, d channelDocument, files []eventReplacement) (Package, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return Package{}, err
	}
	ref := eventReference{PackageID: d.PackageID, MetadataFile: metaName, Digest: digest(raw)}
	if err := e.tx.root.WriteFile(path.Join(stage, "next", metaName), raw, 0600); err != nil {
		return Package{}, err
	}
	files = append(files, eventReplacement{Name: metaName, Before: e.ref.Digest, After: ref.Digest})
	event := e.manifest
	if e.ref.PackageID == "" {
		event.Channels = append(event.Channels, ref)
	} else {
		for i, c := range event.Channels {
			if c.PackageID == ref.PackageID {
				event.Channels[i] = ref
				break
			}
		}
	}
	sort.Slice(event.Channels, func(i, j int) bool { return event.Channels[i].PackageID < event.Channels[j].PackageID })
	event.Revision++
	raw, err = json.Marshal(event)
	if err != nil {
		return Package{}, err
	}
	if err := e.tx.root.WriteFile(path.Join(stage, "next", eventManifestName), raw, 0600); err != nil {
		return Package{}, err
	}
	files = append(files, eventReplacement{Name: eventManifestName, Before: e.digest, After: digest(raw)})
	if err := e.tx.commit(stage, files); err != nil {
		return Package{}, err
	}
	return d.asPackage(e.tx.dir, ref), nil
}

func (p *Publisher) reviseEvent(r RevisionRequest, dir string) (Package, error) {
	tx, err := p.openEventTransaction(dir)
	if err != nil {
		return Package{}, err
	}
	defer tx.lock.Close()
	e, err := tx.load(r.PackageID)
	if err != nil {
		return Package{}, err
	}
	d := e.prior
	fenced, err := p.archive.Exists(eventFence(r.PackageID))
	if err != nil || fenced {
		return Package{}, errors.Join(ErrPackageState, err)
	}
	if r.BaseRevision == 0 || e.ref.PackageID == "" || d.State != archive.PackageStored || r.CreatedAt.IsZero() || (d.Revision != r.BaseRevision && d.Revision != r.BaseRevision+1) {
		return Package{}, ErrPackageState
	}
	if r.ExpectedMetadataPath != "" && r.ExpectedMetadataPath != path.Join(dir, e.ref.MetadataFile) {
		return Package{}, ErrLayoutPathMismatch
	}
	stem := strings.TrimSuffix(e.ref.MetadataFile, ".json")
	sidecars := []struct {
		kind, name string
		source     FileSource
	}{
		{"TRANSCRIPT", stem + ".transcript.json", r.Transcript}, {"TRANSCRIPT_TEXT", stem + ".txt", r.TranscriptText}, {"SUBTITLE", stem + ".srt", r.Subtitle}}
	priorFiles := map[string]eventFile{}
	for _, f := range d.Files {
		priorFiles[f.Name] = f
	}
	var replacements []eventReplacement
	var added []eventFile
	var payloads [][]byte
	replay := d.Revision == r.BaseRevision+1
	for _, s := range sidecars {
		raw, hash, err := p.readVerifiedSource(s.source)
		if err != nil {
			return Package{}, err
		}
		before := priorFiles[s.name]
		if before.Name == "" && e.claimed[strings.ToLower(s.name)] {
			return Package{}, ErrPackageExists
		}
		if before.Name != "" && before.Kind != s.kind {
			return Package{}, ErrPackageState
		}
		if replay && before.Digest != hash {
			return Package{}, ErrPackageState
		}
		if s.kind == "TRANSCRIPT" {
			var saved struct {
				Content transcription.Content `json:"content"`
			}
			if json.Unmarshal(raw, &saved) != nil {
				return Package{}, ErrInvalidRequest
			}
			q, err := transcription.AssessQuality(saved.Content)
			if err != nil {
				return Package{}, err
			}
			d.Quality = &q
		}
		payloads = append(payloads, raw)
		added = append(added, eventFile{Kind: s.kind, Name: s.name, Digest: hash, Size: int64(len(raw))})
		replacements = append(replacements, eventReplacement{Name: s.name, Before: before.Digest, After: hash})
	}
	if replay {
		return d.asPackage(dir, e.ref), nil
	}
	d.Revision++
	d.CreatedAt = r.CreatedAt.UTC()
	d.TranscriptPath = path.Join(dir, sidecars[0].name)
	d.TranscriptTextPath = path.Join(dir, sidecars[1].name)
	d.SubtitlePath = path.Join(dir, sidecars[2].name)
	var preserved []eventFile
	for _, f := range d.Files {
		if f.Kind != "TRANSCRIPT" && f.Kind != "TRANSCRIPT_TEXT" && f.Kind != "SUBTITLE" {
			preserved = append(preserved, f)
		}
	}
	d.Files = append(preserved, added...)
	stage, err := tx.prepare()
	if err != nil {
		return Package{}, err
	}
	for i, f := range added {
		if err := p.archive.WriteFile(path.Join(stage, "next", f.Name), payloads[i], 0600); err != nil {
			return Package{}, err
		}
	}
	return e.publish(stage, e.ref.MetadataFile, d, replacements)
}
