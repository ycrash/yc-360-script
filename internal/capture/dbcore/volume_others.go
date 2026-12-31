//go:build !windows

package dbcore

import "github.com/shirou/gopsutil/v3/disk"

// volumeUsage measures the volume that holds path. On Linux and macOS the free space
// is what statfs gives a process without privileges.
func volumeUsage(path string) (VolumeUsage, error) {
	usage, err := disk.Usage(path)
	if err != nil {
		return VolumeUsage{}, err
	}

	return VolumeUsage{Total: usage.Total, Available: usage.Free}, nil
}
