//go:build windows

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/archivecatalog"
	"videoarchive/internal/adapter/bootconfig"
	"videoarchive/internal/adapter/sqlitecommand"
	"videoarchive/internal/adapter/windowsvolume"
	"videoarchive/internal/application/archivepreservation"
	"videoarchive/internal/core/archive"
)

// Run against the real two-device test installation after the operator has
// reviewed and approved the card in its separate Control process.
func TestWindowsApplyApprovedCardAcrossTwoPhysicalDevices(t *testing.T) {
	if os.Getenv("ARCHIVE_PRESERVATION_TWO_DISK") != "1" {
		t.Skip("explicit two-disk acceptance")
	}
	get := func(name string) string {
		v := os.Getenv("ARCHIVE_PRESERVATION_" + name)
		if v == "" {
			t.Fatal("missing " + name)
		}
		return v
	}
	cfg, media, key := get("CONFIG"), get("MEDIA_EXE"), get("CARD")
	onScratch := func(name string) bool {
		return strings.HasPrefix(strings.ToLower(filepath.Clean(name)), "c:\\archive\\scratch\\")
	}
	c, err := bootconfig.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !onScratch(cfg) || !onScratch(c.DatabasePath) {
		t.Fatal("expected isolated C test config and database")
	}
	// Query actual physical identity before the child starts. D and aliases
	// for its disk are excluded even when another drive letter is configured.
	device := func(dir string) string {
		r, err := archive.OpenStorageRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		d, err := windowsvolume.PreservationDevice(r)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	protected := device("D:\\")
	if device(filepath.Dir(c.DatabasePath)) == protected {
		t.Fatal("test ledger is on the source-only device")
	}
	primaryID, replicaID := get("PRIMARY"), get("REPLICA")
	var primary, replica string
	for _, st := range c.Storages {
		if st.StorageID == primaryID {
			primary = st.Root
		}
		if st.StorageID == replicaID {
			replica = st.Root
		}
	}
	if !onScratch(primary) || !filepath.IsAbs(replica) || !strings.EqualFold(filepath.Base(replica), "archive-preservation-test") {
		t.Fatal("expected C scratch primary and dedicated replica test root")
	}
	first, second := device(primary), device(replica)
	if first == second || first == protected || second == protected {
		t.Fatal("test archives require independent, writable test disks distinct from DATA18")
	}
	// Validate the card's actual storage selections before passing its key
	// to a write-capable process.
	store, err := sqlitecommand.Open(c.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	svc := archivepreservation.Service{Store: store}
	card, err := svc.Card(key)
	store.Close()
	if err != nil || card.Approval == nil || card.Spec.Primary != primaryID || card.Spec.Replica != replicaID || card.Spec.PrimaryDevice != first || card.Spec.ReplicaDevice != second {
		t.Fatal("card does not approve these exact test devices", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Hour)
	defer cancel()
	var receipt *archivebundle.PreservationReceipt
	var completed archivepreservation.Card
	for attempt := 0; attempt < 2; attempt++ {
		cmd := exec.CommandContext(ctx, media, "preservation", "apply", "-config", cfg, "-card", key)
		cmd.Stderr = os.Stderr
		raw, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		var result struct{ Card archivepreservation.Card }
		if json.Unmarshal(raw, &result) != nil || result.Card.Receipt == nil || archive.ValidateCommit(result.Card.Receipt.Evidence) != nil || !reflect.DeepEqual(result.Card.Approval, card.Approval) {
			t.Fatal("invalid completion")
		}
		if attempt == 1 && !reflect.DeepEqual(receipt, result.Card.Receipt) {
			t.Fatal("replay changed receipt")
		}
		receipt = result.Card.Receipt
		completed = result.Card
	}
	for _, dir := range []string{primary, replica} {
		r, err := archive.OpenStorageRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		publisher, err := archivebundle.NewPublisher(r, r)
		if err != nil {
			t.Fatal(err)
		}
		current, err := publisher.Current(card.Spec.PackageID)
		if err != nil || current.State != archive.PackageCommitted || current.ManifestDigest != completed.CommittedManifest || current.Revision != completed.CommittedRevision {
			t.Fatal("package on test device disagrees with completion", dir, current, err)
		}
		reconciler, err := archivecatalog.NewReconciler(r)
		if err != nil {
			t.Fatal(err)
		}
		verification, err := reconciler.Verify()
		if err != nil {
			t.Fatal(err)
		}
		matches := 0
		for _, entry := range verification.Entries {
			if entry.PackageID == card.Spec.PackageID && entry.State == archivecatalog.ConsistencyCurrent && entry.ResultFolder == card.Spec.Directory {
				matches++
			}
		}
		if matches != 1 {
			t.Fatal("expected one reconciled catalog row for the committed package", dir, verification.Entries)
		}
		t.Logf("root=%s revision=%d manifest=%s catalog_sha256=%s", dir, current.Revision, current.ManifestDigest, verification.CatalogSHA256)
	}
	t.Logf("package=%s approved_revision=%d approved_sha256=%s primary=%s replica=%s approval=%s verified=%s", card.Spec.PackageID, card.Spec.Revision, card.Spec.Manifest, first, second, card.Approval.ID, receipt.Evidence.Manifest.VerifiedAt)
}
