package archivebundle

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"strings"

	"videoarchive/internal/core/archive"
)

// Each intent describes exactly the prior and next bytes at its destination.
// The last rename is always event.json. A retry can finish after any rename,
// including a lost reply after the manifest became visible.
type eventReplacement struct {
	Name   string `json:"name"`
	Before string `json:"before,omitempty"`
	After  string `json:"after"`
}

type eventTransaction struct {
	root          *archive.StorageRoot
	dir           string
	journal       string
	lock          *archive.StorageLock
	beforeReplace func(string) error
}

func eventJournal(dir string) string {
	return path.Join(".archive-receipts", "events", digest([]byte(strings.ToLower(dir))))
}

func (p *Publisher) openEventTransaction(dir string) (*eventTransaction, error) {
	root := p.archive
	if !validEventDirectory(dir) {
		return nil, ErrInvalidRequest
	}
	key := digest([]byte(strings.ToLower(dir)))
	lockDir := ".archive-locks/events"
	if err := root.MkdirAll(lockDir, 0755); err != nil {
		return nil, err
	}
	lock, err := root.AcquireExclusiveLock(context.Background(), path.Join(lockDir, key+".lock"))
	if err != nil {
		return nil, err
	}
	entries, err := root.ReadDir(".")
	if err != nil {
		lock.Close()
		return nil, err
	}
	for _, entry := range entries {
		if entry.Name() != dir && strings.EqualFold(entry.Name(), dir) {
			lock.Close()
			return nil, ErrPackageExists
		}
	}
	tx := &eventTransaction{root: root, dir: dir, journal: eventJournal(dir), lock: lock, beforeReplace: p.beforeEventReplace}
	if err := tx.resume(); err != nil {
		lock.Close()
		return nil, err
	}
	return tx, nil
}

func (tx *eventTransaction) prepare() (string, error) {
	stage := path.Join(tx.journal, "preparing")
	if err := tx.root.RemoveAll(stage); err != nil {
		return "", err
	}
	if err := tx.root.MkdirAll(path.Join(stage, "next"), 0700); err != nil {
		return "", err
	}
	if err := tx.root.MkdirAll(path.Join(stage, "previous"), 0700); err != nil {
		return "", err
	}
	return stage, nil
}

func (tx *eventTransaction) commit(stage string, files []eventReplacement) error {
	// Keep the previous public sidecars and metadata until the new manifest
	// is durable. A pre-existing, unowned filename must never be adopted.
	for _, f := range files {
		public := path.Join(tx.dir, f.Name)
		exists, err := tx.root.Exists(public)
		if err != nil {
			return err
		}
		if exists != (f.Before != "") {
			return ErrPackageExists
		}
		if exists {
			_, hash, err := tx.root.CopyFileFrom(tx.root, public, path.Join(stage, "previous", f.Name), 0600)
			if err != nil || hash != f.Before {
				return errors.Join(ErrStoredFileMismatch, err)
			}
		}
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return err
	}
	if err := tx.root.WriteFile(path.Join(stage, "intent.json"), raw, 0600); err != nil {
		return err
	}
	remaining, err := tx.remaining(stage, files)
	if err != nil {
		return err
	}
	// Make the intent active and publish all replacements while the root
	// catalog writer is excluded. Large copies and hashes are already done.
	lock, err := tx.root.AcquireExclusiveLock(context.Background(), ".archive-catalog.csv.lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	pending := path.Join(tx.journal, "pending")
	if err := tx.root.Rename(stage, pending); err != nil {
		return err
	}
	return tx.finish(pending, remaining)
}

func (tx *eventTransaction) resume() error {
	pending := path.Join(tx.journal, "pending")
	exists, err := tx.root.Exists(pending)
	if err != nil || !exists {
		return err
	}
	lock, err := tx.root.AcquireExclusiveLock(context.Background(), ".archive-catalog.csv.lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	raw, err := tx.root.ReadFile(path.Join(pending, "intent.json"))
	if err != nil {
		return err
	}
	var files []eventReplacement
	if json.Unmarshal(raw, &files) != nil {
		return ErrInvalidRequest
	}
	remaining, err := tx.remaining(pending, files)
	if err != nil {
		return err
	}
	return tx.finish(pending, remaining)
}

func (tx *eventTransaction) remaining(pending string, files []eventReplacement) ([]eventReplacement, error) {
	if len(files) < 2 || files[len(files)-1].Name != eventManifestName {
		return nil, ErrInvalidRequest
	}
	seen := map[string]bool{}
	// Validate every remaining file before advancing another replacement.
	var remaining []eventReplacement
	for _, f := range files {
		key := strings.ToLower(f.Name)
		if !directEventName(f.Name) || seen[key] || !checksumPattern.MatchString(f.After) || (f.Before != "" && !checksumPattern.MatchString(f.Before)) {
			return nil, ErrInvalidRequest
		}
		seen[key] = true
		public := path.Join(tx.dir, f.Name)
		exists, err := tx.root.Exists(public)
		if err != nil {
			return nil, err
		}
		var observed string
		if exists {
			_, observed, err = tx.root.FileSHA256(public)
			if err != nil {
				return nil, err
			}
		}
		if observed == f.After {
			continue
		}
		if observed != f.Before {
			return nil, ErrStoredFileMismatch
		}
		_, hash, err := tx.root.FileSHA256(path.Join(pending, "next", f.Name))
		if err != nil || hash != f.After {
			return nil, errors.Join(ErrStoredFileMismatch, err)
		}
		remaining = append(remaining, f)
	}
	return remaining, nil
}

func (tx *eventTransaction) finish(pending string, remaining []eventReplacement) error {
	if err := tx.root.MkdirAll(tx.dir, 0755); err != nil {
		return err
	}
	for _, f := range remaining {
		if tx.beforeReplace != nil {
			if err := tx.beforeReplace(f.Name); err != nil {
				return err
			}
		}
		if err := tx.root.Rename(path.Join(pending, "next", f.Name), path.Join(tx.dir, f.Name)); err != nil {
			return err
		}
	}
	// A crash during cleanup cannot leave a half-deleted active intent.
	done := path.Join(tx.journal, "finished")
	if err := tx.root.RemoveAll(done); err != nil {
		return err
	}
	if err := tx.root.Rename(pending, done); err != nil {
		return err
	}
	return tx.root.RemoveAll(done)
}
