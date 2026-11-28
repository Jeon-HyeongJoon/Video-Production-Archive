package archiveintakeworkspace_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/core/organization"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
)

type unavailableWorkHistory struct {
	workstationStore
	reads int
}

func (store *unavailableWorkHistory) Receipts(context.Context) ([]organization.ArchiveOrganizationReceipt, error) {
	store.reads++
	return nil, errors.New("work history unavailable")
}

// Requirement: DSH-060
func TestFolderInventoryAvailableWithoutWorkHistory(t *testing.T) {
	now := time.Now().UTC()
	store := &unavailableWorkHistory{}
	candidates := candidateInventory{{VolumeID: "drive", WorkerID: "worker", StorageID: "source", Connected: true, Revision: 4}}
	statuses := statusInventory{{WorkerID: "worker", State: "ONLINE", Metrics: worker.Metrics{
		ObservedAt: now, AttachedVolumes: []worker.AttachedVolumeObservation{{VolumeID: "drive", StorageID: "source"}},
		StorageObservations: []worker.StorageObservation{{StorageID: "source", Connected: true, DiscoveryState: vocabulary.FolderDiscoveryReady, DiscoveryRevision: 7,
			Folders: []worker.MediaFolderObservation{{Folder: "행사/PGM", VideoCount: 2, InputBytes: 400}}}},
	}}}
	service, err := archiveintakeworkspace.New(store, workstationJobs{}, archiveintakeworkspace.WithInventory(candidates, storageInventory{}, statuses, func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	drives, err := service.FolderInventory(context.Background())
	if err != nil || len(drives) != 1 || store.reads != 0 {
		t.Fatalf("folder inventory: %+v, err %v, history reads %d", drives, err, store.reads)
	}
	d := drives[0]
	if d.State != "INVENTORY_ONLY" || !d.CatalogCountUnknown || d.ConnectionState != vocabulary.VolumeConnected || d.FolderDiscoveryRevision != 7 || d.DiscoveredFileCount != 2 || len(d.DiscoveredFolders) != 1 {
		t.Fatalf("drive observation: %+v", d)
	}
	f := d.DiscoveredFolders[0]
	if f.Folder != "행사/PGM" || f.VideoCount != 2 || f.EstimatedOutputBytes != 400 || len(f.ClassificationAssets) != 0 {
		t.Fatalf("folder observation: %+v", f)
	}
	if _, err := service.Projection(context.Background()); err == nil || store.reads != 1 {
		t.Fatalf("full history control: err %v, reads %d", err, store.reads)
	}
}
