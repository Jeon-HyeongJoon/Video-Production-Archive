//go:build !windows

package windowsvolume

import "videoarchive/internal/core/archive"

func PreservationDevice(root *archive.StorageRoot) (string, error) { return "", ErrObservationFailed }
