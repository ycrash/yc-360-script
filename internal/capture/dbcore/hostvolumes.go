package dbcore

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strconv"
)

// hostVolumesSource is HostVolumesBlock's source=.
const hostVolumesSource = "host_volumes"

var hostVolumesColumns = []string{"directory", "path", "used_bytes", "total_bytes", "error"}

// reasonPermissionDenied is reason= on a block the role may not read, and a
// host_volumes row's error= for a directory the agent may not read.
const reasonPermissionDenied = "permission_denied"

// reasonSettingsUnread is host_volumes' reason= where cycles have connected since the
// agent started but no read of the server's settings named the directories.
const reasonSettingsUnread = "settings_unread"

// A host_volumes row's error= for a directory that could not be measured, other than
// for want of permission.
const (
	volumeErrorNotFound = "not_found"
	volumeErrorOther    = "other"
)

// VolumeDirectory is one of the database's directories whose volume host_volumes
// measures.
type VolumeDirectory struct {
	// Name is the row's directory=, such as data_directory or wal.
	Name string
	Path string
}

// VolumeDirectories are the database's directories as it last named them, kept for
// the length of the process, so that host_volumes measures them also in a cycle that
// could not read them.
type VolumeDirectories struct {
	list []VolumeDirectory
	set  bool
}

// Set records the directories the database named in a cycle; none where the role
// may not read them.
func (d *VolumeDirectories) Set(list []VolumeDirectory) {
	d.list, d.set = list, true
}

// VolumeUsage is a volume's size, and the space on it that a process without
// privileges may still use, in bytes.
type VolumeUsage struct {
	Total     uint64
	Available uint64
}

// HostVolumesBlock is the sample's host_volumes block: the disk usage of the volumes
// that hold the database's directories, one row each. It describes the machine the
// agent runs on, so a sample has it only where the same-host block answered yes. It
// needs no connection, and measures the directories last named.
type HostVolumesBlock[Q, E any] struct {
	// SameHost is the sample's same-host block, read before this one.
	SameHost *SameHostBlock[Q, E]

	// Directories are the directories to measure, named by the engine's read of the
	// server's settings.
	Directories *VolumeDirectories

	// Usage measures the volume that holds path; nil reads it from this machine.
	// Replaced in tests.
	Usage func(path string) (VolumeUsage, error)
}

// Info implements SampleBlock.
func (b *HostVolumesBlock[Q, E]) Info() BlockInfo { return BlockInfo{Source: hostVolumesSource} }

// Applies implements ConditionalBlock: the block is in the sample only where the
// cycle's same-host answer is yes.
func (b *HostVolumesBlock[Q, E]) Applies(Cycle[Q, E]) bool {
	return b.SameHost.answer.OnDBHost == OnDBHostYes
}

// Read measures each directory's volume. A directory that cannot be measured keeps
// its row, with empty sizes and an error=. With no directories the block has no rows
// and says why: no connection since the agent started, no read that named them, or
// the role may not read them. The block runs no statement, so its times are empty.
func (b *HostVolumesBlock[Q, E]) Read(_ context.Context, cycle Cycle[Q, E], body io.Writer) (SampleHeader, error) {
	header := SampleHeader{Status: StatusOK}

	var rows [][]string

	switch {
	case !b.Directories.set && !cycle.ConnectedSinceStart():
		header.Fields = []HeaderField{{Key: "reason", Value: HostReasonNoConnection}}

	case !b.Directories.set:
		header.Fields = []HeaderField{{Key: "reason", Value: reasonSettingsUnread}}

	case len(b.Directories.list) == 0:
		header.Fields = []HeaderField{{Key: "reason", Value: reasonPermissionDenied}}

	default:
		for _, directory := range b.Directories.list {
			rows = append(rows, b.row(directory))
		}
	}

	header.Rows = len(rows)

	return header, WriteRows(body, hostVolumesColumns, rows)
}

// row is a directory's row. used_bytes is the total less the space still available
// to a process without privileges, so a volume whose only free space is reserved for
// the superuser reads as full.
func (b *HostVolumesBlock[Q, E]) row(directory VolumeDirectory) []string {
	usage, err := b.usage(directory.Path)
	if err != nil {
		return []string{directory.Name, directory.Path, "", "", volumeError(err)}
	}

	used := usage.Total - min(usage.Available, usage.Total)

	return []string{
		directory.Name,
		directory.Path,
		strconv.FormatUint(used, 10),
		strconv.FormatUint(usage.Total, 10),
		"",
	}
}

func (b *HostVolumesBlock[Q, E]) usage(path string) (VolumeUsage, error) {
	if b.Usage != nil {
		return b.Usage(path)
	}

	return volumeUsage(path)
}

// volumeError is the error= for a directory that could not be measured.
func volumeError(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return reasonPermissionDenied
	case errors.Is(err, fs.ErrNotExist):
		return volumeErrorNotFound
	default:
		return volumeErrorOther
	}
}
