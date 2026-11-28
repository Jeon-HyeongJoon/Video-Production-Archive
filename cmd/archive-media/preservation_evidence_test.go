package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/sqliteevidence"
	"videoarchive/internal/application/archivepreservation"
	"videoarchive/internal/application/capability"
)

func TestPreservationCLIReportsVerifiedCardAndFailedReplay(t *testing.T) {
	store, err := sqliteevidence.Open(filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	card := archivepreservation.Card{Spec: archivebundle.PreservationSpec{PackageID: "pkg", QCID: "qc", QCDigest: "hash", JobID: "job", Manifest: "manifest"}}
	_, run, err := observePreservation(context.Background(), store, "review", "pkg", func() (archivepreservation.Card, error) { return card, nil })
	if err != nil {
		t.Fatal(err)
	}
	log, err := store.ByRun(context.Background(), run)
	if err != nil || len(log) != 3 || log[2].Phase != capability.EvidenceCompleted || log[2].ResultIDs[0] != card.Spec.Key() || log[2].VerificationReferences[0] != "qc" {
		t.Fatal(log, err)
	}
	failed := errors.New("replica failed verification")
	_, run, err = observePreservation(context.Background(), store, "apply", card.Spec.Key(), func() (archivepreservation.Card, error) { return archivepreservation.Card{}, failed })
	if !errors.Is(err, failed) {
		t.Fatal(err)
	}
	log, err = store.ByRun(context.Background(), run)
	if err != nil || len(log) != 3 || log[2].Phase != capability.EvidenceFailed || len(log[2].ResultIDs) != 0 {
		t.Fatal(log, err)
	}
}
