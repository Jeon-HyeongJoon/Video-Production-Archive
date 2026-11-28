package archivepackage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"modernc.org/sqlite"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/sqlitebase"
	"videoarchive/internal/adapter/sqlitecatalog"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/command"
	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/intake"
)

const checkpointFile = ".archive-recovery.json"

type RecoveryReport struct {
	StorageID        string   `json:"storage_id"`
	Packages         int      `json:"packages"`
	OriginalAssets   int      `json:"registered_originals"`
	SourceReferences int      `json:"source_references"`
	VerifiedFiles    int      `json:"verified_files"`
	RevisionEvents   int      `json:"recorded_revision_events"`
	CommandEvents    int      `json:"command_events"`
	Gaps             []string `json:"gaps,omitempty"`
}

type producer struct {
	JobID  string               `json:"job_id"`
	StepID string               `json:"step_id"`
	Output execution.StepOutput `json:"output"`
}

type packagePin struct {
	ID                   string               `json:"id"`
	Revision             uint64               `json:"revision"`
	Digest               string               `json:"publication_sha256"`
	State                archive.PackageState `json:"state"`
	StoredMetadataSHA256 string               `json:"stored_metadata_sha256"`
	Producers            []producer           `json:"producers"`
}

type controlCheckpoint struct {
	Version      int                           `json:"version"`
	StorageID    string                        `json:"storage_id"`
	Packages     []packagePin                  `json:"packages"`
	Snapshot     archive.ArchiveSnapshot       `json:"snapshot"`
	Observations []intake.InputFileObservation `json:"observations"`
	// Keep the original event JSON. Decoding payload numbers through float64
	// would lose persisted fencing tokens and other large integer observations.
	Events []json.RawMessage `json:"events"`
}

func checksum(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func checkpointFromPublications(storageID string, records []archivebundle.RecoveryPublication) (controlCheckpoint, RecoveryReport, error) {
	c := controlCheckpoint{Version: 1, StorageID: storageID}
	report := RecoveryReport{StorageID: storageID, Packages: len(records)}
	sources := map[string]string{}
	for _, p := range records {
		raw, err := json.Marshal(p)
		if err != nil {
			return c, report, err
		}
		storedHash := p.MetadataSHA256
		if p.StoredMetadataSHA256 != "" {
			storedHash = p.StoredMetadataSHA256
		}
		c.Packages = append(c.Packages, packagePin{ID: p.PackageID, Revision: p.Revision, Digest: checksum(raw), State: p.State, StoredMetadataSHA256: storedHash})
		report.VerifiedFiles += len(p.Files)
		report.RevisionEvents += len(p.RevisionEvents)
		report.SourceReferences += len(p.Sources)
		for _, s := range p.Sources {
			if prior, ok := sources[s.OriginalAssetID]; ok && prior != s.Checksum {
				return c, report, fmt.Errorf("%w: source %s", ErrPackageConflict, s.OriginalAssetID)
			}
			sources[s.OriginalAssetID] = s.Checksum
		}
	}
	return c, report, nil
}

func readCheckpoint(root *archive.StorageRoot) (controlCheckpoint, error) {
	var envelope struct {
		Digest  string          `json:"sha256"`
		Content json.RawMessage `json:"content"`
	}
	var c controlCheckpoint
	raw, err := root.ReadFile(checkpointFile)
	if err != nil {
		return c, err
	}
	if json.Unmarshal(raw, &envelope) != nil || checksum(envelope.Content) != envelope.Digest || json.Unmarshal(envelope.Content, &c) != nil || c.Version != 1 || c.StorageID == "" {
		return c, fmt.Errorf("%s: %w", checkpointFile, ErrInvalidPackage)
	}
	return c, nil
}

// SaveDestination captures committed Control evidence in one consistent read
// transaction. The final rename publishes a complete checkpoint or leaves the
// previous checkpoint available to another process.
func SaveDestination(ctx context.Context, root *archive.StorageRoot, storageID, dbPath string) (RecoveryReport, error) {
	lock, err := root.AcquireExclusiveLock(ctx, ".archive-recovery.lock")
	if err != nil {
		return RecoveryReport{}, err
	}
	defer lock.Close()
	records, err := archivebundle.ReadRecoveryPublications(ctx, root)
	if err != nil {
		return RecoveryReport{}, err
	}
	c, report, err := checkpointFromPublications(storageID, records)
	if err != nil {
		return report, err
	}
	if err := readControlEvidence(ctx, dbPath, records, &c); err != nil {
		return report, err
	}
	if err := c.validate(records, &report); err != nil {
		return report, err
	}
	report.OriginalAssets = len(c.Snapshot.OriginalAssets)
	report.CommandEvents = len(c.Events)
	prior, err := readCheckpoint(root)
	if err == nil {
		if prior.StorageID != storageID {
			return report, ErrPackageConflict
		}
		if !c.preserves(prior) {
			return report, fmt.Errorf("%w: checkpoint would discard existing evidence", ErrPackageConflict)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return report, err
	}
	content, err := json.Marshal(c)
	if err != nil {
		return report, err
	}
	payload, err := json.Marshal(struct {
		Digest  string          `json:"sha256"`
		Content json.RawMessage `json:"content"`
	}{checksum(content), content})
	if err != nil {
		return report, err
	}
	tmp := checkpointFile + ".partial"
	defer root.Remove(tmp)
	if err := root.WriteFile(tmp, payload, 0600); err != nil {
		return report, err
	}
	saved, err := root.ReadFile(tmp)
	if err != nil || !bytes.Equal(saved, payload) {
		return report, errors.Join(ErrInvalidPackage, err)
	}
	return report, root.Rename(tmp, checkpointFile)
}

func (c controlCheckpoint) preserves(prior controlCheckpoint) bool {
	pins := map[string]packagePin{}
	for _, p := range c.Packages {
		pins[p.ID] = p
	}
	for _, p := range prior.Packages {
		next := pins[p.ID]
		confirmed := p.State == archive.PackageStored && next.State == archive.PackageCommitted && next.StoredMetadataSHA256 == p.StoredMetadataSHA256
		if next.Revision < p.Revision || (next.Revision == p.Revision && next.Digest != p.Digest && !confirmed) {
			return false
		}
		for _, old := range p.Producers {
			found := false
			for _, current := range next.Producers {
				if old.JobID == current.JobID && old.StepID == current.StepID && old.Output.Checksum == current.Output.Checksum && old.Output.RelativePath == current.Output.RelativePath {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	assets := map[string]archive.OriginalAsset{}
	for _, a := range c.Snapshot.OriginalAssets {
		assets[a.ID] = a
	}
	for _, a := range prior.Snapshot.OriginalAssets {
		if assets[a.ID] != a {
			return false
		}
	}
	observations := map[string]intake.InputFileObservation{}
	for _, o := range c.Observations {
		observations[o.ID] = o
	}
	for _, o := range prior.Observations {
		if observations[o.ID] != o {
			return false
		}
	}
	// A newer checkpoint must still contain the original ledger contents.
	have := map[string]bool{}
	for _, raw := range c.Events {
		have[string(raw)] = true
	}
	for _, raw := range prior.Events {
		if !have[string(raw)] {
			return false
		}
	}
	return true
}

func readControlEvidence(ctx context.Context, dbPath string, records []archivebundle.RecoveryPublication, c *controlCheckpoint) error {
	db, release, err := sqlitebase.Acquire(dbPath)
	if err != nil {
		return err
	}
	defer release()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	assets := map[string]bool{}
	for _, p := range records {
		for _, s := range p.Sources {
			if assets[s.OriginalAssetID] {
				continue
			}
			var a, b []byte
			err := tx.QueryRowContext(ctx, `SELECT a.payload,o.payload FROM original_assets a LEFT JOIN input_file_observations o ON o.observation_id=a.registered_observation_id WHERE a.asset_id=?`, s.OriginalAssetID).Scan(&a, &b)
			if errors.Is(err, sql.ErrNoRows) {
				assets[s.OriginalAssetID] = true
				continue
			}
			if err != nil {
				return fmt.Errorf("registration for %s: %w", s.OriginalAssetID, err)
			}
			var original archive.OriginalAsset
			var obs intake.InputFileObservation
			if json.Unmarshal(a, &original) != nil || json.Unmarshal(b, &obs) != nil {
				return ErrInvalidPackage
			}
			c.Snapshot.OriginalAssets = append(c.Snapshot.OriginalAssets, original)
			c.Observations = append(c.Observations, obs)
			assets[s.OriginalAssetID] = true
		}
	}
	// Only settled package outputs identify producing Jobs. Input references
	// and planned execution targets do not establish publication.
	query := `SELECT a.target_id,json_extract(s.value,'$.workflow.ID'),o.value
		FROM aggregate_states a, json_each(a.state,'$.steps') s, json_each(s.value,'$.output_record.outputs') o
		WHERE json_extract(o.value,'$.storage_id')=?1 AND json_extract(o.value,'$.kind') IN (?2,?3)`
	var recovered bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='recovered_archive_producers')`).Scan(&recovered); err != nil {
		return err
	}
	if recovered {
		query += ` UNION SELECT r.job_id,r.step_id,CAST(r.payload AS TEXT) FROM recovered_archive_producers r JOIN recovered_archive_packages p ON r.package_id=p.package_id WHERE p.storage_id=?1`
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY 1,2,3", c.StorageID, execution.OutputOrganizedMedia, execution.OutputArchiveRevision)
	if err != nil {
		return err
	}
	defer rows.Close()
	pins := map[string]*packagePin{}
	for i := range c.Packages {
		pins[c.Packages[i].ID] = &c.Packages[i]
	}
	jobs := map[string]bool{}
	for rows.Next() {
		var p producer
		var raw []byte
		if err := rows.Scan(&p.JobID, &p.StepID, &raw); err != nil {
			return err
		}
		if json.Unmarshal(raw, &p.Output) != nil {
			return ErrInvalidPackage
		}
		if pin := pins[p.Output.ID]; pin != nil {
			if n := len(pin.Producers); n > 0 && pin.Producers[n-1].JobID == p.JobID && pin.Producers[n-1].StepID == p.StepID {
				return fmt.Errorf("%w: multiple outputs for %s/%s/%s", ErrPackageConflict, p.JobID, p.StepID, pin.ID)
			}
			pin.Producers = append(pin.Producers, p)
			jobs[p.JobID] = true
		}
	}
	if err := closeRows(rows); err != nil {
		return err
	}
	jobIDs := make([]string, 0, len(jobs))
	for id := range jobs {
		jobIDs = append(jobIDs, id)
	}
	ids, err := json.Marshal(jobIDs)
	if err != nil {
		return err
	}
	events, err := tx.QueryContext(ctx, `SELECT payload FROM domain_events WHERE target_id IN (SELECT value FROM json_each(?)) ORDER BY sequence`, string(ids))
	if err != nil {
		return err
	}
	defer events.Close()
	for events.Next() {
		var raw json.RawMessage
		if err := events.Scan(&raw); err != nil {
			return err
		}
		c.Events = append(c.Events, raw)
	}
	return events.Err()
}

func (c controlCheckpoint) validate(records []archivebundle.RecoveryPublication, report *RecoveryReport) error {
	expected, _, err := checkpointFromPublications(c.StorageID, records)
	if err != nil {
		return err
	}
	if len(c.Packages) == 0 || len(c.Snapshot.Artifacts) != 0 {
		return ErrInvalidPackage
	}
	if _, err := archive.ExportSnapshot(c.Snapshot); err != nil {
		return err
	}
	originals := map[string]archive.OriginalAsset{}
	observations := map[string]intake.InputFileObservation{}
	for _, o := range c.Observations {
		if _, err := intake.NewInputFileObservation(o); err != nil {
			return err
		}
		if _, ok := observations[o.ID]; ok {
			return ErrInvalidPackage
		}
		observations[o.ID] = o
	}
	for _, a := range c.Snapshot.OriginalAssets {
		o, ok := observations[a.RegisteredFromObservationID]
		if !ok || o.Checksum != a.Checksum || o.SizeBytes != a.SizeBytes || o.OriginalName != a.OriginalName {
			return ErrInvalidPackage
		}
		originals[a.ID] = a
	}
	seen := map[string]bool{}
	jobs := map[string]bool{}
	index := map[string]int{}
	for i, p := range expected.Packages {
		index[p.ID] = i
	}
	pinned := map[string]bool{}
	for _, p := range c.Packages {
		i, ok := index[p.ID]
		if !ok || pinned[p.ID] {
			return fmt.Errorf("%w: missing or repeated package %s", ErrPackageConflict, p.ID)
		}
		pinned[p.ID] = true
		e := expected.Packages[i]
		if p.ID != e.ID || p.Digest != e.Digest || p.Revision != e.Revision || p.State != e.State || p.StoredMetadataSHA256 != e.StoredMetadataSHA256 {
			return fmt.Errorf("%w: checkpoint for %s differs from destination", ErrPackageConflict, p.ID)
		}
		m := records[i]
		for _, s := range m.Sources {
			a, ok := originals[s.OriginalAssetID]
			if !ok {
				report.Gaps = append(report.Gaps, fmt.Sprintf("%s (%s): no Control registration for source %s", p.ID, m.MetadataPath, s.OriginalAssetID))
				continue
			}
			if a.Checksum != s.Checksum || (s.SizeBytes > 0 && a.SizeBytes != s.SizeBytes) {
				return fmt.Errorf("%w: registration for %s", ErrPackageConflict, s.OriginalAssetID)
			}
			seen[a.ID] = true
		}
		current := false
		for _, producer := range p.Producers {
			o := producer.Output
			if o.ID != p.ID || o.StorageID != c.StorageID || producer.JobID == "" || producer.StepID == "" || (o.Kind != execution.OutputOrganizedMedia && o.Kind != execution.OutputArchiveRevision) {
				return ErrInvalidPackage
			}
			if o.RelativePath == m.MetadataPath && (o.Checksum == m.MetadataSHA256 || o.Checksum == e.StoredMetadataSHA256) {
				current = true
			}
			jobs[producer.JobID] = false
		}
		if len(p.Producers) == 0 {
			report.Gaps = append(report.Gaps, fmt.Sprintf("%s (%s): no settled Control output for this package and storage", p.ID, m.MetadataPath))
		} else if !current {
			return fmt.Errorf("no Control output matching %s at %s", p.ID, m.MetadataPath)
		}
	}
	for _, p := range records {
		if !pinned[p.PackageID] {
			report.Gaps = append(report.Gaps, fmt.Sprintf("%s (%s): package absent from saved Control checkpoint", p.PackageID, p.MetadataPath))
		}
	}
	if len(seen) != len(originals) || len(observations) != len(originals) {
		return ErrInvalidPackage
	}
	eventIDs := map[string]bool{}
	for _, raw := range c.Events {
		var e command.Event
		if json.Unmarshal(raw, &e) != nil || e.Validate() != nil || eventIDs[e.EventID] {
			return ErrInvalidPackage
		}
		if _, ok := jobs[e.TargetID]; !ok {
			return ErrInvalidPackage
		}
		jobs[e.TargetID] = true
		eventIDs[e.EventID] = true
	}
	for job, found := range jobs {
		if !found {
			report.Gaps = append(report.Gaps, fmt.Sprintf("%s: no recorded Control command events", job))
		}
	}
	slices.Sort(report.Gaps)
	return nil
}

// RestoreDestination verifies every package before starting a single write
// transaction. Restored history never executes a Command or creates a lease.
func RestoreDestination(ctx context.Context, root *archive.StorageRoot, storageID, dbPath string) (RecoveryReport, error) {
	records, err := archivebundle.ReadRecoveryPublications(ctx, root)
	if err != nil {
		return RecoveryReport{}, err
	}
	_, report, err := checkpointFromPublications(storageID, records)
	if err != nil {
		return report, err
	}
	c, err := readCheckpoint(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		for _, p := range records {
			report.Gaps = append(report.Gaps, fmt.Sprintf("%s layout %d (%s): no %s; no Control registration or command events", p.PackageID, p.LayoutVersion, p.MetadataPath, checkpointFile))
		}
	case err != nil:
		return report, err
	case c.StorageID != storageID:
		return report, ErrPackageConflict
	default:
		if err := c.validate(records, &report); err != nil {
			return report, err
		}
	}
	report.OriginalAssets = len(c.Snapshot.OriginalAssets)
	report.CommandEvents = len(c.Events)
	// Use the same catalog and command schema initializers as Control.
	catalog, err := sqlitecatalog.Open(dbPath)
	if err != nil {
		return report, err
	}
	defer catalog.Close()
	commands, err := sqlitecommand.Open(dbPath)
	if err != nil {
		return report, err
	}
	defer commands.Close()
	db, release, err := sqlitebase.Acquire(dbPath)
	if err != nil {
		return report, err
	}
	defer release()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return report, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS recovered_archive_packages(package_id TEXT PRIMARY KEY,storage_id TEXT NOT NULL,payload BLOB NOT NULL);
	CREATE TABLE IF NOT EXISTS recovered_archive_source_checksums(asset_id TEXT PRIMARY KEY,checksum TEXT NOT NULL);
	CREATE TABLE IF NOT EXISTS recovered_archive_producers(package_id TEXT NOT NULL REFERENCES recovered_archive_packages(package_id),job_id TEXT NOT NULL,step_id TEXT NOT NULL,payload BLOB NOT NULL,PRIMARY KEY(package_id,job_id,step_id));
	CREATE VIEW IF NOT EXISTS recovered_archive_sources AS SELECT p.package_id,json_extract(s.value,'$.original_asset_id') AS asset_id,s.value AS source FROM recovered_archive_packages p,json_each(p.payload,'$.sources') s;
	CREATE VIEW IF NOT EXISTS recovered_archive_files AS SELECT p.package_id,json_extract(f.value,'$.path') AS path,json_extract(f.value,'$.size_bytes') AS size_bytes,json_extract(f.value,'$.sha256') AS checksum FROM recovered_archive_packages p,json_each(p.payload,'$.verified_files') f;
	CREATE VIEW IF NOT EXISTS recovered_archive_revision_events AS SELECT p.package_id,e.key AS ordinal,e.value AS payload FROM recovered_archive_packages p,json_each(p.payload,'$.revision_events') e`)
	if err != nil {
		return report, err
	}
	for _, p := range records {
		raw, err := json.Marshal(p)
		if err != nil {
			return report, err
		}
		if err := mergeRecord(ctx, tx, "recovered_archive_packages", "package_id", "storage_id,payload", p.PackageID, storageID, raw); err != nil {
			return report, err
		}
		for _, s := range p.Sources {
			if err := mergeRecord(ctx, tx, "recovered_archive_source_checksums", "asset_id", "checksum", s.OriginalAssetID, s.Checksum); err != nil {
				return report, err
			}
			var conflict bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM original_assets WHERE asset_id=? AND checksum!=?)`, s.OriginalAssetID, s.Checksum).Scan(&conflict); err != nil {
				return report, err
			}
			if conflict {
				return report, fmt.Errorf("%w: %s", ErrPackageConflict, s.OriginalAssetID)
			}
		}
	}
	for _, p := range c.Packages {
		for _, producer := range p.Producers {
			raw, err := json.Marshal(producer.Output)
			if err != nil {
				return report, err
			}
			if err := mergeRecord(ctx, tx, "recovered_archive_producers", "package_id,job_id,step_id", "payload", p.ID, producer.JobID, producer.StepID, raw); err != nil {
				return report, err
			}
		}
	}
	for _, o := range c.Observations {
		raw, err := json.Marshal(o)
		if err != nil {
			return report, err
		}
		if err := mergeRecord(ctx, tx, "input_file_observations", "observation_id", "checksum,payload", o.ID, o.Checksum, raw); err != nil {
			return report, err
		}
	}
	for _, a := range c.Snapshot.OriginalAssets {
		raw, err := json.Marshal(a)
		if err != nil {
			return report, err
		}
		if err := mergeRecord(ctx, tx, "original_assets", "asset_id", "checksum,registered_observation_id,payload", a.ID, a.Checksum, a.RegisteredFromObservationID, raw); err != nil {
			return report, err
		}
	}
	for _, raw := range c.Events {
		var e command.Event
		if err := json.Unmarshal(raw, &e); err != nil {
			return report, err
		}
		if err := mergeRecord(ctx, tx, "domain_events", "event_id", "target_id,payload", e.EventID, e.TargetID, []byte(raw)); err != nil {
			return report, err
		}
	}
	return report, tx.Commit()
}

// Table and column names are fixed by the adapter. EXCEPT produces no row
// for an exact replay, including when INSERT/UPDATE triggers are installed.
func mergeRecord(ctx context.Context, tx *sql.Tx, table, keys, fields string, values ...any) error {
	columns := keys + "," + fields
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")
	keyColumns := strings.Split(keys, ",")
	predicates := strings.Join(keyColumns, "=? AND ") + "=?"
	statement := "INSERT INTO " + table + "(" + columns + ") SELECT " + placeholders +
		" EXCEPT SELECT " + columns + " FROM " + table + " WHERE " + predicates
	args := append(values, values[:len(keyColumns)]...)
	_, err := tx.ExecContext(ctx, statement, args...)
	var constraint *sqlite.Error
	if errors.As(err, &constraint) && (constraint.Code() == 1555 || constraint.Code() == 2067) {
		return fmt.Errorf("%w: %s %v", ErrPackageConflict, table, values[0])
	}
	return err
}
