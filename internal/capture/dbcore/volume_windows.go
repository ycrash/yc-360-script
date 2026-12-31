//go:build windows

package dbcore

import "golang.org/x/sys/windows"

// volumeUsage measures the volume that holds path. The free space is what the volume
// gives this process, quotas included.
func volumeUsage(path string) (VolumeUsage, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return VolumeUsage{}, err
	}

	var available, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(name, &available, &total, &free); err != nil {
		return VolumeUsage{}, err
	}

	return VolumeUsage{Total: total, Available: available}, nil
}
