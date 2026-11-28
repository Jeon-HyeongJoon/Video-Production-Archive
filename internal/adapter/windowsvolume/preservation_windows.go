//go:build windows

package windowsvolume

import (
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/stableid"
)

// PreservationDevice uses the volume GUID of the opened directory handle.
// Never substitute a volume ID, partition, mount point, or drive letter for
// the physical device. Virtual, network and multi-extent media fail closed.
func PreservationDevice(root *archive.StorageRoot) (string, error) {
	dir, err := root.DirectoryHandle()
	if err != nil {
		return "", err
	}
	defer dir.Close()
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(dir.Fd()), &buf[0], uint32(len(buf)), 1)
	if err != nil || n >= uint32(len(buf)) {
		return "", ErrObservationFailed
	}
	name := windows.UTF16ToString(buf[:n])
	volume, _, ok := strings.Cut(name, "}\\")
	if !ok || !strings.HasPrefix(strings.ToLower(volume), "\\\\?\\volume{") {
		return "", ErrObservationFailed
	}
	open := func(path string) (windows.Handle, error) {
		ptr, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return 0, err
		}
		return windows.CreateFile(ptr, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
	}
	handle, err := open(volume + "}")
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	number, err := volumeDiskNumber(handle)
	if err != nil {
		return "", err
	}
	disk, err := open(fmt.Sprintf("\\\\.\\PhysicalDrive%d", number))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(disk)
	d, err := descriptorForHandle(disk)
	if err != nil || strings.TrimSpace(d.serial) == "" {
		return "", ErrObservationFailed
	}
	switch d.busType {
	case 3, 4, 7, 10, 11, 12, 13, 17: // ATA, 1394, USB, SAS, SATA, SD, MMC, NVMe
		return stableid.FromParts("disk", strings.ToUpper(strings.TrimSpace(d.serial))), nil
	default:
		return "", ErrObservationFailed
	}
}
