package mysql

import (
	"context"
	"path/filepath"

	"yc-agent/internal/capture/dbcore"
)

// m3SameHost runs the full capture's same-host test in an M3 cycle, over the held
// connection.
type m3SameHost struct {
	// inspect is the process table to check; nil is this machine's.
	inspect processLister
}

// check reads the server's start and the paths that support a yes, and looks for the
// server among this machine's processes.
func (h m3SameHost) check(ctx context.Context, c MonitorCycle) dbcore.SameHostCheck {
	row, err := readSameHostRow(ctx, c.Querier, c.Sample, c.Sample.Engine.Variant)
	if err != nil {
		return dbcore.SameHostCheck{
			Answer: dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostUnknown, Reason: hostReasonUptimeUnread},
			Reads:  row.reads,
			Err:    err,
			Status: readStatus(err),
		}
	}

	return dbcore.SameHostCheck{Answer: checkSameHost(ctx, row.facts(), h.inspect), Reads: row.reads}
}

// volumeDirectories are the directories whose volumes host_volumes measures, as the
// server names them: the data directory, and the binary log's directory where binary
// logging is on.
func volumeDirectories(datadir, logBinBasename string) []dbcore.VolumeDirectory {
	var directories []dbcore.VolumeDirectory

	if datadir != "" {
		directories = append(directories, dbcore.VolumeDirectory{Name: "datadir", Path: datadir})
	}

	if logBinBasename != "" {
		directories = append(directories, dbcore.VolumeDirectory{Name: "binary_log", Path: filepath.Dir(logBinBasename)})
	}

	return directories
}
