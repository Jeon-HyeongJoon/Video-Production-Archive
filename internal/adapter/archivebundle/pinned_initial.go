package archivebundle

import (
	"errors"
	"path"
	"reflect"

	"videoarchive/internal/core/archive"
)

// PublishInitialAt executes a pre-event organize specification. Its fixed
// metadata output selects the original writer before any file is changed.
func (p *Publisher) PublishInitialAt(r InitialRequest, target string) (Package, error) {
	names := make([]string, 0, len(r.Sources))
	for _, s := range r.Sources {
		names = append(names, s.OriginalName)
	}
	flat, err := archive.PresentFlatPackage(r.PackageID, r.MediaFolder, names)
	if err != nil {
		return Package{}, err
	}
	revision, err := archive.PackageRevisionDirectory(r.PackageID, 1)
	if err != nil {
		return Package{}, err
	}
	undated := path.Join("packages", r.PackageID, "revisions", "000001", "metadata.json")
	var pkg Package
	switch target {
	case path.Join(revision, "metadata.json"), undated:
		r.LayoutVersion = archive.PackageLayoutDateRevisionTree
		pkg, err = p.publishInitialTree(r, target == undated)
	case path.Join(flat.PackageDirectory, "metadata.json"):
		r.LayoutVersion = archive.PackageLayoutFlatResultFolder
		pkg, err = p.PublishInitialV2(r)
	case path.Join(flat.PackageDirectory, CompactPackageDocumentName):
		r.LayoutVersion = archive.PackageLayoutCompactResultFolder
		pkg, err = p.PublishInitialCompact(r)
	default:
		return Package{}, ErrLayoutPathMismatch
	}
	if !errors.Is(err, ErrPackageExists) {
		return pkg, err
	}
	lock, err := p.acquirePackageLock(r.PackageID)
	if err != nil {
		return Package{}, err
	}
	defer lock.Close()
	cur, err := p.readCurrent(r.PackageID)
	if err != nil {
		return Package{}, err
	}
	if cur.LayoutVersion != r.LayoutVersion || cur.Revision != 1 || cur.State != archive.PackageStored {
		return Package{}, ErrPackageState
	}
	pkg = p.loadPackage(cur)
	if pkg.MetadataPath != target {
		return Package{}, ErrLayoutPathMismatch
	}
	var metadata Metadata
	var videoHash string
	if cur.LayoutVersion == archive.PackageLayoutCompactResultFolder {
		doc, readErr := p.readCompactDocument(cur.packageDirectory)
		if readErr != nil {
			return Package{}, readErr
		}
		pkg, err = doc.inspectFiles(p.archive, cur.packageDirectory, cur.packageDirectory)
		metadata = doc.Metadata
		for _, file := range doc.Revisions[0].Files {
			if file.Path == pkg.VideoFileName {
				videoHash = file.Checksum
			}
		}
	} else {
		verified, readErr := readManifestPublication(p.archive, cur.packageDirectory)
		if readErr != nil {
			return Package{}, readErr
		}
		metadata = verified.Metadata
		for _, file := range verified.Files {
			if file.Path == pkg.VideoPath {
				videoHash = file.Checksum
			}
		}
	}
	if err != nil {
		return Package{}, err
	}
	sources, err := normalizeSources(r.Sources)
	if err != nil {
		return Package{}, err
	}
	if metadata.PackageID != r.PackageID || metadata.WorkspaceDriveID != r.WorkspaceDriveID || metadata.DecisionID != r.DecisionID || metadata.MediaFolder != flat.MediaFolder ||
		metadata.Disposition != r.Disposition || metadata.ProfileReference != r.ProfileReference || !reflect.DeepEqual(metadata.Sources, sources) || videoHash != r.Video.Checksum {
		return Package{}, ErrPackageState
	}
	return pkg, nil
}
