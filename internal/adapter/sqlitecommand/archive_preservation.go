package sqlitecommand

import (
	"context"
	"videoarchive/internal/core/archive"
)

func (s *Store) EventSequence(id string) (uint64, error) {
	var sequence uint64
	err := s.db.QueryRow("SELECT sequence FROM domain_events WHERE event_id=?", id).Scan(&sequence)
	return sequence, err
}

// PackageState reads the durable completion recorded after both file and
// catalog projections were verified. The original Folder Job stays immutable.
func (s *Store) PackageState(ctx context.Context, storageID, packageID string) (archive.PackageState, error) {
	var committed bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM domain_events
		WHERE json_extract(payload,'$.event_type')='ArchiveCommitted'
		AND json_extract(payload,'$.payload.storage_id')=? AND json_extract(payload,'$.payload.package_id')=?)`, storageID, packageID).Scan(&committed)
	if err != nil {
		return "", err
	}
	if committed {
		return archive.PackageCommitted, nil
	}
	return archive.PackageStored, nil
}
