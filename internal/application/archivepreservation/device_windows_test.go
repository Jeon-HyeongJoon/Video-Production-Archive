//go:build windows

package archivepreservation_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"videoarchive/internal/adapter/archivebundle"
	"videoarchive/internal/adapter/windowsvolume"
	"videoarchive/internal/core/archive"
)

func TestWindowsRejectsTwoRegisteredArchivesOnTheActualCDevice(t *testing.T) {
	if os.Getenv("ARCHIVE_PRESERVATION_C_TEST") != "1" {
		t.Skip("isolated C drive test")
	}
	parent := strings.ToLower(filepath.Clean(os.TempDir()))
	if !strings.HasPrefix(parent, "c:\\archive\\scratch\\") {
		t.Fatal("TEMP must be in C:/Archive/scratch")
	}
	f := fixture(t, archive.PackageLayoutEventFolder)
	f.s.Device = windowsvolume.PreservationDevice
	a, err := f.s.Device(f.primary)
	assertOK(t, err)
	b, err := f.s.Device(f.mirror)
	assertOK(t, err)
	if a == "" || a != b {
		t.Fatal("expected a single actual physical device", a, b)
	}
	before, err := f.mirror.ReadFile("event/event.json")
	assertOK(t, err)
	_, err = f.s.Prepare(f.sel)
	if !errors.Is(err, archivebundle.ErrSamePhysicalDevice) {
		t.Fatalf("expected actual disk identity rejection, got %v", err)
	}
	all, err := f.publisher.Current(f.sel.PackageID)
	assertOK(t, err)
	after, err := f.mirror.ReadFile("event/event.json")
	assertOK(t, err)
	if string(before) != string(after) || all.State != archive.PackageStored {
		t.Fatal("same-device attempt changed package files")
	}
	t.Logf("primary=%s replica=%s state=%s mirror_event_sha256=%s", a, b, all.State, digest(after))
}
